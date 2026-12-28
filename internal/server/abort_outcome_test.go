package server

import (
	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamFinishAbortIsNotSuccess(t *testing.T) {
	for _, finish := range []string{"abort", "aborted", "error", "network_error", "stop", "length"} {
		t.Run(finish, func(t *testing.T) {
			sse := `data: {"id":"demo","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n\n" +
				`data: {"id":"demo","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"` + finish + `"}],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13}}` + "\n\ndata: [DONE]\n\n"
			calls := 0
			up := newFakeUpstream(t, func(string) (int, string, bool) { calls++; return http.StatusOK, sse, true })
			reqLog := reqlog.New(reqlog.Config{})
			t.Cleanup(reqLog.Close)
			h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "fixture", ExpiresAt: 9999999999}), Upstream: up, RequestLog: reqLog})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
				strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"synthetic"}]}`)))
			isAbort := abnormalFinishReason(finish)
			if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), "data: [DONE]") != 1 ||
				!strings.Contains(rec.Body.String(), `"finish_reason":"`+finish+`"`) || (finish != "length" && calls != 1) {
				t.Fatalf("wire status=%d calls=%d body=%s", rec.Code, calls, rec.Body)
			}
			recent := reqLog.Snapshot().Recent
			expected := reqlog.OutcomeSuccess
			if isAbort {
				expected = reqlog.OutcomeStreamError
			}
			if isAbort && len(recent) == 1 && recent[0].FinishReason != finish {
				t.Fatalf("finish_reason=%q want %q", recent[0].FinishReason, finish)
			}
			if len(recent) != 1 || recent[0].Status != http.StatusOK || recent[0].Outcome != expected || recent[0].OK == isAbort {
				t.Fatalf("request result=%+v, want HTTP 200 outcome=%s", recent, expected)
			}
		})
	}
}

// 非流式（聚合）路径同样把 abort/error 终态记成 stream_error：此前这里无条件记
// success，客户端报 finish_reason=abort 时面板里查不到失败请求（issue #432）。
func TestSyncFinishAbortIsNotSuccess(t *testing.T) {
	for _, finish := range []string{"abort", "aborted", "error", "network_error", "stop"} {
		t.Run(finish, func(t *testing.T) {
			sse := `data: {"id":"demo","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n\n" +
				`data: {"id":"demo","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"` + finish + `"}],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13}}` + "\n\ndata: [DONE]\n\n"
			up := newFakeUpstream(t, func(string) (int, string, bool) { return http.StatusOK, sse, true })
			reqLog := reqlog.New(reqlog.Config{})
			t.Cleanup(reqLog.Close)
			h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "fixture", ExpiresAt: 9999999999}), Upstream: up, RequestLog: reqLog})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
				strings.NewReader(`{"model":"glm-5.2","stream":false,"messages":[{"role":"user","content":"synthetic"}]}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
			}
			recent := reqLog.Snapshot().Recent
			expected := reqlog.OutcomeSuccess
			if abnormalFinishReason(finish) {
				expected = reqlog.OutcomeStreamError
			}
			if len(recent) != 1 || recent[0].Outcome != expected || recent[0].FinishReason != finish {
				t.Fatalf("request result=%+v, want outcome=%s finish=%q", recent, expected, finish)
			}
		})
	}
}
