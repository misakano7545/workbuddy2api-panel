package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
)

func TestMarkedPaidTarget(t *testing.T) {
	fb := map[string]string{
		"global:deepseek-v4.1-flash": "deepseek-v4.1-flash-sg",
		"deepseek-v4.1-flash":        "deepseek-v4-flash",
		"global:same":                "same",
		"global:hidden-target":       "hidden",
	}
	allowAll := func(realm, model string) bool { return true }
	denyHidden := func(realm, model string) bool { return model != "hidden" }
	cases := []struct {
		name      string
		realm     string
		acctRealm string
		cur       string
		marked    bool
		permitted func(string, string) bool
		want      string
		ok        bool
	}{
		{"marked + prefix target", "cn", "global", "deepseek-v4.1-flash", true, allowAll, "deepseek-v4.1-flash-sg", true},
		{"unmarked does not switch", "cn", "global", "deepseek-v4.1-flash", false, allowAll, "", false},
		{"target equals current", "global", "global", "same", true, allowAll, "", false},
		{"hidden target rejected", "global", "global", "hidden-target", true, denyHidden, "", false},
		{"bare-only config not used by mark", "global", "global", "bare-only", true, allowAll, "", false},
		{"empty acctRealm falls back to realm", "global", "", "deepseek-v4.1-flash", true, allowAll, "deepseek-v4.1-flash-sg", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := markedPaidTarget(fb, tc.realm, tc.acctRealm, tc.cur, tc.marked, tc.permitted)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("markedPaidTarget = (%q,%v), want (%q,%v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// 直接 global 请求：第一次 6004 打标并降级 -sg；第二次请求只发 -sg（不再先撞免费线）。
func TestDirectGlobalSecondRequestSkipsFreeByMark(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g1", ExpiresAt: 9999999999})
	up := &borrowUpstream{}
	h := NewHandler(Config{
		Pool: p, Upstream: up.client(), MaxRotate: 4,
		ModelFallback: func() map[string]string { return bothRealmFallbackRules() },
	})
	rec := doFallbackChat(h, "global:deepseek-v4.1-flash")
	if rec.Code != http.StatusOK {
		t.Fatalf("first request status=%d body=%s", rec.Code, rec.Body.String())
	}
	until, marked := p.FreeQuotaMarked("g1", "deepseek-v4.1-flash", time.Now())
	if !marked {
		t.Fatal("6004 后应对 (g1, deepseek-v4.1-flash) 打免费额度用尽标记")
	}
	if d := time.Until(until); d < 11*time.Hour || d > 13*time.Hour {
		t.Fatalf("无可用 resetAt 时标记 TTL 应约 12h，实际 %v", d)
	}
	if st, ok := p.Status("g1"); !ok || len(st.RateLimitedModels) == 0 {
		t.Fatalf("Status.RateLimitedModels 应能看到标记行: %+v ok=%v", st, ok)
	}
	first := up.snapshot()
	if len(first) != 2 || first[0].model != "deepseek-v4.1-flash" || first[1].model != "deepseek-v4.1-flash-sg" {
		t.Fatalf("第一次请求模型序列=%+v, want [free,-sg]", first)
	}

	rec2 := doFallbackChat(h, "global:deepseek-v4.1-flash")
	if rec2.Code != http.StatusOK {
		t.Fatalf("second request status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	all := up.snapshot()
	if len(all) != 3 {
		t.Fatalf("第二次请求应只新增一次上游调用（-sg），实际 calls=%+v", all)
	}
	if all[2].model != "deepseek-v4.1-flash-sg" || all[2].authz != "Bearer at-g1" {
		t.Fatalf("第二次请求调用=%+v, want -sg @ at-g1（不再先打免费线）", all[2])
	}
	if len(all) >= 2 && all[1].model == "deepseek-v4.1-flash" {
		t.Fatalf("第二次请求不应调用免费线: %+v", all)
	}
}

// cn 请求 + 借调 global 号：标记已存在时直接发 -sg，不先撞免费线；
// 带标记的借调号仍在候选池里可选（不被 healthyForModel 踢掉）。
func TestBorrowedGlobalUsesFreeQuotaMarkWithoutFreeCall(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u-cn", AccessToken: "at-cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g1", ExpiresAt: 9999999999},
	)
	p.CooldownSoftForModel("u-cn", time.Minute, time.Now().Add(time.Hour), "deepseek-v4.1-flash", "test: force borrow")
	p.SetRealmJoin([]pool.RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"deepseek-v4.1-flash"},
	}})
	until := time.Now().Add(12 * time.Hour)
	p.MarkFreeQuotaExhausted("g1", "deepseek-v4.1-flash", until, until,
		"免费额度用尽(6004/14003)，已转付费线 deepseek-v4.1-flash-sg")
	up := &borrowUpstream{}
	h := NewHandler(Config{
		Pool: p, Upstream: up.client(), MaxRotate: 4,
		ModelFallback: func() map[string]string { return bothRealmFallbackRules() },
	})
	rec := doFallbackChat(h, "deepseek-v4.1-flash")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	calls := up.snapshot()
	if len(calls) != 1 || calls[0].model != "deepseek-v4.1-flash-sg" || calls[0].authz != "Bearer at-g1" {
		t.Fatalf("有标记的借调号应一次直接发 -sg，实际 calls=%+v", calls)
	}
}

// -sg 也 6004 时：首次两线各试一次后收尾；后续请求付费线不可选时直接跳过，
// 不再打上游、不死循环。
func TestPaidAlsoLimitedStopsWithoutLoop(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g1", ExpiresAt: 9999999999})
	p.SetRealmJoin([]pool.RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"deepseek-v4.1-flash"},
	}})
	// 无 resetAt 的 6004：-sg 走正常模型冷却（长窗口），free 走 12h 免费标记。
	const limitNoReset = `{"error":{"code":6004,"message":"该模型使用量超限"}}`
	up := &borrowUpstream{limitAll: true, limitBody: limitNoReset}
	h := NewHandler(Config{
		Pool: p, Upstream: up.client(), MaxRotate: 4,
		ModelFallback: func() map[string]string { return bothRealmFallbackRules() },
	})
	rec := doFallbackChat(h, "deepseek-v4.1-flash")
	if rec.Code == http.StatusOK {
		t.Fatalf("两线都 6004 不应 200: %s", rec.Body.String())
	}
	calls := up.snapshot()
	want := []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-sg"}
	if len(calls) != len(want) || calls[0].model != want[0] || calls[1].model != want[1] {
		t.Fatalf("首次请求 calls=%+v, want exactly %v", calls, want)
	}
	// 后续请求：free 有标记但 -sg 仍在冷却 → 付费线不可选，不应再打上游。
	rec2 := doFallbackChat(h, "deepseek-v4.1-flash")
	if rec2.Code == http.StatusOK {
		t.Fatalf("付费线冷却中后续请求不应 200: %s", rec2.Body.String())
	}
	if after := up.snapshot(); len(after) != len(calls) {
		t.Fatalf("付费线不可选时不应再打上游: %+v -> %+v", calls, after)
	}
}

// 标记到期（Until 在过去）后应回到「先试免费线」的语义。
func TestExpiredFreeQuotaMarkRetriesFree(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g1", ExpiresAt: 9999999999})
	p.MarkFreeQuotaExhausted("g1", "deepseek-v4.1-flash", time.Now().Add(-time.Minute), time.Time{}, "expired")
	if _, ok := p.FreeQuotaMarked("g1", "deepseek-v4.1-flash", time.Now()); ok {
		t.Fatal("过期标记不应生效")
	}
	up := &borrowUpstream{}
	h := NewHandler(Config{
		Pool: p, Upstream: up.client(), MaxRotate: 4,
		ModelFallback: func() map[string]string { return bothRealmFallbackRules() },
	})
	rec := doFallbackChat(h, "global:deepseek-v4.1-flash")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	calls := up.snapshot()
	if len(calls) != 2 || calls[0].model != "deepseek-v4.1-flash" || calls[1].model != "deepseek-v4.1-flash-sg" {
		t.Fatalf("过期标记后应先试免费线，calls=%+v", calls)
	}
}
