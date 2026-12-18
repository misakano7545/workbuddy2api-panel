package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// sseReasoningOnly 上游把整轮预算花在思考上：只有 reasoning_content、正文零字节、
// 没有 tool_calls，收尾 finish_reason=stop（不是 length）。这是 cn:deepseek 系在
// effort=max 下的高频形态（2026-11-07 本机实测 think/completion 可到 0.93）。
const sseReasoningOnly = `data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"先想清楚需求"}}]}` + "\n\n" +
	`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"reasoning_content":"再权衡方案"}}]}` + "\n\n" +
	`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":200,"total_tokens":210,"completion_thinking_tokens":200}}` + "\n\n" +
	"data: [DONE]\n\n"

// TestResponsesStreamReasoningOnlyFails 只有思考、没有正文与工具调用时，流式必须发
// response.failed 而不是 response.completed：completed 等于告诉客户端「模型想完了、
// 没话要说」，Agent 就此收尾、用户看到空回复（issue #508 同判据，借鉴 hub）。
func TestResponsesStreamReasoningOnlyFails(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseReasoningOnly, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"glm-5.2","input":"hi","stream":true}`))
	h.ServeHTTP(rec, req)

	types := sseTypes(rec.Body.String())
	if containsStr(types, "response.completed") {
		t.Fatalf("只有思考不应回 completed：types=%v\n%s", types, rec.Body.String())
	}
	if !containsStr(types, "response.failed") {
		t.Fatalf("应回 response.failed：types=%v\n%s", types, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "empty_reasoning_only") {
		t.Fatalf("失败原因应可辨（empty_reasoning_only）：\n%s", rec.Body.String())
	}
}

// TestResponsesNonStreamReasoningOnly502 非流式同一条判据：502 + empty_reasoning_only，
// 让客户端按自己的重试策略重来，而不是拿到一个「成功但 output 全空」的对象。
func TestResponsesNonStreamReasoningOnly502(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseReasoningOnly, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"glm-5.2","input":"hi","stream":false}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d want 502 body=%s", rec.Code, rec.Body.Bytes())
	}
	var obj map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
		t.Fatalf("body 非 JSON: %s", rec.Body.Bytes())
	}
	e, _ := obj["error"].(map[string]any)
	if e == nil || e["code"] != "empty_reasoning_only" {
		t.Fatalf("error=%v", obj["error"])
	}
}

// TestResponsesReasoningOnlyNotTriggeredByLength length 截断（正文为空但有额度原因）
// 必须仍然走 incomplete：它是「额度用尽」而不是「上游故障」，变成 failed 会让客户端
// 误以为是链路问题去重试，白烧额度。
func TestResponsesReasoningOnlyNotTriggeredByLength(t *testing.T) {
	const sseLen = `data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"reasoning_content":"想想想"}}]}` + "\n\n" +
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseLen, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"glm-5.2","input":"hi","stream":true}`))
	h.ServeHTTP(rec, req)
	types := sseTypes(rec.Body.String())
	if !containsStr(types, "response.incomplete") {
		t.Fatalf("length 应走 incomplete：types=%v", types)
	}
	if containsStr(types, "response.failed") {
		t.Fatalf("length 不该被抢成 failed：types=%v", types)
	}
}

// TestResponsesReasoningOnlyKeepsHostedImage 网关代执行的托管出图（preItems 里的
// image_generation_call）已经交付、也已经扣过积分；模型随后只想不说是正常收尾。
// 判成 failed / 502 会让客户端重试，把已扣费的图再出一遍——流式与非流式都不能判。
func TestResponsesReasoningOnlyKeepsHostedImage(t *testing.T) {
	img := map[string]any{"id": "ig_1", "type": "image_generation_call", "status": "completed", "result": "aGk="}
	const chatJSON = `{"id":"c1","object":"chat.completion","model":"glm-5.2","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_content":"图已经出好了"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`
	for _, stream := range []bool{true, false} {
		rec := httptest.NewRecorder()
		rw := &responsesWriter{ResponseWriter: rec, stream: stream, meta: &responsesMeta{preItems: []any{img}}}
		rw.Header().Set("Content-Type", "text/event-stream")
		if !stream {
			rw.Header().Set("Content-Type", "application/json")
		}
		rw.WriteHeader(http.StatusOK)
		if stream {
			_, _ = rw.Write([]byte(sseReasoningOnly))
		} else {
			_, _ = rw.Write([]byte(chatJSON))
		}
		rw.finish()
		s := rec.Body.String()
		if strings.Contains(s, "empty_reasoning_only") || rec.Code != http.StatusOK {
			t.Fatalf("stream=%v: 已交付托管出图不该判 reasoning-only（code=%d）:\n%s", stream, rec.Code, s)
		}
		if !strings.Contains(s, "image_generation_call") {
			t.Fatalf("stream=%v: 回程应带出图项:\n%s", stream, s)
		}
		if stream {
			types := sseTypes(s)
			if n := countStr(types, "response.completed") + countStr(types, "response.failed") + countStr(types, "response.incomplete"); n != 1 {
				t.Fatalf("终态事件应恰好 1 个，实际 %d：types=%v", n, types)
			}
			if !containsStr(types, "response.completed") {
				t.Fatalf("应 completed：types=%v", types)
			}
		}
	}
}

func countStr(xs []string, s string) int {
	n := 0
	for _, x := range xs {
		if x == s {
			n++
		}
	}
	return n
}

// TestResponsesReasoningWithToolCallNotFailed 思考 + 工具调用是正常回合（模型想完就
// 动手），不能在收尾时被判成「只有思考」。
func TestResponsesReasoningWithToolCallNotFailed(t *testing.T) {
	const sseTool = `data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"reasoning_content":"需要执行命令"}}]}` + "\n\n" +
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}}]}}]}` + "\n\n" +
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseTool, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(
		`{"model":"glm-5.2","input":"hi","stream":true,"tools":[{"type":"function","name":"Bash","parameters":{"type":"object","properties":{"command":{"type":"string"}}}}]}`))
	h.ServeHTTP(rec, req)
	types := sseTypes(rec.Body.String())
	if containsStr(types, "response.failed") {
		t.Fatalf("思考+工具调用不该判 failed：types=%v\n%s", types, rec.Body.String())
	}
	if !containsStr(types, "response.completed") {
		t.Fatalf("应 completed：types=%v", types)
	}
}

// TestResponsesReasoningOnlyAllowedForUserDeliveryTool 声明了 SendToUser 的 Responses 会话允许
// 仅思考 + 零正文 + stop（流式返回 response.completed，非流式返回 200），不再误判成 empty_reasoning_only。
func TestResponsesReasoningOnlyAllowedForUserDeliveryTool(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(map[bool]string{true: "stream", false: "non_stream"}[stream], func(t *testing.T) {
			up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseReasoningOnly, true })
			p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
			h := NewHandler(Config{Pool: p, Upstream: up})
			rec := httptest.NewRecorder()
			payload := `{"model":"glm-5.2","input":"巡检一次","stream":` +
				map[bool]string{true: "true", false: "false"}[stream] +
				`,"tools":[{"type":"function","name":"SendToUser","parameters":{"type":"object"}}]}`
			req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(payload))
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("stream=%v code=%d want 200 body=%s", stream, rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "empty_reasoning_only") {
				t.Fatalf("stream=%v SendToUser 合法静默收尾不应报 empty_reasoning_only:\n%s", stream, rec.Body.String())
			}
			if stream {
				types := sseTypes(rec.Body.String())
				if !containsStr(types, "response.completed") {
					t.Fatalf("stream 应 completed：types=%v\n%s", types, rec.Body.String())
				}
				if containsStr(types, "response.failed") {
					t.Fatalf("stream 不应 failed：types=%v\n%s", types, rec.Body.String())
				}
			}
		})
	}
}
