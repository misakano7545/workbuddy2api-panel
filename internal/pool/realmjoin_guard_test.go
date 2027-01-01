package pool

import (
	"testing"
	"time"
)

// TestJoinedCandidatesSkipAccountQuota 借调号按自身域查本地 token 配额（不在请求域 quota 行里）。
func TestJoinedCandidatesSkipAccountQuota(t *testing.T) {
	p := New("")
	p.Add(mkRealm("g1", "global"))
	rules := []RealmJoinRule{{ToRealm: "cn", FromRealm: "global", Models: []string{"m"}}}
	var gotRealm, gotModel, gotUID string
	p.SetAccountQuotaExceeded(func(realm, model, uid string) bool {
		gotRealm, gotModel, gotUID = realm, model, uid
		return true
	})
	p.mu.Lock()
	out := p.joinedCandidatesLocked(rules, nil, "m", time.Now())
	p.mu.Unlock()
	if len(out) != 0 {
		t.Fatalf("配额到线的借调号不应进入候选: %+v", out)
	}
	if gotRealm != "global" || gotModel != "m" || gotUID != "g1" {
		t.Fatalf("quota 查询应使用借调号自身域，got realm=%q model=%q uid=%q", gotRealm, gotModel, gotUID)
	}
	p.SetAccountQuotaExceeded(func(realm, model, uid string) bool { return false })
	p.mu.Lock()
	out = p.joinedCandidatesLocked(rules, nil, "m", time.Now())
	p.mu.Unlock()
	if len(out) != 1 || out[0].a.UID != "g1" {
		t.Fatalf("配额未到线应放行: %+v", out)
	}
}

// TestJoinedCandidatesSkipExclusive 借调号也过 exclusive（免费号调不通）闸门。
func TestJoinedCandidatesSkipExclusive(t *testing.T) {
	p := New("")
	p.Add(mkRealm("g1", "global"))
	rules := []RealmJoinRule{{ToRealm: "cn", FromRealm: "global", Models: []string{"m"}}}
	p.SetExclusiveModels(
		func(realm, model string) bool { return realm == "global" && model == "m" },
		func(uid string) (bool, bool) { return false, true },
	)
	p.mu.Lock()
	out := p.joinedCandidatesLocked(rules, nil, "m", time.Now())
	p.mu.Unlock()
	if len(out) != 0 {
		t.Fatalf("exclusive 模型下免费借调号不应进入候选: %+v", out)
	}
}

// TestRealmJoinFromRealms 供 handler 计算换号预算用：按 (toRealm, model) 返回来源域。
func TestRealmJoinFromRealms(t *testing.T) {
	p := New("")
	p.SetRealmJoin([]RealmJoinRule{
		{ToRealm: "cn", FromRealm: "global", Models: []string{"m"}},
		{ToRealm: "cn", FromRealm: "global", Models: []string{"m"}},
		{ToRealm: "cn", FromRealm: "other", Models: []string{"m"}},
		{ToRealm: "cn", FromRealm: "global", Models: []string{"x"}},
	})
	got := p.RealmJoinFromRealms("cn", "m")
	if len(got) != 2 || got[0] != "global" || got[1] != "other" {
		t.Fatalf("from realms=%v want [global other]", got)
	}
	if got := p.RealmJoinFromRealms("cn", "y"); len(got) != 0 {
		t.Fatalf("未命中模型应为空，got %v", got)
	}
}
