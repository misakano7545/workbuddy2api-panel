package pool

import (
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func TestAccountDailyCreditLimitCoolAndRecoverOnEarn(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "tok"})
	p.Add(&auth.Auth{UID: "c1", Domain: "www.workbuddy.cn", AccessToken: "tok"})
	p.SetCredits("g1", 350, 350)
	p.SetCredits("c1", 1000, 1000)
	p.SetAccountDailyCreditLimits(0, map[string]float64{"global": 29, "cn": 0}, nil)

	// 0-credit request never triggers cap.
	p.NoteModelCost("g1", "deepseek-v4.1-flash", 0, 10000)
	if got := p.PickExcludingForRealm(nil, "deepseek-v4.1-flash", "global"); got == nil || got.UID != "g1" {
		t.Fatalf("expected g1 pickable after 0-credit usage, got %v", got)
	}

	// Paid usage reaching 29 cools down g1.
	p.NoteModelCost("g1", "glm-5.4", 29.0, 1000)
	if got := p.PickExcludingForRealm(nil, "glm-5.4", "global"); got != nil {
		t.Fatalf("expected g1 cooled after hitting 29 limit, got %v", got.UID)
	}

	// CN has 0 (unlimited), so 50 credits does not block c1.
	p.NoteModelCost("c1", "glm-5.4", 50.0, 1000)
	if got := p.PickExcludingForRealm(nil, "glm-5.4", "cn"); got == nil || got.UID != "c1" {
		t.Fatalf("expected c1 unlimited, got %v", got)
	}

	// Earning credits clears cooldown and resets daily spend.
	p.SetCredits("g1", 380, 380)
	if got := p.PickExcludingForRealm(nil, "glm-5.4", "global"); got == nil || got.UID != "g1" {
		t.Fatalf("expected g1 recovered after earning credits, got %v", got)
	}
}
