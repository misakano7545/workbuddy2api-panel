// errors.go 错误观测：把日志环形缓冲里的 WARN/ERR 行按「账号 × 错误类型」聚合。
//
// 为什么不是再开一个日志流：原始日志里几十行同质 WARN，人眼抓不到真正重要的差异
// （某个号报错 44 次、另一个只 1 次）。按 (账号, 类型) 聚合成十几行才读得动。
//
// 数据源：面板日志环（Ring）—— 不新增存储，日志本来就在内存里（Ring 的 Text 已剥
// 行首时间戳，故时刻取 LogEntry.TS，不从文本里解析）。
package panel

import (
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
)

// ErrStat 单条「账号 × 错误类型」聚合行。
type ErrStat struct {
	Account string `json:"account"`         // 打印用的账号标签（logfmt.Label 的「昵称(uid8)」）；空 = 非账号级
	Kind    string `json:"kind"`            // 人话类型
	Code    string `json:"code,omitempty"`  // 上游业务码（6004/11102/12153…）
	Model   string `json:"model,omitempty"` // 相关模型
	Count   int    `json:"count"`           // 累计次数
	// Key 稳定确认键（账号 uid8 × 类型 × 模型）：面板「确认」按它存服务端文件，
	// 昵称改了不会丢确认（见 errKey）。
	Key string `json:"key,omitempty"`
	// Scope 问题域（账号/模型/请求/上游/任务/网关/其他），面板按它区分处置方式。
	Scope string `json:"scope,omitempty"`
	First string `json:"first,omitempty"` // 窗口内首次出现时刻 MM-DD HH:MM:SS
	// FirstUnix 与 First 同一时刻的 unix 秒。
	FirstUnix int64 `json:"first_unix,omitempty"`
	// PrevCount 上一等长窗口内的次数（窗口对比用；无上一窗口数据时为 0）。
	PrevCount int `json:"prev_count"`
	// Buckets 窗口内 24 个等分时间桶的计数（迷你分布条）。
	Buckets []int `json:"buckets,omitempty"`
	// Active 最近一次发生在活跃阈值内（errActiveWindow）：仍在发生 vs 已停止。
	Active bool `json:"active"`
	// Acked 已确认（last_unix <= 确认时刻）；新的一次发生会自动回到未确认。
	Acked bool `json:"acked"`
	// AckedAt 确认时刻 MM-DD HH:MM:SS（Acked 为 true 时才有）。
	AckedAt string `json:"acked_at,omitempty"`
	Last    string `json:"last,omitempty"` // 窗口内最近一次时刻 MM-DD HH:MM:SS
	// LastUnix 与 Last 同一时刻的 unix 秒：面板「标为已读」（issue #288）按它比较——
	// HH:MM:SS 跨天不可比，前端只拿到时分秒就分不出「今天 09:00」与「昨天 09:00」。
	LastUnix int64  `json:"last_unix,omitempty"`
	Sev      string `json:"sev"`              // bad | warn | info
	Until    string `json:"until,omitempty"`  // 模型级限流的解除时刻（上游文案里的重置时间）
	Sample   string `json:"sample,omitempty"` // 表格正文样本（截断，供一眼认出类别）
	// SampleFull 与 Sample 同一行原文，只放宽到 sampleFullBytes 供 title 悬停看全文。
	// 分开两个字段：正文要短才不撑爆表格，而 160B 常把上游 body 的 msg 切掉一半
	// （issue #61：悬停也看不到剩下的，因为 title 原先复用了已截断的 Sample）。
	SampleFull string `json:"sample_full,omitempty"`
}

const (
	sampleBytes     = 160  // 表格正文上限
	sampleFullBytes = 2048 // title 全文上限：装得下 1024 字节上游 body + 行前缀，又不让 5s 轮询载荷失控
)

const (
	sevBad  = "bad"  // 需处理：限流/额度/会话失效/WAF/传输失败
	sevWarn = "warn" // 需留意：内容拦截、解析失败、目录拉取、续写降级
	sevInfo = "info" // 正常但值得知道：轮转退避、保底让位
)

// 错误汇总的时间口径（面板按窗口聚合，见 AggregateErrorsRange）。
const (
	// errActiveWindow 判定「仍在发生」的回看窗口：最近一次发生距窗口终点不超过它。
	errActiveWindow = 5 * time.Minute
	// errBuckets 每行/每组的时间分布桶数（固定 24 桶，窗口内等分）。
	errBuckets = 24
)

// 问题域：面板按它区分处置方式（账号问题换号/停号、模型问题换模型/降级、
// 请求问题改客户端参数、上游故障等待、任务问题查调度、网关问题查内部）。
const (
	scopeAccount  = "账号"
	scopeModel    = "模型"
	scopeRequest  = "请求"
	scopeUpstream = "上游"
	scopeTask     = "任务"
	scopeGateway  = "网关"
	scopeOther    = "其他"
)

// scopeOf 把「人话类型」映射到问题域。
func scopeOf(kind string) string {
	if strings.HasPrefix(kind, "缓存重算") {
		return scopeGateway
	}
	switch kind {
	case "限流/额度", "会话失效", "WAF 拦截", "账号授权/配额故障":
		return scopeAccount
	case "模型限流(6004)", "模型不存在(11102)", "模型不可用", "模型降级":
		return scopeModel
	case "请求参数错误", "内容拦截", "客户端中断",
		"正文截断（finish=length）", "工具调用被剪断（无 usage）", "工具调用被剪断（参数不完整）":
		return scopeRequest
	case "上游 5xx", "传输失败", "响应体读取失败", "上游超时（未罚号）", "WAF IP 级拦截",
		"上游空流", "首帧否决（换号）", "上游流解析失败", "上游断流（已补 error 帧）", "上游 404":
		return scopeUpstream
	case "凭证落盘失败", "模型目录拉取异常", "续写降级",
		"续写救援（预告句）", "续写救援（说一句就停）", "续写救援（思考吃光预算）",
		"积分保底让位", "轮转退避中止", "活跃自检未对上（上报已 200）", "其他（未归类）":
		return scopeGateway
	}
	for _, tk := range taskKinds {
		if tk == kind {
			return scopeTask
		}
	}
	if strings.HasPrefix(kind, "上游 ") {
		return scopeUpstream
	}
	return scopeOther
}

// errKey 确认键：账号取 uid8（从「昵称(uid8)」里取括号部分，昵称改了不丢确认），
// 拼上类型与模型。用 \x1f（单元分隔符）拼接，避免账号/模型里出现分隔歧义。
func errKey(acct, kind, model string) string {
	return acctKey(acct) + "\x1f" + kind + "\x1f" + model
}

func acctKey(acct string) string {
	if i := strings.LastIndex(acct, "("); i >= 0 && strings.HasSuffix(acct, ")") {
		if u := acct[i+1 : len(acct)-1]; u != "" {
			return u
		}
	}
	return acct
}

// formatErrTime 面板统一的时间显示口径（与日志落盘一致，CST）。
func formatErrTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(cst.Loc).Format("01-02 15:04:05")
}

// ErrRange 聚合区间：From/To 是本窗口，PrevFrom/PrevTo 是上一窗口（零值 = 不统计上一窗口）。
type ErrRange struct {
	From, To         time.Time
	PrevFrom, PrevTo time.Time
}

// ErrGroup 按「类型」汇总的一行（跨账号/模型），面板主表默认按它展示。
type ErrGroup struct {
	Kind       string `json:"kind"`
	Sev        string `json:"sev"`
	Scope      string `json:"scope"`
	Count      int    `json:"count"`
	PrevCount  int    `json:"prev_count"`
	Accounts   int    `json:"accounts"` // 涉及账号数（去重）
	Models     int    `json:"models"`   // 涉及模型数（去重）
	Rows       int    `json:"rows"`     // 明细行数
	First      string `json:"first,omitempty"`
	FirstUnix  int64  `json:"first_unix,omitempty"`
	Last       string `json:"last,omitempty"`
	LastUnix   int64  `json:"last_unix,omitempty"`
	Until      string `json:"until,omitempty"`
	Buckets    []int  `json:"buckets,omitempty"`
	Active     bool   `json:"active"`
	Unacked    int    `json:"unacked"` // 未确认的明细行数
	Sample     string `json:"sample,omitempty"`
	SampleFull string `json:"sample_full,omitempty"`
}

// ErrTotals 顶部概览计数（按明细行计）。
type ErrTotals struct {
	Bad     int `json:"bad"`
	Warn    int `json:"warn"`
	Info    int `json:"info"`
	Active  int `json:"active"`  // 活跃中的 bad+warn 行数
	Unacked int `json:"unacked"` // 未确认的 bad+warn 行数（页签徽标用它）
	Rows    int `json:"rows"`
}

// 从本仓真实日志行里抽字段（样本见 errors_test.go）。
var (
	reUpstream = regexp.MustCompile(`upstream (\d{3}) ([a-z_]+)`) // WARN: [upstream] chat_stream acct=X: upstream 429 soft_rate body=…
	reAcct     = regexp.MustCompile(`acct=([^\s:]+)`)             // acct=昵称(a1b2c3d4) / acct=u1
	reModel    = regexp.MustCompile(`model=([^\s:,]+)`)           // model=glm-5.2（尾随 :/, 是句读，不是模型名）
	reCode     = regexp.MustCompile(`"code"\s*:\s*"?(\d+)"?`)     // body 里的业务码
	reReset    = regexp.MustCompile(`将在\s*(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})|will reset at (\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})`)
	// 调度族失败行（scheduler）：`WARN: keepalive 昵称(uid8): <err>` —— 账号标签紧跟任务名，
	// 没有 acct= 前缀，账号要从这里取。
	reTask     = regexp.MustCompile(`^(?:WARN: |ERR: )?(checkin|keepalive|balance|travel|activity|user-resource|streak-bonus|lottery) ([^:]+):`)
	reFallback = regexp.MustCompile(`model fallback: ([^\s]+) -> ([^\s]+)`)
)

// taskKinds 调度任务名 → 错误类型（人话）。
var taskKinds = map[string]string{
	"checkin":       "签到失败",
	"keepalive":     "保活失败",
	"balance":       "余额查询失败",
	"travel":        "猫猫旅行失败",
	"activity":      "活跃上报失败",
	"user-resource": "账号资源查询失败",
	"streak-bonus":  "连登兑换/抽奖失败",
	"lottery":       "抽奖失败",
}

// kindOf 把一行归类为「人话类型 + 上游码 + 严重度」。空类型 = 不参与聚合。
//
// 为什么不直接用上游原文当类型：原文带 requestId / 时间戳，同一类错误会被拆成 N 条，
// 聚合就失效了。
func kindOf(line string) (kind, code string, sev string) {
	// 客户端掐断（Stop / 掉线）不是网关也不是上游故障，但同一原因散在多种文案里
	// （transport error / upstream parse failed / 续写失败 / rotate backoff aborted）。
	// 先归到 info，否则这些噪声会把真故障挤出汇总首屏（线上实测 54 条聚合里 37 条是它）。
	if strings.Contains(line, "context canceled") || strings.Contains(line, "ctx cancelled") ||
		strings.Contains(line, "context cancelled") {
		return "客户端中断", "", sevInfo
	}
	if m := reUpstream.FindStringSubmatch(line); m != nil {
		code = m[1]
		switch m[2] {
		case "soft_rate", "hard_credit":
			kind, sev = "限流/额度", sevBad
		case "session_dead":
			kind, sev = "会话失效", sevBad
		case "waf_block":
			kind, sev = "WAF 拦截", sevBad
		case "server":
			kind, sev = "上游 5xx", sevBad
		case "account_fault":
			kind, sev = "账号授权/配额故障", sevBad
		case "model_blocked":
			kind, sev = "模型不可用", sevBad
		case "content_blocked":
			kind, sev = "内容拦截", sevWarn
		case "not_found":
			kind, sev = "上游 404", sevWarn
		case "bad_params", "client", "model_param_invalid", "prompt_too_long", "image_invalid":
			kind, sev = "请求参数错误", sevInfo // 请求本身的问题：不罚账号、不影响他人
		default:
			kind, sev = "上游 "+m[2], sevWarn
		}
	} else {
		switch {
		case strings.Contains(line, "transport error"):
			kind, sev = "传输失败", sevBad
		case strings.Contains(line, "read body"):
			kind, sev = "响应体读取失败", sevBad
		case strings.Contains(line, "upstream timeout"):
			kind, sev = "上游超时（未罚号）", sevBad
		case strings.Contains(line, "waf ip-level block"):
			kind, sev = "WAF IP 级拦截", sevBad
		case strings.Contains(line, "save auth failed"):
			kind, sev = "凭证落盘失败", sevWarn
		case strings.Contains(line, "empty upstream stream"):
			kind, sev = "上游空流", sevWarn
		case strings.Contains(line, "upstream error frame before first byte"):
			kind, sev = "首帧否决（换号）", sevWarn
		case strings.Contains(line, "upstream parse failed"):
			kind, sev = "上游流解析失败", sevWarn
		case strings.Contains(line, "[continue]"):
			kind, sev = "续写降级", sevWarn
		case strings.Contains(line, "[narration]"):
			// 预告句救援：模型停在「……：」上被续写。与 toolonly 分开计数，运维才能
			// 判断是哪条规则在动（issue #209 的建议 3）。
			kind, sev = "续写救援（预告句）", sevInfo
		case strings.Contains(line, "[toolonly]"):
			// 「说一句就停」的救援：命中说明客户端刚才差点看到中途停下，救回来是好事，
			// 但要能算出救了多少、救回的是工具调用还是只有正文——按 info 记，进「救援」一栏。
			kind, sev = "续写救援（说一句就停）", sevInfo
		case strings.Contains(line, "[starved]"):
			kind, sev = "续写救援（思考吃光预算）", sevInfo
		case strings.Contains(line, "fetch models"), strings.Contains(line, "global models"),
			strings.Contains(line, "models.dev fetch"), strings.Contains(line, "model.json"):
			kind, sev = "模型目录拉取异常", sevWarn
		case strings.Contains(line, "credit floor"):
			kind, sev = "积分保底让位", sevInfo
		case strings.Contains(line, "本次大前缀未命中"):
			kind, sev = cacheMissKind(line), sevWarn
		case strings.Contains(line, "finish_reason=length 正文截断"):
			// 输出额度用尽被切断（客户端 max_tokens 太小，或思考吃光同一份额度）。
			// 上游回的是 200 + finish_reason=length，链路本身成功，所以既不是 bad 也不是
			// 上游故障——单独成一类，运维才能把「回答写到一半停了」与真正的失败分开看。
			kind, sev = "正文截断（finish=length）", sevWarn
		case strings.Contains(line, "工具调用流在末帧 usage 前结束"):
			// 工具调用分片发完就没了末帧 usage：客户端拿着半截 JSON 参数只能拒跑。
			// 链路 200，但这一回合实际没跑成——与「上游断流（已补 error 帧）」分开计数。
			kind, sev = "工具调用被剪断（无 usage）", sevWarn
		case strings.Contains(line, "工具调用参数不完整"):
			// 同族但末帧 usage 齐全：只能靠累计参数 JSON 校验发现。Hermes 侧表现为
			// 只看到思考过程、回合被拒（「action arrived cut off partway through」）。
			kind, sev = "工具调用被剪断（参数不完整）", sevWarn
		case strings.Contains(line, "上游未给终态就结束"):
			// 上游连接说到一半断开（无 finish_reason、无 [DONE]）。网关已补 error 帧
			// （issue #418，此前补的是 finish_reason=length），客户端据此走重试；
			// 这是上游侧的真故障，值得单独一类盯。
			// 客户端自己断开的场景不再记这条（见 StreamHint 的 clientGone 判定），
			// 所以这里看到的都是上游的问题。
			kind, sev = "上游断流（已补 error 帧）", sevWarn
		case strings.Contains(line, "rotate backoff aborted"):
			kind, sev = "轮转退避中止", sevInfo
		case strings.Contains(line, "streak.days=0"), strings.Contains(line, "streak check failed"):
			// 活跃上报本身已经 200，这两条是「回读连登天数」的只读自检没对上：可能当天
			// 已计过、也可能是真被静默丢弃。归到「活跃上报失败」会让人去查账号，而账号
			// 完全正常（issue #317）。
			kind, sev = "活跃自检未对上（上报已 200）", sevInfo
		default:
			if m := reTask.FindStringSubmatch(line); m != nil {
				kind, sev = taskKinds[m[1]], sevWarn
				// 连续 12153 禁用是账号级终态，比"某次保活失败"严重。
				if strings.Contains(line, "session dead") {
					sev = sevBad
				}
			} else {
				return "", "", ""
			}
		}
	}
	// 模型级限流单列：6004 与账号级 429 的处置完全不同（换模型 vs 等冷却）。
	if strings.Contains(line, "6004") {
		kind = "模型限流(6004)"
	}
	if strings.Contains(line, "11102") {
		kind, code = "模型不存在(11102)", "11102"
	}
	if m := reCode.FindStringSubmatch(line); m != nil && code == "" {
		code = m[1]
	}
	return kind, code, sev
}

// cacheMissKind 把缓存重算按归因拆类（why= 由 server 的 cacheMissSignal 写入）：
// 换号（前缀缓存按账号隔离）、间隔超过粘性 TTL、同号未命中、无历史/无会话键。
// 旧日志没有 why= 字段，仍归「缓存重算（费用）」。
func cacheMissKind(line string) string {
	switch {
	case strings.Contains(line, "why=switch"):
		return "缓存重算（换号）"
	case strings.Contains(line, "why=ttl"):
		return "缓存重算（超时）"
	case strings.Contains(line, "why=same"):
		return "缓存重算（同号）"
	case strings.Contains(line, "why=nohist"):
		return "缓存重算（无历史）"
	case strings.Contains(line, "why=nosess"):
		return "缓存重算（无会话键）"
	default:
		return "缓存重算（费用）"
	}
}

// LogLine 聚合输入（Text + 该行时刻）。
type LogLine struct {
	Text string
	TS   time.Time
}

// AggregateErrors 无窗口版本的聚合（取输入行最早/最晚时刻当窗口）。
// 面板端点走 AggregateErrorsRange（显式窗口 + 上一窗口对比）。
func AggregateErrors(lines []LogLine) []ErrStat {
	var from, to time.Time
	for _, ln := range lines {
		if ln.TS.IsZero() {
			continue
		}
		if from.IsZero() || ln.TS.Before(from) {
			from = ln.TS
		}
		if to.IsZero() || ln.TS.After(to) {
			to = ln.TS
		}
	}
	if from.IsZero() {
		now := time.Now()
		from, to = now.Add(-time.Hour), now
	}
	return AggregateErrorsRange(lines, ErrRange{From: from, To: to})
}

// AggregateErrorsRange 把落在 [From, To] 内的日志行聚合成「账号 × (类型, 模型)」统计，
// 同时统计 [PrevFrom, PrevTo) 内的次数（PrevCount）。排序：严重度 → 活跃优先 →
// 本窗口次数降序 → 最近时间降序（最该看的排最前）。
//
// 非 WARN/ERR 行不参与；WARN/ERR 但没匹配到规则的行归入「其他（未归类）」，绝不静默丢弃。
// 只出现在上一窗口、本窗口一次都没有的行不进结果（本窗口没有发生，不该占主表）。
func AggregateErrorsRange(lines []LogLine, r ErrRange) []ErrStat {
	type key struct{ acct, kind, model string }
	agg := map[key]*ErrStat{}
	var order []key

	bucketDur := r.To.Sub(r.From) / errBuckets
	if bucketDur <= 0 {
		bucketDur = time.Second
	}
	inCur := func(ts time.Time) bool { return !ts.Before(r.From) && !ts.After(r.To) }
	inPrev := func(ts time.Time) bool {
		return !r.PrevFrom.IsZero() && !ts.Before(r.PrevFrom) && ts.Before(r.PrevTo)
	}
	for _, ln := range lines {
		if ln.TS.IsZero() {
			continue // 没有时刻的行无法归入窗口
		}
		cur, prev := inCur(ln.TS), inPrev(ln.TS)
		if !cur && !prev {
			continue
		}
		txt := strings.TrimSpace(ln.Text)
		// WARN/ERR 之外，只额外放行「续写救援」这三族（它们是 info 级的好消息，
		// 但必须能数出来）：其余 INFO 噪音不进汇总。
		rescue := strings.Contains(txt, "[toolonly]") || strings.Contains(txt, "[narration]") ||
			strings.Contains(txt, "[starved]")
		// 模型降级（6004 后改道备用模型）是正常运维动作，与续写救援同属 info：
		// 既不进 bad/warn 告警、也不该从汇总里消失，否则「限流了但服务没断」看不出来。
		fallback := strings.HasPrefix(txt, "model fallback:")
		if fallback && strings.Contains(txt, "(chain exhausted, retry original model on next account,") {
			continue // 备用链耗尽后返回原模型换号，不是一次新的模型降级。
		}
		if !rescue && !fallback && !strings.HasPrefix(txt, "WARN") && !strings.HasPrefix(txt, "ERR") {
			continue
		}
		kind, code, sev := kindOf(txt)
		if fallback {
			kind, sev = "模型降级", sevInfo
		}
		if kind == "" {
			// 未归类 ≠ 不重要：新增日志文案时要当场看见它，而不是从汇总里静默消失
			// （这类漏报最难发现——汇总看着正常，错的只是它少了一行）。
			kind, sev = "其他（未归类）", sevWarn
		}
		acct := ""
		if m := reAcct.FindStringSubmatch(txt); m != nil {
			acct = m[1]
		} else if m := reTask.FindStringSubmatch(txt); m != nil {
			acct = strings.TrimSpace(m[2]) // 调度族：账号标签紧跟任务名
		}
		model := ""
		if fallback {
			// "model fallback: deepseek-v4.1-flash -> cn:deepseek-v4.1-flash-paid (...)"：
			// 记录实际改道后的目标模型，与请求事件 model_eff 同口径；样本里保留完整 from→to。
			if m := reFallback.FindStringSubmatch(txt); m != nil {
				model = m[2]
			}
		} else if m := reModel.FindStringSubmatch(txt); m != nil {
			model = m[1]
		}
		until := ""
		if m := reReset.FindStringSubmatch(txt); m != nil {
			for _, g := range m[1:] {
				if g != "" {
					until = g
				}
			}
		}
		k := key{acct, kind, model}
		st, ok := agg[k]
		if !ok {
			st = &ErrStat{Account: acct, Kind: kind, Code: code, Model: model,
				Sev: sev, Sample: logfmt.Truncate(txt, sampleBytes),
				SampleFull: logfmt.Truncate(txt, sampleFullBytes),
				Key:        errKey(acct, kind, model), Scope: scopeOf(kind),
				Buckets: make([]int, errBuckets)}
			agg[k] = st
			order = append(order, k)
		}
		if prev {
			st.PrevCount++
		}
		if !cur {
			continue
		}
		st.Count++
		if until != "" {
			st.Until = until // 后写的覆盖：更接近当前状态
		}
		if st.FirstUnix == 0 || ln.TS.Unix() < st.FirstUnix {
			st.FirstUnix = ln.TS.Unix()
			st.First = formatErrTime(ln.TS)
		}
		if ln.TS.Unix() >= st.LastUnix {
			st.LastUnix = ln.TS.Unix()
			st.Last = formatErrTime(ln.TS)
			// 样本/上游码跟随最近一次发生：同一类错误里上游文案或状态码可能变化，
			// 保留第一条会让人看到过期的原因（「最近」列却已是新时刻）。
			st.Sample = logfmt.Truncate(txt, sampleBytes)
			st.SampleFull = logfmt.Truncate(txt, sampleFullBytes)
			if code != "" {
				st.Code = code
			}
		}
		bi := int(ln.TS.Sub(r.From) / bucketDur)
		if bi < 0 {
			bi = 0
		}
		if bi >= errBuckets {
			bi = errBuckets - 1
		}
		st.Buckets[bi]++
	}

	out := make([]ErrStat, 0, len(agg))
	for _, k := range order {
		st := agg[k]
		if st.Count == 0 {
			continue // 只出现在上一窗口
		}
		st.Active = r.To.Sub(time.Unix(st.LastUnix, 0)) <= errActiveWindow
		out = append(out, *st)
	}
	rank := map[string]int{sevBad: 0, sevWarn: 1, sevInfo: 2}
	sort.SliceStable(out, func(i, j int) bool {
		if rank[out[i].Sev] != rank[out[j].Sev] {
			return rank[out[i].Sev] < rank[out[j].Sev]
		}
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].LastUnix != out[j].LastUnix {
			return out[i].LastUnix > out[j].LastUnix
		}
		return out[i].Account < out[j].Account
	})
	return out
}

// GroupErrors 把明细行按「类型」汇总（跨账号/模型），主表默认按它展示。
// 入参应是已合并确认状态的明细行（Unacked 由它算）。
func GroupErrors(rows []ErrStat) []ErrGroup {
	type acc struct {
		g      *ErrGroup
		accts  map[string]struct{}
		models map[string]struct{}
	}
	idx := map[string]*acc{}
	var order []string
	for i := range rows {
		r := &rows[i]
		a, ok := idx[r.Kind]
		if !ok {
			a = &acc{
				g: &ErrGroup{Kind: r.Kind, Sev: r.Sev, Scope: r.Scope,
					Buckets: make([]int, errBuckets)},
				accts:  map[string]struct{}{},
				models: map[string]struct{}{},
			}
			idx[r.Kind] = a
			order = append(order, r.Kind)
		}
		g := a.g
		g.Count += r.Count
		g.PrevCount += r.PrevCount
		g.Rows++
		if r.Account != "" {
			a.accts[r.Account] = struct{}{}
		}
		if r.Model != "" {
			a.models[r.Model] = struct{}{}
		}
		if r.FirstUnix > 0 && (g.FirstUnix == 0 || r.FirstUnix < g.FirstUnix) {
			g.FirstUnix = r.FirstUnix
			g.First = r.First
		}
		if r.LastUnix >= g.LastUnix {
			g.LastUnix = r.LastUnix
			g.Last = r.Last
			g.Until = r.Until
			g.Sample = r.Sample
			g.SampleFull = r.SampleFull
		}
		if r.Active {
			g.Active = true
		}
		if !r.Acked {
			g.Unacked++
		}
		for bi, n := range r.Buckets {
			if bi < len(g.Buckets) {
				g.Buckets[bi] += n
			}
		}
	}
	out := make([]ErrGroup, 0, len(order))
	for _, k := range order {
		a := idx[k]
		a.g.Accounts = len(a.accts)
		a.g.Models = len(a.models)
		out = append(out, *a.g)
	}
	rank := map[string]int{sevBad: 0, sevWarn: 1, sevInfo: 2}
	sort.SliceStable(out, func(i, j int) bool {
		if rank[out[i].Sev] != rank[out[j].Sev] {
			return rank[out[i].Sev] < rank[out[j].Sev]
		}
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].LastUnix != out[j].LastUnix {
			return out[i].LastUnix > out[j].LastUnix
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// SumErrTotals 顶部概览计数：bad/warn/info 按明细行数；active/unacked 只算 bad+warn
// （info 是正常事件，不该把徽标顶起来）。
func SumErrTotals(rows []ErrStat) ErrTotals {
	t := ErrTotals{Rows: len(rows)}
	for i := range rows {
		r := &rows[i]
		switch r.Sev {
		case sevBad:
			t.Bad++
		case sevWarn:
			t.Warn++
		default:
			t.Info++
		}
		if r.Sev == sevInfo {
			continue
		}
		if r.Active {
			t.Active++
		}
		if !r.Acked {
			t.Unacked++
		}
	}
	return t
}
