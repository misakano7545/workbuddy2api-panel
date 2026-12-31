// Package usage 记录并聚合逐请求 token 用量，供面板「用量」视图展示。
//
// 与 internal/pool 的 TokenUsage 的区别：
//   - pool 的 TokenUsage 是**每账号一个累计计数器**，只保留总量与「最近一次」，
//     没有时间维度，也无法按模型/时间下钻；
//   - 本包按 (时间片, realm, uid, model, rate) 分桶累计，因此可以出「今天各模型各用了多少」
//     「这一小时 prompt 涨得多快」这类问题，且能长期保留。
//
// 保留策略（分片粒度自动降级，总量因此有界）：
//   - 近 hourlyKeep 小时内：小时桶（细粒度，看尖峰）
//   - 更早：折叠为日桶，**永久保留**（看长期趋势）
//
// 落盘：data/usage.json，原子替换 + 防抖刷新（默认 30s），重启不丢。
// 桶数上界 ≈ 账号数 × 模型数 × (hourlyKeep + 已过天数)，实测单桶约 90 字节。
package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
)

// hourlyKeep 小时桶的保留时长；超出后折叠为日桶。
const hourlyKeep = 90 * 24 * time.Hour

// flushInterval 防抖落盘间隔。
const flushInterval = 30 * time.Second

// maxBuckets 桶数硬上限。超过时立即触发一次折叠，避免异常流量把内存/文件撑爆。
// var 而非 const：测试要把它调小才能覆盖该守卫。
var maxBuckets = 400_000

// hourLayout / dayLayout 分片键的时间格式（本地时区，与用户直觉一致）。
const (
	hourLayout = "2006-01-02T15"
	dayLayout  = "2006-01-02"
)

// fileVersion 是 usage.json 的当前格式版本。版本 2 增加积分观测字段，版本 3
// 增加模型生效倍率分区，版本 4 增加前缀缓存命中/未命中累计，版本 5 增加首帧
// 等待（TTFT）累计；版本 6 增加计费请求（credit>0）的 token 子集，供积分效用
// 统计剔除免费/限免请求；旧版本缺失字段按零值加载，旧数据不会丢弃。
const fileVersion = 6

// bucket 一个 (时间片, realm, uid, model, rate) 的累计量。
// JSON 字段名刻意取短，因为桶数量会随时间增长。
type bucket struct {
	Scope string `json:"s"` // "h:2006-01-02T15" 或 "d:2006-01-02"
	Realm string `json:"r"`
	UID   string `json:"u"`
	Model string `json:"m"`
	// Rate 请求时生效的积分倍率（规范化数值；旧桶为空）。上游 PR #69 引入：
	// 同一模型不同倍率档分开聚合，才能算准「这段倍率下的积分/Token」。
	Rate  string  `json:"x,omitempty"`
	Req   int64   `json:"q"`  // 请求数（含失败）
	Err   int64   `json:"e"`  // 失败数
	PT    int64   `json:"p"`  // prompt tokens
	CT    int64   `json:"c"`  // completion tokens
	TT    int64   `json:"t"`  // total tokens（上游给什么用什么的合计）
	CH    int64   `json:"ch"` // prompt 缓存命中 token
	CM    int64   `json:"cm"` // prompt 缓存未命中 token
	LatMs int64   `json:"l"`  // 延迟累计（ms）
	LatN  int64   `json:"ln"` // 延迟样本数
	TPS   float64 `json:"v"`  // 吐字速率累计
	TPSN  int64   `json:"vn"` // 速率样本数
	// TtfbMs/TtfbN 首帧等待（TTFT）累计（ms）与样本数。仅流式请求有首帧观测；
	// 非流式没有「首个 data 帧」→ 不计样本。无样本时均值不输出（不冒充 0ms）。
	TtfbMs int64 `json:"fm,omitempty"`
	TtfbN  int64 `json:"fn,omitempty"`
	// CR 本片实测扣费积分（上游末帧 usage.credit 累计）。仅统计拿到 credit 的请求：
	// 免费/限免请求记 0，没观测到 credit 的请求不参与，避免把"没测到"算成"没花钱"。
	CR float64 `json:"cr"`
	// CRN/CRT 同一次请求同时拿到 credit 与 token 的样本数/Token 合计（换算比例分母）。
	CRN int64 `json:"cn,omitempty"`
	CRT int64 `json:"ct,omitempty"`
	// PCH/PCM/PCO/PCT 只累计真正扣费（credit>0）请求的 token（缓存命中/未命中/输出/合计）；
	// CRPN 是这类请求的样本数。积分效用统计（平均积分/1M Token、100 积分≈官网价）
	// 用它剔除 credit=0 的免费/限免请求；旧桶缺字段时按 CR>0 回退整桶 token。
	PCH  int64 `json:"pch,omitempty"`
	PCM  int64 `json:"pcm,omitempty"`
	PCO  int64 `json:"pco,omitempty"`
	PCT  int64 `json:"pct,omitempty"`
	CRPN int64 `json:"cp,omitempty"`
}

// file 落盘结构。
type file struct {
	Version int      `json:"version"`
	Saved   string   `json:"saved"`
	Buckets []bucket `json:"buckets"`
}

// Recorder 并发安全的用量记录器。
type Recorder struct {
	mu      sync.Mutex
	path    string
	buckets map[string]*bucket // key: scope|realm|uid|model|rate
	dirty   bool
	started time.Time

	// 落盘失败观测（进 Snapshot，面板可见「用量文件已 N 轮没写成功」）：
	// 失败计数 + 最近一次错误。dirty 在失败后立即置回 true，等下个 tick 重试。
	lastErr       string
	failedFlushes int

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	// flushMu 串行化落盘（快照→写盘→rename 整段）：后台 ticker 与面板 Save() 可并发进
	// flush，没有它时旧快照会盖掉新快照并把 dirty 清掉。锁序：先 flushMu 后 mu。
	flushMu sync.Mutex

	// aliasMerge 统计层模型别名归并（默认关，见 SetAliasMerge）：聚合时把
	// models.aliases 里的客户端名并到它指向的真实模型。只影响报表口径，
	// 不改桶的存储键——开关随时关掉，历史数据立即按原样呈现。
	aliasMerge func(realm, model string) string
}

// New 创建记录器。path 为空时禁用落盘（纯内存，测试用）。
func New(path string) *Recorder {
	r := &Recorder{
		path:    path,
		buckets: make(map[string]*bucket),
		started: time.Now(),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	if path != "" {
		if err := r.load(); err != nil {
			log.Printf("[usage] 读取 %s 失败（从零开始）: %v", path, err)
		}
	}
	return r
}

// Start 启动后台防抖落盘与折叠。Stop 前一直运行。
func (r *Recorder) Start() {
	go func() {
		defer close(r.done)
		t := time.NewTicker(flushInterval)
		defer t.Stop()
		for {
			select {
			case <-r.stop:
				r.flush(true)
				return
			case <-t.C:
				r.mu.Lock()
				n := len(r.buckets)
				r.mu.Unlock()
				if n > maxBuckets {
					r.Rollup(time.Now())
				}
				r.flush(false)
			}
		}
	}()
}

// Stop 停止后台循环并做最后一次落盘。
func (r *Recorder) Stop() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}

// Delta 一次请求尝试的用量增量（与 pool.TokenUsageDelta 同形，避免包间依赖）。
type Delta struct {
	PromptTokens     int64
	HasPromptTokens  bool
	CompletionTokens int64
	HasCompletion    bool
	TotalTokens      int64
	HasTotal         bool
	LatencyMs        int64
	HasLatency       bool
	TokensPerSecond  float64
	HasTPS           bool
	// TTFBMs 首帧等待（ms）；只有流式有首帧观测，非流式 HasTTFB=false。
	TTFBMs  int64
	HasTTFB bool
	// 上游 usage 的 prompt 缓存命中/未命中 token。
	CacheHitTokens  int64
	CacheMissTokens int64
	HasCache        bool
	// 上游末帧 usage.credit：本次请求的真实扣费积分。没观测到 → HasCredit=false，
	// 该次不参与积分累计（与 token 的"有就给"同口径）。
	Credit    float64
	HasCredit bool
	// ModelRate 请求时生效的积分倍率（规范化数值文本；目录缓存取不到则为空）。
	ModelRate string
}

// Add 记录一次请求尝试。
//
// ok=false 表示该次尝试失败（传输错误 / 上游 >=400 / 解析失败）。失败尝试通常
// 没有 usage，但**仍要计入请求数与失败数**——重试放大正是靠这一列才看得出来。
func (r *Recorder) Add(now time.Time, realm, uid, model string, d Delta, ok bool) {
	if r == nil {
		return
	}
	if realm == "" {
		realm = "cn"
	}
	if model == "" {
		model = "(unknown)"
	}
	scope := "h:" + now.Format(hourLayout)
	key := scope + "|" + realm + "|" + uid + "|" + model + "|" + d.ModelRate

	r.mu.Lock()
	defer r.mu.Unlock()

	b := r.buckets[key]
	if b == nil {
		b = &bucket{Scope: scope, Realm: realm, UID: uid, Model: model, Rate: d.ModelRate}
		r.buckets[key] = b
	}
	b.Req++
	if !ok {
		b.Err++
	}
	if d.HasPromptTokens {
		b.PT += d.PromptTokens
	}
	if d.HasCompletion {
		b.CT += d.CompletionTokens
	}
	if d.HasTotal {
		b.TT += d.TotalTokens
	} else if d.HasPromptTokens || d.HasCompletion {
		// 上游没给 total：用 pt+ct 兜底，保证总量口径连续。
		b.TT += d.PromptTokens + d.CompletionTokens
	}
	if d.HasCredit {
		b.CR += d.Credit
		b.CRN++
		// 比例只使用同一次请求同时具备 credit 与 token 的样本，避免把
		// 仅 token 的旧记录或仅 credit 的观测混进分母。
		if d.HasTotal {
			b.CRT += d.TotalTokens
		} else if d.HasPromptTokens || d.HasCompletion {
			b.CRT += d.PromptTokens + d.CompletionTokens
		}
		// 只有真正扣费（credit>0）的请求才计入积分效用分子/分母；免费/限免（credit=0）
		// 保留在总 token/请求数里，但不参与积分效用折算（否则大流量 0 积分把比值拉爆）。
		if d.Credit > 0 {
			b.CRPN++
			if d.HasCache {
				b.PCH += d.CacheHitTokens
				b.PCM += d.CacheMissTokens
			} else if d.HasPromptTokens {
				b.PCM += d.PromptTokens
			}
			if d.HasCompletion {
				b.PCO += d.CompletionTokens
			} else if d.HasTotal && d.HasPromptTokens && d.TotalTokens > d.PromptTokens {
				b.PCO += d.TotalTokens - d.PromptTokens
			}
			if d.HasTotal {
				b.PCT += d.TotalTokens
			} else if d.HasPromptTokens || d.HasCompletion {
				b.PCT += d.PromptTokens + d.CompletionTokens
			}
		}
	}
	if d.HasLatency {
		b.LatMs += d.LatencyMs
		b.LatN++
	}
	if d.HasTPS {
		b.TPS += d.TokensPerSecond
		b.TPSN++
	}
	if d.HasTTFB {
		b.TtfbMs += d.TTFBMs
		b.TtfbN++
	}
	if d.HasCache {
		b.CH += d.CacheHitTokens
		b.CM += d.CacheMissTokens
	}
	r.dirty = true
}

// Rollup 把超出 hourlyKeep 的小时桶折叠为日桶（按本地日历日）；桶数超 maxBuckets
// 时额外从最旧的小时桶开始折（否则那个硬上限是空转，见下）。
// 幂等：同一小时反复折叠不会重复计数（先累加再删源桶）。
func (r *Recorder) Rollup(now time.Time) {
	if r == nil {
		return
	}
	cutoff := now.Add(-hourlyKeep)

	r.mu.Lock()
	defer r.mu.Unlock()

	type move struct {
		from, to string
		ts       time.Time
	}
	// 候选 = 全部小时桶（该不该折在下面的应用循环里判：年龄达标 或 桶数超硬上限）。
	// 上限是硬性的：Start 的守卫超限时调的就是本函数，只折 90 天前的桶在异常流量下
	// 永远折不下来（新桶都在保留窗口内）——那守卫等于空转。
	// 天花板：若每个 (账号,模型,倍率) 每小时都唯一，折叠无损但降不下来，这种情况
	// 只能靠保留策略兜（无损折叠换不来更小的上界）。
	var cand []move
	for k, b := range r.buckets {
		if !strings.HasPrefix(b.Scope, "h:") {
			continue
		}
		ts, err := time.ParseInLocation(hourLayout, strings.TrimPrefix(b.Scope, "h:"), time.Local)
		if err != nil {
			continue
		}
		day := "d:" + ts.Format(dayLayout)
		cand = append(cand, move{k, day + "|" + b.Realm + "|" + b.UID + "|" + b.Model + "|" + b.Rate, ts})
	}
	sort.Slice(cand, func(i, j int) bool { return cand[i].ts.Before(cand[j].ts) })
	folded := 0
	for _, m := range cand {
		src := r.buckets[m.from]
		if src == nil {
			continue
		}
		// 没到龄且桶数没超限 → 保留细粒度；超限时逐个折最旧的，直到回到上限内
		// （折一个不一定减少总量：目标日桶可能是新建的，所以按当前桶数判而非折叠次数）。
		if !m.ts.Before(cutoff) && len(r.buckets) <= maxBuckets {
			continue
		}
		dst := r.buckets[m.to]
		if dst == nil {
			cp := *src
			cp.Scope = strings.SplitN(m.to, "|", 2)[0]
			dst = &cp
			r.buckets[m.to] = dst
		} else {
			dst.Req += src.Req
			dst.Err += src.Err
			dst.PT += src.PT
			dst.CT += src.CT
			dst.TT += src.TT
			dst.CH += src.CH
			dst.CM += src.CM
			dst.CR += src.CR
			dst.LatMs += src.LatMs
			dst.LatN += src.LatN
			dst.TPS += src.TPS
			dst.TPSN += src.TPSN
			dst.TtfbMs += src.TtfbMs
			dst.TtfbN += src.TtfbN
			dst.CRN += src.CRN
			dst.CRT += src.CRT
			dst.PCH += src.PCH
			dst.PCM += src.PCM
			dst.PCO += src.PCO
			dst.PCT += src.PCT
			dst.CRPN += src.CRPN
		}
		delete(r.buckets, m.from)
		folded++
	}
	if folded > 0 {
		r.dirty = true
		log.Printf("[usage] 折叠 %d 个小时桶为日桶（保留 %v 细粒度，现 %d 桶）", folded, hourlyKeep, len(r.buckets))
	}
}

// ---------------------------------------------------------------- 持久化 ----

func (r *Recorder) load() error {
	// safefile.Read：正文坏（掉电留全 0、被截断）时回退 .bak，统计不归零。
	raw, err := safefile.Read(r.path, nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		return err
	}
	for i := range f.Buckets {
		b := f.Buckets[i]
		r.buckets[b.Scope+"|"+b.Realm+"|"+b.UID+"|"+b.Model+"|"+b.Rate] = &b
	}
	log.Printf("[usage] 已恢复 %d 个用量桶（%s）", len(r.buckets), r.path)
	return nil
}

func (r *Recorder) flush(force bool) {
	if r == nil || r.path == "" {
		return
	}
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.mu.Lock()
	if !r.dirty && !force {
		r.mu.Unlock()
		return
	}
	snap := file{Version: fileVersion, Saved: time.Now().Format(time.RFC3339), Buckets: make([]bucket, 0, len(r.buckets))}
	for _, b := range r.buckets {
		snap.Buckets = append(snap.Buckets, *b)
	}
	r.dirty = false
	r.mu.Unlock()

	raw, err := json.Marshal(snap)
	if err != nil {
		r.noteFlushFailure("序列化失败", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		r.noteFlushFailure("建目录失败", err)
		return
	}
	if err := safefile.WriteKeep(r.path, raw, 0o600); err != nil {
		r.noteFlushFailure("原子替换失败", err)
	}
}

// noteFlushFailure 记一次落盘失败并恢复 dirty：此前 dirty 在写盘前就被清掉且
// 失败不恢复——若无新请求进来，后续每轮 flush 都直接跳过，改动只能等下一次
// Add 或进程退出兜底，期间进程崩溃即丢一个防抖周期的数据。
func (r *Recorder) noteFlushFailure(stage string, err error) {
	log.Printf("[usage] %s: %v", stage, err)
	r.mu.Lock()
	r.dirty = true
	r.lastErr = stage + ": " + err.Error()
	r.failedFlushes++
	r.mu.Unlock()
}

// Save 立即落盘（面板「刷新」或关闭前调用）。
func (r *Recorder) Save() { r.flush(true) }

// ---------------------------------------------------------------- 聚合 ----

// paidSampleCount 桶内真正扣费（credit>0）的积分样本数。
// 新桶读 CRPN；旧桶没有 CRPN 时：CR>0 视为全部样本都是计费样本（历史上没有免费流量混入），
// CR==0 则视为只有免费/无有效扣费样本 → 0（积分效用剔除）。
func paidSampleCount(b *bucket) int64 {
	if b == nil {
		return 0
	}
	if b.CRPN > 0 {
		return b.CRPN
	}
	if b.CR > 0 {
		return b.CRN
	}
	return 0
}

// paidTokens 桶内真正扣费（credit>0）请求的 token 合计（旧桶回退 CRT）。
func paidTokens(b *bucket) int64 {
	if b == nil {
		return 0
	}
	if b.PCT > 0 {
		return b.PCT
	}
	if b.CR > 0 {
		return b.CRT
	}
	return 0
}

// Agg 一组累计量。
type Agg struct {
	Requests      int64   `json:"requests"`
	Errors        int64   `json:"errors"`
	PromptTokens  int64   `json:"prompt_tokens"`
	CompletionTok int64   `json:"completion_tokens"`
	TotalTokens   int64   `json:"total_tokens"`
	CacheHitTok   int64   `json:"cache_hit_tokens"`
	CacheMissTok  int64   `json:"cache_miss_tokens"`
	AvgLatencyMs  float64 `json:"avg_latency_ms"`
	AvgTPS        float64 `json:"avg_tokens_per_second"`
	// AvgTTFBMs 首帧等待（TTFT）均值（ms）；无流式样本时 0 且不输出（omitempty）。
	AvgTTFBMs float64 `json:"avg_ttfb_ms,omitempty"`
	// Credits 窗口内实测扣费积分合计（上游 usage.credit；未观测到的请求不计）。
	Credits float64 `json:"credits"`
	// CreditSamples/CreditTokens：同时拿到 credit 与 token 的样本数与 Token 合计；
	// CreditsPer1MTokens 按该分母换算（仅样本非空时有意义）。
	CreditSamples      int64   `json:"credit_samples"`
	CreditTokens       int64   `json:"credit_tokens"`
	CreditsPer1MTokens float64 `json:"credits_per_1m_tokens"`
	// PaidCreditSamples/PaidCreditTokens 只统计真正扣费（credit>0）的样本与 Token；
	// PaidCreditsPer1MTokens 是积分效用口径（剔除免费/限免，旧桶缺子集时回退整桶）。
	PaidCreditSamples      int64   `json:"paid_credit_samples,omitempty"`
	PaidCreditTokens       int64   `json:"paid_credit_tokens,omitempty"`
	PaidCreditsPer1MTokens float64 `json:"paid_credits_per_1m_tokens,omitempty"`
	// CacheHitRate 前缀缓存命中率（%，命中/(命中+未命中)；无观测样本时 0 省略）。
	CacheHitRate float64 `json:"cache_hit_rate,omitempty"`
}

// aggAcc 是聚合过程中的累加器：Agg 只放已算好的结果，均值需要样本数才能
// 正确加权（不能对每桶的均值再取平均），所以样本数留在这里。
type aggAcc struct {
	Agg
	latSum      int64
	latSamples  int64
	tpsSum      float64
	tpsSamples  int64
	ttfbSum     int64
	ttfbSamples int64
}

func (g *aggAcc) add(b *bucket) {
	g.Requests += b.Req
	g.Errors += b.Err
	g.PromptTokens += b.PT
	g.CompletionTok += b.CT
	g.TotalTokens += b.TT
	g.CacheHitTok += b.CH
	g.CacheMissTok += b.CM
	g.Credits += b.CR
	g.CreditSamples += b.CRN
	g.CreditTokens += b.CRT
	g.PaidCreditSamples += paidSampleCount(b)
	g.PaidCreditTokens += paidTokens(b)
	g.latSum += b.LatMs
	g.latSamples += b.LatN
	g.tpsSum += b.TPS
	g.tpsSamples += b.TPSN
	g.ttfbSum += b.TtfbMs
	g.ttfbSamples += b.TtfbN
}

func (g *aggAcc) finish() Agg {
	a := g.Agg
	if g.latSamples > 0 {
		a.AvgLatencyMs = float64(g.latSum) / float64(g.latSamples)
	}
	if g.tpsSamples > 0 {
		a.AvgTPS = g.tpsSum / float64(g.tpsSamples)
	}
	if g.ttfbSamples > 0 {
		a.AvgTTFBMs = float64(g.ttfbSum) / float64(g.ttfbSamples)
	}
	if g.CreditTokens > 0 {
		a.CreditsPer1MTokens = g.Credits / float64(g.CreditTokens) * 1_000_000
	}
	if g.PaidCreditTokens > 0 {
		a.PaidCreditsPer1MTokens = g.Credits / float64(g.PaidCreditTokens) * 1_000_000
	}
	if total := g.CacheHitTok + g.CacheMissTok; total > 0 {
		a.CacheHitRate = float64(g.CacheHitTok) / float64(total) * 100
	}
	return a
}

// KeyedAgg 按某个维度聚合的一行。
type KeyedAgg struct {
	Key   string `json:"key"`
	Realm string `json:"realm,omitempty"`
	Extra string `json:"extra,omitempty"` // 账号行放昵称
	Agg
}

// Point 时序上的一个点。
type Point struct {
	T     string `json:"t"`
	Scope string `json:"scope"` // "hour" | "day"
	Agg
}

// CreditAgg 积分扣除统计的一行。Key 在账号维度是 UID，在模型维度是「域:模型」
// （cn:xxx / global:xxx，与 /v1/models 的调用值同形）；行按 (域, 模型, 生效倍率)
// 分组；Rate 仅模型维度使用；比例分母只统计与 credit 同时存在的 Token 样本。
type CreditAgg struct {
	Key                string  `json:"key"`
	Realm              string  `json:"realm,omitempty"`
	Nickname           string  `json:"nickname,omitempty"`
	Rate               string  `json:"rate,omitempty"`
	Requests           int64   `json:"requests"`
	Credits            float64 `json:"credits"`
	CreditSamples      int64   `json:"credit_samples"`
	CreditTokens       int64   `json:"credit_tokens"`
	CreditsPer1MTokens float64 `json:"credits_per_1m_tokens"`
	// 积分效用口径：只算 credit>0 的计费样本（剔除免费/限免）。
	PaidCreditSamples      int64   `json:"paid_credit_samples,omitempty"`
	PaidCreditTokens       int64   `json:"paid_credit_tokens,omitempty"`
	PaidCreditsPer1MTokens float64 `json:"paid_credits_per_1m_tokens,omitempty"`
	// 前缀缓存维度（issue #92 同步）：命中率 = 命中/(命中+未命中)，无样本时省略。
	CacheHitTokens  int64   `json:"cache_hit_tokens,omitempty"`
	CacheMissTokens int64   `json:"cache_miss_tokens,omitempty"`
	CacheHitRate    float64 `json:"cache_hit_rate,omitempty"`
}

type creditAcc struct {
	CreditAgg
}

func (a *creditAcc) add(b *bucket) {
	a.Requests += b.Req
	a.Credits += b.CR
	a.CreditSamples += b.CRN
	a.CreditTokens += b.CRT
	a.PaidCreditSamples += paidSampleCount(b)
	a.PaidCreditTokens += paidTokens(b)
	a.CacheHitTokens += b.CH
	a.CacheMissTokens += b.CM
}

func (a *creditAcc) finish() CreditAgg {
	out := a.CreditAgg
	if a.CreditTokens > 0 {
		out.CreditsPer1MTokens = a.Credits / float64(a.CreditTokens) * 1_000_000
	}
	if a.PaidCreditTokens > 0 {
		out.PaidCreditsPer1MTokens = a.Credits / float64(a.PaidCreditTokens) * 1_000_000
	}
	if total := a.CacheHitTokens + a.CacheMissTokens; total > 0 {
		out.CacheHitRate = float64(a.CacheHitTokens) / float64(total) * 100
	}
	return out
}

// TPSPoint 一个账号在某一时间桶的吐字速率原值（V=速率累计、VN=样本数）。
// 前端按账号套餐类型分组求均值时必须 ΣV/ΣVN —— 不能把各账号/各桶的均值再平均
// （样本数不同的桶权重不同）。
type TPSPoint struct {
	T     string  `json:"t"`
	Scope string  `json:"scope"`
	V     float64 `json:"v"`
	VN    int64   `json:"vn"`
}

// AccountTPSSeries 单个账号的吐字速率时序（「吐字速率」图按套餐分组用）。
type AccountTPSSeries struct {
	UID    string     `json:"uid"`
	Points []TPSPoint `json:"points"`
}

// Snapshot 面板一次拉取的全部用量视图数据。
type Snapshot struct {
	Totals    Agg        `json:"totals"`
	ByRealm   []KeyedAgg `json:"by_realm"`
	ByAccount []KeyedAgg `json:"by_account"`
	ByModel   []KeyedAgg `json:"by_model"`
	Series    []Point    `json:"series"`
	// TPSByAccount 按账号的吐字速率时序（只有 t/scope/v/vn 四个字段的紧凑形态）。
	// 供用量页「吐字速率」图按账号套餐分组画线。无速率样本的桶 VN=0 也输出，
	// 前端见 VN=0 就断线（不画成 0 tok/s）。无数据时不序列化（omitempty）。
	TPSByAccount    []AccountTPSSeries `json:"tps_by_account,omitempty"`
	CreditByAccount []CreditAgg        `json:"credit_by_account"`
	CreditByModel   []CreditAgg        `json:"credit_by_model"`
	// DeepSeekRef 窗口内 token 按 DeepSeek 官网价折算的参考（见 deepseek_ref.go）；
	// 只按 token 量与官价计算，与积分样本无关（无样本时 per_100_cny 为 0）。
	DeepSeekRef *DeepSeekRef `json:"deepseek_ref,omitempty"`
	// DeepSeekRefByModel 按实际模型（ByModel 同 key）的官网价折算，见 deepseek_ref.go。
	DeepSeekRefByModel []DeepSeekRefRow `json:"deepseek_ref_by_model,omitempty"`
	// DeepSeekRefSeries 各参考模型的「100 积分 ≈ 官网价」时序（折线图用，见
	// deepseek_ref.go）：与 DeepSeekRef.Models 同序，只含有官网价或有积分样本的桶。
	DeepSeekRefSeries []DeepSeekRefSeries `json:"deepseek_ref_series,omitempty"`
	// DeepSeekRefDaily 近 30 天（含今天）按本地日历日聚合的官网价折算（用量页
	// 「官网价折算 时序」近 30 天口径）：不随窗口参数变化，每个参考模型 30 个日点，
	// 无数据的日期补零点（见 deepseek_ref.go dsRefDaysAcc）。
	DeepSeekRefDaily []DeepSeekRefSeries `json:"deepseek_ref_daily,omitempty"`
	// DeepSeekRefYear 近一年（含今天，today-364d ~ today）按本地日历日的官网价折算：
	// 口径与 DeepSeekRefDaily 相同，每个参考模型 365 个日点，不随窗口参数变化。
	DeepSeekRefYear []DeepSeekRefSeries `json:"deepseek_ref_year,omitempty"`
	Buckets         int                 `json:"buckets"`
	FileBytes       int64               `json:"file_bytes"`
	Since           string              `json:"since,omitempty"`
	// LastError/FailedFlushes 落盘健康观测：失败计数与最近一次错误（面板可显示
	// 「用量文件已 N 轮没写成功」）；零值省略，健康时不出现。
	LastError     string `json:"last_error,omitempty"`
	FailedFlushes int    `json:"failed_flushes,omitempty"`
	// WindowFrom/WindowTo 本次实际生效的统计区间（本地时间，RFC3339），供面板
	// 回显口径——「自定义」区间下用户必须能确认服务端到底按哪段算的。
	// 空串 = 该侧不设界（全部历史 / 到今天为止）。
	WindowFrom string `json:"window_from,omitempty"`
	WindowTo   string `json:"window_to,omitempty"`
	Generated  string `json:"generated"`
}

// Window 用量统计窗口。三种口径按优先级解析（见 bounds）：
//   - From/To 任一非零 → 显式区间 [From, To]（To 零值 = 不设上界）
//   - 否则 Hours>0     → 滚动窗口：当前整点往回 Hours-1 小时
//   - 否则             → 全部历史
//
// 为什么显式区间用「桶起点落在 [From, To] 内」判定而不是求交集：小时桶的粒度
// 就是一小时，用户选到 14:00 时把 14:00 这一小时的桶算进来符合直觉；同时这也
// 让 Hours 口径与历史行为逐位一致（原实现就是 ts.Before(from) 即跳过）。
type Window struct {
	Hours int
	From  time.Time
	To    time.Time
	// Day=true 时把所选窗口内的桶按本地日历日再聚合一次（series/tps_by_account
	// 只出日点）；卡片/分项汇总不受影响。用量页「按小时/按天」切换用。
	Day bool
}

// bounds 解析出实际生效的 [from, to]；零值表示该侧不设界。
func (w Window) bounds() (time.Time, time.Time) {
	if !w.From.IsZero() || !w.To.IsZero() {
		return w.From, w.To
	}
	if w.Hours <= 0 {
		return time.Time{}, time.Time{}
	}
	h := w.Hours
	if h > 24*60 {
		h = 24 * 60
	}
	return time.Now().Truncate(time.Hour).Add(-time.Duration(h-1) * time.Hour), time.Time{}
}

// bucketTime 把桶 scope 解析成本地时间；脏 scope 返回 false（不进任何口径）。
func bucketTime(scope string) (time.Time, bool) {
	if strings.HasPrefix(scope, "h:") {
		ts, err := time.ParseInLocation(hourLayout, strings.TrimPrefix(scope, "h:"), time.Local)
		return ts, err == nil
	}
	ts, err := time.ParseInLocation(dayLayout, strings.TrimPrefix(scope, "d:"), time.Local)
	return ts, err == nil
}

// Snapshot 聚合**所选窗口内**的桶，产出面板一次拉取的全部用量视图数据。
//
// hours>0：窗口 = [当前整点-(hours-1)小时, now]，卡片汇总/按域/按账号/按模型/
// 时序**全部**按同一窗口口径统计——切窗口时所有数字随之变化（曾长期是"卡片为
// 全部历史累计、hours 只改时序分片"的口径，界面上被读成"筛选没生效"，已废弃）。
// 小时桶按整点入窗；日桶（Rollup 折叠出的长期数据）按日起点入窗，故小时窗口
// 天然不含更早的日桶。
// hours<=0：全部历史（含已折叠日桶），供「全部历史」选项看长期趋势。
//
// nicks 是 uid→昵称映射，仅用于展示。
func (r *Recorder) Snapshot(hours int, nicks map[string]string) Snapshot {
	return r.SnapshotWithRates(hours, nicks, nil)
}

// SnapshotWithRates 与 Snapshot 相同，但允许为缺少历史倍率的旧桶提供当前
// 模型倍率回填。currentRate 返回空串时该行按“未知倍率”聚合，不伪造价格。
func (r *Recorder) SnapshotWithRates(hours int, nicks map[string]string, currentRate func(realm, model string) string) Snapshot {
	return r.SnapshotWindow(Window{Hours: hours}, nicks, currentRate)
}

// SnapshotWindow 聚合**所选窗口内**的桶，产出面板一次拉取的全部用量视图数据。
//
// 窗口语义见 Window：滚动窗口（Hours）/ 显式区间（From-To）/ 全部历史。卡片汇总、
// 按域、按账号、按模型、时序**全部**按同一窗口口径统计——切窗口时所有数字随之变化
// （曾长期是"卡片为全部历史累计、hours 只改时序分片"的口径，界面上被读成"筛选没
// 生效"，已废弃）。小时桶按整点入窗；日桶（Rollup 折叠出的长期数据）按日起点入窗，
// 故小时窗口天然不含更早的日桶。
func (r *Recorder) SnapshotWindow(w Window, nicks map[string]string, currentRate func(realm, model string) string) Snapshot {
	if r == nil {
		return Snapshot{Generated: time.Now().Format(time.RFC3339)}
	}
	from, to := w.bounds()
	explicit := !w.From.IsZero() || !w.To.IsZero()
	windowed := !from.IsZero() || !to.IsZero()

	r.mu.Lock()
	bs := make([]bucket, 0, len(r.buckets))
	for _, b := range r.buckets {
		bs = append(bs, *b)
	}
	lastErr, failedFlushes := r.lastErr, r.failedFlushes
	r.mu.Unlock()

	var total aggAcc
	realmAgg := map[string]*aggAcc{}
	acctAgg := map[string]*aggAcc{}
	acctRealm := map[string]string{}
	modelAgg := map[string]*aggAcc{}
	hourSeries := map[string]*aggAcc{}
	daySeries := map[string]*aggAcc{}
	// acctTPS: uid → (scope 原串，如 "h:2026-12-15T14") → 该账号该时段的累计。
	acctTPS := map[string]map[string]*aggAcc{}
	creditAcctAgg := map[string]*creditAcc{}
	creditModelAgg := map[string]*creditAcc{}
	rateCache := map[string]string{}

	// 数据起点（全库最早分片）：不受窗口影响，表示"记录自何时开始"。scope 字典序
	// 即时间序（同前缀内同格式排序；"d:" 恒早于 "h:"——日桶只来自 90 天前的小时折叠）。
	since := ""
	matched := 0
	dsRef := newDSRefAcc()
	dsRefSeries := newDSRefSeriesAcc()
	dsRefDays := newDSRefDaysAcc(time.Now()) // 近 30 天 / 近一年共用一次桶扫描
	dsModelAgg := map[string]*dsModelAcc{}
	for i := range bs {
		b := &bs[i]
		if b.Scope < since || since == "" {
			since = b.Scope
		}
		// 一次解析，窗口过滤与官网价折算共用同一个时刻（"d:" 日桶 = 当日 00:00）。
		bts, btOK := bucketTime(b.Scope)
		// 近 30 天 / 近一年按天聚合独立于所选窗口：窗口外的桶也要计入（小时桶按
		// 各自时刻判峰谷，日桶按谷价）；一次扫描同时供两份序列产出。
		if btOK {
			dsRefDays.add(b, bts, strings.HasPrefix(b.Scope, "h:"))
		}
		if windowed {
			// 解析失败的脏桶不进窗口聚合（也不该出现在任何口径里）。
			if !btOK {
				continue
			}
			if !from.IsZero() && bts.Before(from) {
				continue
			}
			if !to.IsZero() && bts.After(to) {
				continue
			}
		}
		matched++
		total.add(b)
		seriesScope := b.Scope
		if w.Day && btOK {
			seriesScope = "d:" + bts.Format(dayLayout)
		}
		if btOK {
			// 官网价参考：小时桶按桶起点判峰谷；日桶无小时信息按谷价（下界）。
			hour := strings.HasPrefix(b.Scope, "h:")
			dsRef.add(b, bts, hour)
			dsRefSeries.add(b, bts, hour)
		}

		if realmAgg[b.Realm] == nil {
			realmAgg[b.Realm] = &aggAcc{}
		}
		realmAgg[b.Realm].add(b)

		if acctAgg[b.UID] == nil {
			acctAgg[b.UID] = &aggAcc{}
		}
		acctAgg[b.UID].add(b)
		// 一个账号只属于一个 realm，这里记下来供前端展示「域」列；
		// keyed() 的 Realm 字段默认是空的（它按 key 分组，不知道 realm）。
		if acctRealm[b.UID] == "" {
			acctRealm[b.UID] = b.Realm
		}

		// 报表按「归并后」的模型名分组：models.aliases 的客户端名并到真实模型，
		// 否则同一个上游模型会按调用名分裂成多行（hub 5ca55c6 的口径）。
		mName := r.statsModel(b.Realm, b.Model)
		if modelAgg[mName] == nil {
			modelAgg[mName] = &aggAcc{}
		}
		modelAgg[mName].add(b)
		// 按模型（与 by_model 同 key）累计官网价等效费用与实测积分。
		// 只在命中官价或确有积分样本时建行，不给别家模型造 0 行。
		if btOK {
			mp := dsModelPriceFor(mName)
			if mp != nil || b.CRN > 0 {
				dm := dsModelAgg[mName]
				if dm == nil {
					dm = &dsModelAcc{}
					dsModelAgg[mName] = dm
				}
				dm.addBucket(b, bts, strings.HasPrefix(b.Scope, "h:"), mp)
			}
		}

		if strings.HasPrefix(seriesScope, "h:") {
			scope := strings.TrimPrefix(seriesScope, "h:")
			if hourSeries[scope] == nil {
				hourSeries[scope] = &aggAcc{}
			}
			hourSeries[scope].add(b)
		} else {
			scope := strings.TrimPrefix(seriesScope, "d:")
			if daySeries[scope] == nil {
				daySeries[scope] = &aggAcc{}
			}
			daySeries[scope].add(b)
		}
		if acctTPS[b.UID] == nil {
			acctTPS[b.UID] = map[string]*aggAcc{}
		}
		if acctTPS[b.UID][seriesScope] == nil {
			acctTPS[b.UID][seriesScope] = &aggAcc{}
		}
		acctTPS[b.UID][seriesScope].add(b)
		if b.CRN > 0 {
			ca := creditAcctAgg[b.UID]
			if ca == nil {
				ca = &creditAcc{CreditAgg: CreditAgg{
					Key:      b.UID,
					Realm:    b.Realm,
					Nickname: nicks[b.UID],
				}}
				creditAcctAgg[b.UID] = ca
			}
			ca.add(b)

			model := canonicalUsageModel(b.Model)
			rate := b.Rate
			if rate == "" && currentRate != nil {
				cacheKey := b.Realm + "\x00" + model
				if cached, ok := rateCache[cacheKey]; ok {
					rate = cached
				} else {
					rate = currentRate(b.Realm, model)
					rateCache[cacheKey] = rate
				}
			}
			// 行键带域前缀：cn / global 同名模型的倍率和实扣是两笔账，裸模型名会把它们
			// 并成一行，也看不出某行属于哪个域。展示口径与 /v1/models 一致——模型 id
			// 就是调用时要填的那个完整值。
			label := b.Realm + ":" + model
			modelKey := label + "\x00" + rate
			cm := creditModelAgg[modelKey]
			if cm == nil {
				cm = &creditAcc{CreditAgg: CreditAgg{Key: label, Realm: b.Realm, Rate: rate}}
				creditModelAgg[modelKey] = cm
			}
			cm.add(b)
		}
	}

	snap := Snapshot{
		Totals: total.finish(),
		ByRealm: keyed(realmAgg, func(k string) (string, string) {
			return k, ""
		}),
		ByAccount: keyed(acctAgg, func(k string) (string, string) {
			return k, nicks[k]
		}),
		ByModel:         keyed(modelAgg, func(k string) (string, string) { return k, "" }),
		CreditByAccount: creditKeyed(creditAcctAgg),
		CreditByModel:   creditKeyed(creditModelAgg),
		Buckets:         matched,
		Generated:       time.Now().Format(time.RFC3339),
		LastError:       lastErr,
		FailedFlushes:   failedFlushes,
	}
	snap.DeepSeekRef = dsRef.finish(snap.Totals.Credits, snap.Totals.PaidCreditSamples)
	snap.DeepSeekRefByModel = dsModelRows(dsModelAgg)
	snap.DeepSeekRefSeries = dsRefSeries.finish()
	snap.DeepSeekRefDaily = dsRefDays.finish(dsRefDays30)
	snap.DeepSeekRefYear = dsRefDays.finish(dsRefDays365)
	for i := range snap.ByAccount {
		snap.ByAccount[i].Realm = acctRealm[snap.ByAccount[i].Key]
	}

	// 日点（升序）+ 小时点（升序）拼成一条连续时序。
	dayKeys := make([]string, 0, len(daySeries))
	for k := range daySeries {
		dayKeys = append(dayKeys, k)
	}
	sort.Strings(dayKeys)
	for _, k := range dayKeys {
		snap.Series = append(snap.Series, Point{T: k, Scope: "day", Agg: daySeries[k].finish()})
	}
	hourKeys := make([]string, 0, len(hourSeries))
	for k := range hourSeries {
		hourKeys = append(hourKeys, k)
	}
	sort.Strings(hourKeys)
	for _, k := range hourKeys {
		snap.Series = append(snap.Series, Point{T: k, Scope: "hour", Agg: hourSeries[k].finish()})
	}

	// 按账号的速率时序（uid、scope 均升序，输出稳定）。scope 用原始串排序：
	// "d:" 字典序小于 "h:"，所以日点恒在小时点之前，与 snap.Series 同序。
	tpsUids := make([]string, 0, len(acctTPS))
	for uid := range acctTPS {
		tpsUids = append(tpsUids, uid)
	}
	sort.Strings(tpsUids)
	for _, uid := range tpsUids {
		scopes := acctTPS[uid]
		keys := make([]string, 0, len(scopes))
		for k := range scopes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		as := AccountTPSSeries{UID: uid}
		for _, k := range keys {
			a := scopes[k]
			scope, t := "hour", strings.TrimPrefix(k, "h:")
			if strings.HasPrefix(k, "d:") {
				scope, t = "day", strings.TrimPrefix(k, "d:")
			}
			as.Points = append(as.Points, TPSPoint{T: t, Scope: scope, V: a.tpsSum, VN: a.tpsSamples})
		}
		if len(as.Points) > 0 {
			snap.TPSByAccount = append(snap.TPSByAccount, as)
		}
	}

	if r.path != "" {
		if fi, err := os.Stat(r.path); err == nil {
			snap.FileBytes = fi.Size()
		}
	}
	// since 去掉 scope 前缀（"h:2026-09-16T13" → "2026-09-16T13"）给前端展示；
	// 无任何桶时保持空（无数据不伪造起点）。
	snap.Since = strings.TrimPrefix(strings.TrimPrefix(since, "h:"), "d:")
	// 回显实际生效的区间：**仅显式区间口径**。滚动窗口由 hours 表达（前端自己
	// 知道选的是哪个预设），全部历史没有区间——两者回显都会变成噪音。
	if explicit {
		if !w.From.IsZero() {
			snap.WindowFrom = w.From.Format(time.RFC3339)
		}
		if !w.To.IsZero() {
			snap.WindowTo = w.To.Format(time.RFC3339)
		}
	}
	return snap
}

func canonicalUsageModel(model string) string {
	model = strings.TrimSpace(model)
	for _, prefix := range []string{"cn:", "global:"} {
		if strings.HasPrefix(model, prefix) {
			model = strings.TrimPrefix(model, prefix)
			break
		}
	}
	if model == "" {
		return "(unknown)"
	}
	return model
}

// SetAliasMerge 打开统计层模型别名归并：fn(realm, model) 返回别名指向的真实
// 模型名，空串 = 不改名。只影响聚合口径（ByModel / ModelWindow），桶仍按出站
// 真实名存储。fn 为 nil 关闭，与未接时逐字节一致。
func (r *Recorder) SetAliasMerge(fn func(realm, model string) string) {
	if r == nil {
		return
	}
	r.aliasMerge = fn
}

// statsModel 报表口径的模型名：先归并别名，再归一化（去域前缀 / 空值占位）。
// 顺序不能反——别名表的键是归一化小写、可带域前缀的形态，先剥前缀会查不到。
func (r *Recorder) statsModel(realm, model string) string {
	if r != nil && r.aliasMerge != nil {
		if dst := r.aliasMerge(realm, model); dst != "" {
			model = dst
		}
	}
	return canonicalUsageModel(model)
}

func creditKeyed(m map[string]*creditAcc) []CreditAgg {
	out := make([]CreditAgg, 0, len(m))
	for _, v := range m {
		out = append(out, v.finish())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Credits != out[j].Credits {
			return out[i].Credits > out[j].Credits
		}
		if out[i].CreditTokens != out[j].CreditTokens {
			return out[i].CreditTokens > out[j].CreditTokens
		}
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Rate < out[j].Rate
	})
	return out
}

func keyed(m map[string]*aggAcc, label func(string) (string, string)) []KeyedAgg {
	out := make([]KeyedAgg, 0, len(m))
	for k, v := range m {
		key, extra := label(k)
		out = append(out, KeyedAgg{Key: key, Extra: extra, Agg: v.finish()})
	}
	// 按总量降序；同量按 key 升序，保证输出稳定（前端 diff 不抖）。
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// Describe 返回一行人类可读的占用摘要（启动日志用）。
func (r *Recorder) Describe() string {
	if r == nil {
		return "disabled"
	}
	r.mu.Lock()
	n := len(r.buckets)
	r.mu.Unlock()
	var sz int64
	if r.path != "" {
		if fi, err := os.Stat(r.path); err == nil {
			sz = fi.Size()
		}
	}
	return fmt.Sprintf("%d buckets, file %d bytes", n, sz)
}
