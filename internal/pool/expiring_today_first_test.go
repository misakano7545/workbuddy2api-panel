package pool

import (
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
)

// todayBucketsOrSkip 给「今日到期硬路由」测试造时间戳：所有到期时刻都落在 CST 当天。
// 时区必须固定 CST（上游自然日口径），夜间临近零点窗口不足时跳过，避免跨日 flake。
func todayBucketsOrSkip(t *testing.T) (now, first, second, tomorrow time.Time) {
	t.Helper()
	now = time.Now()
	first = now.Add(2 * time.Minute)
	second = now.Add(4 * time.Minute)
	tomorrow = now.Add(24 * time.Hour)
	if cst.Day(first) != cst.Day(now) || cst.Day(second) != cst.Day(now) {
		t.Skip("测试接近 CST 零点，今日到期窗口不足，跳过")
	}
	return
}

func todaySnapshot(total, todayRemain int64, todayAt time.Time, laterRemain int64, laterAt time.Time) CreditsSnapshot {
	s := CreditsSnapshot{Remain: total, Total: total}
	if todayRemain > 0 {
		s.ExpiryBuckets = append(s.ExpiryBuckets, ExpiryBucket{
			Date: cst.Day(todayAt), ExpireAt: todayAt, Remain: todayRemain,
		})
	}
	if laterRemain > 0 {
		s.ExpiryBuckets = append(s.ExpiryBuckets, ExpiryBucket{
			Date: cst.Day(laterAt), ExpireAt: laterAt, Remain: laterRemain,
		})
	}
	return s
}

// TestExpiringTodayFirstRoutesAndHandsOff 硬路由核心语义：
// 所有请求集中到今日到期最早的账号；其今日桶扣完后自动切下一个今日到期账号；
// 全池今日桶都烧完后退回既有加权路由（不会继续压到明天的号）。
func TestExpiringTodayFirstRoutesAndHandsOff(t *testing.T) {
	withNoPickGap(t)
	_, aAt, bAt, tomorrowAt := todayBucketsOrSkip(t)
	p := New("")
	// 随机源固定返回 0：普通加权路由会选余额最大的 c（1000），用来验证硬路由确实压过了它。
	p.SetRandomSource(func(n int64) int64 { return 0 })
	for _, uid := range []string{"a", "b", "c"} {
		p.Add(&auth.Auth{UID: uid})
	}
	p.SetCreditsSnapshot("a", todaySnapshot(100, 10, aAt, 90, tomorrowAt))
	p.SetCreditsSnapshot("b", todaySnapshot(100, 20, bAt, 80, tomorrowAt))
	p.SetCreditsSnapshot("c", todaySnapshot(1000, 0, time.Time{}, 1000, tomorrowAt))
	p.SetExpiringTodayFirst(true)

	for i := 0; i < 5; i++ {
		got := p.Pick()
		if got == nil || got.UID != "a" {
			t.Fatalf("第 %d 次应硬选今日最早到期的 a（即使 c 余额高得多），得到 %v", i+1, got)
		}
	}
	// 消费掉 a 的今日桶 10 分（余额 100→90；今日桶 10→0 被移除，最早批次变明天）。
	p.NoteModelCost("a", "m", 10, 1000)
	if got := p.Pick(); got == nil || got.UID != "b" {
		t.Fatalf("a 今日桶耗尽后应切到下一个今日到期号 b，得到 %v", got)
	}
	// 消费掉 b 的今日桶 20 分（余额 100→80）。
	p.NoteModelCost("b", "m", 20, 1000)
	// 今日桶全部耗尽 → 回退普通路由；random=0 命中余额最高的 c（1000 > 90/80）。
	if got := p.Pick(); got == nil || got.UID != "c" {
		t.Fatalf("今日桶烧完后应退回普通加权路由（命中余额最高的 c），得到 %v", got)
	}
}

// TestExpiringTodayFirstTieBreaksByUID 同到期时刻用稳定 UID 排序，不按动态余量抖动。
func TestExpiringTodayFirstTieBreaksByUID(t *testing.T) {
	withNoPickGap(t)
	_, at, _, tomorrowAt := todayBucketsOrSkip(t)
	p := New("")
	for _, uid := range []string{"z", "a"} {
		p.Add(&auth.Auth{UID: uid})
	}
	p.SetCreditsSnapshot("z", todaySnapshot(100, 50, at, 50, tomorrowAt))
	p.SetCreditsSnapshot("a", todaySnapshot(100, 50, at, 50, tomorrowAt))
	p.SetExpiringTodayFirst(true)
	for i := 0; i < 3; i++ {
		if got := p.Pick(); got == nil || got.UID != "a" {
			t.Fatalf("同到期时刻应按 UID 稳定选 a，第 %d 次得到 %v", i+1, got)
		}
	}
}

// TestExpiringTodayFirstIgnoresReserveAndFloor 硬路由按用户批注允许烧穿：
// 保留积分停牌与积分保底对今日到期候选不生效；但关闭硬路由后闸门恢复。
func TestExpiringTodayFirstIgnoresReserveAndFloor(t *testing.T) {
	withNoPickGap(t)
	_, aAt, _, tomorrowAt := todayBucketsOrSkip(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	// a 今日桶 5 分、总余额 5 分：既低于保留积分 10，也低于积分保底 100。
	p.SetCreditsSnapshot("a", todaySnapshot(5, 5, aAt, 0, time.Time{}))
	// b 无今日到期桶、余额充足。
	p.SetCreditsSnapshot("b", todaySnapshot(1000, 0, time.Time{}, 1000, tomorrowAt))
	p.SetReserveCredits(10)
	p.SetCreditFloor(100)
	p.SetModelRateOf(func(realm, model string) string { return "1.0" })
	p.SetExpiringTodayFirst(true)

	if got := p.PickExcludingForModel(nil, "paid-model"); got == nil || got.UID != "a" {
		t.Fatalf("硬路由应忽略保留积分/积分保底，仍选今日到期 a，得到 %v", got)
	}

	// a 冷却后必须让位：禁用/冷却等健康闸门仍生效（不是无脑选 a）。
	p.Cooldown("a", CoolSoft, time.Hour, "test")
	if got := p.PickExcludingForModel(nil, "paid-model"); got == nil || got.UID != "b" {
		t.Fatalf("a 冷却后应让位给 b，得到 %v", got)
	}

	// 关闭硬路由：a 的保留积分/保底闸门恢复，不能再选 a（只应选 b）。
	p2 := New("")
	p2.Add(&auth.Auth{UID: "a"})
	p2.Add(&auth.Auth{UID: "b"})
	p2.SetCreditsSnapshot("a", todaySnapshot(5, 5, aAt, 0, time.Time{}))
	p2.SetCreditsSnapshot("b", todaySnapshot(1000, 0, time.Time{}, 1000, tomorrowAt))
	p2.SetReserveCredits(10)
	p2.SetCreditFloor(100)
	p2.SetModelRateOf(func(realm, model string) string { return "1.0" })
	if got := p2.PickExcludingForModel(nil, "paid-model"); got == nil || got.UID != "b" {
		t.Fatalf("关闭硬路由后 a 应被保留积分/保底挡住，只选 b，得到 %v", got)
	}
}

// TestExpiringTodayFirstSpillsWhenInFlightFull 单号在途上限仍生效：
// 目标号在途满后溢出到下一个今日到期号（对应线上 max_in_flight=6 的溢出语义）。
func TestExpiringTodayFirstSpillsWhenInFlightFull(t *testing.T) {
	withNoPickGap(t)
	_, aAt, bAt, tomorrowAt := todayBucketsOrSkip(t)
	p := New("")
	p.SetMaxInFlight(1)
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	p.SetCreditsSnapshot("a", todaySnapshot(100, 50, aAt, 50, tomorrowAt))
	p.SetCreditsSnapshot("b", todaySnapshot(100, 50, bAt, 50, tomorrowAt))
	p.SetExpiringTodayFirst(true)

	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("在途未满时应选今日最早到期的 a，得到 %v", got)
	}
	if !p.Acquire("a") {
		t.Fatal("a 首个在途名额应可获取")
	}
	if got := p.Pick(); got == nil || got.UID != "b" {
		t.Fatalf("a 在途满后应溢出到下一个今日到期号 b，得到 %v", got)
	}
}

// TestExpiringTodayFirstOffLeavesWeightedRouting 开关关闭时行为保持原样：
// 即使 a 今日到期更早，普通加权仍应命中余额更高的 b。
func TestExpiringTodayFirstOffLeavesWeightedRouting(t *testing.T) {
	withNoPickGap(t)
	_, aAt, bAt, tomorrowAt := todayBucketsOrSkip(t)
	p := New("")
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	p.SetCreditsSnapshot("a", todaySnapshot(100, 100, aAt, 0, time.Time{}))
	p.SetCreditsSnapshot("b", todaySnapshot(1000, 100, bAt, 900, tomorrowAt))

	if got := p.Pick(); got == nil || got.UID != "b" {
		t.Fatalf("开关关闭时应维持加权路由选余额最高的 b，得到 %v", got)
	}
	p.SetExpiringTodayFirst(true)
	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("开启后应硬选今日最早到期的 a，得到 %v", got)
	}
}

// TestExpiringTodayFirstFallsBackWithoutTodayBucket 没有任何今日到期桶时直接回退普通路由。
func TestExpiringTodayFirstFallsBackWithoutTodayBucket(t *testing.T) {
	withNoPickGap(t)
	_, _, _, tomorrowAt := todayBucketsOrSkip(t)
	p := New("")
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "small"})
	p.Add(&auth.Auth{UID: "big"})
	p.SetCreditsSnapshot("small", todaySnapshot(100, 0, time.Time{}, 100, tomorrowAt))
	p.SetCreditsSnapshot("big", todaySnapshot(1000, 0, time.Time{}, 1000, tomorrowAt))
	p.SetExpiringTodayFirst(true)
	for i := 0; i < 5; i++ {
		if got := p.Pick(); got == nil || got.UID != "big" {
			t.Fatalf("无今日到期桶时应回退普通加权路由选 big，第 %d 次得到 %v", i+1, got)
		}
	}
}

// TestNoteModelCostTokenlessDeductsBalanceAndExpiryBucket 3D 等 tokens=0 的实扣也要
// 扣本地余额与到期桶：否则今日到期硬路由最长 5 分钟仍认为今日桶没烧完而打在同一号上。
func TestNoteModelCostTokenlessDeductsBalanceAndExpiryBucket(t *testing.T) {
	_, todayAt, _, tomorrowAt := todayBucketsOrSkip(t)
	p := New("")
	p.Add(&auth.Auth{UID: "u"})
	p.SetCreditsSnapshot("u", todaySnapshot(100, 30, todayAt, 70, tomorrowAt))

	// 扣 40：今日桶 30 先归零，剩余 10 从明日桶扣（70→60）。
	p.NoteModelCost("u", "hy-3d", 40, 0)

	p.mu.RLock()
	e := p.byUID["u"]
	credits := e.credits
	earliestRemaining := e.creditsEarliestRemaining
	buckets := append([]ExpiryBucket(nil), e.expiryBuckets...)
	p.mu.RUnlock()
	if credits != 60 {
		t.Fatalf("tokens=0 实扣应扣余额：credits=%d want 60", credits)
	}
	if earliestRemaining != 60 || len(buckets) != 1 || buckets[0].Remain != 60 {
		t.Fatalf("tokens=0 实扣应按 FEFO 扣桶：earliest=%d buckets=%+v", earliestRemaining, buckets)
	}
}

// windowBucketsOrSkip 给多日到期窗口测试造时间戳：todayAt 落在 CST 今天、其余依次
// +24h/+48h/+72h（CST 无夏令时，固定偏移下 Add(24h) 恒进一个自然日）。
// 靠近 CST 零点时 todayAt 会跨日，跳过避免 flake。
func windowBucketsOrSkip(t *testing.T) (now, todayAt, tomorrowAt, day2At, day3At time.Time) {
	t.Helper()
	now = time.Now()
	todayAt = now.Add(2 * time.Minute)
	tomorrowAt = now.Add(24 * time.Hour)
	day2At = now.Add(48 * time.Hour)
	day3At = now.Add(72 * time.Hour)
	if cst.Day(todayAt) != cst.Day(now) {
		t.Skip("测试接近 CST 零点，今日到期窗口不足，跳过")
	}
	return
}

func bucketAt(at time.Time, remain int64) ExpiryBucket {
	return ExpiryBucket{Date: cst.Day(at), ExpireAt: at, Remain: remain}
}

func expiringSnapshot(total int64, buckets ...ExpiryBucket) CreditsSnapshot {
	s := CreditsSnapshot{Remain: total, Total: total}
	for _, b := range buckets {
		if b.Remain > 0 {
			s.ExpiryBuckets = append(s.ExpiryBuckets, b)
		}
	}
	return s
}

// TestExpiringFirstDaysRoutesAcrossWindow：窗口 > 1 时硬路由按「窗口内最早到期」跨账号
// FEFO——今日桶 → 明日桶 → 后天桶依次烧完，全部窗口桶耗尽后才回退普通加权路由。
func TestExpiringFirstDaysRoutesAcrossWindow(t *testing.T) {
	withNoPickGap(t)
	now, todayAt, tomorrowAt, day2At, _ := windowBucketsOrSkip(t)
	farAt := now.Add(10 * 24 * time.Hour)
	p := New("")
	p.SetRandomSource(func(n int64) int64 { return 0 })
	for _, uid := range []string{"a", "b", "c", "big"} {
		p.Add(&auth.Auth{UID: uid})
	}
	p.SetCreditsSnapshot("a", expiringSnapshot(100, bucketAt(todayAt, 10), bucketAt(farAt, 90)))
	p.SetCreditsSnapshot("b", expiringSnapshot(100, bucketAt(tomorrowAt, 20), bucketAt(farAt, 80)))
	p.SetCreditsSnapshot("c", expiringSnapshot(1000, bucketAt(day2At, 30), bucketAt(farAt, 970)))
	p.SetCreditsSnapshot("big", expiringSnapshot(10000))
	p.SetExpiringFirst(true, 3)
	if got := p.ExpiringFirstDays(); got != 3 {
		t.Fatalf("ExpiringFirstDays=%d want 3", got)
	}

	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("应先选今日到期的 a（即使 big 余额高得多），得到 %v", got)
	}
	p.NoteModelCost("a", "m", 10, 1000) // 今日桶耗尽，a 窗口内最早剩明天 90（窗口外）
	if got := p.Pick(); got == nil || got.UID != "b" {
		t.Fatalf("a 今日桶耗尽后应切到明日到期的 b，得到 %v", got)
	}
	p.NoteModelCost("b", "m", 20, 1000) // b 明日桶耗尽
	if got := p.Pick(); got == nil || got.UID != "c" {
		t.Fatalf("b 明日桶耗尽后应切到后天到期的 c，得到 %v", got)
	}
	p.NoteModelCost("c", "m", 30, 1000) // c 后天桶耗尽
	if got := p.Pick(); got == nil || got.UID != "big" {
		t.Fatalf("窗口内桶全部烧完后应回退普通加权路由命中 big，得到 %v", got)
	}
}

// TestExpiringFirstDaysWindowBoundary：窗口天数按「含今天的 CST 自然日」精确切边界：
// days=2 覆盖今日+明日，days=3 覆盖到后天，days=7 覆盖到第 7 天；窗口外的桶不触发硬路由，
// 越界天数夹紧到 1..7。estimated 桶与普通桶同口径纳入。
func TestExpiringFirstDaysWindowBoundary(t *testing.T) {
	withNoPickGap(t)
	_, _, tomorrowAt, day2At, day3At := windowBucketsOrSkip(t)
	p := New("")
	p.SetRandomSource(func(n int64) int64 { return 0 })
	for _, uid := range []string{"tom", "d2", "d3", "big"} {
		p.Add(&auth.Auth{UID: uid})
	}
	tomBucket := bucketAt(tomorrowAt, 10)
	tomBucket.Estimated = true // 推算桶照常纳入（与今日口径一致）
	p.SetCreditsSnapshot("tom", expiringSnapshot(100, tomBucket))
	p.SetCreditsSnapshot("d2", expiringSnapshot(100, bucketAt(day2At, 10)))
	p.SetCreditsSnapshot("d3", expiringSnapshot(100, bucketAt(day3At, 10)))
	p.SetCreditsSnapshot("big", expiringSnapshot(10000))

	p.SetExpiringFirst(true, 1) // 今天没有桶：回退普通加权，命中余额最高的 big
	if got := p.Pick(); got == nil || got.UID != "big" {
		t.Fatalf("days=1 且无今日桶时应回退普通路由选 big，得到 %v", got)
	}
	p.SetExpiringFirst(true, 2) // 明日进入窗口
	if got := p.Pick(); got == nil || got.UID != "tom" {
		t.Fatalf("days=2 应选中明日到期的 tom，得到 %v", got)
	}
	p.NoteModelCost("tom", "m", 10, 1000)
	if got := p.Pick(); got == nil || got.UID != "big" {
		t.Fatalf("days=2 不应命中后天的 d2，应回退普通路由选 big，得到 %v", got)
	}
	p.SetExpiringFirst(true, 3) // 后天进入窗口
	if got := p.Pick(); got == nil || got.UID != "d2" {
		t.Fatalf("days=3 应选中后天到期的 d2，得到 %v", got)
	}
	p.NoteModelCost("d2", "m", 10, 1000)
	if got := p.Pick(); got == nil || got.UID != "big" {
		t.Fatalf("days=3 不应命中第 3 天的 d3，应回退普通路由选 big，得到 %v", got)
	}
	p.SetExpiringFirst(true, 7) // 第 3 天在 7 日窗口内
	if got := p.Pick(); got == nil || got.UID != "d3" {
		t.Fatalf("days=7 应选中第 3 天到期的 d3，得到 %v", got)
	}
	p.NoteModelCost("d3", "m", 10, 1000)
	if got := p.Pick(); got == nil || got.UID != "big" {
		t.Fatalf("窗口内桶耗尽后应回退普通路由选 big，得到 %v", got)
	}

	// 夹紧：0/负数 → 1，>7 → 7，关闭 → 0。
	p.SetExpiringFirst(true, 0)
	if got := p.ExpiringFirstDays(); got != 1 {
		t.Fatalf("days=0 应夹紧为 1，得到 %d", got)
	}
	p.SetExpiringFirst(true, 99)
	if got := p.ExpiringFirstDays(); got != 7 {
		t.Fatalf("days=99 应夹紧为 7，得到 %d", got)
	}
	p.SetExpiringFirst(false, 5)
	if got := p.ExpiringFirstDays(); got != 0 {
		t.Fatalf("关闭时 ExpiringFirstDays 应为 0，得到 %d", got)
	}
}

// TestExpiringFirstDaysIgnoresReserveAndFloorInWindow：多日窗口内同样允许烧穿保留积分/
// 积分保底；窗口外的桶（days=1 时的明日桶）不触发硬路由，闸门恢复。
func TestExpiringFirstDaysIgnoresReserveAndFloorInWindow(t *testing.T) {
	withNoPickGap(t)
	_, _, tomorrowAt, _, _ := windowBucketsOrSkip(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	p.SetCreditsSnapshot("a", expiringSnapshot(5, bucketAt(tomorrowAt, 5))) // 余额 5：低于保留 10 与保底 100
	p.SetCreditsSnapshot("b", expiringSnapshot(1000))
	p.SetReserveCredits(10)
	p.SetCreditFloor(100)
	p.SetModelRateOf(func(realm, model string) string { return "1.0" })
	p.SetExpiringFirst(true, 2)

	if got := p.PickExcludingForModel(nil, "paid-model"); got == nil || got.UID != "a" {
		t.Fatalf("days=2 硬路由应忽略保留积分/积分保底选明日到期的 a，得到 %v", got)
	}
	p.SetExpiringFirst(true, 1) // 明日桶不在今日窗口内：a 被闸门挡住，只选 b
	if got := p.PickExcludingForModel(nil, "paid-model"); got == nil || got.UID != "b" {
		t.Fatalf("days=1 时 a 的明日桶不触发硬路由，应被保留积分/保底挡住而选 b，得到 %v", got)
	}
}

// TestExpiringFirstDaysUsesEarliestFieldsWithoutBuckets：旧状态/无 buckets 时回落
// creditsEarliestExpiry/creditsEarliestRemaining，同样按窗口自然日判断。
func TestExpiringFirstDaysUsesEarliestFieldsWithoutBuckets(t *testing.T) {
	withNoPickGap(t)
	now := time.Now()
	tomorrowAt := now.Add(24 * time.Hour)
	if cst.Day(now.Add(2*time.Minute)) != cst.Day(now) {
		t.Skip("测试接近 CST 零点，跳过")
	}
	p := New("")
	p.SetRandomSource(func(n int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "u"})
	p.Add(&auth.Auth{UID: "big"})
	p.SetCreditsDetailed("u", 100, 100, 0, tomorrowAt, 50) // 无 buckets；expiring=0 避免快过期加权干扰普通路由对照
	p.SetCreditsSnapshot("big", expiringSnapshot(10000))

	p.SetExpiringFirst(true, 1)
	if got := p.Pick(); got == nil || got.UID != "big" {
		t.Fatalf("days=1 时无 buckets 的明日最早批次不应触发硬路由，应选 big，得到 %v", got)
	}
	p.SetExpiringFirst(true, 2)
	if got := p.Pick(); got == nil || got.UID != "u" {
		t.Fatalf("days=2 时应按回落最早批次字段选中 u，得到 %v", got)
	}
}

// TestHasExpiringFirstCandidate：handler 用来判断「本次是否真的会走硬路由」的只读检测
// 必须与 pickCost 的候选收集同口径：窗口边界、保留积分忽略、在途/健康门禁都一致。
func TestHasExpiringFirstCandidate(t *testing.T) {
	withNoPickGap(t)
	_, _, tomorrowAt, day2At, _ := windowBucketsOrSkip(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.Add(&auth.Auth{UID: "b"})
	p.SetCreditsSnapshot("a", expiringSnapshot(5, bucketAt(tomorrowAt, 5))) // 余额 5 低于保留线 10
	p.SetCreditsSnapshot("b", expiringSnapshot(1000, bucketAt(day2At, 10)))
	p.SetReserveCredits(10)

	if p.HasExpiringFirstCandidate("", "") {
		t.Fatal("开关关闭时不应报告硬路由候选")
	}
	p.SetExpiringFirst(true, 1)
	if p.HasExpiringFirstCandidate("", "") {
		t.Fatal("days=1 且无今日桶时不应报告候选")
	}
	p.SetExpiringFirst(true, 2)
	if !p.HasExpiringFirstCandidate("", "") {
		t.Fatal("days=2 时 a 的明日桶应命中候选（保留积分忽略）")
	}

	// 在途满：唯一候选 a 被排除，b 的第 2 天桶在 days=2 窗口外 → 无候选。
	p.SetMaxInFlight(1)
	if !p.Acquire("a") {
		t.Fatal("a 首个在途名额应可获取")
	}
	if p.HasExpiringFirstCandidate("", "") {
		t.Fatal("a 在途满且 b 窗口外时不应报告候选")
	}
	p.Release("a")

	// a 冷却后不可选；把窗口开到 3 天让 b 的桶进入窗口 → 又有候选。
	p.Cooldown("a", CoolSoft, time.Hour, "test")
	if p.HasExpiringFirstCandidate("", "") {
		t.Fatal("a 冷却且 days=2 时不应报告候选")
	}
	p.SetExpiringFirst(true, 3)
	if !p.HasExpiringFirstCandidate("", "") {
		t.Fatal("days=3 时 b 的第 2 天桶应命中候选")
	}
}
