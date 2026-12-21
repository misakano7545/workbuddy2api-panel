package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// 上游把 tool name 后置（首片只有 id/arguments）：后到的 name 不能被当重复分片删掉，
// 否则 chat 客户端拿到无名调用、messages 适配器整条调用被丢弃。
const lateNameSSE = `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"arguments":"{\"a\":"}}]}}]}` + "\n\n" +
	`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"get_x","arguments":"1}"}}]}}]}` + "\n\n" +
	`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
	"data: [DONE]\n\n"

func TestLateToolNameNotStripped(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, lateNameSSE, true })
	h := NewHandler(Config{
		Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream:   up,
		RequestLog: nil,
	})
	t.Run("chat", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
		if body := rec.Body.String(); !strings.Contains(body, `"name":"get_x"`) {
			t.Fatalf("late tool name stripped; body=%s", body)
		}
	})
	t.Run("messages", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
			strings.NewReader(`{"model":"glm-5.2","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
		body := rec.Body.String()
		if !strings.Contains(body, `"type":"tool_use"`) || !strings.Contains(body, `"name":"get_x"`) {
			t.Fatalf("late-name tool call dropped by messages adapter; body=%s", body)
		}
		if !strings.Contains(body, `{\"a\":1}`) {
			t.Fatalf("messages tool input lost args-before-name; body=%s", body)
		}
	})
}

// name 到达前收到的 arguments 要攒住，开块时整段补发（否则 input 不是合法 JSON）。
func TestMessagesToolArgsBeforeNameNotLost(t *testing.T) {
	rec := httptest.NewRecorder()
	rw := &messagesWriter{ResponseWriter: rec, stream: true}
	rw.Header().Set("Content-Type", "text/event-stream")
	for _, f := range []string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"arguments":"{\"a\":"}}]}}]}` + "\n\n",
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"get_x","arguments":"1}"}}]}}]}` + "\n\n",
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
	} {
		if _, err := rw.Write([]byte(f)); err != nil {
			t.Fatal(err)
		}
	}
	rw.finish()
	body := rec.Body.String()
	if !strings.Contains(body, `"partial_json":"{\"a\":1}"`) {
		t.Fatalf("buffered args not replayed on block open; body=%s", body)
	}
}
