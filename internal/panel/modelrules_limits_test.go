package panel

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/ratelimit"
)

func TestModelRuleMutationsRefreshModelLimits(t *testing.T) {
	accounts := pool.New("")
	t.Cleanup(accounts.Close)
	accounts.Add(&auth.Auth{UID: "u1"})
	rule, err := accounts.UpsertRule(pool.ModelRule{Name: "deny", Mode: pool.RuleModeDeny, Models: []string{"other"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.AssignRules("u1", []string{rule.ID}); err != nil {
		t.Fatal(err)
	}
	tr := ratelimit.NewTracker(ratelimit.TrackerConfig{
		Path: filepath.Join(t.TempDir(), "model_limits.json"),
		Deps: ratelimit.Deps{
			Realms: func() []string { return []string{"cn"} },
			Models: func(string) []string { return []string{"m1"} },
			Allowed: func(realm, model string) bool {
				blocked, eligible := accounts.RulesBlockedForRealm(model, realm)
				return eligible == 0 || blocked < eligible
			},
		},
	})
	p := New(Config{Version: "test", APIKey: "test-key", Pool: accounts, ModelLimits: tr})
	for _, step := range []struct {
		path    string
		body    map[string]any
		visible bool
	}{
		{"/panel/api/model_rules", map[string]any{"id": rule.ID, "name": "deny", "mode": "deny", "models": []string{"m1"}}, false},
		{"/panel/api/accounts/u1/model_rules", map[string]any{"ids": []string{}}, true},
		{"/panel/api/model_rules/apply", map[string]any{"id": rule.ID, "uids": []string{"u1"}, "assigned": true}, false},
		{"/panel/api/model_rules/delete", map[string]any{"id": rule.ID}, true},
	} {
		body, err := json.Marshal(step.body)
		if err != nil {
			t.Fatal(err)
		}
		code, resp := mlDo(t, p, "POST", step.path, string(body))
		if code != 200 {
			t.Fatalf("%s: HTTP %d: %s", step.path, code, resp)
		}
		found := false
		for _, row := range tr.View().Rows {
			if row.Realm == "cn" && row.Model == "m1" {
				found = true
			}
		}
		if found != step.visible {
			t.Fatalf("after %s: cached m1 visible = %v, want %v", step.path, found, step.visible)
		}
	}
}
