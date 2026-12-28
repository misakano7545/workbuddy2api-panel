package pool

import (
	"math"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
)

// demandTestNow 返回当前时间；临近 CST 零点时跳过（自然日差在测试中途翻篇会 flake）。
func demandTestNow(t *testing.T) time.Time {
	t.Helper()
	now := time.Now()
	nowCST := now.In(cst.Loc)
	next := time.Date(nowCST.Year(), nowCST.Month(), nowCST.Day()+1, 0, 0, 0, 0, cst.Loc)
	if next.Sub(nowCST) < time.Minute {
		t.Skip("测试临近 CST 零点，跳过")
	}
	return now
}

func l2TestBucket(now time.Time, remain int64, days int) ExpiryBucket {
	at := now.AddDate(0, 0, days)
	if days == 0 {
		at = now.Add(2 * time.Hour) // 今天但仍在 now 之后，避免被「已过期」判掉
	}
	return ExpiryBucket{Date: cst.Day(at), ExpireAt: at, Remain: remain}
}

func l2TestSnapshot(credits int64, buckets ...ExpiryBucket) CreditsSnapshot {
	return CreditsSnapshot{Remain: credits, Total: credits, ExpiryBuckets: buckets}
}

// TestExpiringDailyDemandFormula 口径与面板「积分到期提醒」一致：
// D = ceil(窗口内最早到期批的 Remain ÷ max(1, 距到期自然日数))（积分/天）。
func TestExpiringDailyDemandFormula(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, cst.Loc)
	const window = 168 * time.Hour
	mk := func(remain int64, days int) ExpiryBucket {
		at := now.AddDate(0, 0, days)
		if days == 0 {
			at = now.Add(2 * time.Hour)
		}
		return ExpiryBucket{Date: cst.Day(at), ExpireAt: at, Remain: remain}
	}
	cases := []struct {
		name string
		e    *entry
		want float64
	}{
		{"today ceil→max(1,0)=1", &entry{expiryBuckets: []ExpiryBucket{mk(10, 0)}}, 10},
		{"tomorrow", &entry{expiryBuckets: []ExpiryBucket{mk(10, 1)}}, 10},
		{"3 days ceil", &entry{expiryBuckets: []ExpiryBucket{mk(10, 3)}}, 4}, // ceil(10/3)=4
		{"7 days ceil", &entry{expiryBuckets: []ExpiryBucket{mk(10, 7)}}, 2}, // ceil(10/7)=2
		{"outside window → 0", &entry{expiryBuckets: []ExpiryBucket{mk(10, 8)}}, 0},
		{"no bucket → 0", &entry{}, 0},
		{"later big bucket ignored", &entry{expiryBuckets: []ExpiryBucket{mk(2, 1), mk(100, 2)}}, 2},
		{"legacy fallback", &entry{creditsEarliestRemaining: 9, creditsEarliestExpiry: now.AddDate(0, 0, 1)}, 9},
		{"expired bucket → 0", &entry{expiryBuckets: []ExpiryBucket{{Date: cst.Day(now), ExpireAt: now.Add(-time.Minute), Remain: 10}}}, 0},
	}
	for _, tc := range cases {
		if got := expiringDailyDemand(tc.e, now, window); got != tc.want {
			t.Errorf("%s: expiringDailyDemand=%v want %v", tc.name, got, tc.want)
		}
	}
	if got := expiringDailyDemand(&entry{expiryBuckets: []ExpiryBucket{mk(10, 1)}}, now, 0); got != 0 {
		t.Errorf("window=0 应返回 0，得到 %v", got)
	}
	if got := expiringDailyDemand(nil, now, window); got != 0 {
		t.Errorf("nil entry 应返回 0，得到 %v", got)
	}
}

// TestLayer2BoostUsesMaxOfAmountAndTime：第二层不是只看 D/R，也不是旧只看时间；
// 金额维度 u1 与时间维度 u2 取 max，且同一 D 的号会被到期时间区分。
func TestLayer2BoostUsesMaxOfAmountAndTime(t *testing.T) {
	now := demandTestNow(t)
	const window = 168 * time.Hour
	p := New("")
	for _, uid := range []string{"high", "today6", "week42"} {
		p.Add(&auth.Auth{UID: uid})
	}
	p.SetPreferExpiring(true, window)
	p.SetCreditsSnapshot("high", l2TestSnapshot(1000, l2TestBucket(now, 1000, 0)))
	p.SetCreditsSnapshot("today6", l2TestSnapshot(6, l2TestBucket(now, 6, 0)))
	p.SetCreditsSnapshot("week42", l2TestSnapshot(42, l2TestBucket(now, 42, 7)))

	p.mu.Lock()
	defer p.mu.Unlock()
	// 同样 D=6：今天到期 6 分 vs 7 天后到期 42 分（42/7=6）。
	for _, uid := range []string{"today6", "week42"} {
		if d := expiringDailyDemand(p.byUID[uid], now, window); d != 6 {
			t.Fatalf("%s D=%v want 6", uid, d)
		}
	}
	rmax := layer2RMaxOf([]*entry{p.byUID["high"], p.byUID["today6"], p.byUID["week42"]}, now, window)
	if rmax != 1000 {
		t.Fatalf("层2 Rmax=%v want 1000", rmax)
	}
	uHigh := p.layer2Boost(p.byUID["high"], now, rmax)
	uToday := p.layer2Boost(p.byUID["today6"], now, rmax)
	uWeek := p.layer2Boost(p.byUID["week42"], now, rmax)
	if math.Abs(uHigh-expiringUrgencyMax) > 1e-9 {
		t.Fatalf("high 应约 20 倍，得到 %v", uHigh)
	}
	if !(uToday > uWeek) {
		t.Fatalf("同 D 时今天到期应高于 7 天后到期: today=%v week=%v", uToday, uWeek)
	}
	if uWeek <= expiringUrgencyMin {
		t.Fatalf("week42 金额维度应高于时间下限，得到 %v", uWeek)
	}
	for _, u := range []float64{uHigh, uToday, uWeek} {
		if u < 1 || u > expiringUrgencyMax {
			t.Fatalf("倍率越界: %v", u)
		}
	}
}

// TestLayer2ZeroRemainingNoBoost：今日已用 >= D 时倍率固定 1，时间维度也不能把它抬回来。
func TestLayer2ZeroRemainingNoBoost(t *testing.T) {
	now := demandTestNow(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.SetPreferExpiring(true, 168*time.Hour)
	p.SetCreditsSnapshot("a", l2TestSnapshot(10, l2TestBucket(now, 10, 0)))
	p.mu.Lock()
	e := p.byUID["a"]
	e.dailyDay = cst.Day(now)
	e.dailySpent = 10 // 今日已用 == D=10
	p.mu.Unlock()
	if got := p.layer2Boost(e, now, 100); got != 1 {
		t.Fatalf("R=0 倍率必须为 1，得到 %v", got)
	}
}

// TestLayer2WeightFallbackOffAndNoLower：关闭 prefer_expiring 权重与普通一致；
// 开启且 R>0 时取 max(normal, 降权权重×u)，不会低于基线。
func TestLayer2WeightFallbackOffAndNoLower(t *testing.T) {
	now := demandTestNow(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.SetCreditsSnapshot("a", l2TestSnapshot(100, l2TestBucket(now, 100, 1)))
	base := 0.0
	p.mu.RLock()
	e := p.byUID["a"]
	e.lastUsed = now
	base = p.weightOfScaled(e, 100, now, 1, 0)
	p.mu.RUnlock()
	p.SetPreferExpiring(false, 168*time.Hour)
	p.mu.RLock()
	off := p.routingWeightOfWithLayer2(e, 100, now, 0, 100)
	p.mu.RUnlock()
	p.SetPreferExpiring(true, 168*time.Hour)
	p.mu.RLock()
	on := p.routingWeightOfWithLayer2(e, 100, now, 0, 100)
	p.mu.RUnlock()
	if off != base {
		t.Fatalf("关闭第二层后权重应等于普通权重: off=%v base=%v", off, base)
	}
	if on < base {
		t.Fatalf("开启第二层不得低于普通基线: on=%v base=%v", on, base)
	}
	if on <= base {
		t.Fatalf("开启第二层且 R>0 应高于基线: on=%v base=%v", on, base)
	}
}

// TestWeightedAvailableUIDsUseLayer2：新会话粘性分配的虚拟实例数也使用新 max 公式。
func TestWeightedAvailableUIDsUseLayer2(t *testing.T) {
	now := demandTestNow(t)
	p := New("")
	for _, uid := range []string{"high", "today6", "week42"} {
		p.Add(&auth.Auth{UID: uid})
	}
	p.SetPreferExpiring(true, 168*time.Hour)
	p.SetCreditsSnapshot("high", l2TestSnapshot(1000, l2TestBucket(now, 1000, 0)))
	p.SetCreditsSnapshot("today6", l2TestSnapshot(6, l2TestBucket(now, 6, 0)))
	p.SetCreditsSnapshot("week42", l2TestSnapshot(42, l2TestBucket(now, 42, 7)))
	count := map[string]int{}
	for _, uid := range p.WeightedAvailableUIDsForModelRealm("", "") {
		count[uid]++
	}
	if count["high"] != 20 {
		t.Fatalf("high 应有 20 个虚拟实例，得到 %d", count["high"])
	}
	if count["today6"] <= count["week42"] {
		t.Fatalf("同 D 时今天到期应比 7 天后更多实例: today=%d week=%d", count["today6"], count["week42"])
	}
}
