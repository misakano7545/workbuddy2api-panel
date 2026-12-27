package pool

import (
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
)

// expFirstNow 返回当前时间；临近 CST 零点时跳过，保证「今天 +2h」仍落在今天。
func expFirstNow(t *testing.T) time.Time {
	t.Helper()
	now := time.Now()
	nowCST := now.In(cst.Loc)
	next := time.Date(nowCST.Year(), nowCST.Month(), nowCST.Day()+1, 0, 0, 0, 0, cst.Loc)
	if next.Sub(nowCST) < 3*time.Hour {
		t.Skip("测试临近 CST 零点，跳过")
	}
	return now
}

func expFirstBucket(now time.Time, remain int64, days int) ExpiryBucket {
	at := now.AddDate(0, 0, days)
	if days == 0 {
		at = now.Add(2 * time.Hour)
	}
	return ExpiryBucket{Date: cst.Day(at), ExpireAt: at, Remain: remain}
}

func expFirstSnapshot(credits int64, buckets ...ExpiryBucket) CreditsSnapshot {
	return CreditsSnapshot{Remain: credits, Total: credits, ExpiryBuckets: buckets}
}

// TestExpiringFirstRoutesByUAndLocksUntilZero：按窗口内 U 降序选目标，选中后即使
// S 掉到准入线 H 以下也继续锁定，直到 S=0 才换下一个合格目标。
func TestExpiringFirstRoutesByUAndLocksUntilZero(t *testing.T) {
	withNoPickGap(t)
	now := expFirstNow(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	// A: S=60, U=ceil(60/3)=20；B: S=120, U=ceil(120/2)=60。
	p.SetCreditsSnapshot("a", expFirstSnapshot(60, expFirstBucket(now, 60, 3)))
	p.SetCreditsSnapshot("b", expFirstSnapshot(120, expFirstBucket(now, 120, 2)))
	p.SetExpiringFirst(true, 4)
	p.SetExpiringFirstPolicy(50, false)

	if got := p.Pick(); got == nil || got.UID != "b" {
		t.Fatalf("应选 U 更高的 b，得到 %v", got)
	}
	// b 的 S 掉到 H 以下但尚未清零：仍是锁定目标。
	p.SetCreditsSnapshot("b", expFirstSnapshot(40, expFirstBucket(now, 40, 2)))
	if got := p.Pick(); got == nil || got.UID != "b" {
		t.Fatalf("锁定目标 S=40 < H=50 仍应继续服务，得到 %v", got)
	}
	// b 清零 → 锁释放，选 A。
	p.SetCreditsSnapshot("b", expFirstSnapshot(0))
	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("b 清零后应切到 a，得到 %v", got)
	}
}

// TestExpiringFirstMinTotalAdmission：S < H 的号不进入硬路由；H=0 时任意 S>0 入场。
func TestExpiringFirstMinTotalAdmission(t *testing.T) {
	now := expFirstNow(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.SetCreditsSnapshot("a", expFirstSnapshot(40, expFirstBucket(now, 40, 1)))
	p.SetExpiringFirst(true, 3)
	p.SetExpiringFirstPolicy(80, false)
	if p.HasExpiringFirstCandidate("", "") {
		t.Fatalf("S=40 < H=80 不应有硬路由候选")
	}
	p.SetExpiringFirstPolicy(30, false)
	if !p.HasExpiringFirstCandidate("", "") {
		t.Fatalf("S=40 >= H=30 应有硬路由候选")
	}
	p.SetExpiringFirstPolicy(0, false)
	if !p.HasExpiringFirstCandidate("", "") {
		t.Fatalf("H=0 时 S>0 应有硬路由候选")
	}
}

// TestExpiringFirstWindowBoundaryAndAllBuckets：窗口 N 天按自然日取 [今天, 今天+N-1]；
// 同窗口多批的 S 与 U 都要累加，不是只看最早批。
func TestExpiringFirstWindowBoundaryAndAllBuckets(t *testing.T) {
	withNoPickGap(t)
	now := expFirstNow(t)
	p := New("")
	for _, uid := range []string{"a", "b", "c"} {
		p.Add(&auth.Auth{UID: uid})
	}
	// A: day1 30 + day2 40 → S=70, U=30+20=50；B: day2 60 → S=60, U=30。
	p.SetCreditsSnapshot("a", expFirstSnapshot(70, expFirstBucket(now, 30, 1), expFirstBucket(now, 40, 2)))
	p.SetCreditsSnapshot("b", expFirstSnapshot(60, expFirstBucket(now, 60, 2)))
	// C: day3 1000 → 在 N=2 窗口外。
	p.SetCreditsSnapshot("c", expFirstSnapshot(1000, expFirstBucket(now, 1000, 3)))
	p.SetExpiringFirst(true, 3)
	p.SetExpiringFirstPolicy(40, false)

	if p.HasExpiringFirstCandidate("", "") != true {
		t.Fatalf("应存在硬路由候选")
	}
	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("应选窗口内 S/U 累加后更高的 a，得到 %v", got)
	}
}

// TestExpiringFirstTieBreak：U 相同取最早到期，再相同按 UID；不按动态余量。
func TestExpiringFirstTieBreak(t *testing.T) {
	withNoPickGap(t)
	now := expFirstNow(t)
	p := New("")
	for _, uid := range []string{"z", "a"} {
		p.Add(&auth.Auth{UID: uid})
	}
	// 同一到期批次、同一 S → U 相同，按 UID 选 a。
	p.SetCreditsSnapshot("z", expFirstSnapshot(60, expFirstBucket(now, 60, 2)))
	p.SetCreditsSnapshot("a", expFirstSnapshot(60, expFirstBucket(now, 60, 2)))
	p.SetExpiringFirst(true, 4)
	p.SetExpiringFirstPolicy(50, false)
	for i := 0; i < 2; i++ {
		if got := p.Pick(); got == nil || got.UID != "a" {
			t.Fatalf("同 U/同到期应按 UID 选 a，第 %d 次得到 %v", i+1, got)
		}
		p.SetCreditsSnapshot("a", expFirstSnapshot(60, expFirstBucket(now, 60, 2)))
	}
	// 同为 U=30：早到期（2 天/60 分）优先于晚到期（3 天/90 分）。
	p2 := New("")
	p2.Add(&auth.Auth{UID: "early"})
	p2.Add(&auth.Auth{UID: "late"})
	p2.SetCreditsSnapshot("early", expFirstSnapshot(60, expFirstBucket(now, 60, 2)))
	p2.SetCreditsSnapshot("late", expFirstSnapshot(90, expFirstBucket(now, 90, 3)))
	p2.SetExpiringFirst(true, 4)
	p2.SetExpiringFirstPolicy(50, false)
	if got := p2.Pick(); got == nil || got.UID != "early" {
		t.Fatalf("U 相同应优先最早到期 early，得到 %v", got)
	}
}

// TestExpiringFirstAllowsBurningReserveAndFloor：硬路由允许烧穿保留积分/积分保底，
// 但冷却等健康闸门仍生效；锁释放后回退普通路径。
func TestExpiringFirstAllowsBurningReserveAndFloor(t *testing.T) {
	withNoPickGap(t)
	now := expFirstNow(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	p.SetCreditsSnapshot("a", expFirstSnapshot(5, expFirstBucket(now, 5, 0)))
	p.SetCreditsSnapshot("b", expFirstSnapshot(1000, l2TestBucket(now, 1000, 5)))
	p.SetReserveCredits(10)
	p.SetCreditFloor(100)
	p.SetModelRateOf(func(realm, model string) string { return "1.0" })
	p.SetExpiringFirst(true, 3)
	p.SetExpiringFirstPolicy(0, false)
	if got := p.PickExcludingForModel(nil, "paid-model"); got == nil || got.UID != "a" {
		t.Fatalf("硬路由应忽略保留积分/积分保底选 a，得到 %v", got)
	}
	p.Cooldown("a", CoolSoft, time.Hour, "test")
	if got := p.PickExcludingForModel(nil, "paid-model"); got == nil || got.UID != "b" {
		t.Fatalf("a 冷却后应回退到 b，得到 %v", got)
	}
}

// TestExpiringFirstLockPerModelRealm：锁定按 realm+model 隔离，不同模型不共用锁。
func TestExpiringFirstLockPerModelRealm(t *testing.T) {
	withNoPickGap(t)
	now := expFirstNow(t)
	p := New("")
	for _, uid := range []string{"a", "b"} {
		p.Add(&auth.Auth{UID: uid})
	}
	p.SetCreditsSnapshot("a", expFirstSnapshot(100, expFirstBucket(now, 100, 3)))
	p.SetCreditsSnapshot("b", expFirstSnapshot(100, expFirstBucket(now, 100, 2)))
	p.SetExpiringFirst(true, 4)
	p.SetExpiringFirstPolicy(50, false)
	if got := p.PickExcludingForModel(nil, "m1"); got == nil || got.UID != "b" {
		t.Fatalf("m1 应选更紧迫的 b，得到 %v", got)
	}
	// m2 尚无锁，应按自身 U 重新选（仍 b）；随后把 b 降为低 S，m2 锁到 b。
	if got := p.PickExcludingForModel(nil, "m2"); got == nil || got.UID != "b" {
		t.Fatalf("m2 首次应选 b，得到 %v", got)
	}
	p.SetCreditsSnapshot("b", expFirstSnapshot(30, expFirstBucket(now, 30, 2)))
	if got := p.PickExcludingForModel(nil, "m2"); got == nil || got.UID != "b" {
		t.Fatalf("m2 已锁 b 应继续 b，得到 %v", got)
	}
	if got := p.PickExcludingForModel(nil, "m3"); got == nil || got.UID != "a" {
		t.Fatalf("m3 未锁且 b S=30<H 应选 a，得到 %v", got)
	}
}

// TestExpiringFirstBypassStickySwitch：默认不绕过粘性；显式开启且有候选时才绕过。
func TestExpiringFirstBypassStickySwitch(t *testing.T) {
	now := expFirstNow(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.SetCreditsSnapshot("a", expFirstSnapshot(100, expFirstBucket(now, 100, 1)))
	p.SetExpiringFirst(true, 3)
	p.SetExpiringFirstPolicy(0, false)
	if p.ExpiringFirstBypassSticky() {
		t.Fatalf("默认 bypass 应为 false")
	}
	if p.ShouldBypassStickyForExpiringFirst("", "") {
		t.Fatalf("bypass=false 时不应绕过粘性")
	}
	p.SetExpiringFirstPolicy(0, true)
	if !p.ExpiringFirstBypassSticky() || !p.ShouldBypassStickyForExpiringFirst("", "") {
		t.Fatalf("bypass=true 且有候选时应绕过粘性")
	}
	p.SetCreditsSnapshot("a", expFirstSnapshot(0))
	if p.ShouldBypassStickyForExpiringFirst("", "") {
		t.Fatalf("无候选时即使 bypass=true 也不应绕过")
	}
}

// TestExpiringFirstLockReleaseOnTriedTarget：锁定的目标被 tried 排除时，本轮选下一个
// 合格候选，但不能让单个请求把全局锁改写到别的号上。
func TestExpiringFirstLockReleaseOnTriedTarget(t *testing.T) {
	withNoPickGap(t)
	now := expFirstNow(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	p.SetCreditsSnapshot("a", expFirstSnapshot(60, expFirstBucket(now, 60, 3)))
	p.SetCreditsSnapshot("b", expFirstSnapshot(120, expFirstBucket(now, 120, 2)))
	p.SetExpiringFirst(true, 4)
	p.SetExpiringFirstPolicy(50, false)
	if got := p.Pick(); got == nil || got.UID != "b" {
		t.Fatalf("首次应选 b，得到 %v", got)
	}
	// 直接带 tried{b} 选：本轮应回退到 a，但 b 的锁仍在（下轮无 tried 仍选 b）。
	if got := p.PickExcludingForModel(map[string]bool{"b": true}, ""); got == nil || got.UID != "a" {
		t.Fatalf("tried 排除 b 后本轮应回退到 a，得到 %v", got)
	}
	if got := p.Pick(); got == nil || got.UID != "b" {
		t.Fatalf("全局锁不应被 tried 改写，下轮仍应选 b，得到 %v", got)
	}
}

// TestExpiringFirstLockRetainedWhileTargetInFlightFull：锁定目标只是本次在途满时，
// 本轮可以选替补，但不能覆盖全局锁；目标腾出名额后应立即回到锁定目标。
func TestExpiringFirstLockRetainedWhileTargetInFlightFull(t *testing.T) {
	withNoPickGap(t)
	now := expFirstNow(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	p.SetCreditsSnapshot("a", expFirstSnapshot(120, expFirstBucket(now, 120, 2))) // U=60
	p.SetCreditsSnapshot("b", expFirstSnapshot(60, expFirstBucket(now, 60, 2)))   // U=30
	p.SetExpiringFirst(true, 4)
	p.SetExpiringFirstPolicy(0, false)
	p.SetMaxInFlight(1)

	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("首次应锁定 U 更高的 a，得到 %v", got)
	}
	if !p.Acquire("a") {
		t.Fatal("应能为 a 占用唯一在途名额")
	}
	for i := 0; i < 2; i++ {
		if got := p.Pick(); got == nil || got.UID != "b" {
			t.Fatalf("a 在途满时第 %d 次应临时用替补 b，得到 %v", i+1, got)
		}
	}
	p.Release("a")
	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("a 腾出名额后应回到原锁定目标 a（锁未被覆盖），得到 %v", got)
	}
}
