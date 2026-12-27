package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// 跨域借调场景的模型降级测试（pool.realm_pool_join）。
//
// 背景：cn 请求借调到 global 账号后，global 的免费 deepseek-v4.1-flash 撞 6004
// 应自动切到 global 付费变体 deepseek-v4.1-flash-sg，而不是把 cn 的
// deepseek-v4-flash（global 上游没有）发出去。

func TestFallbackLookupByAccountRealm(t *testing.T) {
	m := map[string]string{
		"deepseek-v4.1-flash":        "deepseek-v4-flash",
		"global:deepseek-v4.1-flash": "deepseek-v4.1-flash-sg",
		"cn:model-x":                 "cn-target",
		"bare-only":                  "bare-target",
	}
	cases := []struct {
		name      string
		rules     map[string]string
		realm     string
		acctRealm string
		cur       string
		want      string
		borrowed  bool
	}{
		{"borrowed prefix hit", m, "cn", "global", "deepseek-v4.1-flash", "deepseek-v4.1-flash-sg", true},
		{"borrowed does not fall back to bare", m, "cn", "global", "bare-only", "", true},
		{"same realm prefix hit", m, "cn", "cn", "model-x", "cn-target", false},
		{"same realm prefix miss falls back to bare", m, "cn", "cn", "deepseek-v4.1-flash", "deepseek-v4-flash", false},
		{"no acct uses request realm prefix then bare", m, "cn", "", "deepseek-v4.1-flash", "deepseek-v4-flash", false},
		{"direct global prefix hit", m, "global", "global", "deepseek-v4.1-flash", "deepseek-v4.1-flash-sg", false},
		{"nil rules returns empty", nil, "cn", "cn", "deepseek-v4.1-flash", "", false},
		{"borrowed no rules returns empty", m, "cn", "global", "unknown-model", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, borrowed := fallbackLookup(tc.rules, tc.realm, tc.acctRealm, tc.cur)
			if got != tc.want || borrowed != tc.borrowed {
				t.Fatalf("fallbackLookup(%q,%q,%q) = (%q,%v), want (%q,%v)",
					tc.realm, tc.acctRealm, tc.cur, got, borrowed, tc.want, tc.borrowed)
			}
		})
	}
}

type borrowCall struct {
	model string
	authz string
}

// borrowUpstream 记录上游每次收到的模型与凭证；默认只对免费 free 模型回 6004，
// limitAll=true 时所有模型都回 6004（用于验证链尾不循环）。
type borrowUpstream struct {
	mu        sync.Mutex
	calls     []borrowCall
	limitAll  bool
	limitBody string // 空则用 rateLimit6004Body
}

func (b *borrowUpstream) client() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var obj map[string]any
			model := ""
			if json.Unmarshal(raw, &obj) == nil {
				model, _ = obj["model"].(string)
			}
			b.mu.Lock()
			b.calls = append(b.calls, borrowCall{model: model, authz: r.Header.Get("Authorization")})
			limitAll := b.limitAll
			limitBody := b.limitBody
			b.mu.Unlock()
			if limitAll || model == "deepseek-v4.1-flash" {
				if limitBody == "" {
					limitBody = rateLimit6004Body
				}
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(limitBody)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(okChatSSE)),
			}, nil
		})},
	}
}

func (b *borrowUpstream) snapshot() []borrowCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]borrowCall, len(b.calls))
	copy(out, b.calls)
	return out
}

func bothRealmFallbackRules() map[string]string {
	return map[string]string{
		"deepseek-v4.1-flash":        "deepseek-v4-flash",
		"global:deepseek-v4.1-flash": "deepseek-v4.1-flash-sg",
	}
}

// TestBorrowedGlobalAccountFallsBackToPaidVariant：cn 请求借调 global 账号，
// 免费 free 6004 → 同账号立刻切 -sg（routeRealm 切到 global，不能拿 -sg 去选
// 本域 cn 账号），且绝不能把 cn 的 deepseek-v4-flash 发给 global 上游。
func TestBorrowedGlobalAccountFallsBackToPaidVariant(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u-cn", AccessToken: "at-cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g1", ExpiresAt: 9999999999},
	)
	// 本域 cn 号先在该模型上冷却 → 这次只能借调 global 号，选号确定。
	p.CooldownSoftForModel("u-cn", time.Minute, time.Now().Add(time.Hour), "deepseek-v4.1-flash", "test: force borrow")
	p.SetRealmJoin([]pool.RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"deepseek-v4.1-flash"},
	}})
	up := &borrowUpstream{}
	h := NewHandler(Config{
		Pool:      p,
		Upstream:  up.client(),
		MaxRotate: 4,
		ModelFallback: func() map[string]string {
			return bothRealmFallbackRules()
		},
	})
	rec := doFallbackChat(h, "deepseek-v4.1-flash")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	calls := up.snapshot()
	want := []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-sg"}
	if len(calls) != len(want) {
		t.Fatalf("upstream calls = %+v, want models %v", calls, want)
	}
	for i, w := range want {
		if calls[i].model != w {
			t.Errorf("call %d model=%q, want %q (all=%+v)", i, calls[i].model, w, calls)
		}
		if calls[i].authz != "Bearer at-g1" {
			t.Errorf("call %d authz=%q, want Bearer at-g1（必须用借调的 global 号）", i, calls[i].authz)
		}
		if calls[i].model == "deepseek-v4-flash" {
			t.Errorf("错把 cn 的 deepseek-v4-flash 发到 global 上游: %+v", calls)
		}
	}
}

// TestDirectGlobalRequestFallsBackToPaidVariant：直接 global 请求保持可用，
// 6004 → 同域 -sg（前缀键优先于裸名键，不能误用 cn 的 v4-flash）。
func TestDirectGlobalRequestFallsBackToPaidVariant(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u-cn", AccessToken: "at-cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g1", ExpiresAt: 9999999999},
	)
	up := &borrowUpstream{}
	h := NewHandler(Config{
		Pool:      p,
		Upstream:  up.client(),
		MaxRotate: 4,
		ModelFallback: func() map[string]string {
			return bothRealmFallbackRules()
		},
	})
	rec := doFallbackChat(h, "global:deepseek-v4.1-flash")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	calls := up.snapshot()
	want := []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-sg"}
	if len(calls) != len(want) {
		t.Fatalf("upstream calls = %+v, want models %v", calls, want)
	}
	for i, w := range want {
		if calls[i].model != w || calls[i].authz != "Bearer at-g1" {
			t.Errorf("call %d = %+v, want model=%q authz=Bearer at-g1", i, calls[i], w)
		}
	}
}

// TestBorrowedFallbackChainExhaustedDoesNotLoop：-sg 也 6004 时链尾无配置 →
// fail 借调号、回原模型 + 请求域收尾，只打免费和 -sg 各一次，不死循环。
func TestBorrowedFallbackChainExhaustedDoesNotLoop(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g1", ExpiresAt: 9999999999})
	p.SetRealmJoin([]pool.RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"deepseek-v4.1-flash"},
	}})
	up := &borrowUpstream{limitAll: true}
	h := NewHandler(Config{
		Pool:      p,
		Upstream:  up.client(),
		MaxRotate: 4,
		ModelFallback: func() map[string]string {
			return bothRealmFallbackRules()
		},
	})
	rec := doFallbackChat(h, "deepseek-v4.1-flash")
	if rec.Code == http.StatusOK {
		t.Fatalf("全模型 6004 时不应 200, body=%s", rec.Body.String())
	}
	calls := up.snapshot()
	want := []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-sg"}
	if len(calls) != len(want) {
		t.Fatalf("upstream calls = %+v, want exactly %v (no loop)", calls, want)
	}
	for i, w := range want {
		if calls[i].model != w {
			t.Errorf("call %d model=%q, want %q (all=%+v)", i, calls[i].model, w, calls)
		}
	}
}
