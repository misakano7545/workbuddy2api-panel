package pool

import (
	"math"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
)

// 到期积分选号的两层逻辑（issue #435）。
//
// 第一层（硬路由，expiring_today_first）：
//   - 在 expiring_first_days 的 CST 自然日窗口内，把每批到期积分按
//     「剩余 ÷ 距今天数（今天按 1 天，向上取整）」摊成每天必须烧掉的量；
//   - S = 窗口内所有批次剩余之和；U = 上面每天量的总和；
//   - S >= expiring_first_min_total 才有资格入场；
//   - 选中后锁定目标，直到窗口内 S=0 或目标不可用才换下一个（H 只做入场门槛）；
//   - 硬路由优先于普通规则，允许烧穿保留/积分保底/媒体保留线，但健康、冷却、
//     在途、模型可用、当日预算仍需满足；
//   - 接入顺序：先在候选循环里按「健康/模型/在途/当日预算/域/exclusive」过滤并
//     计算 S/U（只对保留/保底/媒体保留线豁免），候选合格后硬路由在
//     priority/costTier/share/strategy/weighted 之前直接返回；普通路径再应用
//     保留/保底/媒体等规则。
//
// 第二层（软轮转，prefer_expiring）：
//   - 沿用 expiring_soon 快过期窗口与面板「日均需耗」口径
//     D = ceil(最早未来到期批剩余 ÷ max(1, 距该批自然日数))；
//   - R = max(0, D - 今日已用)；R==0 的号倍率 1（今日达标，回到普通权重）；
//   - R>0 时倍率取两个维度的较大值：
//       金额维度 u1 = 1.5 + 18.5 * sqrt(R / 候选最大R)
//       时间维度 u2 = 1.5 + 18.5 * (1 - sqrt(距最早到期 / expiring_soon窗口))
//     u = max(u1, u2)，上限 20；不叠乘；
//   - 仍用 max(normal, 余额项降为 0.2 的权重 * u) 组合，保证只加不减；
//   - 只在普通加权路径生效，不覆盖优先级/成本分层/占比/策略/粘性；
//   - 加权组合公式固定为 max(normal, weightOfScaled(creditScale=0.2) × u)：
//     weightOfScaled = (1 + 10 × creditScale × min(credits, maxCredits)/maxCredits
//                      + 闲置补偿) × 延迟因子。creditScale=0.2 只缩放 credits 项，
//     不是把整个权重乘 0.2。
//
// 已知口径限制（有意保留，不是实现遗漏）：
//   - 第二层 D 严格复用面板「日均需耗」口径，只看窗口内最早未来到期批；不汇总
//     后续批次。第一层窗口最大 7 天，而 expiring_soon 默认 30 天，因此 7～30 天
//     之间后到的大额批次不会进入第一层，也可能不进入第二层 D；这是当前方案的
//     跨批覆盖缺口，若将来要覆盖需同时改面板口径/第二层公式，不能只改一处。
//
// 本文件只负责统计、倍率与硬路由候选排序，接入点见 pick.go / realm.go。

// expiringFirstStats 第一层硬路由窗口统计。
type expiringFirstStats struct {
	total    float64   // S：窗口内到期积分总额
	urgency  float64   // U：按天拆分的日均需耗总和（向上取整后加总）
	earliest time.Time // 窗口内最早到期时刻，用于 U 平手时的稳定排序
}

// expiringFirstCandidate 第一层候选及统计（pickCost 收集）。
type expiringFirstCandidate struct {
	e     *entry
	stats expiringFirstStats
}

// cstDayDiff 返回两个 CST 自然日字符串（"2006-01-02"）之间相差的天数：to - from。
// 解析失败回落 0（调用方会夹到 ≥1，避免除零）。口径对齐面板 expDayDiff。
func cstDayDiff(from, to string) int {
	f, err := time.ParseInLocation("2006-01-02", from, cst.Loc)
	if err != nil {
		return 0
	}
	t, err := time.ParseInLocation("2006-01-02", to, cst.Loc)
	if err != nil {
		return 0
	}
	return int(t.Sub(f).Hours() / 24)
}

// expiryBatch 是一个未来到期批次的最小读取快照。
type expiryBatch struct {
	remain int64
	date   string
	at     time.Time
}

// earliestFutureExpiry 返回账号最早的一批有效未来到期积分。
// 优先读 expiryBuckets（与面板同源）；只有旧状态完全没有 buckets 时才回退
// creditsEarliest*（与 expiringDeadlineWithin 同口径，避免陈旧旧字段与已有 buckets 打架）。
// 调用方须已持 p.mu（只读 entry 字段）。
func earliestFutureExpiry(e *entry, now time.Time) (expiryBatch, bool) {
	if e == nil {
		return expiryBatch{}, false
	}
	if len(e.expiryBuckets) > 0 {
		var best expiryBatch
		found := false
		for i := range e.expiryBuckets {
			b := &e.expiryBuckets[i]
			if b.Remain <= 0 || !b.ExpireAt.After(now) {
				continue
			}
			if !found || b.ExpireAt.Before(best.at) {
				date := b.Date
				if date == "" {
					date = cst.Day(b.ExpireAt)
				}
				best = expiryBatch{remain: b.Remain, date: date, at: b.ExpireAt}
				found = true
			}
		}
		return best, found
	}
	if e.creditsEarliestRemaining > 0 && e.creditsEarliestExpiry.After(now) {
		return expiryBatch{
			remain: e.creditsEarliestRemaining,
			date:   cst.Day(e.creditsEarliestExpiry),
			at:     e.creditsEarliestExpiry,
		}, true
	}
	return expiryBatch{}, false
}

// expiringDailyDemand 计算账号的日均到期需求 D（积分/天）。
//
// 只取 expiring_soon 窗口内**最早到期**的一批（与面板「日均需耗」同口径）：
//
//	D = ceil(Remain / max(1, 距到期自然日差))
//
// 没有有效批次、批次在窗口外、窗口 <= 0 或账号为 nil 时返回 0（不参与第二层）。
// 调用方须已持 p.mu（只读 entry 字段）。
func expiringDailyDemand(e *entry, now time.Time, window time.Duration) float64 {
	if e == nil || window <= 0 {
		return 0
	}
	b, ok := earliestFutureExpiry(e, now)
	if !ok {
		return 0
	}
	if b.at.Sub(now) > window {
		return 0
	}
	days := cstDayDiff(cst.Day(now), b.date)
	if days < 1 {
		days = 1
	}
	return math.Ceil(float64(b.remain) / float64(days))
}

// layer2Remaining 返回第二层的今日剩余日均额度 R = max(0, D - 今日已用)。
// 不在 expiring_soon 窗口内、无未来批次或窗口关闭时返回 0（不参与加成）。
func layer2Remaining(e *entry, now time.Time, window time.Duration) float64 {
	d := expiringDailyDemand(e, now, window)
	if d <= 0 {
		return 0
	}
	r := d - e.dailySpentOn(cst.Day(now))
	if r <= 0 {
		return 0
	}
	return r
}

// layer2TimeUrgency 第二层时间维度倍率（沿用旧 prefer_expiring 的 sqrt 形状）。
// 最早到期越接近，倍率越高（窗口边缘 1.5 → 临近到期 20）。
func layer2TimeUrgency(e *entry, now time.Time, window time.Duration) float64 {
	if e == nil || window <= 0 {
		return 1
	}
	b, ok := earliestFutureExpiry(e, now)
	if !ok {
		return 1
	}
	remain := b.at.Sub(now)
	if remain <= 0 {
		return 1
	}
	if remain >= window {
		return expiringUrgencyMin
	}
	frac := math.Sqrt(float64(remain) / float64(window))
	u := expiringUrgencyMin + (expiringUrgencyMax-expiringUrgencyMin)*(1-frac)
	if u < 1 {
		return 1
	}
	if u > expiringUrgencyMax {
		return expiringUrgencyMax
	}
	return u
}

// layer2Boost 返回第二层最终倍率 u = max(金额维度, 时间维度)。
// R==0（今日已达标/不在窗口/无 D）返回 1，不加成。调用方须已持锁。
func (p *Pool) layer2Boost(e *entry, now time.Time, rmax float64) float64 {
	if e == nil || p.expiringWindow <= 0 || rmax <= 0 {
		return 1
	}
	r := layer2Remaining(e, now, p.expiringWindow)
	if r <= 0 {
		return 1
	}
	u1 := expiringUrgencyMin + (expiringUrgencyMax-expiringUrgencyMin)*math.Sqrt(r/rmax)
	u2 := layer2TimeUrgency(e, now, p.expiringWindow)
	u := math.Max(u1, u2)
	if u < 1 {
		return 1
	}
	if u > expiringUrgencyMax {
		return expiringUrgencyMax
	}
	return u
}

// layer2RMaxOf 统计候选集里最大的今日剩余日均额度（只考虑当前窗口内 R>0 的账号）。
func layer2RMaxOf(entries []*entry, now time.Time, window time.Duration) float64 {
	if window <= 0 {
		return 0
	}
	var maxR float64
	for _, e := range entries {
		if e == nil {
			continue
		}
		if r := layer2Remaining(e, now, window); r > maxR {
			maxR = r
		}
	}
	return maxR
}

// expiringFirstStatsFor 计算账号在硬路由窗口 days（含今天的 CST 自然日）内的 S/U/最早到期。
// 窗口内没有剩余批次时 ok=false。调用方须已持锁（只读 entry 字段）。
func expiringFirstStatsFor(e *entry, now time.Time, days int) (expiringFirstStats, bool) {
	if e == nil {
		return expiringFirstStats{}, false
	}
	days = clampExpiringFirstDays(days)
	nowCST := now.In(cst.Loc)
	firstDay := cst.Day(nowCST)
	lastDay := cst.Day(nowCST.AddDate(0, 0, days-1))
	var st expiringFirstStats
	add := func(remain int64, at time.Time, date string) {
		if remain <= 0 || !at.After(now) {
			return
		}
		if date == "" {
			date = cst.Day(at)
		}
		if date < firstDay || date > lastDay {
			return
		}
		daysTo := cstDayDiff(firstDay, date)
		if daysTo < 1 {
			daysTo = 1
		}
		st.total += float64(remain)
		st.urgency += math.Ceil(float64(remain) / float64(daysTo))
		if st.earliest.IsZero() || at.Before(st.earliest) {
			st.earliest = at
		}
	}
	if len(e.expiryBuckets) > 0 {
		for i := range e.expiryBuckets {
			b := &e.expiryBuckets[i]
			add(b.Remain, b.ExpireAt, b.Date)
		}
	} else {
		add(e.creditsEarliestRemaining, e.creditsEarliestExpiry, "")
	}
	if st.total <= 0 {
		return expiringFirstStats{}, false
	}
	return st, true
}

// expiringFirstLockRetains 判断已锁定的目标是否仍保留全局锁。规则与
// expiringFirstCandidateFor 基本一致，但忽略 inFlightFull：在途满只是本次请求
// 临时换替补，不能改写全局锁；健康/模型/当日预算/域/exclusive 仍会释放锁。
// 调用方须已持 p.mu（读锁或写锁）。
func (p *Pool) expiringFirstLockRetains(e *entry, now time.Time, days int, reqModel, realm string) bool {
	if e == nil {
		return false
	}
	if realm != "" && e.a.Realm() != realm {
		return false
	}
	if e.exactCredits() <= 0 {
		return false
	}
	if _, ok := expiringFirstStatsFor(e, now, days); !ok {
		return false
	}
	if !p.selectableIgnoringBalanceForLock(e, now, reqModel) {
		return false
	}
	if p.exclusiveBlockedForRealmModel(e, reqModel, realm) {
		return false
	}
	return true
}

// expiringFirstCandidateFor 判断账号对当前请求是否为第一层候选，并返回统计。
// lockedUID 是当前锁定的目标（其 S<H 时仍可继续服务，直到 S=0 或不可用）；
// 其它账号必须满足 S >= p.expiringFirstMinTotal。
// tried 不在这里判断：锁定目标被本次重试跳过是请求级状态，不应释放全局锁。
func (p *Pool) expiringFirstCandidateFor(e *entry, now time.Time, days int, lockedUID, reqModel, realm string) (expiringFirstStats, bool) {
	if e == nil {
		return expiringFirstStats{}, false
	}
	if realm != "" && e.a.Realm() != realm {
		return expiringFirstStats{}, false
	}
	if e.exactCredits() <= 0 {
		return expiringFirstStats{}, false
	}
	st, ok := expiringFirstStatsFor(e, now, days)
	if !ok {
		return expiringFirstStats{}, false
	}
	if e.a.UID != lockedUID && st.total < p.expiringFirstMinTotal {
		return expiringFirstStats{}, false
	}
	if !p.selectableIgnoringBalance(e, now, reqModel) {
		return expiringFirstStats{}, false
	}
	if p.exclusiveBlockedForRealmModel(e, reqModel, realm) {
		return expiringFirstStats{}, false
	}
	return st, true
}

// expiringFirstBetter 硬路由候选排序：U 高优先；U 相同按最早到期；再按 UID 稳定兜底。
func expiringFirstBetter(a, b expiringFirstCandidate) bool {
	if a.stats.urgency != b.stats.urgency {
		return a.stats.urgency > b.stats.urgency
	}
	if !a.stats.earliest.Equal(b.stats.earliest) {
		return a.stats.earliest.Before(b.stats.earliest)
	}
	return a.e.a.UID < b.e.a.UID
}

// expiringFirstLockKey 锁定目标按 (realm, 模型) 隔离：不同域/模型的候选集不同，
// 不能互相抢占同一个目标。锁是运行态，不落 state.json，配置是事实源。
func expiringFirstLockKey(reqModel, realm string) string {
	return realm + "\x1f" + reqModel
}

// pickExpiringFirstLocked 在候选里执行第一层目标选择/锁定（调用方已持写锁）。
// lockStillEligible=true 但锁定目标不在 cands 时（本次 tried 排除或在途满），
// 返回当前最优替补但绝不覆盖全局锁；只有目标账号级不保留时才改锁。
func (p *Pool) pickExpiringFirstLocked(cands []expiringFirstCandidate, now time.Time, days int, reqModel, realm, lockedUID string, lockStillEligible bool) *entry {
	key := expiringFirstLockKey(reqModel, realm)
	if p.expiringFirstLocks == nil {
		p.expiringFirstLocks = map[string]string{}
	}
	if len(cands) == 0 {
		if !lockStillEligible {
			delete(p.expiringFirstLocks, key)
		}
		return nil
	}
	best := cands[0]
	for i := 1; i < len(cands); i++ {
		if expiringFirstBetter(cands[i], best) {
			best = cands[i]
		}
	}
	if lockStillEligible && lockedUID != "" {
		for i := range cands {
			if cands[i].e.a.UID == lockedUID {
				return cands[i].e
			}
		}
		// 锁定目标仍全局有效，但被本次请求的 tried 排除了：本次临时选最优替补，
		// 不覆盖全局锁，避免一次重试把锁抖到别的号。
		return best.e
	}
	p.expiringFirstLocks[key] = best.e.a.UID
	return best.e
}
