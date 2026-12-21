package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func TestPrepareBodyForcesStream(t *testing.T) {
	out := PrepareBodyOpt([]byte(`{"model":"glm-5.2","messages":[]}`), true)
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["stream"] != true {
		t.Errorf("stream=%v", m["stream"])
	}
}

func TestPrepareBodyToolChoiceFunctionObject(t *testing.T) {
	out := PrepareBodyOpt([]byte(`{"tool_choice":{"type":"function","function":{"name":"get_weather"}},"tools":[{"type":"function"}]}`), true)
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["tool_choice"] != "get_weather" {
		t.Errorf("tool_choice=%v", m["tool_choice"])
	}
	if _, ok := m["tools"]; !ok {
		t.Error("tools should be kept for function choice")
	}
}

func TestPrepareBodyToolChoiceNone(t *testing.T) {
	for _, in := range []string{
		`{"tool_choice":"none","tools":[{}],"functions":[{}]}`,
		`{"tool_choice":{"type":"none"},"tools":[{}]}`,
	} {
		out := PrepareBodyOpt([]byte(in), true)
		var m map[string]any
		json.Unmarshal(out, &m)
		if _, ok := m["tool_choice"]; ok {
			t.Errorf("%s: tool_choice should be deleted", in)
		}
		if _, ok := m["tools"]; ok {
			t.Errorf("%s: tools should be deleted", in)
		}
		if _, ok := m["functions"]; ok {
			t.Errorf("%s: functions should be deleted", in)
		}
	}
}

func TestPrepareBodyToolChoiceAuto(t *testing.T) {
	out := PrepareBodyOpt([]byte(`{"tool_choice":{"type":"auto"}}`), true)
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["tool_choice"] != "auto" {
		t.Errorf("tool_choice=%v", m["tool_choice"])
	}
}

func TestPrepareBodyInvalidJSON(t *testing.T) {
	in := []byte(`{broken`)
	out := PrepareBodyOpt(in, true)
	if string(out) != string(in) {
		t.Error("invalid json should pass through unchanged")
	}
}

const sseFixture = "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"你好\"}}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"，世界\"}}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n" +
	"data: [DONE]\n\n"

func TestAggregate(t *testing.T) {
	resp, err := Aggregate(strings.NewReader(sseFixture))
	if err != nil {
		t.Fatal(err)
	}
	if resp["object"] != "chat.completion" {
		t.Errorf("object=%v", resp["object"])
	}
	if resp["model"] != "glm-5.2" {
		t.Errorf("model=%v", resp["model"])
	}
	choices := resp["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "你好，世界" {
		t.Errorf("content=%q", msg["content"])
	}
	if msg["role"] != "assistant" {
		t.Errorf("role=%v", msg["role"])
	}
	if choices[0].(map[string]any)["finish_reason"] != "stop" {
		t.Errorf("finish_reason=%v", choices[0].(map[string]any)["finish_reason"])
	}
	usage := resp["usage"].(map[string]any)
	if usage["total_tokens"].(float64) != 7 {
		t.Errorf("usage=%v", usage)
	}
}

func TestAggregateSkipsNonDataLines(t *testing.T) {
	raw := ": comment\n\n" + sseFixture
	resp, err := Aggregate(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	msg := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "你好，世界" {
		t.Errorf("content=%q", msg["content"])
	}
}

func TestAggregateToolCalls(t *testing.T) {
	// 流式 tool_calls：首片带 id/type/name + 空 arguments，后续只带 arguments 片段
	raw := `data: {"id":"x1","model":"deepseek-v4-pro","created":1,"choices":[{"index":0,"delta":{"role":"assistant","content":"","tool_calls":[{"id":"call_a","type":"function","function":{"name":"get_weather","arguments":""},"index":0}]}}],"usage":null}

data: {"id":"x1","choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"{\"city\":"},"index":0}]}}]}

data: {"id":"x1","choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"\"北京\"}"},"index":0}]}}]}

data: {"id":"x1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"total_tokens":11}}

data: [DONE]

`
	resp, err := Aggregate(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	choice := resp["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason=%v", choice["finish_reason"])
	}
	msg := choice["message"].(map[string]any)
	calls, ok := msg["tool_calls"].([]map[string]any)
	if !ok || len(calls) != 1 {
		t.Fatalf("tool_calls=%#v", msg["tool_calls"])
	}
	if calls[0]["id"] != "call_a" || calls[0]["type"] != "function" {
		t.Errorf("call meta=%v", calls[0])
	}
	fn := calls[0]["function"].(map[string]any)
	if fn["name"] != "get_weather" {
		t.Errorf("fn.name=%v", fn["name"])
	}
	if fn["arguments"] != `{"city":"北京"}` {
		t.Errorf("fn.arguments=%q", fn["arguments"])
	}
}

// TestStripToolCallNames 直测跨帧 name 收敛：首片保留 name、同 index 后续分片删除
// name 键（空串或重复非空串都删），不同 index 互不串扰，非 tool_calls 帧零影响。
func TestStripToolCallNames(t *testing.T) {
	mkFrame := func(idx float64, name, args string) map[string]any {
		fn := map[string]any{}
		if name != "" {
			fn["name"] = name
		}
		if args != "" {
			fn["arguments"] = args
		}
		return map[string]any{"choices": []any{
			map[string]any{"delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": idx, "function": fn},
			}}},
		}}
	}
	getFn := func(f map[string]any) map[string]any {
		return f["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	}
	seen := map[string]bool{}

	// 首片带 name：保留，seen 建立
	f0 := mkFrame(0, "lookup", "")
	stripToolCallNames(f0, seen)
	if !seen["i:0"] {
		t.Fatal("index 0 should be marked seen after first chunk")
	}
	if getFn(f0)["name"] != "lookup" {
		t.Errorf("first chunk name=%v want lookup", getFn(f0)["name"])
	}

	// 后续 chunk name 为空串：删除 name 键
	f1 := mkFrame(0, "", `{"term":"x"}`)
	stripToolCallNames(f1, seen)
	if _, ok := getFn(f1)["name"]; ok {
		t.Errorf("subsequent empty name should be stripped: %#v", getFn(f1))
	}
	if getFn(f1)["arguments"] != `{"term":"x"}` {
		t.Errorf("arguments altered: %#v", getFn(f1)["arguments"])
	}

	// 后续 chunk 重复非空 name（上游噪声）：同样删除，arguments 原样
	f2 := mkFrame(0, "lookup", "y")
	stripToolCallNames(f2, seen)
	if _, ok := getFn(f2)["name"]; ok {
		t.Errorf("subsequent duplicate non-empty name should be stripped: %#v", getFn(f2))
	}
	if getFn(f2)["arguments"] != "y" {
		t.Errorf("arguments altered: %#v", getFn(f2)["arguments"])
	}

	// 不同 index 互不串扰：index 1 首片保留 name
	f3 := mkFrame(1, "other", "")
	stripToolCallNames(f3, seen)
	if getFn(f3)["name"] != "other" {
		t.Errorf("index 1 first name=%v want other", getFn(f3)["name"])
	}
	if !seen["i:1"] {
		t.Error("index 1 should be marked seen")
	}

	// 非 tool_calls 帧（content only）零影响
	f4 := map[string]any{"choices": []any{
		map[string]any{"delta": map[string]any{"content": "hi"}},
	}}
	stripToolCallNames(f4, seen)
	if got := f4["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any); len(got) != 1 || got["content"] != "hi" {
		t.Errorf("content-only frame altered: %#v", got)
	}
}

// TestStreamToolCallNameOnce 11 帧 tool_call：首帧 name=Bash，后续 10 帧不得携带
// name 键，arguments 逐帧原样透传（issue #82：累加型客户端把每个分片 name 拼接成
// Bash×帧数；正确行为是 name 只在首帧出现一次）。
func TestStreamToolCallNameOnce(t *testing.T) {
	const nFrames = 11
	var sb strings.Builder
	for i := 0; i < nFrames; i++ {
		sb.WriteString(`data: {"id":"x1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"Bash","arguments":"arg` + string(rune('0'+i)) + `"}}]}}]}`)
		sb.WriteString("\n\n")
	}
	sb.WriteString("data: [DONE]\n\n")

	frames, done := streamFrames(t, sb.String())
	if done != 1 {
		t.Fatalf("done=%d want 1", done)
	}
	if len(frames) != nFrames {
		t.Fatalf("frames=%d want %d", len(frames), nFrames)
	}
	gotName := 0
	for i, fr := range frames {
		chs, _ := fr["choices"].([]any)
		d, _ := chs[0].(map[string]any)["delta"].(map[string]any)
		tcs, _ := d["tool_calls"].([]any)
		if len(tcs) != 1 {
			t.Fatalf("frame %d tool_calls len=%d want 1", i, len(tcs))
		}
		fn, _ := tcs[0].(map[string]any)["function"].(map[string]any)
		if _, ok := fn["name"]; ok {
			gotName++
			if i != 0 || fn["name"] != "Bash" {
				t.Errorf("frame %d unexpected name=%v (name 只能出现在首帧且为 Bash)", i, fn["name"])
			}
		}
		if want := "arg" + string(rune('0'+i)); fn["arguments"] != want {
			t.Errorf("frame %d arguments=%v want %q", i, fn["arguments"], want)
		}
	}
	if gotName != 1 {
		t.Errorf("name 出现帧数=%d want 1", gotName)
	}
}

// TestStreamToolCallParallelFragments 多 tool_call（index 0 与 1 并行分片交错下发）：
// 每个 index 只保留自己的首帧 name，后续分片互不串扰、arguments 各自原样。
func TestStreamToolCallParallelFragments(t *testing.T) {
	raw := "data: {\"id\":\"x1\",\"object\":\"chat.completion.chunk\",\"created\":0,\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_0\",\"type\":\"function\",\"function\":{\"name\":\"Bash\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"Read\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"Bash\",\"arguments\":\"a0\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"function\":{\"name\":\"Read\",\"arguments\":\"a1\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"

	frames, done := streamFrames(t, raw)
	if done != 1 {
		t.Fatalf("done=%d want 1", done)
	}

	argByIndex := map[int]string{}
	nameCount := map[int]int{}
	for _, fr := range frames {
		chs, _ := fr["choices"].([]any)
		d, _ := chs[0].(map[string]any)["delta"].(map[string]any)
		tcs, _ := d["tool_calls"].([]any)
		for _, tci := range tcs {
			tc, _ := tci.(map[string]any)
			idx := int(tc["index"].(float64))
			fn, _ := tc["function"].(map[string]any)
			if _, ok := fn["name"]; ok {
				nameCount[idx]++
			}
			if a, _ := fn["arguments"].(string); a != "" {
				argByIndex[idx] = a
			}
		}
	}
	// 每个 index 恰好出现一次 name，arguments 逐片原样（a0/a1 各自保留）
	if nameCount[0] != 1 || nameCount[1] != 1 {
		t.Errorf("name 出现次数 index0=%d index1=%d，各 want 1", nameCount[0], nameCount[1])
	}
	if argByIndex[0] != "a0" || argByIndex[1] != "a1" {
		t.Errorf("arguments index0=%q index1=%q want a0/a1", argByIndex[0], argByIndex[1])
	}
}

// TestStreamToolCallNoiseEmptyName 上游后续帧带空串 name（噪声形态）→ 输出帧无 name 键。
// 键缺失是比空串更安全的形态，客户端「键缺失则保留旧值」不会清空工具名。
func TestStreamToolCallNoiseEmptyName(t *testing.T) {
	raw := "data: {\"id\":\"x1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"\",\"arguments\":\"arg1\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"\",\"arguments\":\"arg2\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"

	frames, done := streamFrames(t, raw)
	if done != 1 {
		t.Fatalf("done=%d want 1", done)
	}
	for i, fr := range frames {
		chs, _ := fr["choices"].([]any)
		d, _ := chs[0].(map[string]any)["delta"].(map[string]any)
		tcs, _ := d["tool_calls"].([]any)
		for _, tci := range tcs {
			tc, _ := tci.(map[string]any)
			fn, _ := tc["function"].(map[string]any)
			if i == 0 {
				if fn["name"] != "lookup" {
					t.Errorf("frame 0 name=%v want lookup", fn["name"])
				}
				continue
			}
			if _, ok := fn["name"]; ok {
				t.Errorf("frame %d: 空串 name 应被剥离为键缺失, got %#v", i, fn)
			}
		}
	}
}

// TestStreamToolCallOverwriteClientSemantics 覆盖型语义验证：模拟「键缺失则保留旧值」
// 的覆盖型客户端（name ?? state.name / if (name) state.name = name），在输出流上逐帧
// 重建 name，最终必须收敛为 Bash——证明键缺失形态不会清空工具名。
func TestStreamToolCallOverwriteClientSemantics(t *testing.T) {
	raw := "data: {\"id\":\"x1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"Bash\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"\",\"arguments\":\"{\\\"cmd\\\":\\\"ls\\\"}\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"Bash\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: [DONE]\n\n"

	frames, done := streamFrames(t, raw)
	if done != 1 {
		t.Fatalf("done=%d want 1", done)
	}
	state := map[int]string{}
	reconstructed := map[int]string{}
	for _, fr := range frames {
		chs, _ := fr["choices"].([]any)
		d, _ := chs[0].(map[string]any)["delta"].(map[string]any)
		tcs, _ := d["tool_calls"].([]any)
		for _, tci := range tcs {
			tc, _ := tci.(map[string]any)
			idx := int(tc["index"].(float64))
			fn, _ := tc["function"].(map[string]any)
			// 覆盖型语义：键缺失 → ?? 保留旧值；非空 name → 覆盖。
			if name, ok := fn["name"]; ok {
				state[idx] = name.(string)
			}
			if state[idx] != "" {
				reconstructed[idx] = state[idx]
			}
		}
	}
	// 覆盖型客户端重建后最终 name 必须是 Bash（首帧建立，后续空/重复分片均不破坏）。
	if len(reconstructed) != 1 || reconstructed[0] != "Bash" {
		t.Errorf("覆盖型重建 name=%v want map[0:Bash]", reconstructed)
	}
}

// streamFrames 把原始 SSE 输入经 Stream 处理后解析出所有 JSON 帧及 [DONE] 计数。
func streamFrames(t *testing.T, raw string) (frames []map[string]any, doneCount int) {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := Stream(rec, strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, ln := range strings.Split(body, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "data: [DONE]") {
			doneCount++
			continue
		}
		if strings.HasPrefix(ln, "data: ") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(ln, "data: ")), &obj); err != nil {
				t.Fatalf("bad frame %q: %v", ln, err)
			}
			frames = append(frames, obj)
		}
	}
	return frames, doneCount
}

// TestStreamInStreamErrorFrame 上游把失败塞在 HTTP 200 的流里（顶层 {code,msg,displayMsg}、
// 无 choices、无 error）：此前 normalizeFrame 的白名单把 code/msg 一并剥掉，客户端只看到
// 「干净地停止、无任何失败」，我们的日志也只剩「段无 finish 结束」。现在如实透出为 error 帧。
// 判据必须**窄**：带 choices 的帧（正文里出现 11140 / request illegal 是常态）与只有 usage
// 的帧都不得被改写。
func TestStreamInStreamErrorFrame(t *testing.T) {
	raw := "data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"正文在讨论 11140 与 request illegal 的语义\"}}]}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\n\n" +
		"data: {\"code\":11140,\"msg\":\"request illegal\",\"displayMsg\":\"请求被安全策略拦截\",\"requestId\":\"rid-1\"}\n\n" +
		"data: [DONE]\n\n"
	frames, done := streamFrames(t, raw)
	if done != 1 {
		t.Fatalf("done=%d want 1", done)
	}
	if len(frames) != 3 {
		t.Fatalf("frames=%d want 3（正文帧 + usage 帧 + error 帧）：%v", len(frames), frames)
	}
	if chs, _ := frames[0]["choices"].([]any); len(chs) != 1 {
		t.Fatalf("带 choices 的正文帧不得改写：%v", frames[0])
	}
	if _, has := frames[1]["error"]; has {
		t.Fatalf("只有 usage 的帧不得被当成失败帧：%v", frames[1])
	}
	e, ok := frames[2]["error"].(map[string]any)
	if !ok {
		t.Fatalf("内嵌失败帧应透出为 error 帧，实际：%v", frames[2])
	}
	if e["code"].(float64) != 11140 || e["message"] != "request illegal" || e["requestId"] != "rid-1" {
		t.Fatalf("error 帧内容=%v want code=11140 message=request illegal requestId=rid-1", e)
	}
	if _, has := frames[2]["choices"]; has {
		t.Fatalf("error 帧不应带 choices：%v", frames[2])
	}
}

// TestStreamErrorFramePredicate 判据本身的边界（无 choices 才认；displayMsg 兜底 message；
// 非 JSON 数字 / 缺 code / 无 error 缺 code 都不算）。
func TestStreamErrorFramePredicate(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		code int
		msg  string
		ok   bool
	}{
		{"典型拦截", map[string]any{"code": float64(11140), "msg": "request illegal"}, 11140, "request illegal", true},
		{"displayMsg 兜底", map[string]any{"code": float64(11140), "displayMsg": "拦截"}, 11140, "拦截", true},
		{"带 choices 的正文", map[string]any{"code": float64(11140), "choices": []any{}}, 0, "", false},
		{"标准 error 帧让给既有分支", map[string]any{"code": float64(11140), "error": map[string]any{}}, 0, "", false},
		{"只有 usage", map[string]any{"usage": map[string]any{}}, 0, "", false},
		{"code 非数字", map[string]any{"code": "11140"}, 0, "", false},
		{"code 为 0", map[string]any{"code": float64(0)}, 0, "", false},
	}
	for _, c := range cases {
		code, msg, ok := StreamErrorFrame(c.obj)
		if code != c.code || msg != c.msg || ok != c.ok {
			t.Errorf("%s: got (%d,%q,%v) want (%d,%q,%v)", c.name, code, msg, ok, c.code, c.msg, c.ok)
		}
	}
}

func TestNormalizeFrame(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]any
		want string // 规范化后 marshal 的期望 JSON（Go map 键按字典序输出）
	}{
		{"empty content/refusal and finish_reason empty string",
			map[string]any{"id": "x", "choices": []any{
				map[string]any{"index": 0, "delta": map[string]any{"content": "", "refusal": ""}, "finish_reason": ""},
			}},
			`{"choices":[{"delta":{},"finish_reason":null,"index":0}],"id":"x","object":"chat.completion.chunk","usage":null}`},
		{"non-empty tool_calls kept",
			map[string]any{"choices": []any{
				map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"id": "c1", "type": "function"}}}},
			}},
			`{"choices":[{"delta":{"tool_calls":[{"id":"c1","type":"function"}]},"finish_reason":null,"index":0}],"id":"chatcmpl-wb2api","object":"chat.completion.chunk","usage":null}`},
		{"empty tool_calls list dropped",
			map[string]any{"choices": []any{
				map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{}, "content": "hi"}},
			}},
			`{"choices":[{"delta":{"content":"hi"},"finish_reason":null,"index":0}],"id":"chatcmpl-wb2api","object":"chat.completion.chunk","usage":null}`},
		{"empty placeholder function_call dropped",
			map[string]any{"choices": []any{
				map[string]any{"index": 0, "delta": map[string]any{"function_call": map[string]any{"name": "", "arguments": ""}}},
			}},
			`{"choices":[{"delta":{},"finish_reason":null,"index":0}],"id":"chatcmpl-wb2api","object":"chat.completion.chunk","usage":null}`},
		{"empty choices gets one empty-delta choice (strict clients reject [])",
			map[string]any{"id": "x", "choices": []any{},
				"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 2, "total_tokens": 3}},
			`{"choices":[{"delta":{},"index":0}],"id":"x","object":"chat.completion.chunk","usage":{"completion_tokens":2,"prompt_tokens":1,"total_tokens":3}}`},
		{"top-level unknown fields dropped, usage null when absent",
			map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "junk": "noise", "choices": []any{
				map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"},
			}},
			`{"choices":[{"delta":{},"finish_reason":"stop","index":0}],"created":1,"id":"x","object":"chat.completion.chunk","usage":null}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw, err := json.Marshal(normalizeFrame(c.in))
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != c.want {
				t.Errorf("got  %s\nwant %s", raw, c.want)
			}
		})
	}
}

func TestStreamNormalizesFrames(t *testing.T) {
	// 混合噪声帧：空 content/reasoning/refusal/function_call + 空 tool_calls + 顶层非标字段，
	// 随后非空 content + tool_calls 帧，最后 finish/usage 帧。
	raw := "data: {\"id\":\"x1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\",\"reasoning_content\":\"\",\"refusal\":\"\",\"tool_calls\":[],\"function_call\":{\"name\":\"\",\"arguments\":\"\"}},\"finish_reason\":\"\"}],\"extra_field\":\"junk\"}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\",\"tool_calls\":[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"北京\\\"}\"},\"index\":0}]},\"finish_reason\":\"\"}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":7}}\n\n" +
		"data: [DONE]\n\n"

	frames, done := streamFrames(t, raw)
	if done != 1 {
		t.Fatalf("done frames=%d want 1", done)
	}
	if len(frames) != 3 {
		t.Fatalf("frames=%d want 3", len(frames))
	}

	// 帧 1：噪声全剔除，finish_reason ""→null，usage 缺失→null，顶层非标字段剥除
	f0 := frames[0]
	if _, ok := f0["extra_field"]; ok {
		t.Error("top-level extra_field should be dropped")
	}
	if f0["usage"] != nil {
		t.Errorf("usage should be null when absent, got %v", f0["usage"])
	}
	ch0 := f0["choices"].([]any)[0].(map[string]any)
	if ch0["finish_reason"] != nil {
		t.Errorf("frame1 finish_reason=%v want null", ch0["finish_reason"])
	}
	d := ch0["delta"].(map[string]any)
	// role 是合法白名单键保留；空 content/reasoning/refusal/tool_calls/function_call 噪声全剔除
	if len(d) != 1 || d["role"] != "assistant" {
		t.Errorf("frame1 delta should only keep role, got %#v", d)
	}
	for _, noise := range []string{"content", "reasoning_content", "refusal", "tool_calls", "function_call"} {
		if _, ok := d[noise]; ok {
			t.Errorf("frame1 delta should drop %q, got %#v", noise, d)
		}
	}

	// 帧 2：非空 content 与 tool_calls 保留，finish_reason ""→null
	f1 := frames[1]
	ch1 := f1["choices"].([]any)[0].(map[string]any)
	d1 := ch1["delta"].(map[string]any)
	if d1["content"] != "hello" {
		t.Errorf("frame2 content=%v", d1["content"])
	}
	tcs, ok := d1["tool_calls"].([]any)
	if !ok || len(tcs) != 1 {
		t.Fatalf("frame2 tool_calls=%#v", d1["tool_calls"])
	}
	if ch1["finish_reason"] != nil {
		t.Errorf("frame2 finish_reason=%v want null (input empty string)", ch1["finish_reason"])
	}

	// 帧 3：finish_reason 非空保留，usage 保留
	f2 := frames[2]
	ch2 := f2["choices"].([]any)[0].(map[string]any)
	if ch2["finish_reason"] != "stop" {
		t.Errorf("frame3 finish_reason=%v want stop", ch2["finish_reason"])
	}
	if f2["usage"].(map[string]any)["total_tokens"].(float64) != 7 {
		t.Errorf("frame3 usage=%v", f2["usage"])
	}
}

// TestStreamFirstIdPassthrough 帧混合（首帧有 id / 中间帧无 id / 空串 id）：输出每帧 id
// 必须连续一致（取首帧真实值），不再一律 chatcmpl-wb2api（issue #35 后台聚合：透传流里
// 每帧同 id 才能按消息归并）。
func TestStreamFirstIdPassthrough(t *testing.T) {
	raw := "data: {\"id\":\"chatcmpl-upstream-9\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n" +
		// 中间帧无 id：应复用首帧 id。
		"data: {\"object\":\"chat.completion.chunk\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":\" world\"}}]}\n\n" +
		// 中间帧 id 为空串：同样复用首帧 id。
		"data: {\"id\":\"\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"!\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"

	frames, done := streamFrames(t, raw)
	if done != 1 {
		t.Fatalf("done=%d want 1", done)
	}
	if len(frames) != 3 {
		t.Fatalf("frames=%d want 3", len(frames))
	}
	for i, fr := range frames {
		if got := fr["id"]; got != "chatcmpl-upstream-9" {
			t.Errorf("frame %d id=%v want chatcmpl-upstream-9 (首帧真实 id 续传)", i, got)
		}
	}
}

// TestStreamNoIdFallsBackToSentinel 全流无任何真实 id → 兜底 chatcmpl-wb2api
// （整流无 id 时的既有哨兵，帧与帧之间仍一惯性存在）。
func TestStreamNoIdFallsBackToSentinel(t *testing.T) {
	raw := "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{}," +
		"\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	frames, _ := streamFrames(t, raw)
	if len(frames) != 2 {
		t.Fatalf("frames=%d want 2", len(frames))
	}
	for i, fr := range frames {
		if got := fr["id"]; got != "chatcmpl-wb2api" {
			t.Errorf("frame %d id=%v want sentinel chatcmpl-wb2api (无真实 id)", i, got)
		}
	}
}

func TestStreamDoneFallback(t *testing.T) {
	// 上游流在无 [DONE] 时 EOF，Stream 必须兜底写一个 [DONE]
	rec := httptest.NewRecorder()
	err := Stream(rec, strings.NewReader("data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.HasSuffix(strings.TrimRight(body, "\n"), "data: [DONE]") {
		t.Errorf("missing [DONE] fallback: %q", body)
	}

	// 已有 [DONE] 时只写一次，不重复
	rec2 := httptest.NewRecorder()
	if err := Stream(rec2, strings.NewReader("data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(rec2.Body.String(), "data: [DONE]"); n != 1 {
		t.Errorf("[DONE] count=%d want 1: %q", n, rec2.Body.String())
	}
}

func TestStreamPassthrough(t *testing.T) {
	rec := httptest.NewRecorder()
	err := Stream(rec, strings.NewReader(sseFixture))
	if err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "你好") || !strings.Contains(body, "data: [DONE]") {
		t.Errorf("body missing chunks: %q", body)
	}
	// 逐行仍是合法 SSE（每行以 data: 开头或是空行）
	for _, ln := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		if ln != "" && !strings.HasPrefix(ln, "data: ") {
			t.Errorf("bad line: %q", ln)
		}
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.Contains(ct, "text/event-stream") {
		t.Errorf("content-type=%q", ct)
	}
}

// TestAggregateEmptyStreamCases 覆盖空流检测：0 有效事件必须报错、[DONE] 即 break、
// [DONE] 后垃圾不进聚合、正常聚合回归。
func TestAggregateEmptyStreamCases(t *testing.T) {
	// 正常回归基流：content + finish_reason + usage，[DONE] 收尾。
	valid := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":7}}\n\n" +
		"data: [DONE]\n\n"

	cases := []struct {
		name    string
		raw     string
		wantErr bool
		// 回归断言（仅在 wantErr=false 时校验）
		wantContent string
		wantUsage   float64
	}{
		{
			name:    "空流（EOF 即止）",
			raw:     "",
			wantErr: true,
		},
		{
			name:    "只有注释行和空行加 DONE",
			raw:     ": comment\n\n: another comment\n\ndata: [DONE]\n\n",
			wantErr: true,
		},
		{
			name:    "DONE 后跟垃圾帧不进聚合",
			raw:     valid[:len(valid)-len("data: [DONE]\n\n")] + "data: [DONE]\n\ndata: {\"junk\":\"should not aggregate\"}\n\n",
			wantErr: false,
			// 与 valid 基流一致的聚合期望
			wantContent: "hi",
			wantUsage:   7,
		},
		{
			name:        "正常流回归",
			raw:         valid,
			wantErr:     false,
			wantContent: "hi",
			wantUsage:   7,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, err := Aggregate(strings.NewReader(c.raw))
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (resp=%v)", resp)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			msg := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
			if msg["content"] != c.wantContent {
				t.Errorf("content=%q want %q", msg["content"], c.wantContent)
			}
			if u, ok := resp["usage"].(map[string]any); ok {
				if u["total_tokens"].(float64) != c.wantUsage {
					t.Errorf("usage=%v want %v", u["total_tokens"], c.wantUsage)
				}
			} else {
				t.Errorf("usage missing")
			}
		})
	}
}

// TestAggregateEmptyStreamError 校验空流错误信息形如约定文案。
func TestAggregateEmptyStreamError(t *testing.T) {
	_, err := Aggregate(strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "no valid data events") {
		t.Fatalf("err=%v", err)
	}
}

// TestAggregateErrorFrameIsTypedError 非流式聚合遇到「HTTP 200 流内业务错误帧」
// 且零产出时必须返回 *StreamFrameError（交 handler 换号），而不是 200 空成功。
func TestAggregateErrorFrameIsTypedError(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantKind ErrKind
		wantMsg  string
	}{
		{
			name:     "标准 error 帧 6004",
			raw:      "data: {\"error\":{\"message\":\"rate limited\",\"code\":6004}}\n\ndata: [DONE]\n\n",
			wantKind: ErrSoftRate,
			wantMsg:  "rate limited",
		},
		{
			name:     "顶层 code/msg 11140",
			raw:      "data: {\"code\":11140,\"msg\":\"request illegal\",\"requestId\":\"req-1\"}\n\ndata: [DONE]\n\n",
			wantKind: ErrAccountFault,
			wantMsg:  "request illegal",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, err := Aggregate(strings.NewReader(c.raw))
			var fe *StreamFrameError
			if !errors.As(err, &fe) {
				t.Fatalf("err=%v want *StreamFrameError (resp=%v)", err, resp)
			}
			if got := fe.Kind(); got != c.wantKind {
				t.Errorf("Kind()=%v want %v (payload=%s)", got, c.wantKind, fe.Payload)
			}
			if !strings.Contains(fe.Payload, c.wantMsg) {
				t.Errorf("Payload=%q 应包含原文 %q", fe.Payload, c.wantMsg)
			}
			var obj map[string]any
			if json.Unmarshal([]byte(fe.Payload), &obj) != nil || obj["error"] == nil {
				t.Errorf("Payload 必须是标准 error 帧: %q", fe.Payload)
			}
		})
	}
}

// TestAggregateErrorFrameAfterContentKeepsContent 已经产出过正文的流里出现错误帧，
// 不能把已生成内容判死——客户端应拿到正文，而不是换号重来。
func TestAggregateErrorFrameAfterContentKeepsContent(t *testing.T) {
	raw := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"late quota error\",\"code\":6004}}\n\n" +
		"data: [DONE]\n\n"
	resp, err := Aggregate(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("已产出正文的流不应报错: %v", err)
	}
	msg := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "hi" {
		t.Fatalf("content=%q want hi", msg["content"])
	}
}

// TestStreamRoleFrameThenErrorVetoes 上游先发 role-only 帧、再发额度错误帧：
// role 帧没有内容，写出去就把响应头交了，错误帧只能以 200 透传。修法是把它暂存，
// 窗口延到首个可见产出——所以这里必须零字节否决，交上层换号。
func TestStreamRoleFrameThenErrorVetoes(t *testing.T) {
	raw := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"rate limited\",\"code\":6004}}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	err := Stream(rec, strings.NewReader(raw))
	var hv *HeadVetoError
	if !errors.As(err, &hv) {
		t.Fatalf("err=%v want *HeadVetoError", err)
	}
	if !strings.Contains(hv.Payload, "6004") {
		t.Fatalf("Payload=%q 应带上错误帧原文", hv.Payload)
	}
	if body := rec.Body.String(); body != "" {
		t.Fatalf("role 帧不得先写出（否决必须零字节），实际：%q", body)
	}
}

// TestStreamRoleFrameFlushedBeforeContent role 帧被暂存后要随首个可见产出按原顺序
// 补发：客户端先看到 role、再看到正文，顺序不能反。
func TestStreamRoleFrameFlushedBeforeContent(t *testing.T) {
	raw := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"}}]}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	if err := Stream(rec, strings.NewReader(raw)); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	body := rec.Body.String()
	roleAt := strings.Index(body, `"role":"assistant"`)
	contentAt := strings.Index(body, "你好")
	if roleAt < 0 || contentAt < 0 || roleAt > contentAt {
		t.Fatalf("role 帧应在正文之前写出（roleAt=%d contentAt=%d）：\n%s", roleAt, contentAt, body)
	}
}

// TestStreamEmptyFramesCase 覆盖流式空流检测：尚未写出字节的形态走首帧否决
// （零字节 + HeadVetoError，交上层换号）；已经写过注释行、响应头已提交的形态
// 只能旧兜底——写 error 帧（error 字段存活）+ 恰好一个 [DONE]。
func TestStreamEmptyFramesCase(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		veto bool
	}{
		{"空流", "", true},
		{"只有注释行", ": comment\n\n", false},
		{"只有 DONE", "data: [DONE]\n\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			err := Stream(rec, strings.NewReader(c.raw))
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if c.veto {
				var hv *HeadVetoError
				if !errors.As(err, &hv) || hv.Payload != "" {
					t.Fatalf("err=%v want *HeadVetoError{Payload:\"\"}", err)
				}
				if body := rec.Body.String(); body != "" {
					t.Fatalf("首帧否决必须零字节写出，实际：%q", body)
				}
				return
			}
			body := rec.Body.String()
			if n := strings.Count(body, "data: [DONE]"); n != 1 {
				t.Errorf("[DONE] count=%d want 1: %q", n, body)
			}
			// error 帧必须原样保留 error 字段（未被 normalizeFrame 白名单剥掉）
			var e map[string]any
			found := false
			for _, ln := range strings.Split(body, "\n") {
				ln = strings.TrimSpace(ln)
				if strings.HasPrefix(ln, "data: ") {
					payload := strings.TrimPrefix(ln, "data: ")
					if payload == "[DONE]" {
						continue
					}
					if json.Unmarshal([]byte(payload), &e) == nil {
						if em, ok := e["error"].(map[string]any); ok && em["message"] == "empty upstream stream" && em["type"] == "upstream_error" {
							found = true
						}
					}
				}
			}
			if !found {
				t.Errorf("error frame absent or error field stripped: %q", body)
			}
		})
	}
}

// TestStreamHeadVetoEmbeddedCodeFrame 首帧即「HTTP 200 内嵌顶层 {code,msg}」失败帧
// （11140 安全审核 / 6021 队列满等形态，writeFrame 的 StreamErrorFrame 判据）：
// 与 error 键形态同样在首帧否决窗口换号，客户端不会看到「200 + error 帧」。
// 否决 payload 已改写成标准 error 帧（与 writeFrame 的透出形态一致），FrameKind
// 可直接分类、requestId 不丢。
func TestStreamHeadVetoEmbeddedCodeFrame(t *testing.T) {
	const frame = `{"code":11140,"msg":"request illegal","requestId":"req-1"}`
	rec := httptest.NewRecorder()
	err := Stream(rec, strings.NewReader("data: "+frame+"\n\ndata: [DONE]\n\n"))
	var hv *HeadVetoError
	if !errors.As(err, &hv) {
		t.Fatalf("err=%v want *HeadVetoError", err)
	}
	var obj map[string]any
	if json.Unmarshal([]byte(hv.Payload), &obj) != nil {
		t.Fatalf("payload 应已改写为标准 error 帧: %q", hv.Payload)
	}
	e, _ := obj["error"].(map[string]any)
	if e == nil || e["message"] != "request illegal" || e["code"] != float64(11140) || e["requestId"] != "req-1" {
		t.Fatalf("error 帧字段丢失: %q", hv.Payload)
	}
	if body := rec.Body.String(); body != "" {
		t.Fatalf("首帧否决必须零字节写出，实际：%q", body)
	}
}

// TestStreamHeadVetoErrorFrame 首帧即上游 error 帧：网关一个字节都不写就返回
// HeadVetoError（携带该帧原文），上层据此换号重试，客户端不会看到「200 + error 帧」。
// 对照：正文之后才出现的 error 帧照旧透传（TestStreamInStreamErrorFrame）。
func TestStreamHeadVetoErrorFrame(t *testing.T) {
	const frame = `{"error":{"message":"rate limited","code":6004}}`
	rec := httptest.NewRecorder()
	err := Stream(rec, strings.NewReader("data: "+frame+"\n\ndata: [DONE]\n\n"))
	var hv *HeadVetoError
	if !errors.As(err, &hv) {
		t.Fatalf("err=%v want *HeadVetoError", err)
	}
	if hv.Payload != frame {
		t.Errorf("payload=%q want %q", hv.Payload, frame)
	}
	if body := rec.Body.String(); body != "" {
		t.Fatalf("首帧否决必须零字节写出，实际：%q", body)
	}
}

// TestStreamGarbageAfterDone 校验 DONE 之后的垃圾帧不出现在响应里。
func TestStreamGarbageAfterDone(t *testing.T) {
	raw := "data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n" +
		"data: [DONE]\n\n" +
		"data: {\"should\":\"not appear\"}\n\n"
	rec := httptest.NewRecorder()
	if err := Stream(rec, strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if strings.Contains(body, "should") {
		t.Errorf("garbage after DONE leaked into response: %q", body)
	}
	if n := strings.Count(body, "data: [DONE]"); n != 1 {
		t.Errorf("[DONE] count=%d want 1: %q", n, body)
	}
	// 有效帧仍被透传
	if !strings.Contains(body, "hello") {
		t.Errorf("valid frame missing: %q", body)
	}
}

// TestStreamNormalPassthroughRegression 校验正常透传回归：帧被 normalize 后透传、
// 末尾恰好一个 [DONE]、无 error 帧；上游漏发 DONE 时自动补。
func TestStreamNormalPassthroughRegression(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"带 DONE 的正常流", sseFixture},
		{"漏发 DONE 自动补", `data: {"id":"x1","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n" +
			`data: {"id":"x1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if err := Stream(rec, strings.NewReader(c.raw)); err != nil {
				t.Fatal(err)
			}
			body := rec.Body.String()
			if strings.Contains(body, `"error"`) {
				t.Errorf("unexpected error frame: %q", body)
			}
			if n := strings.Count(body, "data: [DONE]"); n != 1 {
				t.Errorf("[DONE] count=%d want 1: %q", n, body)
			}
			// 帧被规范化：含 "id" 且有标准 object 字段
			if !strings.Contains(body, `"object":"chat.completion.chunk"`) {
				t.Errorf("frame not normalized: %q", body)
			}
		})
	}
}

// TestNormalizeUsageCacheAliasesMirrorsNestedHit / PreservesZeroResult 自
// usage_test.go 迁入（PR #57 原新文件按仓库规则不收，核心断言保留在此——
// normalize 钩子就挂在 sse.go 的 Aggregate/normalizeFrame 两个出口）。
func TestNormalizeUsageCacheAliasesMirrorsNestedHit(t *testing.T) {
	usage := map[string]any{
		"prompt_tokens":            21041.0,
		"completion_tokens":        8.0,
		"total_tokens":             21049.0,
		"cache_read_input_tokens":  0.0,
		"cached_tokens":            0.0,
		"prompt_cache_hit_tokens":  0.0,
		"prompt_cache_miss_tokens": 177.0,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 20864.0,
		},
	}

	got := normalizeUsageCacheAliases(usage)

	for _, key := range []string{
		"cache_read_input_tokens",
		"cached_tokens",
		"prompt_cache_hit_tokens",
	} {
		if got[key] != 20864.0 {
			t.Fatalf("%s=%v want 20864", key, got[key])
		}
	}
	details := got["prompt_tokens_details"].(map[string]any)
	if details["cached_tokens"] != 20864.0 {
		t.Fatalf("prompt_tokens_details.cached_tokens=%v want 20864", details["cached_tokens"])
	}
}

func TestNormalizeUsageCacheAliasesPreservesZeroResult(t *testing.T) {
	usage := map[string]any{
		"prompt_tokens":           35.0,
		"completion_tokens":       2.0,
		"total_tokens":            37.0,
		"cache_read_input_tokens": 0.0,
		"prompt_cache_hit_tokens": 0.0,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 0.0,
		},
	}

	got := normalizeUsageCacheAliases(usage)

	details := got["prompt_tokens_details"].(map[string]any)
	if details["cached_tokens"] != 0.0 {
		t.Fatalf("prompt_tokens_details.cached_tokens=%v want 0", details["cached_tokens"])
	}
}

func TestCreditPackagesExpiryTimestamp(t *testing.T) {
	end := time.Now().In(softRateResetLoc).Add(7 * 24 * time.Hour).Truncate(time.Second)
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/get-user-resource") {
			return nil, errors.New("wrong path: " + r.URL.Path)
		}
		return jsonResp(200, `{"code":0,"data":{"Response":{"Data":{"Accounts":[`+
			`{"PackageName":"gift","CycleCapacitySize":100,"CycleCapacityRemain":80,"CycleCapacityUsed":20,"CycleEndTime":"`+
			end.Format(packageEndLayout)+`"},`+
			`{"PackageName":"unknown","CycleCapacitySize":10,"CycleCapacityRemain":10,"CycleCapacityUsed":0}`+
			`]}}}}`), nil
	})
	packs, remain, size, err := c.CreditPackages(&auth.Auth{AccessToken: "at", UID: "u1"})
	if err != nil {
		t.Fatalf("packages: %v", err)
	}
	if remain != 90 || size != 110 {
		t.Fatalf("remain/size=%d/%d want 90/110", remain, size)
	}
	var found bool
	for _, p := range packs {
		if p.Name == "gift" {
			found = p.ExpiresAt == end.UnixMilli()
		}
	}
	if !found {
		t.Fatalf("gift pack missing Unix-ms expiry: %+v", packs)
	}
}

func TestUserResourceDetailedWithExpirySnapshot(t *testing.T) {
	now := time.Now().In(softRateResetLoc)
	soon := now.Add(24 * time.Hour).Truncate(time.Second)
	later := now.Add(10 * 24 * time.Hour).Truncate(time.Second)
	payload := `{"code":0,"data":{"Response":{"Data":{"Accounts":[` +
		`{"PackageName":"soon-a","CycleCapacitySize":10,"CycleCapacityRemain":10,"CycleCapacityUsed":0,"CycleEndTime":"` + soon.Format(packageEndLayout) + `"},` +
		`{"PackageName":"soon-b","CycleCapacitySize":15,"CycleCapacityRemain":15,"CycleCapacityUsed":0,"CycleEndTime":"` + soon.Format(packageEndLayout) + `"},` +
		`{"PackageName":"later","CycleCapacitySize":20,"CycleCapacityRemain":20,"CycleCapacityUsed":0,"CycleEndTime":"` + later.Format(packageEndLayout) + `"},` +
		`{"PackageName":"unknown","CycleCapacitySize":5,"CycleCapacityRemain":5,"CycleCapacityUsed":0}` +
		`]}}}}`
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/get-user-resource") {
			return nil, errors.New("wrong path: " + r.URL.Path)
		}
		return jsonResp(200, payload), nil
	})

	remain, total, expiring, earliestAt, earliestRemaining, err := c.UserResourceDetailedWithExpiry(
		&auth.Auth{AccessToken: "at", UID: "u1"}, 48*time.Hour,
	)
	if err != nil {
		t.Fatalf("resource: %v", err)
	}
	if remain != 50 || total != 50 || expiring != 25 {
		t.Fatalf("remain/total/expiring=%d/%d/%d want 50/50/25", remain, total, expiring)
	}
	if earliestRemaining != 25 || !earliestAt.Equal(soon) {
		t.Fatalf("earliest=%v/%d want %v/25", earliestAt, earliestRemaining, soon)
	}
}

// TestDeductionEndTimePreferredOverCycleEnd 套餐型包的到期判据取 DeductionEndTime
// （真实扣费截止），不是 CycleEndTime（只是月度计量周期）——后者会把 8 年有效的
// 「个人体验版」积分误判成「快到期」而优先烧掉（2026-10-03 实测：cycle=2026-10-31
// vs deduction=2034-12-24，余额 500）。两条消费路径（逐包明细 / 快到期快照）同源。
func TestDeductionEndTimePreferredOverCycleEnd(t *testing.T) {
	now := time.Now().In(softRateResetLoc)
	cycle := now.Add(20 * 24 * time.Hour).Truncate(time.Second) // 月度周期：20 天后
	deduction := now.AddDate(8, 0, 0).Truncate(time.Second)     // 真实扣费截止：8 年后
	payload := `{"code":0,"data":{"Response":{"Data":{"Accounts":[` +
		`{"PackageName":"trial","CycleCapacitySize":500,"CycleCapacityRemain":500,"CycleCapacityUsed":0,` +
		`"CycleEndTime":"` + cycle.Format(packageEndLayout) + `",` +
		`"DeductionEndTime":` + fmt.Sprintf("%d", deduction.UnixMilli()) + `}` +
		`]}}}}`
	c := testClient(func(r *http.Request) (*http.Response, error) { return jsonResp(200, payload), nil })

	packs, _, _, err := c.CreditPackages(&auth.Auth{AccessToken: "at", UID: "u1"})
	if err != nil {
		t.Fatalf("packages: %v", err)
	}
	if len(packs) != 1 || packs[0].ExpiresAt != deduction.UnixMilli() {
		t.Fatalf("逐包到期应取 deduction %v，实得 %+v", deduction.UnixMilli(), packs)
	}
	_, _, expiring, earliestAt, _, err := c.UserResourceDetailedWithExpiry(
		&auth.Auth{AccessToken: "at", UID: "u1"}, 48*time.Hour,
	)
	if err != nil {
		t.Fatalf("resource: %v", err)
	}
	if expiring != 0 {
		t.Fatalf("8 年后到期的包不得计入 48h 快到期窗口：expiring=%d", expiring)
	}
	if !earliestAt.Equal(deduction) {
		t.Fatalf("earliestAt=%v want %v", earliestAt, deduction)
	}
}

// TestUserResourceSnapshotBuckets 快照按自然日聚合：同一自然日的多个包合并成一个桶，
// 日期取该日、剩余量求和、ExpireAt 取该日最早时刻；earliestRemaining 同步为该日合计。
// 这是首页「到期提醒」与「积分构成」同口径的关键——旧实现只记最早单包，同日多包被少算。
func TestUserResourceSnapshotBuckets(t *testing.T) {
	now := time.Now().In(softRateResetLoc)
	at := func(offset, hour int) time.Time {
		return time.Date(now.Year(), now.Month(), now.Day()+offset, hour, 0, 0, 0, softRateResetLoc)
	}
	d2a, d2b, d5 := at(2, 9), at(2, 15), at(5, 9)
	cycle := at(20, 0) // 月度周期边界：快照必须优先 DeductionEndTime，不能落在这里
	payload := `{"code":0,"data":{"Response":{"Data":{"Accounts":[` +
		`{"PackageName":"a","CapacitySize":60,"CapacityRemain":60,"CapacityUsed":0,` +
		`"CycleEndTime":"` + cycle.Format(packageEndLayout) + `","DeductionEndTime":` + fmt.Sprintf("%d", d2a.UnixMilli()) + `},` +
		`{"PackageName":"b","CapacitySize":40,"CapacityRemain":40,"CapacityUsed":0,` +
		`"CycleEndTime":"` + cycle.Format(packageEndLayout) + `","DeductionEndTime":` + fmt.Sprintf("%d", d2b.UnixMilli()) + `},` +
		`{"PackageName":"c","CapacitySize":25,"CapacityRemain":25,"CapacityUsed":0,` +
		`"CycleEndTime":"` + cycle.Format(packageEndLayout) + `","DeductionEndTime":` + fmt.Sprintf("%d", d5.UnixMilli()) + `}` +
		`]}}}}`
	c := testClient(func(r *http.Request) (*http.Response, error) { return jsonResp(200, payload), nil })

	remain, total, _, earliestAt, earliestRemaining, buckets, err := c.UserResourceSnapshot(
		&auth.Auth{AccessToken: "at", UID: "u1"}, 0,
	)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if remain != 125 || total != 125 {
		t.Fatalf("remain/total=%d/%d want 125/125", remain, total)
	}
	if len(buckets) != 2 {
		t.Fatalf("buckets=%+v want 2 个自然日", buckets)
	}
	if buckets[0].Date != d2a.Format("2006-01-02") || buckets[0].Remain != 100 {
		t.Fatalf("首桶=%+v want %s/100（同日两包合并）", buckets[0], d2a.Format("2006-01-02"))
	}
	if !buckets[0].ExpireAt.Equal(d2a) {
		t.Fatalf("首桶 ExpireAt=%v want 该日最早 %v", buckets[0].ExpireAt, d2a)
	}
	if buckets[1].Date != d5.Format("2006-01-02") || buckets[1].Remain != 25 {
		t.Fatalf("次桶=%+v want %s/25", buckets[1], d5.Format("2006-01-02"))
	}
	if !earliestAt.Equal(d2a) || earliestRemaining != 100 {
		t.Fatalf("earliest=%v/%d want %v/100", earliestAt, earliestRemaining, d2a)
	}
}

func TestResourcePointPacksAreNotCredits(t *testing.T) {
	end := time.Now().In(softRateResetLoc).AddDate(1, 0, 0).Truncate(time.Second)
	payload := `{"code":0,"data":{"Response":{"Data":{"Accounts":[` +
		`{"PackageName":"trial","CapacityUnit":"credits","CycleCapacitySize":500,"CycleCapacityRemain":124,"CycleCapacityUsed":376,` +
		`"DeductionEndTime":` + fmt.Sprintf("%d", end.UnixMilli()) + `},` +
		`{"PackageName":"points","CapacityUnit":"point","CycleCapacitySize":15000,"CycleCapacityRemain":15000,"CycleCapacityUsed":0,` +
		`"DeductionEndTime":` + fmt.Sprintf("%d", end.UnixMilli()) + `}` +
		`]}}}}`
	c := testClient(func(r *http.Request) (*http.Response, error) { return jsonResp(200, payload), nil })
	a := &auth.Auth{AccessToken: "at", UID: "u1"}

	packs, remain, size, err := c.CreditPackages(a)
	if err != nil {
		t.Fatalf("packages: %v", err)
	}
	if remain != 124 || size != 500 || len(packs) != 1 {
		t.Fatalf("packages remain/size/n=%d/%d/%d want 124/500/1", remain, size, len(packs))
	}
	remain, total, _, _, _, buckets, err := c.UserResourceSnapshot(a, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if remain != 124 || total != 500 {
		t.Fatalf("snapshot remain/total=%d/%d want 124/500", remain, total)
	}
	if len(buckets) != 1 || buckets[0].Remain != 124 {
		t.Fatalf("buckets=%+v want one bucket of 124", buckets)
	}
}

// --- 标记修复（流式端到端，见 dsml.go）-------------------------------------

// upstreamSSEWithContent 用给定的正文分片拼一条上游 SSE：role 首帧 + N 个正文帧
// + finish 收尾帧 + [DONE]。
func upstreamSSEWithContent(chunks []string, finish string) string {
	var sb strings.Builder
	sb.WriteString(`data: {"id":"resp-1","object":"chat.completion.chunk","created":1,"model":"global:deepseek-v4.1-flash","choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n")
	for _, c := range chunks {
		b, _ := json.Marshal(map[string]any{
			"id": "resp-1", "object": "chat.completion.chunk", "created": 1,
			"model": "global:deepseek-v4.1-flash",
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{"content": c},
			}},
		})
		sb.WriteString("data: " + string(b) + "\n\n")
	}
	b, _ := json.Marshal(map[string]any{
		"id": "resp-1", "object": "chat.completion.chunk", "created": 1,
		"model": "global:deepseek-v4.1-flash",
		"choices": []any{map[string]any{
			"index": 0, "delta": map[string]any{}, "finish_reason": finish,
		}},
	})
	sb.WriteString("data: " + string(b) + "\n\n")
	sb.WriteString("data: [DONE]\n\n")
	return sb.String()
}

// sseFrameView 是测试侧对一帧的扁平视图。
type sseFrameView struct {
	content string
	calls   []map[string]any
	finish  string
}

// viewSSE 解析网关写出的 SSE 文本。
func viewSSE(t *testing.T, body string) []sseFrameView {
	t.Helper()
	var out []sseFrameView
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			t.Fatalf("帧不是合法 JSON: %q (%v)", payload, err)
		}
		chs, _ := obj["choices"].([]any)
		if len(chs) == 0 {
			continue
		}
		ch, _ := chs[0].(map[string]any)
		v := sseFrameView{}
		if d, ok := ch["delta"].(map[string]any); ok {
			v.content, _ = d["content"].(string)
			if tcs, ok := d["tool_calls"].([]any); ok {
				for _, tci := range tcs {
					if tc, ok := tci.(map[string]any); ok {
						v.calls = append(v.calls, tc)
					}
				}
			}
		}
		v.finish, _ = ch["finish_reason"].(string)
		out = append(out, v)
	}
	return out
}

// TestStreamMarkupRepairEndToEnd 上游把工具调用吐成正文标记时，网关必须还原成
// delta.tool_calls：正文里不再残留标记、调用帧带正确的 name/arguments、收尾帧
// finish_reason 为 tool_calls 且出现在调用帧之后。
func TestStreamMarkupRepairEndToEnd(t *testing.T) {
	prose := "先读一遍控制器，把接口清单核实准确。\n\n"
	content := prose + mkBlock(
		mkInvoke("exec_command", mkParam("cmd", "ls -la")),
		mkInvoke("exec_command", mkParam("cmd", "pwd")),
	)
	raw := upstreamSSEWithContent([]string{content}, "stop")

	repair := NewMarkupRepair(testTools, false)
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil, WithMarkupRepair(repair)); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if strings.Contains(body, markupPipe) {
		t.Fatalf("透出内容里仍残留标记: %s", body)
	}
	if repair.Converted() != 2 {
		t.Fatalf("Converted 应为 2，实际 %d", repair.Converted())
	}

	frames := viewSSE(t, body)
	var text strings.Builder
	var calls []map[string]any
	lastCallIdx, finishIdx, finishCount := -1, -1, 0
	for i, f := range frames {
		text.WriteString(f.content)
		for _, tc := range f.calls {
			calls = append(calls, tc)
			lastCallIdx = i
		}
		if f.finish != "" {
			finishCount++
			finishIdx = i
		}
	}
	if text.String() != prose {
		t.Fatalf("正文应只保留标记之外的部分\nwant %q\ngot  %q", prose, text.String())
	}
	if len(calls) != 2 {
		t.Fatalf("应还原 2 个 tool_call，实际 %d（body=%s）", len(calls), body)
	}
	for i, want := range []string{"ls -la", "pwd"} {
		tc := calls[i]
		if tc["type"] != "function" {
			t.Fatalf("第 %d 个 tool_call type=%v want function", i, tc["type"])
		}
		if id, _ := tc["id"].(string); id == "" {
			t.Fatalf("第 %d 个 tool_call 缺 id", i)
		}
		if idx, ok := tc["index"].(float64); !ok || int(idx) != i {
			t.Fatalf("第 %d 个 tool_call index=%v", i, tc["index"])
		}
		fn, _ := tc["function"].(map[string]any)
		if fn == nil || fn["name"] != "exec_command" {
			t.Fatalf("第 %d 个 tool_call 函数名错误: %#v", i, tc)
		}
		argsJSON, _ := fn["arguments"].(string)
		var args map[string]any
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			t.Fatalf("第 %d 个 tool_call arguments 不是合法 JSON: %q", i, argsJSON)
		}
		if args["cmd"] != want {
			t.Fatalf("第 %d 个 tool_call cmd=%#v want %q", i, args["cmd"], want)
		}
	}
	if finishCount != 1 {
		t.Fatalf("收尾帧应恰好 1 个，实际 %d（body=%s）", finishCount, body)
	}
	if frames[finishIdx].finish != "tool_calls" {
		t.Fatalf("收尾 finish_reason=%q want tool_calls", frames[finishIdx].finish)
	}
	if finishIdx < lastCallIdx {
		t.Fatalf("收尾帧（第 %d 帧）必须排在最后一个调用帧（第 %d 帧）之后", finishIdx, lastCallIdx)
	}
}

// TestStreamMarkupRepairAcrossManyChunks 上游把标记切碎成多个正文帧时同样成立。
func TestStreamMarkupRepairAcrossManyChunks(t *testing.T) {
	content := "开头\n" + mkBlock(mkInvoke("exec_command", mkParam("cmd", "ls -la"))) + "\n结尾"
	// 按 rune 边界切：真实上游的 JSON 字符串不可能把多字节字符劈成半个 rune，
	// 字节级切分会在 json.Marshal 时把非法 UTF-8 替换成 U+FFFD，等于先改坏夹具。
	runes := []rune(content)
	chunks := make([]string, 0, len(runes)/5+1)
	for i := 0; i < len(runes); i += 5 {
		end := i + 5
		if end > len(runes) {
			end = len(runes)
		}
		chunks = append(chunks, string(runes[i:end]))
	}
	raw := upstreamSSEWithContent(chunks, "stop")

	repair := NewMarkupRepair(testTools, false)
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil, WithMarkupRepair(repair)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Body.String(), markupPipe) {
		t.Fatalf("透出内容里仍残留标记: %s", rec.Body.String())
	}
	if repair.Converted() != 1 {
		t.Fatalf("Converted 应为 1，实际 %d", repair.Converted())
	}
	var text strings.Builder
	var calls int
	var finish string
	for _, f := range viewSSE(t, rec.Body.String()) {
		text.WriteString(f.content)
		calls += len(f.calls)
		if f.finish != "" {
			finish = f.finish
		}
	}
	if text.String() != "开头\n\n结尾" {
		t.Fatalf("正文错误: %q", text.String())
	}
	if calls != 1 {
		t.Fatalf("应还原 1 个 tool_call，实际 %d", calls)
	}
	if finish != "tool_calls" {
		t.Fatalf("收尾 finish_reason=%q want tool_calls", finish)
	}
}

// TestStreamMarkupRepairUnclosedFlushedVerbatim 未闭合的块在流尾原样回吐，不吞字节。
func TestStreamMarkupRepairUnclosedFlushedVerbatim(t *testing.T) {
	content := "说明\n" + markupOpen + mkInvoke("exec_command", mkParam("cmd", "pwd"))
	raw := upstreamSSEWithContent([]string{content}, "stop")

	repair := NewMarkupRepair(testTools, false)
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil, WithMarkupRepair(repair)); err != nil {
		t.Fatal(err)
	}
	if repair.Converted() != 0 {
		t.Fatalf("未闭合块不得转换，实际 %d", repair.Converted())
	}
	var text strings.Builder
	var calls int
	for _, f := range viewSSE(t, rec.Body.String()) {
		text.WriteString(f.content)
		calls += len(f.calls)
	}
	if calls != 0 {
		t.Fatalf("不得产出 tool_call，实际 %d", calls)
	}
	if text.String() != content {
		t.Fatalf("未闭合块应原样回吐\nwant %q\ngot  %q", content, text.String())
	}
}

// TestStreamWithoutMarkupRepairIsUnchanged 修复器不启用时，流式输出必须与修复前
// 逐字节一致（回归护栏：客户端没声明 tools、或没挂修复器）。
func TestStreamWithoutMarkupRepairIsUnchanged(t *testing.T) {
	content := mkBlock(mkInvoke("exec_command", mkParam("cmd", "ls -la")))
	raw := upstreamSSEWithContent([]string{content}, "stop")

	base := httptest.NewRecorder()
	if err := StreamHint(base, strings.NewReader(raw), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(base.Body.String(), markupPipe) {
		t.Fatal("基线流里本应还带着标记（上游原样透传）")
	}

	disabled := httptest.NewRecorder()
	if err := StreamHint(disabled, strings.NewReader(raw), nil,
		WithMarkupRepair(NewMarkupRepair(nil, false))); err != nil {
		t.Fatal(err)
	}
	if base.Body.String() != disabled.Body.String() {
		t.Fatalf("未声明 tools 时输出被改动\nbase=%s\ngot =%s", base.Body.String(), disabled.Body.String())
	}
}

// TestEmptyCompletion 伪流式的「空完成」判据：零正文/零推理/零工具且 finish_reason=stop
// 才算；finish_reason=length 是截断语义，不归这里管（续写层负责）。
func TestEmptyCompletion(t *testing.T) {
	choice := func(msg map[string]any, finish string) map[string]any {
		return map[string]any{"choices": []any{map[string]any{"message": msg, "finish_reason": finish}}}
	}
	cases := []struct {
		name string
		resp map[string]any
		want bool
	}{
		{"无 choices", map[string]any{}, true},
		{"无 message", map[string]any{"choices": []any{map[string]any{"finish_reason": "stop"}}}, true},
		{"空 message + stop", choice(map[string]any{}, "stop"), true},
		{"只有空正文", choice(map[string]any{"content": "  "}, "stop"), true},
		{"有正文", choice(map[string]any{"content": "hi"}, "stop"), false},
		{"只有推理", choice(map[string]any{"reasoning_content": "think"}, "stop"), false},
		{"有工具调用", choice(map[string]any{"tool_calls": []any{map[string]any{"id": "c1"}}}, "stop"), false},
		{"length 截断", choice(map[string]any{}, "length"), false},
	}
	for _, c := range cases {
		if got := EmptyCompletion(c.resp); got != c.want {
			t.Errorf("%s: EmptyCompletion=%v want %v", c.name, got, c.want)
		}
	}
}

// TestSynthesizeStreamSingleTerminal 伪流式合成帧的顺序与收尾唯一性：
// role → reasoning_content → content → tool_calls → 终态（带 usage）→ [DONE]，
// 恰好一个 finish_reason、恰好一个 [DONE]，model 按 WithModelEcho 回显。
func TestSynthesizeStreamSingleTerminal(t *testing.T) {
	resp := map[string]any{
		"id":      "cmpl-1",
		"model":   "up-model",
		"created": float64(123),
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":              "assistant",
				"reasoning_content": "think",
				"content":           "hello",
				"tool_calls": []any{map[string]any{"id": "call-1", "type": "function",
					"function": map[string]any{"name": "f", "arguments": "{}"}}},
			},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]any{"prompt_tokens": float64(1), "completion_tokens": float64(2), "total_tokens": float64(3)},
	}
	rec := httptest.NewRecorder()
	if err := SynthesizeStream(rec, resp, WithModelEcho("alias-model")); err != nil {
		t.Fatalf("SynthesizeStream: %v", err)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type=%q", ct)
	}
	body := rec.Body.String()
	if n := strings.Count(body, "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] 出现 %d 次，应恰好 1 次:\n%s", n, body)
	}
	if n := strings.Count(body, `"finish_reason":"tool_calls"`); n != 1 {
		t.Fatalf("终态 finish_reason 出现 %d 次，应恰好 1 次:\n%s", n, body)
	}
	order := []string{`"role":"assistant"`, `"reasoning_content":"think"`, `"content":"hello"`, `"tool_calls"`, `"finish_reason":"tool_calls"`}
	last := -1
	for _, frag := range order {
		at := strings.Index(body, frag)
		if at < 0 {
			t.Fatalf("缺少片段 %s:\n%s", frag, body)
		}
		if at <= last {
			t.Fatalf("片段 %s 顺序不对:\n%s", frag, body)
		}
		last = at
	}
	if !strings.Contains(body, `"usage":{"completion_tokens":2`) {
		t.Fatalf("终态帧缺 usage:\n%s", body)
	}
	if strings.Contains(body, `"model":"up-model"`) {
		t.Fatalf("WithModelEcho 未生效:\n%s", body)
	}
}
