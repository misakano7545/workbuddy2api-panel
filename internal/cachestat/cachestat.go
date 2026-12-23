// Package cachestat 模型缓存时间统计。
//
// 数据来源是网关的实时请求事件（reqlog.Event，与请求日志同源）：对同一模型、
// 同一账号、同一会话的相邻两次成功请求，比较「上一次请求写入缓存的时刻」与
// 「本次请求开始时刻」的间隔：
//   - 本次命中（hit/(hit+miss) >= 50%）→ 缓存至少活了这么久（valid 样本，下界）；
//   - 本次整段未命中（hit=0 且 miss>0）→ 缓存在这之前已失效（invalid 样本，上界）。
//
// 每个模型用 P90(valid) 作为已知有效时间 L，P10(invalid) 作为失效上界 U，
// 建议 TTL = clamp(ceil5m(L*1.2), 5m, 7d)，有 U 时再以 floor5m(U*0.9) 封顶。
// 样本不足时不产出建议，TTL 回落全局 session_sticky.ttl（默认 30m）。
//
// 智能开关（smart_ttl，默认开）打开时，Tuner 定期评估并按节流规则把建议值
// 写入该模型的自动 TTL（auto），Router 通过 TTLFor 即时读取；关闭后 auto 冻结
// 为「上一次生效值」，仍按「手动 > 上一次生效 > 全局」解析。
package cachestat

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
)

// Settings 运行期可热更新的配置视图（来自 config session_sticky 节）。
type Settings struct {
	SmartTTL     bool
	GlobalTTL    time.Duration
	ModelTTL     map[string]time.Duration // 已归一化键 "cn:x"/"global:x"
	AutoInterval time.Duration
	// EvalInterval 后台评估/落盘节拍（默认 5m）。只影响统计刷新与落盘频率，
	// 改参频率仍受 AutoInterval 与变化阈值限制。
	EvalInterval           time.Duration
	SampleWindow           time.Duration
	MinSamples             int
	ChangeThresholdPercent int
}

// withDefaults 补齐零值；窗口小于调整间隔时按间隔取（避免样本还没攒够就被清掉）。
func (s Settings) withDefaults() Settings {
	if s.GlobalTTL <= 0 {
		s.GlobalTTL = DefaultGlobalTTL
	}
	if s.AutoInterval <= 0 {
		s.AutoInterval = DefaultInterval
	}
	if s.EvalInterval <= 0 {
		s.EvalInterval = DefaultEvalInterval
	}
	if s.SampleWindow <= 0 {
		s.SampleWindow = DefaultWindow
	}
	if s.SampleWindow < s.AutoInterval {
		s.SampleWindow = s.AutoInterval
	}
	if s.MinSamples <= 0 {
		s.MinSamples = DefaultMinSamples
	}
	if s.ChangeThresholdPercent <= 0 {
		s.ChangeThresholdPercent = DefaultChangeThresholdPercent
	}
	return s
}

// Config Tuner 构造参数。
type Config struct {
	// Path 持久化文件路径（空 = 纯内存，测试用）。
	Path string
	// Settings 读取当前热配置；nil = 使用零值（智能关闭、全局 30m）。
	Settings func() Settings
	// Now 时钟注入（测试用）；nil = time.Now。
	Now func() time.Time
}

// prevReq 相邻请求记忆：上一次成功请求写入缓存的时刻、prompt 规模与落到的账号。
//
// 记忆按 (模型, 会话) 存，不含账号：会话换号再换回来时，上一轮其实发生在别的号上，
// 这个号的前缀已经落后，必然 miss——那是路由噪声，不是缓存过期。所以失效样本要求
// 「本次账号 == 上一轮账号」，而命中样本不论账号都算数（命中就是缓存确实活着）。
type prevReq struct {
	writeTime    time.Time
	promptTokens int64
	modelKey     string
	account      string
}

// Tuner 采样、统计与自动应用。
type Tuner struct {
	mu       sync.Mutex
	models   map[string]*modelStats
	prev     map[string]prevReq
	dirty    bool
	settings func() Settings
	now      func() time.Time
	path     string

	// auto 只读索引：模型键 → 当前自动 TTL（TTLFor 无锁快路径）。
	auto atomic.Pointer[map[string]time.Duration]

	startOnce sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
}

// New 创建 Tuner 并加载持久化状态（损坏时告警后从空开始）。
func New(cfg Config) *Tuner {
	t := &Tuner{
		models:   map[string]*modelStats{},
		prev:     map[string]prevReq{},
		settings: cfg.Settings,
		now:      cfg.Now,
		path:     cfg.Path,
	}
	if t.settings == nil {
		t.settings = func() Settings { return Settings{} }
	}
	if t.now == nil {
		t.now = time.Now
	}
	if t.path != "" {
		t.load()
	}
	t.rebuildAuto()
	return t
}

// Settings 返回补齐默认值后的当前设置。
func (t *Tuner) Settings() Settings {
	if t == nil || t.settings == nil {
		return Settings{}.withDefaults()
	}
	return t.settings().withDefaults()
}

// load 从磁盘恢复统计与自动值。
func (t *Tuner) load() {
	raw, err := safefile.Read(t.path, nil)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("WARN: [cachestat] 读取 %s 失败（从零开始）: %v", t.path, err)
		}
		return
	}
	var f stateFile
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Printf("WARN: [cachestat] 解析 %s 失败（从零开始）: %v", t.path, err)
		return
	}
	if f.Models != nil {
		for k, ms := range f.Models {
			if ms != nil {
				t.models[k] = ms
			}
		}
	}
	log.Printf("[cachestat] 已恢复 %d 个模型的缓存统计（%s）", len(t.models), t.path)
}

// stateFile 持久化结构。
type stateFile struct {
	Version int                    `json:"version"`
	Saved   string                 `json:"saved"`
	Models  map[string]*modelStats `json:"models"`
}

// Start 启动后台评估/落盘循环（幂等）。
func (t *Tuner) Start() {
	if t == nil {
		return
	}
	t.startOnce.Do(func() {
		t.stopCh = make(chan struct{})
		t.doneCh = make(chan struct{})
		go func() {
			defer close(t.doneCh)
			for {
				// 每轮重读热配置：面板改 eval_interval 后下一轮即按新节拍走。
				d := t.Settings().EvalInterval
				if d <= 0 {
					d = DefaultEvalInterval
				}
				timer := time.NewTimer(d)
				select {
				case <-t.stopCh:
					timer.Stop()
					t.flush(true)
					return
				case <-timer.C:
					t.evaluate(t.now())
					t.flush(false)
				}
			}
		}()
	})
}

// Stop 停止后台循环并落盘（幂等）。
func (t *Tuner) Stop() {
	if t == nil || t.stopCh == nil {
		return
	}
	close(t.stopCh)
	<-t.doneCh
	t.stopCh = nil
}

// modelKeyFromEvent 由事件还原统计用的模型键 "realm:model"。
func modelKeyFromEvent(e reqlog.Event) string {
	m := strings.TrimSpace(e.ModelEff)
	if m == "" {
		m = strings.TrimSpace(e.Model)
	}
	if m == "" {
		return ""
	}
	prefix := ""
	if p, bare, ok := strings.Cut(m, ":"); ok && (p == "cn" || p == "global") {
		prefix, m = p, bare
	}
	realm := strings.TrimSpace(e.Realm)
	if realm == "" {
		realm = prefix
	}
	if realm == "" {
		realm = "cn"
	}
	return session.ModelKey(realm + ":" + m)
}

// accountKey 从事件 Account 标签（"昵称(uid8)"）取稳定的 uid8 段；无括号用整串。
func accountKey(label string) string {
	if i := strings.LastIndex(label, "("); i >= 0 && strings.HasSuffix(label, ")") && i+1 < len(label)-1 {
		return label[i+1 : len(label)-1]
	}
	return label
}

// Observe 消费一条请求完成事件（由 reqlog.Recorder 同步回调）。只做内存更新，
// 不阻塞：锁内只做 O(1) 追加与有界表维护。
func (t *Tuner) Observe(e reqlog.Event) {
	if t == nil {
		return
	}
	if !e.OK || e.Outcome != reqlog.OutcomeSuccess {
		return
	}
	hit, miss := e.CacheHitTokens, e.CacheMissTokens
	if hit+miss <= 0 || e.PromptTokens <= 0 {
		return
	}
	if e.Account == "" || e.ConversationKey == "" {
		return
	}
	key := modelKeyFromEvent(e)
	if key == "" {
		return
	}
	acct := accountKey(e.Account)
	pk := key + "\x00" + e.ConversationKey

	writeTime := e.Time.Add(time.Duration(e.TTFBMs) * time.Millisecond)
	if e.TTFBMs <= 0 {
		writeTime = e.Time.Add(time.Duration(e.DurationMs) * time.Millisecond)
	}
	now := t.now()

	t.mu.Lock()
	ms := t.models[key]
	if ms == nil {
		ms = &modelStats{}
		t.models[key] = ms
	}
	prev, ok := t.prev[pk]
	t.prev[pk] = prevReq{writeTime: writeTime, promptTokens: e.PromptTokens, modelKey: key, account: acct}
	if len(t.prev) > maxPrevEntries {
		t.prunePrevLocked(now)
	}
	if !ok || prev.modelKey != key {
		t.mu.Unlock()
		return
	}
	// 非续轮（上下文被裁剪/换了内容）：只重置基线，不产出样本。
	if e.PromptTokens < prev.promptTokens {
		t.mu.Unlock()
		return
	}
	gap := e.Time.Sub(prev.writeTime)
	if gap <= 0 || gap > maxSampleGap {
		t.mu.Unlock()
		return
	}
	// 短 prompt（< minSampleTokens）上游基本不缓存，命中恒为 0：计入会把失效样本
	// 污染成分钟级（实测 172/177 token 的探针请求 2~5 小时一跑、每次全 miss）。
	if hit+miss < minSampleTokens {
		t.mu.Unlock()
		return
	}
	ratio := float64(hit) / float64(hit+miss)
	// 连续任务内秒级的命中不参与建议值（只累计展示计数）：它们只说明任务期间缓存
	// 一直活着，不能反映缓存寿命；真正有信息量的是空闲 ≥ idleMin 后的下一次请求。
	if gap < idleMin {
		if hit > 0 && ratio >= validHitRatio {
			ms.ActiveValid++
			t.dirty = true
		}
		t.mu.Unlock()
		return
	}
	s := sample{T: e.Time, GapMs: gap.Milliseconds()}
	switch {
	case hit > 0 && ratio >= validHitRatio:
		ms.Valid = appendSample(ms.Valid, s, validRing)
		t.dirty = true
	case hit == 0 && miss > 0 && acct == prev.account:
		ms.Invalid = appendSample(ms.Invalid, s, invalidRing)
		t.dirty = true
	}
	t.mu.Unlock()
}

// prunePrevLocked 清理过旧/超量的相邻请求记忆（调用方持锁）。
func (t *Tuner) prunePrevLocked(now time.Time) {
	cutoff := 2 * maxSampleGap
	for k, v := range t.prev {
		if now.Sub(v.writeTime) > cutoff {
			delete(t.prev, k)
		}
	}
	if len(t.prev) <= maxPrevEntries {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	all := make([]kv, 0, len(t.prev))
	for k, v := range t.prev {
		all = append(all, kv{k, v.writeTime})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for i := 0; i < len(all)-maxPrevEntries && i < len(all); i++ {
		delete(t.prev, all[i].k)
	}
}

// rebuildAuto 重建无锁自动值索引（调用方持锁或构造期）。
func (t *Tuner) rebuildAuto() {
	m := make(map[string]time.Duration, len(t.models))
	for k, ms := range t.models {
		if ms != nil && ms.AutoTTLMs > 0 {
			m[k] = time.Duration(ms.AutoTTLMs) * time.Millisecond
		}
	}
	t.auto.Store(&m)
}

// TTLFor 按模型返回当前生效 TTL：手动 > 自动/上一次生效 > 全局。
// 供 session.Router.TTLFor 注入（每请求调用，读路径无锁）。
func (t *Tuner) TTLFor(model string) time.Duration {
	if t == nil {
		return 0
	}
	s := t.Settings()
	key := session.ModelKey(model)
	if key == "" {
		return s.GlobalTTL
	}
	if d := lookupModelTTL(s.ModelTTL, key); d > 0 {
		return d
	}
	if idx := t.auto.Load(); idx != nil {
		if d := (*idx)[key]; d > 0 {
			return d
		}
	}
	return s.GlobalTTL
}

func lookupModelTTL(m map[string]time.Duration, key string) time.Duration {
	if len(m) == 0 {
		return 0
	}
	if d := m[key]; d > 0 {
		return d
	}
	// 兜底：键没归一化时按裸名再查一次（cn:x → x）。
	if i := strings.Index(key, ":"); i >= 0 {
		if d := m[key[i+1:]]; d > 0 {
			return d
		}
	}
	return 0
}

// evaluate 一次自动调参评估（仅 smart_ttl=true 时工作）。
func (t *Tuner) evaluate(now time.Time) {
	if t == nil {
		return
	}
	s := t.Settings()
	if !s.SmartTTL {
		return
	}
	t.mu.Lock()
	keys := make([]string, 0, len(t.models))
	for k := range t.models {
		keys = append(keys, k)
	}
	t.mu.Unlock()

	changed := false
	for _, key := range keys {
		if lookupModelTTL(s.ModelTTL, key) > 0 {
			continue // 手动覆盖优先
		}
		t.mu.Lock()
		ms := t.models[key]
		if ms == nil {
			t.mu.Unlock()
			continue
		}
		autoTTL := time.Duration(ms.AutoTTLMs) * time.Millisecond
		lastChange := timeFromMs(ms.LastChangeMs)
		if !lastChange.IsZero() && now.Sub(lastChange) < s.AutoInterval {
			ms.LastEvalMs = now.UnixMilli()
			t.mu.Unlock()
			continue
		}
		ms.Valid = pruneSamples(ms.Valid, now, s.SampleWindow)
		ms.Invalid = pruneSamples(ms.Invalid, now, s.SampleWindow)
		cur := s.GlobalTTL
		if autoTTL > 0 {
			cur = autoTTL
		}
		est := ms.estimate(now, s.SampleWindow, s.MinSamples, cur)
		ms.LastEvalMs = now.UnixMilli()
		if !est.OK {
			t.mu.Unlock()
			continue
		}
		if !significant(est.Suggestion, cur, s.ChangeThresholdPercent) {
			t.mu.Unlock()
			continue
		}
		ms.AutoTTLMs = est.Suggestion.Milliseconds()
		ms.LastChangeMs = now.UnixMilli()
		t.rebuildAuto()
		t.dirty = true
		t.mu.Unlock()
		changed = true
		log.Printf("[cachestat] 自动调整会话粘性 TTL %s: %s -> %s（空闲有效样本 %d，P90 %s；空闲失效样本 %d，P25 %s）",
			key, cur, est.Suggestion, est.ValidCount, est.ValidP90, est.InvalidCount, est.InvalidP25)
	}
	if changed {
		t.flush(true)
	}
}

// flush 落盘（force=false 时仅在有新样本时写）。
func (t *Tuner) flush(force bool) {
	if t == nil || t.path == "" {
		return
	}
	t.mu.Lock()
	if !force && !t.dirty {
		t.mu.Unlock()
		return
	}
	t.dirty = false
	snap := stateFile{
		Version: 1,
		Saved:   time.Now().Format(time.RFC3339),
		Models:  make(map[string]*modelStats, len(t.models)),
	}
	for k, v := range t.models {
		cp := *v
		cp.Valid = append([]sample(nil), v.Valid...)
		cp.Invalid = append([]sample(nil), v.Invalid...)
		snap.Models[k] = &cp
	}
	t.mu.Unlock()

	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		log.Printf("WARN: [cachestat] 序列化失败: %v", err)
		return
	}
	if dir := filepath.Dir(t.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("WARN: [cachestat] 建目录失败 %s: %v", dir, err)
			return
		}
	}
	if err := safefile.WriteKeep(t.path, raw, 0o600); err != nil {
		log.Printf("WARN: [cachestat] 写 %s 失败: %v", t.path, err)
	}
}

// ModelView 面板单模型视图。
type ModelView struct {
	Model          string `json:"model"`
	ValidSamples   int    `json:"valid_samples"`
	InvalidSamples int    `json:"invalid_samples"`
	ValidP90Ms     int64  `json:"valid_p90_ms"`
	ValidMaxMs     int64  `json:"valid_max_ms"`
	InvalidP25Ms   int64  `json:"invalid_p25_ms"`
	InvalidMinMs   int64  `json:"invalid_min_ms"`
	// ActiveValidSamples 任务内短间隔（< idleMin，5 分钟）的命中次数，不参与建议值。
	ActiveValidSamples int64  `json:"active_valid_samples"`
	HasUpper           bool   `json:"has_upper"`
	SuggestionMs       int64  `json:"suggestion_ms,omitempty"`
	EffectiveMs        int64  `json:"effective_ms"`
	Source             string `json:"source"` // manual | auto | last_auto | global
	// LastValid / LastInvalid 最近一次有效 / 失效样本的观测时间（RFC3339）。
	LastValid    string `json:"last_valid,omitempty"`
	LastInvalid  string `json:"last_invalid,omitempty"`
	LastChange   string `json:"last_change,omitempty"`
	LastEval     string `json:"last_eval,omitempty"`
	NextChangeAt string `json:"next_change_at,omitempty"`
	Insufficient string `json:"insufficient,omitempty"`
}

// Snapshot 面板快照。
type Snapshot struct {
	SmartTTL               bool        `json:"smart_ttl"`
	GlobalTTLMs            int64       `json:"global_ttl_ms"`
	AutoApplyIntervalMs    int64       `json:"auto_apply_interval_ms"`
	EvalIntervalMs         int64       `json:"eval_interval_ms"`
	SampleWindowMs         int64       `json:"sample_window_ms"`
	MinSamples             int         `json:"min_samples"`
	ChangeThresholdPercent int         `json:"change_threshold_percent"`
	Models                 []ModelView `json:"models"`
	UpdatedAt              string      `json:"updated_at"`
}

// Snapshot 返回当前统计与生效值（面板用）。模型集合 = 有样本的 ∪ 手动配置的 ∪ 有自动值的。
func (t *Tuner) Snapshot() Snapshot {
	if t == nil {
		return Snapshot{}
	}
	s := t.Settings()
	now := t.now()
	autoIdx := t.auto.Load()

	type item struct {
		key         string
		valid       []sample
		invalid     []sample
		activeValid int64
		autoTTL     time.Duration
		lastChange  time.Time
		lastEval    time.Time
	}
	keys := map[string]struct{}{}
	t.mu.Lock()
	for k := range t.models {
		keys[k] = struct{}{}
	}
	for k := range s.ModelTTL {
		keys[k] = struct{}{}
	}
	items := make([]item, 0, len(keys))
	for k := range keys {
		it := item{key: k}
		if ms := t.models[k]; ms != nil {
			it.valid = append([]sample(nil), ms.Valid...)
			it.invalid = append([]sample(nil), ms.Invalid...)
			it.activeValid = ms.ActiveValid
			it.autoTTL = time.Duration(ms.AutoTTLMs) * time.Millisecond
			it.lastChange = timeFromMs(ms.LastChangeMs)
			it.lastEval = timeFromMs(ms.LastEvalMs)
		}
		items = append(items, it)
	}
	t.mu.Unlock()
	if autoIdx != nil {
		for k := range *autoIdx {
			found := false
			for i := range items {
				if items[i].key == k {
					found = true
					break
				}
			}
			if !found {
				items = append(items, item{key: k, autoTTL: (*autoIdx)[k]})
			}
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })

	out := Snapshot{
		SmartTTL:               s.SmartTTL,
		GlobalTTLMs:            s.GlobalTTL.Milliseconds(),
		AutoApplyIntervalMs:    s.AutoInterval.Milliseconds(),
		EvalIntervalMs:         s.EvalInterval.Milliseconds(),
		SampleWindowMs:         s.SampleWindow.Milliseconds(),
		MinSamples:             s.MinSamples,
		ChangeThresholdPercent: s.ChangeThresholdPercent,
		UpdatedAt:              now.Format(time.RFC3339),
	}
	for _, it := range items {
		ms := modelStats{Valid: it.valid, Invalid: it.invalid}
		eff := s.GlobalTTL
		src := "global"
		if d := lookupModelTTL(s.ModelTTL, it.key); d > 0 {
			eff, src = d, "manual"
		} else if it.autoTTL > 0 {
			eff = it.autoTTL
			if s.SmartTTL {
				src = "auto"
			} else {
				src = "last_auto"
			}
		}
		est := ms.estimate(now, s.SampleWindow, s.MinSamples, eff)
		v := ModelView{
			Model:              it.key,
			ValidSamples:       est.ValidCount,
			InvalidSamples:     est.InvalidCount,
			ValidP90Ms:         est.ValidP90.Milliseconds(),
			ValidMaxMs:         est.ValidMax.Milliseconds(),
			InvalidP25Ms:       est.InvalidP25.Milliseconds(),
			InvalidMinMs:       est.InvalidMin.Milliseconds(),
			ActiveValidSamples: it.activeValid,
			HasUpper:           est.HasUpper,
		}
		if t := latestSample(it.valid); !t.IsZero() {
			v.LastValid = t.Format(time.RFC3339)
		}
		if t := latestSample(it.invalid); !t.IsZero() {
			v.LastInvalid = t.Format(time.RFC3339)
		}
		if est.OK {
			v.SuggestionMs = est.Suggestion.Milliseconds()
		} else {
			v.Insufficient = est.Reason
		}
		v.EffectiveMs = eff.Milliseconds()
		v.Source = src
		if !it.lastChange.IsZero() {
			v.LastChange = it.lastChange.Format(time.RFC3339)
			if it.autoTTL > 0 && s.SmartTTL {
				v.NextChangeAt = it.lastChange.Add(s.AutoInterval).Format(time.RFC3339)
			}
		}
		if !it.lastEval.IsZero() {
			v.LastEval = it.lastEval.Format(time.RFC3339)
		}
		out.Models = append(out.Models, v)
	}
	return out
}

func timeFromMs(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// latestSample 返回样本里最新的观测时间（样本按事件完成顺序追加，不保证时间有序）。
func latestSample(in []sample) time.Time {
	var out time.Time
	for _, s := range in {
		if s.T.After(out) {
			out = s.T
		}
	}
	return out
}
