package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/ratelimit"
)

// 账号池「⤳ 已路由至」显示与网关降级路由同源的回归测试。
//
// 实案（2027-01-02）：config.json 的 pool.model_fallback 仍写着
// "cn:deepseek-v4.1-flash": "hy4flash-free"，但 data/model_limits.json 的手工链已经
// 覆盖成 "cn:deepseek-v4.1-flash-paid"，请求日志 model_eff 也证实实际出站是 paid。
// 网关 fallbackTo 优先策略链，面板却只读静态表，于是账号池一直显示 hy4flash-free。
func TestOverviewEffectiveFallbackChains(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", Nickname: "A", AccessToken: "at1"})
	policy := ratelimit.Policy{
		Default: ratelimit.ModelLimit{Source: ratelimit.SourceFollow, OnHit: ratelimit.OnHitDegrade, ChainMode: ratelimit.ChainFallback},
		Overrides: []ratelimit.ModelLimit{
			{Realm: "cn", Model: "deepseek-v4.1-flash", Source: ratelimit.SourceFollow,
				OnHit: ratelimit.OnHitDegrade, ChainMode: ratelimit.ChainFallback,
				Chain: []string{"cn:deepseek-v4.1-flash-paid"}},
			{Realm: "cn", Model: "hold-model", Source: ratelimit.SourceManual,
				OnHit: ratelimit.OnHitHold},
		},
	}
	tr := ratelimit.NewTracker(ratelimit.TrackerConfig{
		Path: filepath.Join(t.TempDir(), "model_limits.json"),
		Deps: ratelimit.Deps{
			Fallback: func() map[string]string {
				return map[string]string{
					"cn:deepseek-v4.1-flash": "hy4flash-free",
					"cn:hold-model":          "hy4flash-free",
					"cn:table-only":          "hy4flash-free",
				}
			},
			Models: func(realm string) []string {
				return []string{"deepseek-v4.1-flash", "hold-model", "table-only"}
			},
		},
	})
	if _, err := tr.Save(policy); err != nil {
		t.Fatal(err)
	}
	pn := New(Config{
		Version:       "test",
		Pool:          p,
		ModelLimits:   tr,
		ModelFallback: func() map[string]string { return map[string]string{"cn:deepseek-v4.1-flash": "hy4flash-free"} },
	})
	rec := httptest.NewRecorder()
	pn.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panel/api/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("overview code=%d", rec.Code)
	}
	var d struct {
		ModelFallback       map[string]string `json:"model_fallback"`
		ModelFallbackChains map[string]string `json:"model_fallback_chains"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	// 静态表仍是旧值，但生效链必须是手工链的目标。
	if d.ModelFallback["cn:deepseek-v4.1-flash"] != "hy4flash-free" {
		t.Fatalf("静态表不应被改动: %+v", d.ModelFallback)
	}
	if got := d.ModelFallbackChains["cn/deepseek-v4.1-flash"]; got != "cn:deepseek-v4.1-flash-paid" {
		t.Fatalf("手工链应覆盖静态表，得到 %q", got)
	}
	if got, ok := d.ModelFallbackChains["cn/hold-model"]; !ok || got != "" {
		t.Fatalf("on_hit=hold 应显式记空串，得到 %q ok=%v", got, ok)
	}
	if got := d.ModelFallbackChains["cn/table-only"]; got != "hy4flash-free" {
		t.Fatalf("未配手工链的模型应沿用静态表，得到 %q", got)
	}
}

func TestOverviewFallbackRespectsModelAccess(t *testing.T) {
	for _, tc := range []struct {
		name     string
		allowed  []string
		hidden   []string
		fallback map[string]string
		want     string
	}{
		{name: "permitted chain wins", allowed: []string{"m1", "m2", "m3"}, fallback: map[string]string{"m1": "m3"}, want: "m2"},
		{name: "rejected chain uses static table", allowed: []string{"m1", "m3"}, fallback: map[string]string{"m1": "m3"}, want: "m3"},
		{name: "rejected chain does not skip to next step", allowed: []string{"m1", "m3"}},
		{name: "rejected static target stays empty", allowed: []string{"m1"}, fallback: map[string]string{"m1": "m3"}},
		{name: "hidden chain uses static table", hidden: []string{"m2"}, fallback: map[string]string{"m1": "m3"}, want: "m3"},
		{name: "hidden static target stays empty", hidden: []string{"m2", "m3"}, fallback: map[string]string{"m1": "m3"}},
		{name: "realm static key wins", allowed: []string{"m1", "m3", "m4"}, fallback: map[string]string{"cn:m1": "m4", "m1": "m3"}, want: "m4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := ratelimit.NewTracker(ratelimit.TrackerConfig{Path: filepath.Join(t.TempDir(), "limits.json")})
			if _, err := tr.Save(ratelimit.Policy{Overrides: []ratelimit.ModelLimit{{
				Realm: "cn", Model: "m1", OnHit: ratelimit.OnHitDegrade, Chain: []string{"m2", "m3"},
			}}}); err != nil {
				t.Fatal(err)
			}
			allowed, enabled := livecfg.NormalizeAllowedModels(tc.allowed)
			pn := New(Config{
				Pool: pool.New(""), ModelLimits: tr,
				ModelFallback: func() map[string]string { return tc.fallback },
				Live: livecfg.New(livecfg.Snapshot{
					AllowedModels: allowed, AllowlistEnabled: enabled,
					HiddenModels: livecfg.NormalizeHiddenModels(tc.hidden),
				}),
			})
			rec := httptest.NewRecorder()
			pn.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panel/api/overview", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("overview code=%d", rec.Code)
			}
			var d struct {
				Chains map[string]string `json:"model_fallback_chains"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
				t.Fatal(err)
			}
			if got, ok := d.Chains["cn/m1"]; !ok || got != tc.want {
				t.Fatalf("target=%q present=%v, want %q", got, ok, tc.want)
			}
		})
	}
}

// TestAppJSFallbackTargetForPrefersEffectiveChain 前端标注必须优先读生效链；
// on_hit=hold 的空串键要压住静态表；tracker 未装配时才退回静态表。
func TestAppJSFallbackTargetForPrefersEffectiveChain(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; fallback target render skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* fallbackTargetFor');
const end = src.indexOf('function renderModelLocks(');
assert.ok(start >= 0 && end > start, 'fallbackTargetFor not found');
const ctx = { Object, String,
  overviewData: {
    model_fallback: { 'cn:deepseek-v4.1-flash': 'hy4flash-free', 'cn:hold-model': 'hy4flash-free',
      'global:deepseek-v4.1-flash': 'deepseek-v4.1-flash-sg' },
    model_fallback_chains: {
      'cn/deepseek-v4.1-flash': 'cn:deepseek-v4.1-flash-paid',
      'cn/hold-model': '',
    },
  } };
vm.createContext(ctx);
vm.runInContext(src.slice(start, end) + '\nthis.fn = fallbackTargetFor;', ctx);
assert.equal(ctx.fn('deepseek-v4.1-flash', 'cn'), 'cn:deepseek-v4.1-flash-paid');
assert.equal(ctx.fn('deepseek-v4.1-flash', 'global'), 'deepseek-v4.1-flash-sg', '其他域无生效链时不应命中 cn 的链');
assert.equal(ctx.fn('hold-model', 'cn'), '', 'hold 显式空串必须压住静态表');
ctx.overviewData.model_fallback_chains = {};
assert.equal(ctx.fn('deepseek-v4.1-flash', 'cn'), 'hy4flash-free', 'tracker 未装配时退回静态表');
console.log('fallback target passed');`
	path := filepath.Join(t.TempDir(), "fbtarget.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}
