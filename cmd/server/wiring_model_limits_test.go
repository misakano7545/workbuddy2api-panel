package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/ratelimit"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
	"github.com/misakano7545/workbuddy2api-panel/internal/usage"
)

func TestModelLimitsRespectsAssignedModelRules(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       string
		models     []string
		assigned   bool
		minCredits int64
		credits    int64
		other      string
		wantDenied bool
	}{
		{name: "assigned deny", mode: pool.RuleModeDeny, models: []string{"gpt-6-luna"}, assigned: true, wantDenied: true},
		{name: "unassigned deny", mode: pool.RuleModeDeny, models: []string{"gpt-6-luna"}},
		{name: "allowlist", mode: pool.RuleModeAllow, models: []string{"source", "free", "paid"}, assigned: true, wantDenied: true},
		{name: "another allowed account", mode: pool.RuleModeDeny, models: []string{"gpt-6-luna"}, assigned: true, other: "active"},
		{name: "paused account cannot allow", mode: pool.RuleModeDeny, models: []string{"gpt-6-luna"}, assigned: true, other: "paused", wantDenied: true},
		{name: "disabled account cannot allow", mode: pool.RuleModeDeny, models: []string{"gpt-6-luna"}, assigned: true, other: "disabled", wantDenied: true},
		{name: "deny only cn", mode: pool.RuleModeDeny, models: []string{"cn:gpt-6-luna"}, assigned: true},
		{name: "deny global", mode: pool.RuleModeDeny, models: []string{"global:gpt-6-luna"}, assigned: true, wantDenied: true},
		{name: "below credit threshold", mode: pool.RuleModeDeny, models: []string{"gpt-6-luna"}, assigned: true, minCredits: 1000, credits: 500, wantDenied: true},
		{name: "above credit threshold", mode: pool.RuleModeDeny, models: []string{"gpt-6-luna"}, assigned: true, minCredits: 1000, credits: 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pool.New("")
			t.Cleanup(p.Close)
			p.Add(&auth.Auth{UID: "global", Domain: "www.workbuddy.ai"})
			p.Add(&auth.Auth{UID: "cn"})
			p.SetCreditsDetailed("global", tc.credits, tc.credits, 0, time.Time{}, 0)
			if tc.other != "" {
				p.Add(&auth.Auth{UID: "other", Domain: "www.workbuddy.ai"})
				if tc.other == "paused" {
					p.Pause("other")
				} else if tc.other == "disabled" {
					p.Disable("other", "test")
				}
			}
			rule, err := p.UpsertRule(pool.ModelRule{Name: "paid models", Mode: tc.mode, Models: tc.models, MinCredits: tc.minCredits})
			if err != nil {
				t.Fatal(err)
			}
			up := &upstream.Client{}
			for _, realm := range []string{"cn", "global"} {
				up.StoreModelRatesForTest(realm, map[string]string{"source": "1", "free": "0", "gpt-6-luna": "0.1", "paid": "0.2"})
			}
			tr := newModelLimitsTracker(p, up, usage.New(""), livecfg.New(livecfg.Snapshot{}), filepath.Join(t.TempDir(), "state.json"))
			if _, err := tr.Save(ratelimit.Policy{Default: ratelimit.ModelLimit{Source: ratelimit.SourceManual, ChainMode: ratelimit.ChainAuto}}); err != nil {
				t.Fatal(err)
			}
			if tc.assigned {
				if _, err := p.AssignRules("global", []string{rule.ID}); err != nil {
					t.Fatal(err)
				}
			}
			tr.Refresh()
			assertTarget := func(realm, want string) {
				t.Helper()
				if got := tr.NextChainTarget(realm, "source", map[string]bool{"free": true}); got != want {
					t.Fatalf("%s paid fallback = %q, want %q", realm, got, want)
				}
			}
			want := "gpt-6-luna"
			if tc.wantDenied {
				want = "paid"
			}
			assertTarget("global", want)
			assertTarget("cn", "gpt-6-luna")
			found := false
			for _, row := range tr.View().Rows {
				if row.Realm == "global" && row.Model == "gpt-6-luna" {
					found = true
				}
			}
			if found == tc.wantDenied {
				t.Fatalf("global gpt-6-luna visible = %v, denied = %v", found, tc.wantDenied)
			}
			// 摘掉规则后重算，目录与链缓存都应恢复。
			if _, err := p.AssignRules("global", nil); err != nil {
				t.Fatal(err)
			}
			tr.Refresh()
			assertTarget("global", "gpt-6-luna")
		})
	}
}
