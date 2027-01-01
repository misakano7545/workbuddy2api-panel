// 积分保底（credit floor）：账号余额低于 floor 时，对实测收费模型（tier 2）
// 不再参与选号——防止收费请求把余额打穿、连免费模型都 402 冷却到次日签到。
// tier 0（免费）与 tier 1（无观测）不受影响：保底保的是「还有余额可用」，
// 不是「什么都别调」。签到回血（SetCreditsDetailed）后自动恢复。
package pool

import (
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
)

// TestCreditFloorBlocksPaidBelowFloor 触底号被拦在 tier 2 之外：
// 低于 floor 的号即便积分权重再高，也不能对实测收费模型出票。
func TestCreditFloorBlocksPaidBelowFloor(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "poor"})
	p.Add(&auth.Auth{UID: "rich"})

	// poor 触底 + 实测收费；rich 余额充足 + 实测收费。
	p.SetCredits("poor", 30, 0)
	p.SetCredits("rich", 1_000_000, 0)
	p.NoteModelCost("poor", "hy4-preview", 2.9, 1000)
	p.NoteModelCost("rich", "hy4-preview", 5.0, 1000)

	for i := 0; i < 20; i++ {
		a := p.PickExcludingForRealm(nil, "hy4-preview", "")
		if a == nil {
			t.Fatalf("第 %d 次选号返回 nil，want rich（触底号被 floor 拦截，rich 应承接）", i)
		}
		if a.UID == "poor" {
			t.Fatalf("第 %d 次选中 poor（credits=30 < floor=100 且模型实测收费），floor 应拦截", i)
		}
	}
}

// TestCreditFloorAllowsFreeBelowFloor 触底号对免费模型（tier 0）照常可选：
// 保底的目的恰是「留点余额让免费模型还能用」，免费请求 credit=0 不再扣减。
func TestCreditFloorAllowsFreeBelowFloor(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "poor"})
	p.SetCredits("poor", 30, 0)
	p.NoteModelCost("poor", "hy4-preview", 0, 1000) // 实测免费

	a := p.PickExcludingForRealm(nil, "hy4-preview", "")
	if a == nil {
		t.Fatal("触底号对免费模型应照常可选，got nil")
	}
	if a.UID != "poor" {
		t.Fatalf("选中 %v，want poor（免费模型不受 floor 限制）", a.UID)
	}
}

// TestCreditFloorAllowsUnknownBelowFloor 触底号对无观测模型（tier 1）照常可选：
// 未知模型的实际价格未学，第一笔成功即入账毕业；若 floor 连 tier 1 都拦，
// 账本过期/重启清零后触底号会被永久锁死在「学不回来」的死锁里。
func TestCreditFloorAllowsUnknownBelowFloor(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "poor"})
	p.SetCredits("poor", 30, 0)
	// 无任何 NoteModelCost：hy4-preview 对 poor 是 tier 1。

	a := p.PickExcludingForRealm(nil, "hy4-preview", "")
	if a == nil {
		t.Fatal("触底号对无观测模型应照常可选，got nil")
	}
	if a.UID != "poor" {
		t.Fatalf("选中 %v，want poor（tier 1 不受 floor 限制）", a.UID)
	}
}

// TestCreditFloorAllBelowReturnsNil 全池触底 + 全 tier 2 时选号返回 nil：
// floor 是硬语义，宁可 503 也不放行收费请求打穿保底（放行=回到「烧到 0」现状）。
func TestCreditFloorAllBelowReturnsNil(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	for _, uid := range []string{"a", "b"} {
		p.SetCredits(uid, 10, 0)
		p.NoteModelCost(uid, "hy4-preview", 2.9, 1000)
	}

	if a := p.PickExcludingForRealm(nil, "hy4-preview", ""); a != nil {
		t.Fatalf("全池触底且全 tier 2，want nil，got %v（floor 硬语义：不放行）", a.UID)
	}
}

// TestCreditFloorRecoversAfterCheckin 签到回血后自动恢复：floor 只读当前 credits，
// SetCreditsDetailed 刷回权威余额越过 floor 即刻放行，无需任何复位操作。
func TestCreditFloorRecoversAfterCheckin(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "only"})
	p.SetCredits("only", 30, 0)
	p.NoteModelCost("only", "hy4-preview", 2.9, 1000)

	if a := p.PickExcludingForRealm(nil, "hy4-preview", ""); a != nil {
		t.Fatalf("触底期应被拦，got %v", a.UID)
	}
	// 签到回血：权威余额刷新到 floor 之上。
	p.SetCreditsDetailed("only", 500, 0, 0, time.Time{}, 0)
	a := p.PickExcludingForRealm(nil, "hy4-preview", "")
	if a == nil {
		t.Fatal("回血后（credits=500 ≥ floor=100）应恢复可选，got nil")
	}
	if a.UID != "only" {
		t.Fatalf("选中 %v，want only", a.UID)
	}
}

// TestCreditFloorZeroDisables floor=0（默认）完全关闭：行为与引入前逐字一致。
func TestCreditFloorZeroDisables(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	// 不调用 SetCreditFloor：零值即默认关闭。
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "poor"})
	p.SetCredits("poor", 1, 0)
	p.NoteModelCost("poor", "hy4-preview", 2.9, 1000)

	a := p.PickExcludingForRealm(nil, "hy4-preview", "")
	if a == nil || a.UID != "poor" {
		t.Fatalf("floor=0 应关闭保底（触底收费号照常可选），got %v", a)
	}
}

// TestCreditFloorBoundaryAtFloor credits 恰好等于 floor 时不拦：
// 语义是「低于 floor 才拦」（credits < floor），等于 floor 仍在安全线之上。
func TestCreditFloorBoundaryAtFloor(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "edge"})
	p.NoteModelCost("edge", "hy4-preview", 2.9, 1000)
	// 顺序注意：NoteModelCost 会实扣余额（本地插值），设置边界值必须放在观测之后。
	p.SetCredits("edge", 100, 0)

	a := p.PickExcludingForRealm(nil, "hy4-preview", "")
	if a == nil || a.UID != "edge" {
		t.Fatalf("credits=100 == floor=100 应放行（低于才拦），got %v", a)
	}
}

// TestCreditFloorStickyPathBlocked 粘性路径同样被 floor 约束：
// 触底号即便被会话粘住，对收费模型也不得继续出票（PickByUIDForModel 返回 nil，
// handler 侧解绑换号）。
func TestCreditFloorStickyPathBlocked(t *testing.T) {
	p := New("")
	p.SetCreditFloor(100)
	p.Add(&auth.Auth{UID: "sticky"})
	p.SetCredits("sticky", 30, 0)
	p.NoteModelCost("sticky", "hy4-preview", 2.9, 1000)

	if a := p.PickByUIDForModel("sticky", "hy4-preview"); a != nil {
		t.Fatalf("粘性号触底 + 收费模型应被 floor 拦（want nil），got %v", a.UID)
	}
	// 免费模型不受影响：同一粘性号照常出票。
	p.NoteModelCost("sticky", "free-model", 0, 1000)
	if a := p.PickByUIDForModel("sticky", "free-model"); a == nil {
		t.Fatal("粘性号触底 + 免费模型应照常出票，got nil")
	}
}

// ---------------------------------------------------------------------------
// 目录倍率兜底：堵住「无观测 = 放行」漏洞
// ---------------------------------------------------------------------------

// rates 构造 (realm, 模型) → 上游目录倍率的查表函数（倍率是字符串，如 "1.62"）。
func rates(m map[string]map[string]string) func(realm, model string) string {
	return func(realm, model string) string { return m[realm][model] }
}

// TestCreditFloorBlocksUnobservedPaidModelByCatalogRate 实案回归（kimi-k3-1）：
// 某模型**全池无实测观测**（tier 1）时，仅看本地台账会恒判「放行」——而该模型
// 在上游目录里是明确收费的（x1.62），两笔就能把 100 分的号打穿到 0 并硬冷却
// 到次日 04:00。目录倍率必须堵住这个洞。
//
// 用**单账号**断言而非「多账号看选中谁」：后者会被权重/随机源干扰——即便 floor
// 失效，rich 也可能因为权重高而被选中，测试假绿（实测踩到过）。单账号池里
// 「返回 nil」与「返回 poor」是 floor 生效与否的干净二分。
func TestCreditFloorBlocksUnobservedPaidModelByCatalogRate(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	// 上游目录：kimi-k3-1 = x1.62 收费。
	p.SetModelRateOf(rates(map[string]map[string]string{
		"global": {"kimi-k3-1": "1.62"},
	}))

	g := &auth.Auth{UID: "poor"}
	auth.BackfillRealmFor(g, "global")
	p.Add(g)
	p.SetCredits("poor", 30, 0) // 触底
	// 刻意**不**调 NoteModelCost：无实测观测（实案形态）。

	if a := p.PickExcludingForRealm(nil, "kimi-k3-1", "global"); a != nil {
		t.Fatalf("触底号应被目录倍率 x1.62 拦住（无观测不得等同放行），got %v", a)
	}

	// 对照：回血越过 floor 即恢复可选（证明拦截确实由 floor 触发，而非模型被禁）。
	p.SetCredits("poor", 500, 0)
	if a := p.PickExcludingForRealm(nil, "kimi-k3-1", "global"); a == nil {
		t.Fatal("回血越过 floor 后应恢复可选，got nil")
	}
}

// TestCreditFloorMaxRateThreshold 保底兜底的倍率上限（issue #30 / PR #2）：
// 账本无观测时按目录倍率分档——≤ 上限放行（让便宜新模型跑出第一笔账本），
// > 上限仍拦（保住 kimi-k3-1 那类事故防护）。0 = 严格模式（旧行为）。
func TestCreditFloorMaxRateThreshold(t *testing.T) {
	withNoPickGap(t)
	mkPool := func(maxRate float64) *Pool {
		p := New("")
		p.SetCostExploreInterval(0)
		p.SetCreditFloor(100)
		p.SetCreditFloorMaxRate(maxRate)
		p.SetModelRateOf(rates(map[string]map[string]string{
			"cn": {"cheap-new": "0.11", "pricey-new": "1.62"},
		}))
		p.Add(&auth.Auth{UID: "poor"})
		p.SetCredits("poor", 30, 0) // 触底；刻意不建账本（tier 1）
		return p
	}

	// 严格模式（默认 0）：任何已知正倍率都拦 —— 与 PR #2 之前的行为一致。
	strict := mkPool(0)
	if a := strict.PickExcludingForRealm(nil, "cheap-new", "cn"); a != nil {
		t.Fatalf("严格模式下 x0.11 也应被拦（旧行为不变），got %v", a)
	}

	// 上限 0.2：便宜模型放行入账，贵的仍拦。
	relaxed := mkPool(0.2)
	if a := relaxed.PickExcludingForRealm(nil, "cheap-new", "cn"); a == nil {
		t.Fatal("x0.11 ≤ 上限 0.2，触底号应可选（让新模型跑出第一笔账本）")
	}
	if a := relaxed.PickExcludingForRealm(nil, "pricey-new", "cn"); a != nil {
		t.Fatalf("x1.62 > 上限 0.2，应仍按收费拦，got %v", a)
	}

	// 负值非法：保留原值不写入。
	neg := mkPool(0.2)
	neg.SetCreditFloorMaxRate(-1)
	if got := neg.CreditFloorMaxRate(); got != 0.2 {
		t.Errorf("负值应被忽略（保留 0.2），got %v", got)
	}
}

// TestCreditFloorUnobservedFreeModelStillAllowed 目录判免费的无观测模型照常放行：
// 兜底只拦收费，不得把「没学过」一刀切禁掉（否则新上的免费模型没人接）。
func TestCreditFloorUnobservedFreeModelStillAllowed(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.SetModelRateOf(rates(map[string]map[string]string{
		"global": {"new-free": "0.00"},
	}))

	g := &auth.Auth{UID: "poor"}
	auth.BackfillRealmFor(g, "global")
	p.Add(g)
	p.SetCredits("poor", 30, 0)

	a := p.PickExcludingForRealm(nil, "new-free", "global")
	if a == nil || a.UID != "poor" {
		t.Fatalf("目录倍率 x0.00 的免费模型应放行触底号，got %v", a)
	}
}

// TestCreditFloorUnknownRateStillAllowed 目录未覆盖该模型（倍率未知）→ 放行。
// 有意保守：目录未覆盖的多为内部/别名模型，拦了会让号永久失联。
func TestCreditFloorUnknownRateStillAllowed(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.SetModelRateOf(rates(map[string]map[string]string{
		"global": {"known-paid": "3.31"}, // 目录里没有 unknown-model
	}))

	g := &auth.Auth{UID: "poor"}
	auth.BackfillRealmFor(g, "global")
	p.Add(g)
	p.SetCredits("poor", 30, 0)

	a := p.PickExcludingForRealm(nil, "unknown-model", "global")
	if a == nil || a.UID != "poor" {
		t.Fatalf("目录未覆盖的模型应放行（倍率未知不惩罚），got %v", a)
	}
}

// TestCreditFloorNoRateTableKeepsLegacyBehavior 未注入倍率表（nil）时退化为
// 仅本地台账判定——零回归：老部署/未装配场景下行为与引入前一致。
func TestCreditFloorNoRateTableKeepsLegacyBehavior(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	// 不调 SetModelRateOf。

	p.Add(&auth.Auth{UID: "poor"})
	p.SetCredits("poor", 30, 0)

	a := p.PickExcludingForRealm(nil, "unobserved", "")
	if a == nil || a.UID != "poor" {
		t.Fatalf("未注入倍率表时应退化为放行（零回归），got %v", a)
	}
}

// TestCreditFloorLocalLedgerFreeBeatsCatalogPaid 本地实测优先于目录：某号实测该
// 模型免费（限免/夜间优惠），目录牌价收费时以实测为准——实测是更强的证据。
func TestCreditFloorLocalLedgerFreeBeatsCatalogPaid(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.SetModelRateOf(rates(map[string]map[string]string{
		"global": {"hy4-preview-f": "0.29"}, // 目录牌价收费
	}))

	g := &auth.Auth{UID: "poor"}
	auth.BackfillRealmFor(g, "global")
	p.Add(g)
	p.SetCredits("poor", 30, 0)
	p.NoteModelCost("poor", "hy4-preview-f", 0, 1000) // 实测免费（限免中）

	a := p.PickExcludingForRealm(nil, "hy4-preview-f", "global")
	if a == nil || a.UID != "poor" {
		t.Fatalf("实测免费应优先于目录牌价收费，got %v", a)
	}
}

// TestCreditFloorStickyBlockedByCatalogRate 粘性路径同判据：粘性号触底 + 目录判
// 收费 → PickByUIDForModel 返回 nil，handler 解绑换号（避免钉在打穿的号上）。
func TestCreditFloorStickyBlockedByCatalogRate(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(100)
	p.SetModelRateOf(rates(map[string]map[string]string{
		"global": {"kimi-k3-1": "1.62"},
	}))

	g := &auth.Auth{UID: "poor"}
	auth.BackfillRealmFor(g, "global")
	p.Add(g)
	p.SetCredits("poor", 30, 0)

	if a := p.PickByUIDForModel("poor", "kimi-k3-1"); a != nil {
		t.Fatalf("粘性号触底且目录判收费应返回 nil（解绑换号），got %v", a)
	}
	// 回血后恢复：越过 floor 即放行。
	p.SetCredits("poor", 500, 0)
	if a := p.PickByUIDForModel("poor", "kimi-k3-1"); a == nil {
		t.Fatal("回血越过 floor 后粘性号应恢复可选，got nil")
	}
}

// TestCreditFloorBlocksFallbackPath 全冷却兜底路径同样受保底约束。
// 背景：floor 把健康号全拦掉 → cands 为空 → 走
// pickEarliestExpiryLocked 兜底，而兜底原本不看保底 → 触底号被「捞回来」继续接
// 收费模型，表现为同一条 floor WARN 反复刷同一个号（credits=1 < floor=150 仍持续
// 中选）。兜底是最后一道选号路径，保底在它之前挡不住就等于没挡。
func TestCreditFloorBlocksFallbackPath(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(150)
	p.SetModelRateOf(rates(map[string]map[string]string{"global": {"kimi-k3": "1.62"}}))

	poor := &auth.Auth{UID: "poor"}
	auth.BackfillRealmFor(poor, "global")
	p.Add(poor)
	p.SetCredits("poor", 1, 0)
	// 置入软冷却：让 healthy 候选为空，强制走兜底路径。
	p.Cooldown("poor", CoolSoft, 2*time.Minute, "test")

	if a := p.PickExcludingForRealm(nil, "kimi-k3", "global"); a != nil {
		t.Fatalf("兜底路径应受保底约束：触底号 credits=1 < floor=150 不得被捞出，got %v", a)
	}
}

// TestCreditFloorFallbackAllowsFreeModel 兜底路径对**免费**模型照常放行：保底只拦
// 收费，不得让触底号连免费模型也接不到（那等于变相禁用）。
func TestCreditFloorFallbackAllowsFreeModel(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.SetCreditFloor(150)
	p.SetModelRateOf(rates(map[string]map[string]string{"global": {"hy3": "0.00"}}))

	poor := &auth.Auth{UID: "poor"}
	auth.BackfillRealmFor(poor, "global")
	p.Add(poor)
	p.SetCredits("poor", 1, 0)
	p.Cooldown("poor", CoolSoft, 2*time.Minute, "test")

	if a := p.PickExcludingForRealm(nil, "hy3", "global"); a == nil {
		t.Fatal("兜底路径对免费模型应放行触底号，got nil")
	}
}

// 每账号每日积分预算（pool.daily_credit_limit）测试。与 credit_floor 同属选号硬闸，
// 共用同一份测试文件。

// TestDailyCreditLimitDefaultOff 0 = 关闭：烧再多也不影响选号（零回归）。
func TestDailyCreditLimitDefaultOff(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "solo"})
	p.SetCredits("solo", 1_000_000, 1_000_000)
	p.NoteModelCost("solo", "m1", 500, 1000)
	if a := p.PickExcludingForModel(nil, "m1"); a == nil || a.UID != "solo" {
		t.Fatalf("daily_credit_limit=0（关闭）时不该因日耗排除账号，got %v", a)
	}
}

func TestDailyCreditExemptFree(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	a := &auth.Auth{UID: "u"}
	auth.BackfillRealmFor(a, "global")
	p.Add(a)
	p.SetCredits("u", 1000, 1000)
	p.SetModelRateOf(rates(map[string]map[string]string{
		"global": {"free": "0.00", "paid": "0.1", "bad": "?", "limited": "0"},
		"cn":     {"free": "1", "paid": "0"},
	}))
	p.SetDailyCreditLimit(10)
	p.NoteModelCost("u", "paid", 10, 1000)
	check := func(model string, want bool) {
		t.Helper()
		available, _ := p.CapacityForModel(model, "global")
		noPick := p.NoPickForRealm(model, "global", nil)
		normal := p.PickExcludingForRealm(nil, model, "global") != nil
		sticky := p.PickByUIDForModel("u", model) != nil
		if normal != want || sticky != want || (available == 1) != want || (noPick.DailyCapped == 0) != want {
			t.Fatalf("%q: normal=%v sticky=%v available=%d capped=%d want eligible=%v", model, normal, sticky, available, noPick.DailyCapped, want)
		}
	}
	check("free", false)
	p.SetDailyCreditPolicy(10, true)
	check("free", true)
	for _, model := range []string{"paid", "bad", "unknown", ""} {
		check(model, false)
	}
	p.NoteModelCost("u", "free", 0.5, 1000)
	if s := p.List()[0]; !s.DailyCreditExemptFree || !s.DailyCreditCapped || s.DailyCreditSpent != 10.5 || p.ServableNow() {
		t.Fatal("exemption changed accounting or model-less availability")
	}
	p.SetDailyCreditPolicy(10, false)
	check("free", false)
	p.SetDailyCreditPolicy(10, true)
	p.SetMaxInFlight(1)
	if !p.Acquire("u") || !p.SlotWaitForRealm("free", "global") || p.SlotWaitForRealm("paid", "global") {
		t.Fatal("slot wait must follow model eligibility")
	}
	p.Release("u")
	p.SetExpiringFirst(true, 4)
	p.SetExpiringFirstPolicy(50, false)
	p.SetCreditsSnapshot("u", expFirstSnapshot(990, expFirstBucket(time.Now(), 120, 1)))
	if !p.HasExpiringFirstCandidate("free", "global") || p.HasExpiringFirstCandidate("paid", "global") {
		t.Fatal("expiry priority must follow model eligibility")
	}
	pick := func(m string) bool { return p.PickExcludingForRealm(nil, m, "global") != nil }
	p.Pause("u")
	if pick("free") {
		t.Fatal("paused account selected")
	}
	p.Resume("u")
	p.Cooldown("u", CoolSoft, time.Minute, "test")
	p.BlockModelBackoff("u", "limited", "test")
	if !pick("free") || pick("paid") || pick("limited") {
		t.Fatal("cooldown fallback ignored model eligibility")
	}
	p.Cooldown("u", CoolHard, time.Minute, "test")
	if pick("free") {
		t.Fatal("hard cooldown bypassed")
	}
}

// TestDailyCreditLimitBlocksSpentAccount 单账号到线即退出选号，其他号照常接单。
// 判据与上游一致：spent >= limit（等于上限也算满）。
func TestDailyCreditLimitBlocksSpentAccount(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetDailyCreditLimit(10)
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "capped"})
	p.Add(&auth.Auth{UID: "fresh"})
	p.SetCredits("capped", 1_000_000, 1_000_000)
	p.SetCredits("fresh", 1_000_000, 1_000_000)
	p.NoteModelCost("capped", "m1", 10, 1000) // 正好到线
	p.NoteModelCost("fresh", "m1", 1, 1000)
	for i := 0; i < 30; i++ {
		a := p.PickExcludingForModel(nil, "m1")
		if a == nil {
			t.Fatalf("第 %d 次选号返回 nil，want fresh（capped 满额应让位）", i)
		}
		if a.UID != "fresh" {
			t.Fatalf("第 %d 次选中 %s，want fresh（capped 已到当日上限）", i, a.UID)
		}
	}
}

// TestDailyCreditLimitCountsTokenlessSpend 3D 按次计费（tokens=0）没有 token 观测，
// 也必须计入日预算——否则满额判定漏掉整条计费线。
func TestDailyCreditLimitCountsTokenlessSpend(t *testing.T) {
	p := New("")
	p.SetDailyCreditLimit(5)
	p.Add(&auth.Auth{UID: "solo"})
	p.SetCredits("solo", 1_000_000, 1_000_000)
	p.NoteModelCost("solo", "m1", 5, 0)
	if a := p.PickExcludingForModel(nil, "m1"); a != nil {
		t.Fatalf("tokens=0 的实扣应计入日预算，got %s", a.UID)
	}
}

// TestDailyCreditStatusFields 三个字段要透出给面板/上游插件：未启用时也要显式是 0。
func TestDailyCreditStatusFields(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCredits("u1", 1_000_000, 1_000_000)
	st := p.List()[0]
	if st.DailyCreditLimit != 0 || st.DailyCreditSpent != 0 || st.DailyCreditCapped {
		t.Fatalf("未启用预算时应全零，got limit=%v spent=%v capped=%v", st.DailyCreditLimit, st.DailyCreditSpent, st.DailyCreditCapped)
	}
	p.SetDailyCreditLimit(4)
	p.NoteModelCost("u1", "m1", 4, 1000)
	st = p.List()[0]
	if st.DailyCreditLimit != 4 || st.DailyCreditSpent != 4 || !st.DailyCreditCapped {
		t.Fatalf("到线后应 capped，got limit=%v spent=%v capped=%v", st.DailyCreditLimit, st.DailyCreditSpent, st.DailyCreditCapped)
	}
	if p.ServableNow() {
		t.Fatal("满额号不该算可服务（/healthz 会误报 200）")
	}
	if n := p.NoPickForRealm("m1", "", nil); n.DailyCapped != 1 {
		t.Fatalf("NoPick.DailyCapped=%d want 1（满额不该混进 cooling）", n.DailyCapped)
	}
}

// TestDailyCreditPersistsSameDay 当日计数落盘并在同一天恢复（重启不归零）；
// 跨天的旧账不恢复，否则重启即把昨天的用量带进今天。
func TestDailyCreditPersistsSameDay(t *testing.T) {
	now := time.Now()
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.NoteModelCost("u1", "m1", 3, 1000)
	p.mu.Lock()
	e := p.byUID["u1"]
	if e.dailyDay != cst.Day(now) {
		t.Fatalf("dailyDay=%q want %q", e.dailyDay, cst.Day(now))
	}
	s := stateOf(e, now)
	p.mu.Unlock()
	if s.DailyCreditSpent != 3 || s.DailyCreditDay == "" {
		t.Fatalf("stateOf 未落当日计数: spent=%v day=%q", s.DailyCreditSpent, s.DailyCreditDay)
	}
	q := New("")
	q.applyAccountsLocked(map[string]stateAccount{"u1": s})
	q.mu.RLock()
	got := q.byUID["u1"].dailySpentOn(cst.Day(now))
	q.mu.RUnlock()
	if got != 3 {
		t.Fatalf("同一天恢复后 dailySpent=%v want 3", got)
	}
	// 昨天：不恢复。
	s.DailyCreditDay = cst.Day(now.Add(-24 * time.Hour))
	r := New("")
	r.applyAccountsLocked(map[string]stateAccount{"u1": s})
	r.mu.RLock()
	got = r.byUID["u1"].dailySpentOn(cst.Day(now))
	r.mu.RUnlock()
	if got != 0 {
		t.Fatalf("跨天旧账应丢弃，got %v", got)
	}
}
