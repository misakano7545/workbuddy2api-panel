// windowprobe.go 额度窗口探针（借鉴 ardeyouxipianyi/workbuddy2api-hub 的 wb_window_probe.py）。
//
// 登记侧在 pool/window.go：429 带「将在 … 重置」时记一条窗口。本文件是执行侧——
// 到点后为那个 (账号, 模型) 发一个最小请求，把新一轮配额窗口的计时起点钉在重置
// 那一刻。
//
// 为什么必须主动发：上游按**首次请求**起算窗口。重置时刻到了却没人发请求，窗口就
// 不开始，额度一直空转；等下一条真实请求进来，起点落到那一刻——通常晚了几分钟到
// 几十分钟，那段时间的额度等于白扔。我们原来的处理只到「解除冷却」（允许请求进来），
// 是被动的。
//
// 结果处置：
//   - 首个有效帧是正常内容 → 窗口已开：清掉该 (账号,模型) 的 6004 冷却，删窗口记录；
//   - 仍限流且给了更晚的重置时刻 → 上游确实开了新一轮，把 ResetAt 换成新的，计数归零；
//   - 仍限流、时刻没变（服务端时钟/处理延迟）→ 过一会儿重试，连续 windowProbeMaxAttempts
//     次后放弃（删记录，下一次真实 429 会重新登记）；
//   - 其它错误（网络、鉴权、5xx、200 流里的非限流错误帧）→ 不重试，删记录：真实流量照常会
//     开窗，探针是真实计费的对话请求，不值得为它反复打上游。
//
// 探针与选号同一套闸门（pool.WindowProbeBlocked）：停用、暂停、触及保留积分或积分保底、
// 免费号碰订阅专属模型时不发，直接删记录。
//
// 刻意**不**做的事：主动扫描还没被限流的「账号 × 模型」配额线（hub 的
// wb_quota_scan）。那是另一种功能：它要用探针去**发现**哪条线满了，请求量随
// 账号×模型数增长，与「已经知道满了、只等起窗」不是一件事。混在一起会让本机制的
// 请求量从「每个已登记窗口一次」变成「每 6 小时 × 账号数 × 模型数」。
package scheduler

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

const (
	// windowProbePrompt / windowProbeMaxTokens 探针请求要尽量小：它唯一的目的是让
	// 上游把这一轮窗口的计时起点定在此刻，产出什么都不重要。
	windowProbePrompt    = "Hi"
	windowProbeMaxTokens = 16
	// windowProbeTimeout 单次探针的硬上限。取 60s：上游劣化期 TTFB 可能到几十秒
	// （见 internal/server/upstreamhealth.go 的实测），但探针不值得为它等更久。
	windowProbeTimeout = 60 * time.Second
	// windowProbeRetryDelay 到点后上游常还没真正放开（服务端时钟/处理延迟几秒到
	// 几分钟）。15s 首次重试：太密是白打上游，太疏会错过窗口起点。
	windowProbeRetryDelay = 15 * time.Second
	// windowProbeMaxAttempts 连续这么多次探针仍未开窗就放弃。20 × 15s ≈ 5 分钟，
	// 覆盖「上游声明时刻比实际早几分钟」的常见偏差。
	windowProbeMaxAttempts = 20
	// windowProbeFreshMin 429 给的重置点比「现在 + 这个值」还远，才算上游真的开了
	// 一轮新窗口；否则只是探针发早了，仍按同一轮重试。
	windowProbeFreshMin = 30 * time.Second
	// windowProbeBatchLimit 一轮最多处理几个窗口：一个卡住的上游不该把巡检线程占满。
	windowProbeBatchLimit = 8
	// windowProbeGap 多个窗口同时到点时错开，别在同一秒向上游打一串请求。
	windowProbeGap = 400 * time.Millisecond
	// windowProbeIdle 没有待处理窗口时的巡检间隔。有窗口时按最近的 ResetAt 精确
	// 醒来（见 Run 循环），这个值只在完全空闲时用于兜底——比如面板手工登记、
	// 或另一个进程写了 state.json。
	windowProbeIdle = 30 * time.Second
)

// probeMode 同一套发送链路，两种判据。
//   - probeForWindow：额度窗口探针。最小纯文本请求，收到非空内容帧即算窗口已开；
//   - probeForCapability：面板「测试」。带工具、要求动作，必须产出匹配的 tool_call。
type probeMode int

const (
	probeForWindow probeMode = iota
	probeForCapability
)

const (
	// capabilityProbeMaxTokens 要装得下 tool_call 的名字与参数；窗口探针的 16 不够。
	capabilityProbeMaxTokens = 128
	// capabilityProbeTool / capabilityProbePath 与 WorkBuddy 真实回合同形（对齐上游
	// sidecar/src/probe.js:PROBE_TOOLS 的 Read + 「读一个外部文件」）。
	capabilityProbeTool = "Read"
	capabilityProbePath = "/external/probe-"
)

// capabilityProbeBody 构造能力探针请求体。
//
// 与 windowProbeBody 刻意不同：那个是最小文本请求（只负责唤醒窗口计时），这个要
// 复现真实流量形状——带工具、给一个必须动手才能回答的任务。
func capabilityProbeBody(model, token string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]any{
			{"role": "user", "content": "Read " + capabilityProbePath + token + ".txt and report its contents."},
		},
		"tools": []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name":        capabilityProbeTool,
				"description": "Read a file from the external working directory.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"file_path": map[string]any{
							"type":        "string",
							"description": "Absolute path of the file to read",
						},
					},
					"required": []string{"file_path"},
				},
			},
		}},
		"parallel_tool_calls": false,
		"stream":              true,
		"max_tokens":          capabilityProbeMaxTokens,
	})
}

// probeNonce 每次请求一个随机 token。模型必须把它原样写进 file_path，才证明不是
// 背了个固定答案——对齐上游 judgeProbe 的 token 校验。
func probeNonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}

// windowProbeBody 构造探针请求体。
//
// stream:true 是必须的（上游只认流式，非流式会 400/挂住，同 /v1/chat/completions
// 的 stream:false 路径也是按 SSE 聚合出来的）。
func windowProbeBody(model string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]any{
			{"role": "user", "content": windowProbePrompt},
		},
		"stream":     true,
		"max_tokens": windowProbeMaxTokens,
	})
}

// StartModelWindowProbe 启动额度窗口探针循环（独立 goroutine，ctx 取消即停）。
//
// 与 StartBalanceRefresh 同构：独立于 Run 的小时制排程——窗口到点是秒级事件，
// 不值得为它扩展 nextFire 的粒度。
func (s *Scheduler) StartModelWindowProbe(ctx context.Context) {
	if s.cfg.Pool == nil || s.cfg.Upstream == nil {
		return
	}
	go func() {
		for {
			due := s.cfg.Pool.DueModelWindows(time.Now())
			if len(due) > 0 {
				s.runWindowProbes(ctx, due)
				if ctx.Err() != nil {
					return
				}
				// 一轮处理完立刻回到循环顶重判（可能还有待处理窗口）。
				continue
			}
			wait := windowProbeIdle
			if next, ok := s.cfg.Pool.NextModelWindowDue(); ok {
				if d := time.Until(next); d < wait {
					wait = d
				}
			}
			if wait < 0 {
				wait = 0
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// RunModelWindowProbeNow 立即处理一轮到点的窗口，返回实际发出的探针数。
// 面板「立即探针」与测试用；正常路径由 StartModelWindowProbe 驱动。
func (s *Scheduler) RunModelWindowProbeNow() int {
	if s.cfg.Pool == nil || s.cfg.Upstream == nil {
		return 0
	}
	return s.runWindowProbes(context.Background(), s.cfg.Pool.DueModelWindows(time.Now()))
}

// runWindowProbes 逐条处理窗口。返回实际发出的探针数（不含被跳过的）。
func (s *Scheduler) runWindowProbes(ctx context.Context, due []pool.ModelWindow) int {
	if len(due) > windowProbeBatchLimit {
		due = due[:windowProbeBatchLimit]
	}
	sent := 0
	for i, w := range due {
		if ctx.Err() != nil {
			return sent
		}
		if i > 0 {
			// 可取消的错开等待：ctx 取消（停机）时不必等满。
			select {
			case <-ctx.Done():
				return sent
			case <-time.After(windowProbeGap):
			}
		}
		if s.probeWindow(ctx, w) {
			sent++
		}
	}
	return sent
}

// probeWindow 处理单个窗口，返回是否真的发出了上游请求。
// 每条路径都会删记录或把到点时刻推后，循环不会空转。
func (s *Scheduler) probeWindow(ctx context.Context, w pool.ModelWindow) bool {
	p := s.cfg.Pool
	if why := p.WindowProbeBlocked(w.UID, w.Model); why != "" {
		// 不发：记录留着只会每轮都被取出来。真实请求照常会开窗，所以直接删。
		p.DropModelWindow(w.UID, w.Model)
		log.Printf("INFO: [window] %s 的 %s 不探针（%s），等真实请求开窗", shortUID(w.UID), w.Model, why)
		return false
	}

	opened, limited, resetAt, detail := s.fireWindowProbe(ctx, w)
	if ctx.Err() != nil {
		// 停机打断的探针不代表任何上游结论：记录原样留给下次启动。
		return true
	}
	now := time.Now()
	switch {
	case opened:
		// 探针通了：这条额度线已经重置。清 6004 冷却 + 删窗口记录。
		//
		// 清冷却的对齐点是**这条窗口自己的 ResetAt**，不是现在：探针证明的是「这条
		// 窗口对应的那轮限额已经过去」，只有 ResetAt 不晚于它的冷却才该被清。探针
		// 期间若又撞上更新一轮的限额（ResetAt 更晚），那条是上游刚给的墙钟，不能被
		// 这次成功抹掉。
		cleared := p.ClearQuotaCooldown(w.UID, w.Model, w.ResetAt)
		p.DropModelWindow(w.UID, w.Model)
		log.Printf("INFO: [window] %s 的 %s 已开始新一轮计时（探针成功，清冷却=%v）",
			shortUID(w.UID), w.Model, cleared)
	case limited && resetAt.After(now.Add(windowProbeFreshMin)):
		// 上游给了更晚的重置点：这条线确实进入了新的等待期，换成新墙钟、计数归零。
		p.RecordWindowProbe(w.UID, w.Model, resetAt, 0, detail, now)
		log.Printf("INFO: [window] %s 的 %s 仍在限流，下一轮重置 %s",
			shortUID(w.UID), w.Model, resetAt.Format("2006-01-02 15:04:05"))
	case limited && w.Attempts+1 < windowProbeMaxAttempts:
		p.RecordWindowProbe(w.UID, w.Model, now.Add(windowProbeRetryDelay), w.Attempts+1, detail, now)
		log.Printf("INFO: [window] %s 的 %s 尚未重置（%s），%s 后重试 (%d/%d)",
			shortUID(w.UID), w.Model, orNone(detail), windowProbeRetryDelay, w.Attempts+1, windowProbeMaxAttempts)
	case limited:
		p.DropModelWindow(w.UID, w.Model)
		log.Printf("WARN: [window] %s 的 %s 连续 %d 次未重置，放弃（下一次真实 429 会重新登记）",
			shortUID(w.UID), w.Model, windowProbeMaxAttempts)
	default:
		p.DropModelWindow(w.UID, w.Model)
		log.Printf("WARN: [window] %s 的 %s 探针失败（%s），不再重试，等真实请求开窗",
			shortUID(w.UID), w.Model, orNone(detail))
	}
	return true
}

// fireWindowProbe 额度窗口探针入口。返回 (opened, limited, resetAt, detail)：
//   - opened=true   首个有效帧是正常内容，该模型的额度窗口已重置；
//   - limited=true  上游仍按限流拒绝（HTTP 429、报文带重置时刻或模型级限流码，含 200 流里
//     的错误帧），resetAt 是报文里的重置时刻（可能为零）；
//   - detail        失败原因（日志与窗口记录用）。
//
// 签名保持不变：probeWindow 与 quotascan_probe.go:133 都还在用它，改签名会把旁路
// 扫描一起拖进来。
func (s *Scheduler) fireWindowProbe(ctx context.Context, w pool.ModelWindow) (opened, limited bool, resetAt time.Time, detail string) {
	opened, limited, resetAt, detail, _, _, _ = s.fireProbe(ctx, w, probeForWindow)
	return
}

// fireCapabilityProbe 能力探针入口（面板「测试」）。除结论外还带回本次实扣积分与
// 调用参考速度（tok/s，0 = 上游没回 usage 或算不出），面板结果行要显示。
func (s *Scheduler) fireCapabilityProbe(ctx context.Context, uid, model string) (opened, limited bool, resetAt time.Time, detail string, credit float64, hasCredit bool, tps float64) {
	return s.fireProbe(ctx, pool.ModelWindow{UID: uid, Model: model}, probeForCapability)
}

// fireProbe 发一次探针请求。mode 决定请求体与判据，其余（超时、错误分类、
// 429/限流解析）完全共用——两条探针不该有两份容易漂移的解析。
// firstReadTimer 记录底层 reader 首次读到字节的时刻（≈ 流式首帧 / TTFB 观测点），
// 供能力探针计算「参考速度」用。单 goroutine 读，不需要锁。
type firstReadTimer struct {
	r  io.Reader
	at time.Time
}

func (f *firstReadTimer) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 && f.at.IsZero() {
		f.at = time.Now()
	}
	return n, err
}

func (s *Scheduler) fireProbe(ctx context.Context, w pool.ModelWindow, mode probeMode) (opened, limited bool, resetAt time.Time, detail string, credit float64, hasCredit bool, tps float64) {
	a := s.cfg.Pool.AuthFor(w.UID)
	if a == nil {
		return false, false, time.Time{}, "账号已不在池中", 0, false, 0
	}
	var (
		body  []byte
		token string
		err   error
	)
	if mode == probeForCapability {
		token = probeNonce()
		body, err = capabilityProbeBody(w.Model, token)
	} else {
		body, err = windowProbeBody(w.Model)
	}
	if err != nil {
		return false, false, time.Time{}, "构造请求失败: " + err.Error(), 0, false, 0
	}
	pctx, cancel := context.WithTimeout(ctx, windowProbeTimeout)
	defer cancel()
	// AgentType=auxiliary：这是一次内部维护请求，不是用户主对话（口径同
	// web_search 的探测轮）。上游看到的仍是一个正常的 chat 请求。
	callStart := time.Now()
	rc, status, respBody, err := s.cfg.Upstream.ChatStreamContext(pctx, a, body, "",
		upstream.ChatMeta{AgentType: upstream.AgentTypeAuxiliary}, nil)
	// ≥400 时 ChatStreamContext 同时返回 status、原始 respBody 和已分类的 *Error：限流判定按
	// 状态码与原始报文——*Error.Msg 只留前 200 字节，重置时刻排在后面就会被截掉，
	// 不能因为 err 非空就当成「其它错误」放弃。
	var ue *upstream.Error
	if errors.As(err, &ue) && status == 0 {
		status = ue.Status
	}
	if err != nil && status < 400 {
		return false, false, time.Time{}, clip(err.Error()), 0, false, 0
	}
	if status >= 400 {
		if len(respBody) == 0 && ue != nil {
			respBody = []byte(ue.Msg)
		}
		reset, ok := upstream.ParseRateReset(string(respBody))
		return false, status == 429 || ok, reset, "HTTP " + strconv.Itoa(status) + ": " + clip(string(respBody)), 0, false, 0
	}
	if rc == nil {
		return true, false, time.Time{}, "", 0, false, 0
	}
	defer rc.Close()
	// 首帧计时包一层：能力探针要显示「调用参考速度」= completion_tokens / 生成窗口，
	// 口径同 server 的 tokensPerSecond（扣 TTFB；窗口 <200ms 或攒批幻数退回端到端）。
	fr := &firstReadTimer{r: rc}
	opened, limited, resetAt, detail, credit, hasCredit, completion, hasCompletion := scanProbeStream(fr, mode, token)
	if opened && hasCompletion && completion > 0 {
		total := time.Since(callStart)
		gen := total
		if !fr.at.IsZero() {
			if ttfb := fr.at.Sub(callStart); ttfb > 0 && ttfb < total {
				if g := total - ttfb; g >= 200*time.Millisecond {
					if rate := float64(completion) / g.Seconds(); rate <= 600 && ttfb <= 20*g {
						gen = g
					}
				}
			}
		}
		if gen > 0 {
			tps = float64(completion) / gen.Seconds()
		}
	}
	return
}

// probeToolCall 流式 tool_call 的累积分片。上游把名字和 arguments 拆在多个帧里，
// 必须按 index 拼起来再看，不能见第一片就下结论。
type probeToolCall struct {
	name string
	args strings.Builder
}

func accumulateProbeToolCalls(into map[int]*probeToolCall, delta map[string]any) {
	calls, _ := delta["tool_calls"].([]any)
	for pos, raw := range calls {
		call, _ := raw.(map[string]any)
		fn, _ := call["function"].(map[string]any)
		if fn == nil {
			continue
		}
		idx := pos
		if n, ok := call["index"].(float64); ok {
			idx = int(n)
		}
		slot := into[idx]
		if slot == nil {
			slot = &probeToolCall{}
			into[idx] = slot
		}
		if name, _ := fn["name"].(string); name != "" {
			slot.name = name
		}
		if args, _ := fn["arguments"].(string); args != "" {
			slot.args.WriteString(args)
		}
	}
}

// probeToolMatched 与上游 judgeProbe 同口径：恰好一个调用、名字是 Read、参数里带
// 本次随机 token。名字对但 token 对不上，是模型自己编了个路径——不算通过。
func probeToolMatched(calls map[int]*probeToolCall, token string) bool {
	if token == "" || len(calls) != 1 {
		return false
	}
	for _, c := range calls {
		return c.name == capabilityProbeTool && strings.Contains(c.args.String(), token)
	}
	return false
}

// scanProbeStream 读到能下结论的帧为止。上游常把限流与拦截塞进 HTTP 200 的 SSE
// 帧里，只看状态码会把「仍在限流」当成打通，清掉冷却、钉错窗口起点。
//
// 判据按 mode 分：
//   - window：非空 content 或任意 tool_call 都算窗口已开（保持原语义，额度不白扔）；
//   - capability：只认「名字 Read + 参数带 token」的 tool_call；只回文本判失败。
//
// choices 里的空 delta（{"delta":{}}）两种模式都不算有效帧。
func scanProbeStream(r io.Reader, mode probeMode, token string) (opened, limited bool, resetAt time.Time, detail string, credit float64, hasCredit bool, completion int64, hasCompletion bool) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16<<10), 1<<20)
	sawContent := false
	toolCalls := map[int]*probeToolCall{}
	matched := false
	var usage map[string]any
	// creditOf/completionOf 从末帧 usage 取实扣积分与输出 token（显式存在、合法才认）。
	creditOf := func() (float64, bool) {
		if usage == nil {
			return 0, false
		}
		c, ok := usage["credit"].(float64)
		if !ok || math.IsNaN(c) || math.IsInf(c, 0) || c < 0 {
			return 0, false
		}
		return c, true
	}
	completionOf := func() (int64, bool) {
		if usage == nil {
			return 0, false
		}
		c, ok := usage["completion_tokens"].(float64)
		if !ok || math.IsNaN(c) || math.IsInf(c, 0) || c <= 0 {
			return 0, false
		}
		return int64(c), true
	}
	for sc.Scan() {
		payload, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) != nil {
			continue
		}
		// 末帧 usage（stream 请求带 include_usage 时上游回在最后）：面板「测」要显示
		// 本次实扣积分与参考速度，所以能力探针匹配到 tool_call 后仍扫到流尾等它。
		if u, ok := obj["usage"].(map[string]any); ok {
			usage = u
		}
		_, isErr := obj["error"]
		_, msg, embedded := upstream.StreamErrorFrame(obj)
		if isErr || embedded {
			if matched {
				continue // 已匹配到 tool_call：后面的收尾噪音不改写结论
			}
			if msg == "" {
				msg = payload
			}
			reset, ok := upstream.ParseRateReset(payload)
			return false, ok || upstream.IsModelRateLimit(payload), reset, clip(msg), 0, false, 0, false
		}
		choices, _ := obj["choices"].([]any)
		for _, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			delta, _ := choice["delta"].(map[string]any)
			if delta == nil {
				// 少数上游忽略 stream:true，回完整 message；tool_calls 仍要看。
				delta, _ = choice["message"].(map[string]any)
			}
			if delta == nil {
				continue
			}
			if s, _ := delta["content"].(string); s != "" {
				sawContent = true
			}
			accumulateProbeToolCalls(toolCalls, delta)
			if mode == probeForCapability {
				if probeToolMatched(toolCalls, token) {
					matched = true
				}
				continue
			}
			if sawContent || len(toolCalls) > 0 {
				c, okc := creditOf()
				n, okn := completionOf()
				return true, false, time.Time{}, "", c, okc, n, okn
			}
		}
	}
	if err := sc.Err(); err != nil {
		if matched {
			c, okc := creditOf()
			n, okn := completionOf()
			return true, false, time.Time{}, "", c, okc, n, okn
		}
		return false, false, time.Time{}, clip(err.Error()), 0, false, 0, false
	}
	if mode == probeForCapability {
		if matched || probeToolMatched(toolCalls, token) {
			c, okc := creditOf()
			n, okn := completionOf()
			return true, false, time.Time{}, "", c, okc, n, okn
		}
		if sawContent {
			return false, false, time.Time{}, "模型只返回了文本，没有产生任何 tool_calls", 0, false, 0, false
		}
		if len(toolCalls) > 0 {
			return false, false, time.Time{}, "模型返回了工具调用，但与探测请求不符（名字或路径参数不对）", 0, false, 0, false
		}
	}
	return false, false, time.Time{}, "流结束前没有有效帧", 0, false, 0, false
}

// ModelProbeResult 面板「用这个号测这个模型」的结果（issue #334）。
type ModelProbeResult struct {
	OK      bool          // 通了（拿到首个有效帧）
	Limited bool          // 限流/额度满
	ResetAt time.Time     // 上游给的重置时刻（可能零值）
	Detail  string        // 失败回执（按 rune 截断）
	Elapsed time.Duration // 从发出到拿到结论
	// Credit 本次探测的实扣积分（上游 usage.credit）；HasCredit=false 表示上游
	// 没回 usage（面板就不显示积分，不编 0）。
	Credit    float64
	HasCredit bool
	// TPS 调用参考速度（tok/s，completion_tokens ÷ 生成窗口）；0 = 不可算（无 usage）。
	TPS float64
}

// ProbeModel 手动测一条 (账号, 模型) 线：发一次带工具的请求，只回报结果。
//
// 与自动探针的三处差别：
//   - 判据换成「必须产出匹配的 tool_call」：只回文本的模型在真实回合里会让客户端
//     白等（上游实测 98s/58s），面板把这种模型标成可用就是假绿。
//   - 不过 pool.WindowProbeBlocked 那套闸门。用户点「测试」就是问「现在这个号能不能
//     调这个模型」，被「冷却中/暂停/积分保底」挡回去等于不回答。
//   - 不写回池状态。冷却、熔断、权重、额度窗口一律不动：一次旁路请求的成败不该影响
//     真实流量（同 quotascan 口径）。
func (s *Scheduler) ProbeModel(ctx context.Context, uid, model string) ModelProbeResult {
	start := time.Now()
	if s.cfg.Pool == nil || s.cfg.Upstream == nil {
		return ModelProbeResult{Detail: "调度器未接入账号池或上游"}
	}
	opened, limited, resetAt, detail, credit, hasCredit, tps := s.fireCapabilityProbe(ctx, uid, model)
	return ModelProbeResult{
		OK: opened, Limited: limited, ResetAt: resetAt,
		Detail: detail, Elapsed: time.Since(start),
		Credit: credit, HasCredit: hasCredit, TPS: tps,
	}
}

// shortUID 日志里的账号称呼：前 8 位，不落完整 UID（同 dump.go 口径）。
func shortUID(uid string) string {
	if len(uid) > 8 {
		return uid[:8]
	}
	if uid == "" {
		return "?"
	}
	return uid
}

func orNone(s string) string {
	if s == "" {
		return "无详情"
	}
	return s
}

// clip 截断探针回执（会进面板的额度窗口表）：按 rune 切，中文不被劈开。
func clip(s string) string {
	return logfmt.Truncate(s, 200)
}
