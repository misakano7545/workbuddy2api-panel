package pool

import (
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// 跨域借调（realmjoin.go）的用例。
//
// 本功能的定位是**默认关闭的可选功能**，所以第一条用例就是「不配规则时行为不变」——
// 这条比任何功能用例都重要：它保证既有部署升级后零变化。
//
// 语义是「借调号作为正常候选参与选号」：它和本域账号一样走同一套加权抽签，
// 不是溢出备胎。所以功能用例要断言的是「它会被选中」，而不是「本域耗尽才被选中」。

// mkRealm 造一个指定 realm 的账号（realm 字段未导出，统一走 BackfillRealmFor）。
func mkRealm(uid, realm string) *auth.Auth {
	a := &auth.Auth{UID: uid}
	auth.BackfillRealmFor(a, realm)
	return a
}

// TestRealmJoinDisabledByDefault ⭐ 未配置规则时，借调分支完全不执行。
func TestRealmJoinDisabledByDefault(t *testing.T) {
	p := New("")
	p.Add(mkRealm("cn1", "cn"))
	p.Add(mkRealm("g1", "global"))

	if got := p.realmJoinFor("cn", "deepseek-v4.1-flash"); got != nil {
		t.Fatalf("未配置时应返回 nil，实际 %v", got)
	}

	for i := 0; i < 50; i++ {
		a := p.PickExcludingForRealm(nil, "deepseek-v4.1-flash", "cn")
		if a != nil && a.UID == "g1" {
			t.Fatal("未开启借调时不应选到 global 号")
		}
	}
}

// TestRealmJoinModelsScoped 规则限定模型时，其它模型不受影响。
func TestRealmJoinModelsScoped(t *testing.T) {
	p := New("")
	p.SetRealmJoin([]RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global",
		Models: []string{"deepseek-v4.1-flash"},
	}})

	if got := p.realmJoinFor("cn", "deepseek-v4.1-flash"); len(got) != 1 {
		t.Fatalf("目标模型应命中规则，实际 %d 条", len(got))
	}
	if got := p.realmJoinFor("cn", "deepseek-v4-flash"); len(got) != 0 {
		t.Fatalf("非目标模型不应命中，实际 %d 条", len(got))
	}
	if got := p.realmJoinFor("global", "deepseek-v4.1-flash"); len(got) != 0 {
		t.Fatalf("反向域不应命中，实际 %d 条", len(got))
	}
}

// TestRealmJoinSelfRealmRejected 自借自 / 空域被静默跳过（配置笔误不该让进程起不来）。
func TestRealmJoinSelfRealmRejected(t *testing.T) {
	p := New("")
	p.SetRealmJoin([]RealmJoinRule{
		{ToRealm: "cn", FromRealm: "cn"},
		{ToRealm: "", FromRealm: "global"},
		{ToRealm: "cn", FromRealm: ""},
	})
	if got := p.realmJoinFor("cn", "m"); len(got) != 0 {
		t.Fatalf("无效规则应被丢弃，实际留下 %d 条", len(got))
	}
}

// TestRealmJoinMaxShareDefault 未指定份额时落到默认 0.15。
func TestRealmJoinMaxShareDefault(t *testing.T) {
	p := New("")
	p.SetRealmJoin([]RealmJoinRule{{ToRealm: "cn", FromRealm: "global"}})
	got := p.realmJoinFor("cn", "m")
	if len(got) != 1 {
		t.Fatal("规则应存在")
	}
	if got[0].MaxShare != defaultRealmJoinShare {
		t.Fatalf("MaxShare = %v, want %v", got[0].MaxShare, defaultRealmJoinShare)
	}
}

// TestRealmJoinAlwaysParticipates ⭐ 核心：借调号是**始终参与**的正常候选。
//
// 与本域号同一套加权抽签，本域够用时它照常被选中（不是溢出让位）。
func TestRealmJoinAlwaysParticipates(t *testing.T) {
	p := New("")
	p.Add(mkRealm("cn1", "cn"))
	p.Add(mkRealm("g1", "global"))
	p.SetRealmJoin([]RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"m"},
	}})

	hit := map[string]int{}
	for i := 0; i < 200; i++ {
		if a := p.PickExcludingForRealm(nil, "m", "cn"); a != nil {
			hit[a.UID]++
		}
	}
	if hit["g1"] == 0 {
		t.Fatalf("借调号应始终参与抽签并被选中过，实际 0 次（hit=%v）", hit)
	}
	if hit["cn1"] == 0 {
		t.Fatalf("本域号仍应被选中（借调不是独占），实际 0 次（hit=%v）", hit)
	}
	t.Logf("200 次抽签分布：cn1=%d g1=%d", hit["cn1"], hit["g1"])
}

// TestRealmJoinDisabledStillWorks 借调号禁用后不再参与（健康口径照常生效）。
func TestRealmJoinDisabledStillWorks(t *testing.T) {
	p := New("")
	p.Add(mkRealm("cn1", "cn"))
	p.Add(mkRealm("g1", "global"))
	p.SetRealmJoin([]RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"m"},
	}})
	p.Disable("g1", "test")

	for i := 0; i < 50; i++ {
		if a := p.PickExcludingForRealm(nil, "m", "cn"); a != nil && a.UID == "g1" {
			t.Fatal("禁用号不应被借出")
		}
	}
}

// TestJoinedCandidatesSkipUnhealthy 借调号自身不健康时不进入候选。
func TestJoinedCandidatesSkipUnhealthy(t *testing.T) {
	p := New("")
	p.Add(mkRealm("g1", "global"))
	p.Disable("g1", "test")

	rules := []RealmJoinRule{{ToRealm: "cn", FromRealm: "global"}}
	now := time.Now()
	p.mu.Lock()
	got := p.joinedCandidatesLocked(rules, nil, "m", now)
	p.mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("禁用号不应被借出，实际 %d 个", len(got))
	}
}
