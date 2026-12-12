// 上游 usage.quota 的「窗口已用百分比」必须真的接进选号（#305）：解析出来、
// 达到阈值就停车，全池都停完时回 429 额度语义而不是 503。
package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// TestChatParksAccountOnQuotaPercent 单账号池 + 阈值 90：上游末帧报 95% 已用后，
// 该 (账号, 模型) 必须被停车，下一条请求不再打上游而是回 429 model_quota_window。
func TestChatParksAccountOnQuotaPercent(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Unix()
	calls := 0
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls++
		return 200, fmt.Sprintf(
			`data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"quota":{"model":"glm-5.2","percent":95,"reset_at":"%d","shared_models":[]}}}`+"\n\n"+
				"data: [DONE]\n\n", reset), false
	})
	p := testPoolWith(&auth.Auth{UID: "q1", AccessToken: "at-q1", ExpiresAt: 9999999999})
	p.SetModelQuotaSkipPercent(90)
	h := NewHandler(Config{Pool: p, Upstream: up})

	body := `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("首发 code=%d body=%s (want 200)", rec.Code, rec.Body)
	}
	if calls != 1 {
		t.Fatalf("首发应打一次上游，calls=%d", calls)
	}

	// 停车后同一模型不再可用：全池被挡 → 429 额度语义，且不打上游。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	if calls != 1 {
		t.Fatalf("停车后不该再打上游，calls=%d", calls)
	}
	if rec.Code != 429 {
		t.Fatalf("code=%d body=%s (want 429)", rec.Code, rec.Body)
	}
	var resp struct {
		Error struct {
			Type string `json:"type"`
			Hint string `json:"gateway_hint"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad json: %v body=%s", err, rec.Body)
	}
	if resp.Error.Type != "insufficient_quota" || !strings.Contains(resp.Error.Hint, "model_quota_window") {
		t.Fatalf("error=%+v 应为额度语义（insufficient_quota + model_quota_window）", resp.Error)
	}
}

// TestModelQuotaWindowFieldsLongWindow 只有「最早解封在 10 分钟以外」的窗口才带字段；
// 零值/几分钟内就恢复的窗口必须不带，否则客户端会放弃本可等到的那一轮。
// retryable:false 只在 notRetryable（自家按窗口停车）时带：上游 6004 换模型就能继续，
// 标不可重试会把客户端整轮打死。
func TestModelQuotaWindowFieldsLongWindow(t *testing.T) {
	if got := modelQuotaWindowFields(time.Time{}, true); got != nil {
		t.Fatalf("零值 Until 不该带字段，got %v", got)
	}
	if got := modelQuotaWindowFields(time.Now().Add(2*time.Minute), true); got != nil {
		t.Fatalf("剩余 2 分钟的窗口不该标不可重试，got %v", got)
	}

	until := time.Now().Add(20 * time.Minute)
	got := modelQuotaWindowFields(until, true)
	if got == nil {
		t.Fatal("剩余 20 分钟的窗口应带字段")
	}
	if v, ok := got["retryable"].(bool); !ok || v {
		t.Fatalf("retryable=%v want false", got["retryable"])
	}
	if secs, ok := got["reset_at"].(int64); !ok || secs != until.Unix() {
		t.Fatalf("reset_at=%v want %d", got["reset_at"], until.Unix())
	}

	// 上游模型级限流（6000/6004）：只给 reset_at，不给 retryable。
	soft := modelQuotaWindowFields(until, false)
	if _, ok := soft["retryable"]; ok {
		t.Fatalf("上游模型限流不该标 retryable:false（换模型可继续），got %v", soft)
	}
	if secs, ok := soft["reset_at"].(int64); !ok || secs != until.Unix() {
		t.Fatalf("上游模型限流的 reset_at=%v want %d", soft["reset_at"], until.Unix())
	}
}

// TestChatQuotaWindowCarriesRetryableFalseAndResetAt 全池按窗口百分比停车且重置在
// 10 分钟以外时，429 响应体要带 error.retryable=false 与 error.reset_at（Unix 秒），
// 客户端不必再按默认退避空转。
func TestChatQuotaWindowCarriesRetryableFalseAndResetAt(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Unix()
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, fmt.Sprintf(
			`data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"quota":{"model":"glm-5.2","percent":95,"reset_at":"%d","shared_models":[]}}}`+"\n\n"+
				"data: [DONE]\n\n", reset), false
	})
	p := testPoolWith(&auth.Auth{UID: "q2", AccessToken: "at-q2", ExpiresAt: 9999999999})
	p.SetModelQuotaSkipPercent(90)
	h := NewHandler(Config{Pool: p, Upstream: up})

	body := `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("首发 code=%d body=%s (want 200)", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != 429 {
		t.Fatalf("code=%d body=%s (want 429)", rec.Code, rec.Body)
	}
	var resp struct {
		Error struct {
			Type      string `json:"type"`
			Retryable *bool  `json:"retryable"`
			ResetAt   *int64 `json:"reset_at"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad json: %v body=%s", err, rec.Body)
	}
	if resp.Error.Retryable == nil || *resp.Error.Retryable {
		t.Fatalf("error.retryable=%v want false; body=%s", resp.Error.Retryable, rec.Body)
	}
	if resp.Error.ResetAt == nil || *resp.Error.ResetAt != reset {
		t.Fatalf("error.reset_at=%v want %d; body=%s", resp.Error.ResetAt, reset, rec.Body)
	}
}
