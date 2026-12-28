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

// TestChatExpiringTodayFirstBypassesSticky 今日到期硬路由命中候选时：
//   - 即使会话已绑定到 b（且 b 健康），请求也按池内今日到期顺序落到 a；
//   - 成功后照常把会话绑定更新为最终成功号 a（粘性跟随成功号，计数非 0）；
//   - 关闭开关后粘性恢复，下一请求命中最近成功的绑定号 a。
func TestChatExpiringTodayFirstBypassesSticky(t *testing.T) {
	now := time.Now()
	aAt := now.Add(2 * time.Minute)
	bAt := now.Add(4 * time.Minute)
	tomorrow := now.Add(24 * time.Hour)
	if cst.Day(aAt) != cst.Day(now) || cst.Day(bAt) != cst.Day(now) {
		t.Skip("测试接近 CST 零点，今日到期窗口不足，跳过")
	}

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
	p.SetCreditsSnapshot("a", pool.CreditsSnapshot{
		Remain: 1000, Total: 1000,
		ExpiryBuckets: []pool.ExpiryBucket{
			{Date: cst.Day(aAt), ExpireAt: aAt, Remain: 100},
			{Date: cst.Day(tomorrow), ExpireAt: tomorrow, Remain: 900},
		},
	})
	p.SetCreditsSnapshot("b", pool.CreditsSnapshot{
		Remain: 1000, Total: 1000,
		ExpiryBuckets: []pool.ExpiryBucket{
			{Date: cst.Day(bAt), ExpireAt: bAt, Remain: 100},
			{Date: cst.Day(tomorrow), ExpireAt: tomorrow, Remain: 900},
		},
	})
	p.SetExpiringTodayFirst(true)
	p.SetExpiringFirstPolicy(100, true) // 显式开启绕过旧会话粘性
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess, SoftCooldown: time.Minute})
	sess.Bind("conv-1", "b")

	reqBody := `{"model":"glm-5.2","messages":[],"metadata":{"conversation_id":"conv-1"}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Bearer at-a"] != 1 || calls["Bearer at-b"] != 0 {
		t.Fatalf("硬路由应跳过粘性绑定 b、打到今日最早的 a；calls=%v", calls)
	}
	if uid := rec.Header().Get("X-Wb-Account"); uid != "a" {
		t.Fatalf("X-Wb-Account=%q want a", uid)
	}
	if uid, ok := st.lastUID("conv-1"); !ok || uid != "a" {
		t.Fatalf("硬路由命中后应把绑定更新为最终成功号 a，得到 %q ok=%v", uid, ok)
	}
	if got := sess.Count(); got != 1 {
		t.Fatalf("粘性绑定计数应反映成功绑定，得到 %d want 1", got)
	}

	// 关闭开关：粘性恢复，同一会话回到最近成功绑定号 a。
	p.SetExpiringTodayFirst(false)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec2.Code != 200 {
		t.Fatalf("关闭硬路由后 code=%d body=%s", rec2.Code, rec2.Body)
	}
	if calls["Bearer at-a"] != 2 || calls["Bearer at-b"] != 0 {
		t.Fatalf("关闭硬路由后应恢复粘性命中 a；calls=%v", calls)
	}
}

// TestChatExpiringFirstDaysBypassesStickyForWindow 多日窗口（days=2）：
//   - 关闭开关时按粘性绑定走 b；
//   - 开启 days=2 且 a 有明日到期桶时，绕过粘性硬选 a，并绑定更新为 a（计数 1）；
//   - 再次关闭后粘性命中最近成功的 a。
func TestChatExpiringFirstDaysBypassesStickyForWindow(t *testing.T) {
	now := time.Now()
	tomorrow := now.Add(24 * time.Hour)
	if cst.Day(now.Add(2*time.Minute)) != cst.Day(now) {
		t.Skip("测试接近 CST 零点，跳过")
	}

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
	p.SetCreditsSnapshot("a", pool.CreditsSnapshot{
		Remain: 1000, Total: 1000,
		ExpiryBuckets: []pool.ExpiryBucket{
			{Date: cst.Day(tomorrow), ExpireAt: tomorrow, Remain: 100},
		},
	})
	p.SetCreditsSnapshot("b", pool.CreditsSnapshot{Remain: 1000, Total: 1000})
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess, SoftCooldown: time.Minute})
	sess.Bind("conv-1", "b")

	reqBody := `{"model":"glm-5.2","messages":[],"metadata":{"conversation_id":"conv-1"}}`
	// 关闭开关：粘性命中 b。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Bearer at-b"] != 1 {
		t.Fatalf("关闭开关时应走粘性 b；calls=%v", calls)
	}

	// days=2：a 的明日桶在窗口内 → 硬路由绕过粘性选 a，且不重写绑定。
	p.SetExpiringFirst(true, 2)
	p.SetExpiringFirstPolicy(100, true) // 显式开启绕过旧会话粘性
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec2.Code != 200 {
		t.Fatalf("code=%d body=%s", rec2.Code, rec2.Body)
	}
	if calls["Bearer at-a"] != 1 || calls["Bearer at-b"] != 1 {
		t.Fatalf("days=2 硬路由应绕过粘性打到明日到期的 a；calls=%v", calls)
	}
	if uid := rec2.Header().Get("X-Wb-Account"); uid != "a" {
		t.Fatalf("X-Wb-Account=%q want a", uid)
	}
	if uid, ok := st.lastUID("conv-1"); !ok || uid != "a" {
		t.Fatalf("硬路由命中后应把绑定更新为最终成功号 a，得到 %q ok=%v", uid, ok)
	}
	if got := sess.Count(); got != 1 {
		t.Fatalf("粘性绑定计数应反映成功绑定，得到 %d want 1", got)
	}

	// 关闭：粘性恢复，回到最近成功绑定号 a。
	p.SetExpiringFirst(false, 2)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec3.Code != 200 {
		t.Fatalf("code=%d body=%s", rec3.Code, rec3.Body)
	}
	if calls["Bearer at-a"] != 2 || calls["Bearer at-b"] != 1 {
		t.Fatalf("关闭后应恢复粘性命中 a；calls=%v", calls)
	}
}

// TestChatStickyUsedWhenNoExpiringFirstCandidate 硬路由开关开启但窗口内无候选时：
// 选号回退普通路由，会话粘性照常解析/命中绑定号（不再因开关开启就全程禁用粘性）。
func TestChatStickyUsedWhenNoExpiringFirstCandidate(t *testing.T) {
	now := time.Now()
	day3 := now.Add(72 * time.Hour)
	if cst.Day(now.Add(2*time.Minute)) != cst.Day(now) {
		t.Skip("测试接近 CST 零点，跳过")
	}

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
	// a 的到期桶在第 3 天（days=2 窗口外）；b 无到期桶。
	p.SetCreditsSnapshot("a", pool.CreditsSnapshot{
		Remain: 1000, Total: 1000,
		ExpiryBuckets: []pool.ExpiryBucket{
			{Date: cst.Day(day3), ExpireAt: day3, Remain: 100},
		},
	})
	p.SetCreditsSnapshot("b", pool.CreditsSnapshot{Remain: 1000, Total: 1000})
	p.SetExpiringFirst(true, 2)
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess, SoftCooldown: time.Minute})
	sess.Bind("conv-1", "b")

	reqBody := `{"model":"glm-5.2","messages":[],"metadata":{"conversation_id":"conv-1"}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Bearer at-b"] != 1 || calls["Bearer at-a"] != 0 {
		t.Fatalf("窗口内无硬路由候选时应走粘性绑定 b；calls=%v", calls)
	}
	if uid := rec.Header().Get("X-Wb-Account"); uid != "b" {
		t.Fatalf("X-Wb-Account=%q want b", uid)
	}
	if uid, ok := st.lastUID("conv-1"); !ok || uid != "b" {
		t.Fatalf("绑定应保持 b，得到 %q ok=%v", uid, ok)
	}
	if got := sess.Count(); got != 1 {
		t.Fatalf("粘性绑定计数=%d want 1", got)
	}
}
