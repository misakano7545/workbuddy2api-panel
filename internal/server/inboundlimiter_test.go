package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInboundChatLimitDisabledByDefault(t *testing.T) {
	h := &Handler{}
	w := httptest.NewRecorder()
	release, ok := h.admitInboundChat(w)
	if !ok {
		t.Fatal("默认必须放行")
	}
	release() // no-op，不应 panic
	if w.Header().Get("Retry-After") != "" || w.Body.Len() != 0 {
		t.Fatalf("默认关闭时不应写限流响应: retry-after=%q body=%q", w.Header().Get("Retry-After"), w.Body.String())
	}
}

func TestInboundChatLimitConcurrency(t *testing.T) {
	h := &Handler{}
	h.SetInboundChatLimit(InboundChatLimitConfig{MaxConcurrent: 1})
	w1 := httptest.NewRecorder()
	rel1, ok := h.admitInboundChat(w1)
	if !ok || rel1 == nil {
		t.Fatal("首个请求应放行")
	}
	w2 := httptest.NewRecorder()
	rel2, ok := h.admitInboundChat(w2)
	if ok || rel2 != nil {
		t.Fatal("并发满时应 429")
	}
	if w2.Code != http.StatusTooManyRequests || w2.Header().Get("Retry-After") != "2" {
		t.Fatalf("期望 429 + Retry-After=2，实际 %d / %q", w2.Code, w2.Header().Get("Retry-After"))
	}
	if !strings.Contains(w2.Body.String(), "rate_limit_exceeded") {
		t.Fatalf("错误码不对: %s", w2.Body.String())
	}
	rel1()
	rel1() // 幂等
	w3 := httptest.NewRecorder()
	rel3, ok := h.admitInboundChat(w3)
	if !ok {
		t.Fatal("释放槽位后应放行")
	}
	rel3()
}

func TestInboundChatLimitTokenBucket(t *testing.T) {
	h := &Handler{}
	h.SetInboundChatLimit(InboundChatLimitConfig{PerMin: 60, Burst: 1})
	w1 := httptest.NewRecorder()
	rel1, ok := h.admitInboundChat(w1)
	if !ok {
		t.Fatal("首请求应消耗 burst 令牌")
	}
	w2 := httptest.NewRecorder()
	_, ok = h.admitInboundChat(w2)
	if ok || w2.Code != http.StatusTooManyRequests {
		t.Fatalf("桶空后应 429，实际 code=%d ok=%v", w2.Code, ok)
	}
	if w2.Header().Get("Retry-After") == "" {
		t.Fatal("桶空 429 应带 Retry-After")
	}
	rel1()
	// 热更关闭
	h.SetInboundChatLimit(InboundChatLimitConfig{})
	w3 := httptest.NewRecorder()
	rel3, ok := h.admitInboundChat(w3)
	if !ok {
		t.Fatal("热更关闭后应立刻放行")
	}
	rel3()
}
