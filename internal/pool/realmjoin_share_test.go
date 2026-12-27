package pool

import (
	"math"
	"testing"
	"time"
)

// 跨域借调份额封顶（capBorrowedWeightsLocked）与命中日志节流（realmJoinLogAllowed）的用例。
//
// 背景：MaxShare 原先只解析不生效——借调号按正常权重抽签，高余额 global 号会拿走
// 一半以上流量、很快烧光并饿死它自己的域。封顶后「一次选号里借调候选的总权重份额
// ≤ MaxShare」，且本域无候选时不压（借调是补充容量）。

// shareTestPool 构造「2 个本域号 + 1 个高权重借调号」的池，规则 cn <- global，份额 share。
func shareTestPool(t *testing.T, share float64) *Pool {
	t.Helper()
	withNoPickGap(t)
	p := New("")
	p.Add(mkRealm("cn1", "cn"))
	p.Add(mkRealm("cn2", "cn"))
	p.Add(mkRealm("g1", "global"))
	p.SetCredits("cn1", 1000, 0)
	p.SetCredits("cn2", 1000, 0)
	// 借调号余额远高于本域（原始权重 ~11 vs 本域各 ~1.1，原始份额 >80%，必须靠封顶压回）。
	p.SetCredits("g1", 100000, 0)
	p.SetRealmJoin([]RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"m"}, MaxShare: share,
	}})
	return p
}

// TestRealmJoinShareCapsBorrowedWeight ⭐ 缺陷 1：MaxShare 必须真的生效。
// 大量反复选号，借调号实际占比应 ≈ MaxShare（不封顶时约 >80%）。
func TestRealmJoinShareCapsBorrowedWeight(t *testing.T) {
	const iters = 3000
	for _, share := range []float64{0.15, 0.3} {
		p := shareTestPool(t, share)
		hit := map[string]int{}
		var total int
		for i := 0; i < iters; i++ {
			a := p.PickExcludingForRealm(nil, "m", "cn")
			if a == nil {
				t.Fatalf("share=%v: 第 %d 次选号返回 nil", share, i)
			}
			if a.UID == "g1" && a.Realm() != "global" {
				t.Fatalf("realm 口径异常: %v", a.Realm())
			}
			hit[a.UID]++
			total++
		}
		got := float64(hit["g1"]) / float64(total)
		if math.Abs(got-share) > 0.05 {
			t.Fatalf("share=%v: 借调号实际占比 %.3f，偏离上限（hit=%v total=%d）", share, got, hit, total)
		}
		if hit["g1"] == 0 || hit["cn1"]+hit["cn2"] == 0 {
			t.Fatalf("share=%v: 借调/本域都应被选中（不是独占/不是封死），hit=%v", share, hit)
		}
		t.Logf("share=%.2f → 借调占比 %.3f（%d/%d）", share, got, hit["g1"], total)
	}
}

// TestRealmJoinShareNoCapWhenLocalEmpty ⭐ 本域无候选（L<=0）时不压：
// 借调号仍能被选中（占比 1，不被压成 0 —— 压成 0 等于请求失败）。
func TestRealmJoinShareNoCapWhenLocalEmpty(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(mkRealm("cn1", "cn"))
	p.Add(mkRealm("g1", "global"))
	p.SetCredits("cn1", 1000, 0)
	p.SetCredits("g1", 100000, 0)
	p.SetRealmJoin([]RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"m"}, MaxShare: 0.15,
	}})
	// 本域号全不可用（禁用 → 不进候选、也不进冷却兜底）。
	p.Disable("cn1", "test")

	hits := 0
	for i := 0; i < 50; i++ {
		a := p.PickExcludingForRealm(nil, "m", "cn")
		if a == nil || a.UID != "g1" {
			t.Fatalf("第 %d 次：本域无候选时借调号应被选中，实际 %+v", i, a)
		}
		hits++
	}
	if hits != 50 {
		t.Fatalf("借调号命中 %d/50，应全部命中", hits)
	}

	// helper 口径：local<=0 → 返回 false 且权重不变。
	p.mu.Lock()
	e := p.byUID["g1"]
	p.mu.Unlock()
	ws := []float64{11}
	if p.capBorrowedWeightsLocked("cn", "m", []*entry{e}, ws) {
		t.Fatal("本域权重为 0 时不应缩放")
	}
	if ws[0] != 11 {
		t.Fatalf("本域权重为 0 时借调权重应不变，实际 %v", ws[0])
	}
}

// TestRealmJoinShareCapFormula 封顶公式 + 未配规则/模型不匹配时逐字节不变。
func TestRealmJoinShareCapFormula(t *testing.T) {
	p := New("")
	p.Add(mkRealm("cn1", "cn"))
	p.Add(mkRealm("cn2", "cn"))
	p.Add(mkRealm("g1", "global"))
	p.mu.Lock()
	cn1, cn2, g1 := p.byUID["cn1"], p.byUID["cn2"], p.byUID["g1"]
	p.mu.Unlock()
	cands := []*entry{cn1, cn2, g1}

	// 1) 未配置任何规则 → false，权重不变。
	ws := []float64{10, 10, 100}
	if p.capBorrowedWeightsLocked("cn", "m", cands, ws) {
		t.Fatal("未配置规则时不应缩放")
	}
	for i, want := range []float64{10, 10, 100} {
		if ws[i] != want {
			t.Fatalf("未配置规则时权重应逐字节不变: ws=%v", ws)
		}
	}

	// 2) 规则存在但模型不匹配 / realm 为空 → false，权重不变。
	p.SetRealmJoin([]RealmJoinRule{{
		ToRealm: "cn", FromRealm: "global", Models: []string{"m"}, MaxShare: 0.15,
	}})
	ws = []float64{10, 10, 100}
	if p.capBorrowedWeightsLocked("cn", "other-model", cands, ws) {
		t.Fatal("模型不匹配时不应缩放")
	}
	if p.capBorrowedWeightsLocked("", "m", cands, ws) {
		t.Fatal("realm 为空时不应缩放")
	}
	for i, want := range []float64{10, 10, 100} {
		if ws[i] != want {
			t.Fatalf("无命中规则时权重应逐字节不变: ws=%v", ws)
		}
	}

	// 3) 公式：L=20, B=100, s=0.15 → B' = L*s/(1-s) ≈ 3.5294。
	ws = []float64{10, 10, 100}
	if !p.capBorrowedWeightsLocked("cn", "m", cands, ws) {
		t.Fatal("超上限时应缩放")
	}
	wantB := 20 * 0.15 / 0.85
	if math.Abs(ws[2]-wantB) > 1e-9 {
		t.Fatalf("借调权重 = %v, want %v", ws[2], wantB)
	}
	if ws[0] != 10 || ws[1] != 10 {
		t.Fatalf("本域权重不应被改: ws=%v", ws)
	}

	// 4) 未超上限（B=1 ≤ limit）→ false，权重不变。
	ws = []float64{10, 10, 1}
	if p.capBorrowedWeightsLocked("cn", "m", cands, ws) {
		t.Fatal("未超上限时不应缩放")
	}
	if ws[2] != 1 {
		t.Fatalf("未超上限时权重应不变: ws=%v", ws)
	}

	// 5) 多条规则命中同一 fromRealm → 取最小 MaxShare（0.5 与 0.1 → 0.1）。
	p.SetRealmJoin([]RealmJoinRule{
		{ToRealm: "cn", FromRealm: "global", MaxShare: 0.5},
		{ToRealm: "cn", FromRealm: "global", Models: []string{"m"}, MaxShare: 0.1},
	})
	ws = []float64{10, 10, 100}
	if !p.capBorrowedWeightsLocked("cn", "m", cands, ws) {
		t.Fatal("多规则超上限时应缩放")
	}
	wantB = 20 * 0.1 / 0.9
	if math.Abs(ws[2]-wantB) > 1e-9 {
		t.Fatalf("多规则取最严 share：借调权重 = %v, want %v", ws[2], wantB)
	}
}

// TestRealmJoinLogThrottle 缺陷 2：命中日志按 (realm, model) 节流。
func TestRealmJoinLogThrottle(t *testing.T) {
	old := realmJoinLogEvery
	realmJoinLogEvery = time.Minute
	t.Cleanup(func() { realmJoinLogEvery = old })

	key := "throttle-test-realm\x1fmodel"
	t0 := time.Unix(1700000000, 0)
	if !realmJoinLogAllowed(key, t0) {
		t.Fatal("首次命中应立即放行")
	}
	if realmJoinLogAllowed(key, t0.Add(59*time.Second)) {
		t.Fatal("60s 内同 key 应被节流")
	}
	if !realmJoinLogAllowed(key, t0.Add(60*time.Second)) {
		t.Fatal("超过 60s 后应放行")
	}
	if realmJoinLogAllowed(key, t0.Add(90*time.Second)) {
		t.Fatal("第二次放行后 30s 内应再次被节流")
	}
	// 不同 key 各自计。
	key2 := "throttle-test-realm2\x1fmodel"
	if !realmJoinLogAllowed(key2, t0.Add(61*time.Second)) {
		t.Fatal("不同 key 应独立计数（首次立即放行）")
	}
	// 不同 model（同 realm）也是不同 key。
	key3 := "throttle-test-realm\x1fmodel2"
	if !realmJoinLogAllowed(key3, t0.Add(61*time.Second)) {
		t.Fatal("(realm, model) 组合不同应独立计数")
	}
}
