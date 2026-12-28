// Package reqlog 记录脱敏的请求级指标与可选 JSONL 归档。
//
// 内存指标有界保存最近 100 条并维护进程级计数；磁盘归档只写请求元数据，
// 不写响应正文、Authorization 或其它凭证。可选的调用来源（客户端 IP / User-Agent，
// 见 Event.ClientIP/UserAgent）与会话上下文（见 Event.Context）都由 server 按配置
// 开关决定是否填充——提示词默认不落盘。
// 归档队列满时丢弃并计数，不允许日志写盘阻塞模型请求。
package reqlog

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	recentLimit     = 100
	defaultFileMax  = int64(16 << 20)
	defaultQueue    = 1024
	defaultReadMax  = 1000
	archiveFileGlob = "requests-*.jsonl"
)

// NewRequestID 生成不含用户信息的本地请求 ID。
func NewRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return fmt.Sprintf("req-%x", b[:])
	}
	return fmt.Sprintf("req-%d", time.Now().UnixNano())
}

const (
	OutcomeSuccess     = "success"
	OutcomeHTTPError   = "http_error"
	OutcomeStreamError = "stream_error"
	OutcomeInterrupted = "interrupted"
)

// Config 归档参数。Enabled=false 时仍保留内存指标。
type Config struct {
	Dir           string
	Enabled       bool
	RetentionDays int
	MaxBytes      int64
	FileMaxBytes  int64
	QueueSize     int
}

// Event 是一条脱敏请求记录。Account 只保存“昵称(uid8)”标签，不保存完整 UID。
//
// ClientIP / UserAgent 是**调用来源**：面板「运行日志」用它回答"这条请求是谁打进来的"。
// 二者由 server 侧按 logging.request_client_info 开关决定是否填充（关掉即保持空串，
// 归档里不会出现来源字段）——来源信息比 token 计数敏感，运营可自行决定是否落盘。
// 仍然不写提示词、响应正文、Authorization 或其它凭证。
type Event struct {
	Time      time.Time `json:"time"`
	RequestID string    `json:"request_id"`
	Path      string    `json:"path"`
	Account   string    `json:"account,omitempty"`
	Model     string    `json:"model,omitempty"`
	// ModelEff 模型降级（pool.model_fallback / model_unavailable_fallback）后**实际
	// 使用**的模型（2026-10-25 实案）：只记 Model 会让「global:deepseek-v4.1-flash」
	// 与实际在跑的「deepseek-v4.1-flash-sg」归为一类——两者计价/能力都不同，
	// 归档与面板请求记录必须分开可辨。空 = 未降级。
	ModelEff string `json:"model_eff,omitempty"`
	// Realm 实际服务本次请求的账号所在域（cn / global）。cn 与 global 有同名模型，
	// 而 Model / ModelEff 常是不带域前缀的裸名：面板的模型可用性靠它区分
	// 「这条成功流量属于哪个域的模型」，缺了它裸名只能两边都认。空 = 没选到账号。
	Realm string `json:"realm,omitempty"`
	// ConversationKey 对话级积分归集的键。取值顺序在 chatCompletions 里算一次：
	// 客户端 conversation_id → 客户端会话键（metadata.conversation_id /
	// prompt_cache_key）→ 网关派生键（system + 首条 user 的 SHA-256，d- 前缀）。
	// 前两种是客户端声明，第三种是推测：同一句开场白开两个对话会被并成一笔，
	// 所以 ConversationSource 必须一起落盘，聚合视图才能标注归属依据。
	// 只记标识、不记提示词；派生键是截断哈希，不可反推正文。
	ConversationKey string `json:"conversation_key,omitempty"`
	// ConversationSource 上面这个键的来源，取值见 ConversationSourceID / Key / Derived。
	ConversationSource string  `json:"conversation_source,omitempty"`
	Status             int     `json:"status"`
	OK                 bool    `json:"ok"`
	Outcome            string  `json:"outcome"`
	FinishReason       string  `json:"finish_reason,omitempty"`
	DurationMs         int64   `json:"duration_ms"`
	TTFBMs             int64   `json:"ttfb_ms,omitempty"`
	Attempts           int     `json:"attempts,omitempty"`
	PromptTokens       int64   `json:"prompt_tokens,omitempty"`
	CompletionTokens   int64   `json:"completion_tokens,omitempty"`
	TotalTokens        int64   `json:"total_tokens,omitempty"`
	Credit             float64 `json:"credit,omitempty"`
	HasCredit          bool    `json:"credit_known"`
	// CacheHitTokens / CacheMissTokens 上游前缀缓存命中/未命中 token（issue #92 同步）。
	// 上游未回该维度时两者皆零值省略；hit=0 + miss>0 即整段未命中。
	CacheHitTokens  int64 `json:"cache_hit_tokens,omitempty"`
	CacheMissTokens int64 `json:"cache_miss_tokens,omitempty"`
	// KeyID 本次请求用的下游密钥 id（见 internal/apikey）；空 = 主密钥
	// （config.api_key）或未启用多 key。只存 id 不存名称：名称属当前属性，
	// 读取时按需映射，改名/删除后历史事件跟着更新，不留两份会漂移的真相。
	KeyID string `json:"key_id,omitempty"`
	// 费用换算（元）：token 分量 × 官方价 × 该请求所在时段折扣。与 Credit 严格
	// 分列——Credit 是上游实扣积分，CostEst 是按官方价折算的钱，两者不可互推。
	// 写在事件里而不是读时算：官方调价后历史账必须保持当时口径。
	CostHit   float64 `json:"cost_hit,omitempty"`
	CostMiss  float64 `json:"cost_miss,omitempty"`
	CostOut   float64 `json:"cost_out,omitempty"`
	CostEst   float64 `json:"cost_est,omitempty"`
	CostPeak  bool    `json:"cost_peak,omitempty"`
	CostModel string  `json:"cost_model,omitempty"`
	// CostKnown 显式标记「算过没有」（与 credit_known 同风格，刻意不带 omitempty：
	// 旧归档行没有这个键 = 不知道，新行恒有）。false 时前端显示「—」而不是「¥0.00」。
	CostKnown       bool   `json:"cost_known"`
	ClientIP        string `json:"client_ip,omitempty"`
	UserAgent       string `json:"user_agent,omitempty"`
	Mode            string `json:"mode,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// ReasoningEffortRequested 客户端原始请求的思考档位（reasoning_effort / reasoningEffort
	// 原值；空字符串 = 客户端没携带）。与上一列（生效值）配对：生效值可能来自网关补默认档、
	// 策略改写或就近降级——只给生效值时，「客户端要了 max」与「客户端什么都没发、网关补了
	// max」在事件页/JSONL 里长得一模一样（issue #43 的读法歧义）。
	// **刻意不带 omitempty**：旧归档行没有这个键（「不知道客户端发了什么」），新行恒有
	// （空串「确认客户端没发」）——两种情况在事件页里要能分开。
	ReasoningEffortRequested string `json:"reasoning_effort_requested"`
	ReasoningTokens          int64  `json:"reasoning_tokens,omitempty"`
	ExecutorType             string `json:"executor_type,omitempty"`
	// ToolsDeclared / ToolCalls 本轮的「工具面」观测量（issue #44）：声明了几个工具、
	// 实际拿到几个工具调用。ToolsDeclared>0 且 ToolCalls==0 就是一次「零工具调用
	// 收尾」——上游把本该调工具的回合当成正常完成，客户端据此认为任务做完、工具一次
	// 没跑。只记数量，不记工具名与参数。
	ToolsDeclared int `json:"tools_declared,omitempty"`
	ToolCalls     int `json:"tool_calls,omitempty"`
	// Context 本轮请求的会话上下文（system + messages，或出图/embedding 的 prompt），
	// 由 logging.request_archive_context 决定是否填充（缺省关，空则省略）。
	// 这是用户数据：默认不开，开了等于把提示词落到 state 目录的归档文件里。
	Context json.RawMessage `json:"context,omitempty"`
}

// Filter 用于从归档中筛选最近记录。字符串字段一律「包含」匹配（大小写不敏感），
// 便于面板用一段 IP 前缀或 UA 片段捞请求；From/To 是闭区间（零值 = 该侧不设界），
// 供「今天 / 近 7 天 / 自定义区间」这类时间查询使用。
// MasterKeyID 归档里的主密钥流量标记（config.api_key 打的请求没有 key_id）。
const MasterKeyID = "master"

type Filter struct {
	Outcome   string
	Account   string
	Model     string
	ClientIP  string
	UserAgent string
	// KeyID 下游密钥 id 精确匹配；"" = 不筛。启用该筛选时，升级前没有 key_id 的
	// 旧归档行会被一并剔除（它们确实不属于任何一把 key，不能算进「这个 key 的流量」）。
	// 特殊值 MasterKeyID 表示「主密钥流量」（归档里 key_id 为空）。
	KeyID string
	From  time.Time
	To    time.Time
}

// ArchiveStats 归档存储状态。
type ArchiveStats struct {
	Enabled       bool   `json:"enabled"`
	Dir           string `json:"dir,omitempty"`
	Files         int    `json:"files"`
	Bytes         int64  `json:"bytes"`
	DroppedWrites uint64 `json:"dropped_writes"`
	LastError     string `json:"last_error,omitempty"`
}

// Snapshot 一次面板读取的完整指标快照。
type Snapshot struct {
	StartedAt       time.Time    `json:"started_at"`
	Completed       int64        `json:"completed"`
	InFlight        int64        `json:"in_flight"`
	Succeeded       int64        `json:"succeeded"`
	Failed          int64        `json:"failed"`
	SuccessRate     float64      `json:"success_rate"`
	HTTPSuccessRate float64      `json:"http_success_rate"`
	AvgDurationMs   float64      `json:"avg_duration_ms"`
	Recent          []Event      `json:"recent"`
	Archive         ArchiveStats `json:"archive"`
}

// Recorder 并发安全的有界请求指标与归档记录器。
type Recorder struct {
	mu          sync.Mutex
	started     time.Time
	inFlight    int64
	completed   int64
	succeeded   int64
	httpSuccess int64
	durationSum int64
	recent      []Event
	archive     *archiveWriter
	// observer 请求完成事件的同步观察者（可选，如模型缓存时间统计）。
	// 在 Record 完成记账后、锁外调用；观察者不得阻塞请求路径。
	observer func(Event)
}

// New 创建记录器；Dir 为空或 Enabled=false 时只启用内存指标。
func New(cfg Config) *Recorder {
	if cfg.FileMaxBytes <= 0 {
		cfg.FileMaxBytes = defaultFileMax
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueue
	}
	r := &Recorder{started: time.Now(), recent: make([]Event, 0, recentLimit)}
	r.archive = newArchiveWriter(cfg)
	return r
}

// Begin 标记一个请求进入处理。
func (r *Recorder) Begin() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.inFlight++
	r.mu.Unlock()
}

// SetObserver 设置请求完成事件的同步观察者（nil 清除）。可在运行期热替换。
func (r *Recorder) SetObserver(fn func(Event)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.observer = fn
	r.mu.Unlock()
}

// Record 记录一个请求完成事件并写入归档队列。
func (r *Recorder) Record(e Event) {
	if r == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if e.Outcome == "" {
		if e.Status == 200 && e.OK {
			e.Outcome = OutcomeSuccess
		} else {
			e.Outcome = OutcomeHTTPError
		}
	}
	r.mu.Lock()
	if r.inFlight > 0 {
		r.inFlight--
	}
	r.completed++
	if e.OK {
		r.succeeded++
	}
	if e.Status >= 200 && e.Status < 300 {
		r.httpSuccess++
	}
	r.durationSum += e.DurationMs
	r.recent = append([]Event{e}, r.recent...)
	if len(r.recent) > recentLimit {
		r.recent = r.recent[:recentLimit]
	}
	obs := r.observer
	r.mu.Unlock()
	if obs != nil {
		obs(e)
	}
	if r.archive != nil {
		r.archive.enqueue(e)
	}
}

// Snapshot 返回进程内指标和归档状态。
func (r *Recorder) Snapshot() Snapshot {
	if r == nil {
		return Snapshot{}
	}
	r.mu.Lock()
	s := Snapshot{
		StartedAt: r.started,
		Completed: r.completed,
		InFlight:  r.inFlight,
		Succeeded: r.succeeded,
		Recent:    append([]Event(nil), r.recent...),
	}
	if r.completed > 0 {
		s.Failed = r.completed - r.succeeded
		s.SuccessRate = round1(float64(r.succeeded) / float64(r.completed) * 100)
		s.HTTPSuccessRate = round1(float64(r.httpSuccess) / float64(r.completed) * 100)
		s.AvgDurationMs = float64(r.durationSum) / float64(r.completed)
	}
	r.mu.Unlock()
	if r.archive != nil {
		s.Archive = r.archive.stats()
	}
	return s
}

// ReadArchive 返回最近的归档事件（按时间倒序）。limit<=0 时回落 200，最大 1000。
func (r *Recorder) ReadArchive(limit int, filter Filter) ([]Event, error) {
	if r == nil || r.archive == nil {
		return nil, nil
	}
	return r.archive.read(limit, filter)
}

// ---------------------------------------------------------------------------
// 对话级积分归集：把归档里同一会话键的事件加总，回答「这一次对话花了多少」。
//
// 归集键在 chatCompletions 落盘时算好（见 server 侧 chatStat.convKey）。归档关闭时
// 返回 Enabled=false 的空报告而不报错：面板据它显示「不可用」，不要把「没开归档」
// 渲染成「没有对话」。
// ---------------------------------------------------------------------------

const (
	// ConversationSourceID 客户端在请求体里声明的 conversation_id。
	ConversationSourceID = "conversation_id"
	// ConversationSourceKey 客户端声明的会话键（metadata.conversation_id /
	// prompt_cache_key），不是网关算出来的。
	ConversationSourceKey = "session_key"
	// ConversationSourceDerived 网关派生键（system + 首条 user 的 SHA-256 前 16 字节）。
	ConversationSourceDerived = "derived"

	defaultConversationLimit  = 50
	maxConversationLimit      = 200
	conversationListMaxValues = 8
)

// conversationScanMaxBytes 一次归集最多读取的归档字节数（按文件从新到旧累计）。
// 归档上限默认 100MB，而面板是秒级轮询：全量扫描会把看板变成磁盘压力源。
// 超预算时置 Partial，前端标注「只扫描了最近 N MB」而不是假装覆盖全窗口。
// var 而非 const：测试要把它调小才能覆盖 Partial 分支。
var conversationScanMaxBytes = int64(32 << 20)

// ConvTotals 一组事件的用量合计。Credit 只累计观测到 usage.credit 的请求
// （CreditSamples 是样本数）；没观测到 ≠ 没花钱，前端按样本数为 0 显示「—」。
type ConvTotals struct {
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	Credit           float64 `json:"credit"`
	CreditSamples    int64   `json:"credit_samples"`
}

func (t *ConvTotals) add(e Event) {
	t.Requests++
	if !e.OK {
		t.Errors++
	}
	t.PromptTokens += e.PromptTokens
	t.CompletionTokens += e.CompletionTokens
	// Event 没有 HasTotal 位：上游给 total 就用，没给按 pt+ct 兜底（与 usage.Add 同口径）。
	if e.TotalTokens > 0 {
		t.TotalTokens += e.TotalTokens
	} else {
		t.TotalTokens += e.PromptTokens + e.CompletionTokens
	}
	if e.HasCredit {
		t.Credit += e.Credit
		t.CreditSamples++
	}
}

// Conversation 一次对话（一个会话键）的合计。Accounts 是 "昵称(uid8)" 标签，
// 与 Event.Account 同源；Models 优先取实际出站的 ModelEff。
type Conversation struct {
	Key       string    `json:"key"`
	Source    string    `json:"source"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	ConvTotals
	Accounts []string `json:"accounts,omitempty"`
	Models   []string `json:"models,omitempty"`
}

// ConversationReport 一次归集的结果。
type ConversationReport struct {
	// Enabled=false 表示归档没开：下面字段全空不是「没有对话」，是「没有数据源」。
	Enabled       bool           `json:"enabled"`
	Conversations []Conversation `json:"conversations"`
	// Unattributed 窗口内没有会话键的事件（出图/音频等非对话入口，或旧归档行）。
	Unattributed       ConvTotals `json:"unattributed"`
	ConversationsTotal int        `json:"conversations_total"`
	ScannedEvents      int        `json:"scanned_events"`
	ScannedBytes       int64      `json:"scanned_bytes"`
	Partial            bool       `json:"partial,omitempty"`
}

// Conversations 扫描归档并按会话键归集窗口内的事件。limit<=0 回落 50，最大 200；
// ConversationsTotal 是窗口内全部对话数（limit 只截返回行，不改变计数）。
func (r *Recorder) Conversations(filter Filter, limit int) (ConversationReport, error) {
	if r == nil || r.archive == nil {
		return ConversationReport{Conversations: []Conversation{}}, nil
	}
	return r.archive.conversations(filter, limit)
}

func (w *archiveWriter) conversations(filter Filter, limit int) (ConversationReport, error) {
	if !w.enabled() {
		// 回 [] 而不是 nil：面板把 JSON null 与「归档关闭」混在一起会走错分支，
		// 与 requestLogs 的「空结果回 []」同一契约。
		return ConversationReport{Conversations: []Conversation{}}, nil
	}
	if limit <= 0 {
		limit = defaultConversationLimit
	}
	if limit > maxConversationLimit {
		limit = maxConversationLimit
	}
	files, err := listArchiveFiles(w.cfg.Dir)
	if err != nil {
		return ConversationReport{}, err
	}
	agg := newConvAggregator()
	rep := ConversationReport{Enabled: true}
	for _, f := range files {
		if archiveWindowSkips(f.day, filter) {
			continue
		}
		// 读过一个文件之后再判预算：保证至少推进一档，同时不把超出部分算成「已覆盖」。
		if rep.ScannedEvents > 0 && rep.ScannedBytes+f.size > conversationScanMaxBytes {
			rep.Partial = true
			break
		}
		rows, _, err := readFile(f.path, filter)
		if err != nil {
			return rep, err
		}
		rep.ScannedBytes += f.size
		rep.ScannedEvents += len(rows)
		for i := range rows {
			agg.add(rows[i])
		}
	}
	rep.ConversationsTotal = len(agg.byKey)
	rep.Conversations = agg.top(limit)
	rep.Unattributed = agg.unattributed
	return rep, nil
}

type convAgg struct {
	key      string
	source   string
	totals   ConvTotals
	first    time.Time
	last     time.Time
	accounts map[string]struct{}
	models   map[string]struct{}
}

type convAggregator struct {
	byKey        map[string]*convAgg
	unattributed ConvTotals
}

func newConvAggregator() *convAggregator {
	return &convAggregator{byKey: map[string]*convAgg{}}
}

func (a *convAggregator) add(e Event) {
	if e.ConversationKey == "" {
		a.unattributed.add(e)
		return
	}
	source := e.ConversationSource
	if source == "" {
		// 旧行/手工写入的事件没有来源：按「会话键」处理，不冒充客户端声明。
		source = ConversationSourceKey
	}
	// 来源进聚合键：客户端恰好传了一个与派生键同形的字符串时不能被并进同一笔。
	id := source + "\x00" + e.ConversationKey
	c := a.byKey[id]
	if c == nil {
		c = &convAgg{
			key: e.ConversationKey, source: source,
			first: e.Time, last: e.Time,
			accounts: map[string]struct{}{}, models: map[string]struct{}{},
		}
		a.byKey[id] = c
	}
	c.totals.add(e)
	if e.Time.Before(c.first) {
		c.first = e.Time
	}
	if e.Time.After(c.last) {
		c.last = e.Time
	}
	if e.Account != "" {
		c.accounts[e.Account] = struct{}{}
	}
	model := e.ModelEff
	if model == "" {
		model = e.Model
	}
	if model != "" {
		c.models[model] = struct{}{}
	}
}

func (a *convAggregator) top(limit int) []Conversation {
	out := make([]Conversation, 0, len(a.byKey))
	for _, c := range a.byKey {
		out = append(out, Conversation{
			Key:        c.key,
			Source:     c.source,
			FirstSeen:  c.first,
			LastSeen:   c.last,
			ConvTotals: c.totals,
			Accounts:   sortedSet(c.accounts, conversationListMaxValues),
			Models:     sortedSet(c.models, conversationListMaxValues),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastSeen.Equal(out[j].LastSeen) {
			return out[i].LastSeen.After(out[j].LastSeen)
		}
		return out[i].Key < out[j].Key
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func sortedSet(set map[string]struct{}, max int) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	if len(out) > max {
		out = out[:max]
	}
	return out
}

// archiveFile 归档目录里的一个分片文件。
type archiveFile struct {
	path  string
	mtime time.Time
	day   time.Time // 文件名日期零点；零值 = 解析不出（保守参与读取，不参与短路）
	size  int64
}

// listArchiveFiles 列出 requests-*.jsonl，**新日期在前**（同日内 mtime 新的在前）。
// 排序语义与 read() 原实现逐字一致：新在前配合「集满即停」与归集的字节预算。
func listArchiveFiles(dir string) ([]archiveFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := make([]archiveFile, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "requests-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, archiveFile{
			path: filepath.Join(dir, name), mtime: info.ModTime(),
			day: archiveFileDay(name), size: info.Size(),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		di, dj := files[i].day, files[j].day
		if !di.Equal(dj) {
			if di.IsZero() {
				return false
			}
			if dj.IsZero() {
				return true
			}
			return di.After(dj)
		}
		return files[i].mtime.After(files[j].mtime)
	})
	return files, nil
}

// PurgeResult 清空归档的结果：解掉的字节数 + 删掉的文件数。
// 字节数给面板显示「清了多少」，文件数给测试断言（解掉 0 字节 ≠ 没删文件）。
type PurgeResult struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

// Purge 清空归档目录里的请求事件文件（面板「清空归档」）。返回删除量。
// 只删 requests-*.jsonl（与定期 prune 同口径），目录里其它文件不碰。
// 归档关闭时返回零值：没有可清的东西，不算失败。
func (r *Recorder) Purge() (PurgeResult, error) {
	if r == nil || r.archive == nil {
		return PurgeResult{}, nil
	}
	return r.archive.purge()
}

// Close 刷盘并停止后台归档。
func (r *Recorder) Close() {
	if r == nil || r.archive == nil {
		return
	}
	r.archive.close()
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}

type archiveWriter struct {
	cfg       Config
	ch        chan Event
	purgeCh   chan chan PurgeResult // 手动清空归档：删文件必须由写循环执行（它是 file/buf 唯一持有者），否则会把在写的文件删成「已删除但仍在写」
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	dropped   atomic.Uint64
	lastErrMu sync.Mutex
	lastErr   string

	file *os.File
	buf  *bufio.Writer
	path string
	day  string
	size int64
}

func newArchiveWriter(cfg Config) *archiveWriter {
	if !cfg.Enabled || strings.TrimSpace(cfg.Dir) == "" {
		return &archiveWriter{cfg: cfg}
	}
	if cfg.RetentionDays <= 0 {
		cfg.RetentionDays = 7
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 100 << 20
	}
	if cfg.FileMaxBytes <= 0 {
		cfg.FileMaxBytes = defaultFileMax
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueue
	}
	w := &archiveWriter{
		cfg:     cfg,
		ch:      make(chan Event, cfg.QueueSize),
		purgeCh: make(chan chan PurgeResult),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		w.setErr(err)
		w.cfg.Enabled = false
		close(w.done)
		return w
	}
	go w.run()
	return w
}

func (w *archiveWriter) enabled() bool {
	return w != nil && w.cfg.Enabled && w.cfg.Dir != "" && w.done != nil
}

func (w *archiveWriter) enqueue(e Event) {
	if !w.enabled() {
		return
	}
	select {
	case w.ch <- e:
	default:
		w.dropped.Add(1)
	}
}

func (w *archiveWriter) run() {
	defer close(w.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case e := <-w.ch:
			w.writeEvent(e)
		case out := <-w.purgeCh:
			out <- w.purgeNow()
		case <-ticker.C:
			w.flush()
			w.prune()
		case <-w.stop:
			for {
				select {
				case e := <-w.ch:
					w.writeEvent(e)
				default:
					w.flush()
					w.closeFile()
					return
				}
			}
		}
	}
}

func (w *archiveWriter) writeEvent(e Event) {
	raw, err := json.Marshal(e)
	if err != nil {
		w.setErr(err)
		return
	}
	now := e.Time
	if now.IsZero() {
		now = time.Now()
	}
	day := now.Format("2006-01-02")
	if w.file == nil || w.day != day {
		if err := w.openFile(now, false); err != nil {
			w.setErr(err)
			return
		}
	}
	if w.size > 0 && w.size+int64(len(raw))+1 > w.cfg.FileMaxBytes {
		if err := w.openFile(now, true); err != nil {
			w.setErr(err)
			return
		}
	}
	if _, err := w.buf.Write(raw); err != nil {
		w.setErr(err)
		return
	}
	if err := w.buf.WriteByte('\n'); err != nil {
		w.setErr(err)
		return
	}
	w.size += int64(len(raw)) + 1
}

func (w *archiveWriter) openFile(now time.Time, rotate bool) error {
	w.closeFile()
	day := now.Format("2006-01-02")
	if err := os.MkdirAll(w.cfg.Dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(w.cfg.Dir, "requests-"+day+".jsonl")
	if rotate {
		path = nextArchivePath(w.cfg.Dir, day)
	} else if latest := latestArchiveForDay(w.cfg.Dir, day); latest != "" {
		path = filepath.Join(w.cfg.Dir, latest)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.buf = bufio.NewWriterSize(f, 64<<10)
	w.path = path
	w.day = day
	w.size = info.Size()
	return nil
}

func latestArchiveForDay(dir, day string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	prefix := "requests-" + day
	best := ""
	bestIndex := -1
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		idx := 0
		if name[len(prefix):len(name)-len(".jsonl")] != "" {
			part := strings.TrimSuffix(strings.TrimPrefix(name[len(prefix):], "."), ".jsonl")
			n, err := strconv.Atoi(part)
			if err != nil {
				continue
			}
			idx = n
		}
		if idx > bestIndex {
			bestIndex = idx
			best = name
		}
	}
	if best == "" {
		return ""
	}
	return best
}

func nextArchivePath(dir, day string) string {
	base := filepath.Join(dir, "requests-"+day)
	path := base + ".jsonl"
	for i := 1; fileExists(path); i++ {
		path = fmt.Sprintf("%s.%d.jsonl", base, i)
	}
	return path
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func (w *archiveWriter) flush() {
	if w.buf == nil {
		return
	}
	if err := w.buf.Flush(); err != nil {
		w.setErr(err)
	}
}

func (w *archiveWriter) closeFile() {
	if w.buf != nil {
		_ = w.buf.Flush()
	}
	if w.file != nil {
		_ = w.file.Close()
	}
	w.file = nil
	w.buf = nil
	w.path = ""
	w.day = ""
	w.size = 0
}

// drain 把写入队列里已入队的事件全部写掉（非阻塞，队列空即返回）。
func (w *archiveWriter) drain() {
	for {
		select {
		case e := <-w.ch:
			w.writeEvent(e)
		default:
			return
		}
	}
}

// purge 把清空请求交给写循环并等它做完。归档已停止（done 关闭）时直接返回错误，
// 否则会永久阻塞调用方（HTTP handler 卡死）。
//
// purgeCh 必须无缓冲：发送成功就说明写循环已经收下请求，它一定会回结果。带缓冲时，
// 写循环退出后（或正选中 stop 分支时）请求照样能发进通道却没人处理，<-out 永远等不到。
func (w *archiveWriter) purge() (PurgeResult, error) {
	if !w.enabled() {
		return PurgeResult{}, nil
	}
	out := make(chan PurgeResult, 1)
	select {
	case w.purgeCh <- out:
	case <-w.done:
		return PurgeResult{}, errors.New("请求归档已停止，无法清理")
	}
	return <-out, nil
}

// purgeNow 在写循环内清空归档：先落盘关文件（否则删掉的 inode 还在被 buf 写），
// 再按 prune 同口径删 requests-*.jsonl。closeFile 已把 day 清空，下一条事件会重开新文件。
// 只能由 run() 调用——file/buf 归写循环所有，其他 goroutine 碰会与写入竞争。
func (w *archiveWriter) purgeNow() PurgeResult {
	// 先把队列里待写的事件写完再删：Record 是异步入队的，直接删会让「刚记录的 N 条」
	// 在删除之后才落盘 —— 文件立刻又出现，清不干净。
	w.drain()
	w.flush()
	w.closeFile()
	entries, err := os.ReadDir(w.cfg.Dir)
	if err != nil {
		return PurgeResult{}
	}
	var out PurgeResult
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "requests-") || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(w.cfg.Dir, entry.Name())
		info, statErr := entry.Info()
		if err := os.Remove(path); err == nil {
			out.Files++
			if statErr == nil {
				out.Bytes += info.Size()
			}
		}
	}
	return out
}

func (w *archiveWriter) prune() {
	if !w.enabled() {
		return
	}
	entries, err := os.ReadDir(w.cfg.Dir)
	if err != nil {
		w.setErr(err)
		return
	}
	type item struct {
		path  string
		size  int64
		mtime time.Time
	}
	items := make([]item, 0, len(entries))
	var total int64
	cutoff := time.Now().AddDate(0, 0, -w.cfg.RetentionDays)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "requests-") || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(w.cfg.Dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}
		items = append(items, item{path: path, size: info.Size(), mtime: info.ModTime()})
		total += info.Size()
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].mtime.Equal(items[j].mtime) {
			return items[i].path < items[j].path
		}
		return items[i].mtime.Before(items[j].mtime)
	})
	for _, it := range items {
		if it.path != w.path && (it.mtime.Before(cutoff) || total > w.cfg.MaxBytes) {
			if err := os.Remove(it.path); err == nil {
				total -= it.size
			}
		}
	}
}

func (w *archiveWriter) read(limit int, filter Filter) ([]Event, error) {
	if !w.enabled() {
		return nil, nil
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > defaultReadMax {
		limit = defaultReadMax
	}
	files, err := listArchiveFiles(w.cfg.Dir)
	if err != nil {
		return nil, err
	}
	var out []Event
	maxDay := time.Time{}
	totalSkipped := 0
	for _, file := range files {
		if archiveWindowSkips(file.day, filter) {
			continue
		}
		// 已集满 limit 且当前文件属于更早的日期：它的事件全部早于已收集的每个
		// 事件（按天归档保证），不可能进入「最近 limit 条」，后续文件只会更旧。
		if len(out) >= limit && !file.day.IsZero() && !maxDay.IsZero() && file.day.Before(maxDay) {
			break
		}
		rows, skipped, err := readFile(file.path, filter)
		if err != nil {
			// 列举之后文件消失是正常并发，不是故障：保留期/体积上限的 prune、按天轮转
			// 都会删改 requests-*.jsonl（生产实案 2026-12-08：panel 读归档恰好撞上
			// prune 删掉 requests-2026-12-08.4.jsonl，整页 500「no such file or
			// directory」）。少一个分片只损失那一段旧事件，把整页打成 500 是更糟的选择。
			if os.IsNotExist(err) {
				continue
			}
			return out, err
		}
		out = append(out, rows...)
		totalSkipped += skipped
		if file.day.After(maxDay) {
			maxDay = file.day
		}
	}
	if totalSkipped > 0 {
		// 一条脏行不该让整页失败，但也不能悄悄吞掉：汇总成一行日志，
		// 便于看出是不是开了 logging.request_archive_context、客户端又在请求里带了图片。
		log.Printf("reqlog: 跳过 %d 行超长事件（单行超过 %d 字节）；常见于开启 request_archive_context 且请求带图片", totalSkipped, eventLineMaxBytes)
	}
	// 按事件时间排序，而不是依赖文件 mtime 顺序：分片文件在同一毫秒内落盘时
	// mtime 可能完全相同（粗粒度时间戳的文件系统），文件顺序随机 → 「最近 N 条」取错样本。
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// archiveFileDay 从 requests-YYYY-MM-DD*.jsonl 文件名提取日期零点（本地时区，
// 与归档写入的 day 同口径）；解析不出返回零值——保守处理：照常读取、不参与
// 窗口短路与提前停止。
func archiveFileDay(name string) time.Time {
	s := strings.TrimSuffix(strings.TrimPrefix(name, "requests-"), ".jsonl")
	if len(s) < 10 {
		return time.Time{}
	}
	day, err := time.ParseInLocation("2006-01-02", s[:10], time.Local)
	if err != nil {
		return time.Time{}
	}
	return day
}

// archiveWindowSkips 文件级时间窗短路：归档按天分片（事件全部落在
// [day, day+1) 内），与 Filter.From/To 无交集的文件整档跳过，不再读入解析。
func archiveWindowSkips(day time.Time, filter Filter) bool {
	if day.IsZero() {
		return false
	}
	if !filter.To.IsZero() && filter.To.Before(day) {
		return true
	}
	if !filter.From.IsZero() && !filter.From.Before(day.AddDate(0, 0, 1)) {
		return true
	}
	return false
}

// eventLineMaxBytes 单条事件行的读取上限。
//
// 归档里一行事件通常几百字节；但启用 logging.request_archive_context 时，Event.Context
// 会带上整轮 system+messages——客户端塞一张 base64 图片就是 1 MB 级（线上实测出现过
// 1,098,299 字节的单行）。原先用 bufio.Scanner（上限 1<<20）读：超限时 Scan 返回 false、
// Err() 得到 bufio.ErrTooLong，readFile 把错误原样上抛、read() 立刻中断，结果「一条脏行
// → 整个请求事件日志页 500」。
//
// 现在分两层兜：上限抬到 16 MB（覆盖常见带图请求，这类行仍能正常解析），超过上限的行
// 只丢该行、不打断同文件里其余事件；丢弃条数在 read() 里汇总成一行日志。
var eventLineMaxBytes = 16 << 20

// nextLine 从 r 切出下一行（不含行尾换行符）。
//
// 与 bufio.Scanner 的差别：某一行过长不会让 reader 报废——超限的部分照样读到换行、
// 但内容丢弃（tooLong=true），调用方跳过后还能继续读下一行。
func nextLine(r *bufio.Reader, max int) (line []byte, tooLong bool, err error) {
	var buf []byte
	for {
		chunk, rerr := r.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(chunk) > max {
				tooLong = true
				buf = nil // 已经确定要丢，别再累积内存
			} else {
				buf = append(buf, chunk...)
			}
		}
		if rerr == bufio.ErrBufferFull {
			continue // 本行还没结束
		}
		if rerr != nil {
			if rerr == io.EOF {
				if tooLong {
					return nil, true, io.EOF
				}
				if len(buf) == 0 {
					return nil, false, io.EOF
				}
				return bytes.TrimRight(buf, "\r\n"), false, io.EOF
			}
			return nil, tooLong, rerr
		}
		if tooLong {
			return nil, true, nil
		}
		return bytes.TrimRight(buf, "\r\n"), false, nil
	}
}

func readFile(path string, filter Filter) ([]Event, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	// 不能再用 bufio.Scanner：它一旦遇到超长行就报废整个 reader（Scan 返回 false、
	// Err() 得到 bufio.ErrTooLong），没法「跳过这一行接着读」。
	r := bufio.NewReaderSize(f, 64<<10)
	var out []Event
	skipped := 0
	for {
		line, tooLong, err := nextLine(r, eventLineMaxBytes)
		if tooLong {
			skipped++
		} else if len(line) > 0 {
			var e Event
			if json.Unmarshal(line, &e) == nil && filter.match(e) {
				out = append(out, e)
			}
		}
		if err != nil {
			if err == io.EOF {
				return out, skipped, nil
			}
			return out, skipped, err
		}
	}
}

func (f Filter) match(e Event) bool {
	if f.Outcome != "" && e.Outcome != f.Outcome {
		return false
	}
	if !containsFold(e.Account, f.Account) {
		return false
	}
	if !containsFold(e.Model, f.Model) && !containsFold(e.ModelEff, f.Model) {
		return false
	}
	if !containsFold(e.ClientIP, f.ClientIP) {
		return false
	}
	if !containsFold(e.UserAgent, f.UserAgent) {
		return false
	}
	if f.KeyID == MasterKeyID {
		// 主密钥流量在归档里 key_id 为空：单独筛它才能把「管理/脚本打的流量」与
		// 下游 key 的流量分开看（面板下拉里的「主密钥」一项就映射到这里）。
		if e.KeyID != "" {
			return false
		}
	} else if f.KeyID != "" && e.KeyID != f.KeyID {
		return false
	}
	if !f.From.IsZero() && e.Time.Before(f.From) {
		return false
	}
	if !f.To.IsZero() && e.Time.After(f.To) {
		return false
	}
	return true
}

// containsFold 大小写不敏感的子串匹配；needle 为空视为命中（不筛该字段）。
func containsFold(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}

func (w *archiveWriter) stats() ArchiveStats {
	s := ArchiveStats{Enabled: w.enabled(), Dir: w.cfg.Dir, DroppedWrites: w.dropped.Load(), LastError: w.errString()}
	if !s.Enabled {
		return s
	}
	entries, err := os.ReadDir(w.cfg.Dir)
	if err != nil {
		s.LastError = err.Error()
		return s
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "requests-") || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		if info, err := entry.Info(); err == nil {
			s.Files++
			s.Bytes += info.Size()
		}
	}
	return s
}

func (w *archiveWriter) close() {
	if !w.enabled() {
		return
	}
	w.closeOnce.Do(func() {
		close(w.stop)
		<-w.done
	})
}

func (w *archiveWriter) setErr(err error) {
	if err == nil {
		return
	}
	w.lastErrMu.Lock()
	w.lastErr = err.Error()
	w.lastErrMu.Unlock()
}

func (w *archiveWriter) errString() string {
	w.lastErrMu.Lock()
	defer w.lastErrMu.Unlock()
	return w.lastErr
}

// Aggregate 遍历窗口内的**全部**归档事件，逐条交给 fn（不保留切片）。
//
// 与 ReadArchive 的分工：
//   - ReadArchive 是「最近 N 条」的展示口径，limit 上限 1000（defaultReadMax），
//     越界的事件根本不会被看到；
//   - Aggregate 是「区间全量」的统计口径，内存只与单行大小相关，窗口内有多少条
//     就扫多少条。
//
// 需要它是因为按密钥/按天汇总时用 ReadArchive 会静默截断：一天上万条请求只取到
// 1000 条，算出来的「区间请求 / 费用」既偏小又刚好停在一个整数上（1000），
// 面板上看起来像是「这个键只用了 1000 次」。
//
// 返回扫描的事件行数与文件数（供面板回显口径）。
func (w *archiveWriter) Aggregate(filter Filter, fn func(Event)) (rows, files int, err error) {
	if !w.enabled() || fn == nil {
		return 0, 0, nil
	}
	entries, err := os.ReadDir(w.cfg.Dir)
	if err != nil {
		return 0, 0, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "requests-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		day := archiveFileDay(name)
		// 与 read() 同一窗口短路：文件名日期整段落在窗口外就不必打开。
		if archiveWindowSkips(day, filter) {
			continue
		}
		path := filepath.Join(w.cfg.Dir, name)
		n, _, ferr := streamFile(path, filter, fn)
		if ferr != nil {
			// prune / 轮转导致的消失不是错误（见 read() 里的同款处理）。
			if os.IsNotExist(ferr) {
				continue
			}
			return rows, files, ferr
		}
		rows += n
		files++
	}
	return rows, files, nil
}

// streamFile 逐行扫描一个归档文件，命中的事件交给 fn；返回命中行数与超长跳过数。
func streamFile(path string, filter Filter, fn func(Event)) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	hit, skipped := 0, 0
	for {
		line, tooLong, err := nextLine(r, eventLineMaxBytes)
		if tooLong {
			skipped++
		} else if len(line) > 0 {
			var e Event
			if json.Unmarshal(line, &e) == nil && filter.match(e) {
				fn(e)
				hit++
			}
		}
		if err != nil {
			if err == io.EOF {
				return hit, skipped, nil
			}
			return hit, skipped, err
		}
	}
}

// Aggregate 遍历归档（Recorder 层入口，供面板统计用）。
func (r *Recorder) Aggregate(filter Filter, fn func(Event)) (rows, files int, err error) {
	if r == nil || r.archive == nil {
		return 0, 0, nil
	}
	return r.archive.Aggregate(filter, fn)
}
