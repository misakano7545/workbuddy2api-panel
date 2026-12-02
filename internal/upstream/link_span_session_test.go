// link_span_session_test.go 钉住链路族的**会话级稳定性**（2026-12-02 国际版 5.11.7
// 抓包口径）：同一会话内 X-Trace-ID 与 X-B3-ParentSpanId 恒定、X-B3-SpanId 逐次变化；
// 网关此前每条出站都新造三者，同一条用户链路在上游被拆成互不相干的 N 条。
//
// 同时钉住 body 侧的历史标注：assistant / tool 消息补 traceId（会话级常量）、
// tool 消息补 agent=cli，且客户端自带的值不被覆盖、不可推导的字段（model/stepSeq…）
// 一律不伪造。
package upstream

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func linkProbe(uid, sessKey string) (trace, parent, span string) {
	c := New()
	meta := ChatMeta{CacheKeyID: sessKey, ConversationRequestID: "turn-" + sessKey}
	req := httptest.NewRequest("POST", "https://www.workbuddy.cn/v2/chat/completions", nil)
	c.ChatHeaders(req, &auth.Auth{UID: uid, AccessToken: "AT"}, "", meta)
	return req.Header.Get("X-Trace-ID"),
		req.Header.Get("X-B3-ParentSpanId"),
		req.Header.Get("X-B3-SpanId")
}

func TestLinkIDsStableWithinSession(t *testing.T) {
	tr1, p1, s1 := linkProbe("u-1", "sess-a")
	tr2, p2, s2 := linkProbe("u-1", "sess-a")

	if tr1 != tr2 {
		t.Errorf("同会话 X-Trace-ID 应恒定：%q vs %q", tr1, tr2)
	}
	if p1 != p2 {
		t.Errorf("同会话 X-B3-ParentSpanId 应恒定：%q vs %q", p1, p2)
	}
	if s1 == s2 {
		t.Errorf("X-B3-SpanId 必须逐次变化，两次都是 %q", s1)
	}
	if len(tr1) != 32 || len(p1) != 16 || len(s1) != 16 {
		t.Errorf("长度不符：trace=%d parent=%d span=%d（want 32/16/16）", len(tr1), len(p1), len(s1))
	}
	if tr1 == p1 {
		t.Errorf("trace 与 parent span 不应同值（%q）", tr1)
	}
}

func TestLinkIDsDifferAcrossSessionsAndAccounts(t *testing.T) {
	a1, _, _ := linkProbe("u-1", "sess-a")
	b, _, _ := linkProbe("u-1", "sess-b")
	c, _, _ := linkProbe("u-2", "sess-a")

	if a1 == b {
		t.Errorf("不同会话不应共用 trace（%q）", a1)
	}
	if a1 == c {
		t.Errorf("不同账号 + 同会话键不应共用 trace（%q）—— 会跨号关联", a1)
	}
}

// TestLinkIDsHonorInboundTrace 入站透传优先，且 body 侧标注与头共用同一口径。
func TestLinkIDsHonorInboundTrace(t *testing.T) {
	c := New()
	meta := ChatMeta{
		CacheKeyID:            "sess-a",
		ConversationRequestID: "turn-1",
		TraceID:               "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	req := httptest.NewRequest("POST", "https://www.workbuddy.ai/v2/chat/completions", nil)
	c.ChatHeaders(req, &auth.Auth{UID: "u-1", AccessToken: "AT", Domain: "www.workbuddy.ai"}, "", meta)
	if got := req.Header.Get("X-Trace-ID"); got != meta.TraceID {
		t.Fatalf("X-Trace-ID=%q want 入站值 %q", got, meta.TraceID)
	}
	if got := effectiveTraceID("u-1", meta); got != meta.TraceID {
		t.Errorf("effectiveTraceID=%q 与头不一致", got)
	}
}

// TestBodyHistoryTraceStamped 历史 assistant / tool 消息补 traceId 与 tool 的 agent，
// user / system 不动，客户端自带值不覆盖。
func TestBodyHistoryTraceStamped(t *testing.T) {
	const trace = "792fb0e4aafa4625ac04fc1f2d692457"
	body := []byte(`{"model":"m","messages":[
		{"role":"system","content":"s"},
		{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"Read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"},
		{"role":"assistant","content":"done","traceId":"keep-me"}
	]}`)
	c := New()
	out, _, _ := c.prepareBody(body, "global", "u-1", "sess-a", "turn-1", trace)

	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj.Messages
	if len(msgs) != 5 {
		t.Fatalf("消息数变了：%d", len(msgs))
	}
	if v, _ := msgs[0]["traceId"].(string); v != "" {
		t.Errorf("system 消息不该补 traceId，实际 %q", v)
	}
	if v, _ := msgs[1]["traceId"].(string); v != "" {
		t.Errorf("user 消息不该补 traceId，实际 %q", v)
	}
	if v, _ := msgs[2]["traceId"].(string); v != trace {
		t.Errorf("assistant 缺 traceId，实际 %q", v)
	}
	if v, _ := msgs[2]["agent"].(string); v != "" {
		t.Errorf("assistant 不该补 agent（真机没有），实际 %q", v)
	}
	if v, _ := msgs[3]["traceId"].(string); v != trace {
		t.Errorf("tool 缺 traceId，实际 %q", v)
	}
	if v, _ := msgs[3]["agent"].(string); v != agentCLI {
		t.Errorf("tool agent=%q want %q", v, agentCLI)
	}
	if v, _ := msgs[4]["traceId"].(string); v != "keep-me" {
		t.Errorf("客户端自带 traceId 被覆盖成 %q", v)
	}
	// 不可推导的字段一律不伪造。
	for _, k := range []string{"model", "requestModelId", "requestModelName", "stepSeq", "messageId"} {
		if _, has := msgs[3][k]; has {
			t.Errorf("tool 消息不该凭空补 %s", k)
		}
	}
}
