package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
)

const demandTestReq = `{"model":"glm-5.2","messages":[],"metadata":{"conversation_id":"%s"}}`

func demandReqBody(conv string) string {
	return strings.Replace(demandTestReq, "%s", conv, 1)
}

func demandSnapshot(remain int64, at time.Time) pool.CreditsSnapshot {
	return pool.CreditsSnapshot{
		Remain: 1000, Total: 1000, Expiring: remain,
		ExpiryBuckets: []pool.ExpiryBucket{{Date: cst.Day(at), ExpireAt: at, Remain: remain}},
	}
}

// TestChatLayer2DoesNotStealExistingSticky：第二层只影响新会话的分配权重，
// 已绑定旧会话必须继续走粘性号（保护前缀缓存）。
func TestChatLayer2DoesNotStealExistingSticky(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 200, sseOK, true
	})
	st := newBindStore()
	sess := session.New(session.Config{
		TTL:       time.Minute,
		Store:     st,
		Available: func() []string { return []string{"hot", "b"} },
	})
	p := testPoolWith(
		&auth.Auth{UID: "hot", AccessToken: "at-hot", ExpiresAt: 9999999999},
		&auth.Auth{UID: "b", AccessToken: "at-b", ExpiresAt: 9999999999},
	)
	p.SetCreditsSnapshot("hot", demandSnapshot(1000, time.Now().Add(2*time.Hour)))
	p.SetPreferExpiring(true, 168*time.Hour)
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess, SoftCooldown: time.Minute})
	sess.Bind("conv-bound", "b")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(demandReqBody("conv-bound"))))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Bearer at-b"] != 1 || calls["Bearer at-hot"] != 0 {
		t.Fatalf("已绑定会话应保持粘性 b；calls=%v", calls)
	}
	if uid := rec.Header().Get("X-Wb-Account"); uid != "b" {
		t.Fatalf("X-Wb-Account=%q want b", uid)
	}
}

// TestChatHardRouteOnlyNewSessionByDefault：硬路由开关开着但 bypass=false 时，
// 旧会话保持粘性，新会话（无 binding）才走第一层硬路由。
func TestChatHardRouteOnlyNewSessionByDefault(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 200, sseOK, true
	})
	st := newBindStore()
	sess := session.New(session.Config{
		TTL:       time.Minute,
		Store:     st,
		Available: func() []string { return []string{"a", "b"} },
	})
	p := testPoolWith(
		&auth.Auth{UID: "a", AccessToken: "at-a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "b", AccessToken: "at-b", ExpiresAt: 9999999999},
	)
	p.SetCreditsSnapshot("a", demandSnapshot(100, time.Now().Add(2*time.Hour)))
	p.SetExpiringFirst(true, 3)
	p.SetExpiringFirstPolicy(0, false)
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess, SoftCooldown: time.Minute})
	sess.Bind("conv-bound", "b")

	// 旧会话：硬路由默认不抢粘性。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(demandReqBody("conv-bound"))))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Bearer at-b"] != 1 || calls["Bearer at-a"] != 0 {
		t.Fatalf("旧会话应保持 b；calls=%v", calls)
	}
	if uid := rec.Header().Get("X-Wb-Account"); uid != "b" {
		t.Fatalf("X-Wb-Account=%q want b", uid)
	}

	// 新会话：无 binding → 硬路由选 a。
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(demandReqBody("conv-new"))))
	if rec2.Code != 200 {
		t.Fatalf("code=%d body=%s", rec2.Code, rec2.Body)
	}
	if calls["Bearer at-a"] != 1 || calls["Bearer at-b"] != 1 {
		t.Fatalf("新会话应走硬路由到 a；calls=%v", calls)
	}
	if uid := rec2.Header().Get("X-Wb-Account"); uid != "a" {
		t.Fatalf("X-Wb-Account=%q want a", uid)
	}
	if got, ok := st.lastUID("conv-new"); !ok || got != "a" {
		t.Fatalf("新会话应绑定到 a，得到 %q ok=%v", got, ok)
	}
}

// TestChatHardRouteBypassTrueStealsOldSession：bypass=true 时连已绑定旧会话也切到
// 硬路由目标（用户显式选择牺牲旧会话前缀缓存、优先清仓）。
func TestChatHardRouteBypassTrueStealsOldSession(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 200, sseOK, true
	})
	st := newBindStore()
	sess := session.New(session.Config{
		TTL:       time.Minute,
		Store:     st,
		Available: func() []string { return []string{"a", "b"} },
	})
	p := testPoolWith(
		&auth.Auth{UID: "a", AccessToken: "at-a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "b", AccessToken: "at-b", ExpiresAt: 9999999999},
	)
	p.SetCreditsSnapshot("a", demandSnapshot(100, time.Now().Add(2*time.Hour)))
	p.SetExpiringFirst(true, 3)
	p.SetExpiringFirstPolicy(0, true)
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess, SoftCooldown: time.Minute})
	sess.Bind("conv-bound", "b")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(demandReqBody("conv-bound"))))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Bearer at-a"] != 1 || calls["Bearer at-b"] != 0 {
		t.Fatalf("bypass=true 应把旧会话切到 a；calls=%v", calls)
	}
	if uid := rec.Header().Get("X-Wb-Account"); uid != "a" {
		t.Fatalf("X-Wb-Account=%q want a", uid)
	}
	if got, ok := st.lastUID("conv-bound"); !ok || got != "a" {
		t.Fatalf("硬路由成功后应把绑定更新为 a，得到 %q ok=%v", got, ok)
	}
}
