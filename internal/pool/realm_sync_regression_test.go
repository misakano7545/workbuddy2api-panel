package pool

import (
	"path/filepath"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func TestSyncToDirRestoresRealmRules(t *testing.T) {
	for _, mode := range []string{"allow", "deny"} {
		t.Run(mode, func(t *testing.T) {
			fp := filepath.Join(t.TempDir(), "state.json")
			a := &auth.Auth{UID: "fixture", Domain: "www.workbuddy.ai"}
			p := New(fp)
			p.Add(a)
			r, err := p.UpsertRule(ModelRule{Name: "mixed", Mode: mode, Models: []string{"cn:alpha", "global:beta"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.AssignRules(a.UID, []string{r.ID}); err != nil {
				t.Fatal(err)
			}
			p.Close()
			for i := 0; i < 2; i++ {
				p = New(fp)
				p.SyncToDir([]*auth.Auth{a})
				alpha, total := p.RulesBlockedForRealm("alpha", "global")
				beta, _ := p.RulesBlockedForRealm("beta", "global")
				p.Close()
				if total != 1 || alpha+beta != 1 || (beta == 1) != (mode == "deny") {
					t.Fatalf("restart %d: total=%d blocked alpha=%d beta=%d", i+1, total, alpha, beta)
				}
			}
		})
	}
}

// Add 的 upsert 分支同样换凭证：同一 uid 由 cn 号改挂 global 号（面板重登/改 key）后，
// 白名单必须按新域展开。
func TestAddRealmChangeRecomputesRules(t *testing.T) {
	p := New("")
	cn := &auth.Auth{UID: "fixture", Domain: "www.workbuddy.cn"}
	p.Add(cn)
	r, err := p.UpsertRule(ModelRule{Name: "mixed", Mode: "allow", Models: []string{"cn:alpha", "global:beta"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.AssignRules(cn.UID, []string{r.ID}); err != nil {
		t.Fatal(err)
	}
	if blocked, total := p.RulesBlockedForRealm("alpha", "cn"); total != 1 || blocked != 0 {
		t.Fatalf("cn alpha: total=%d blocked=%d", total, blocked)
	}
	p.Add(&auth.Auth{UID: "fixture", Domain: "www.workbuddy.ai"})
	if blocked, total := p.RulesBlockedForRealm("beta", "global"); total != 1 || blocked != 0 {
		t.Fatalf("global beta: total=%d blocked=%d", total, blocked)
	}
	if blocked, _ := p.RulesBlockedForRealm("alpha", "global"); blocked != 1 {
		t.Fatalf("global alpha: blocked=%d, want 1", blocked)
	}
}
