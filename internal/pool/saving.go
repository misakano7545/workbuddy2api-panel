package pool

import "math"

// 省积分模式（saving_mode）的积分口径辅助：
//   - NoteCreditSpent 记录每请求实扣（usage.credit），让本地估算不用等 15 分钟余额
//     刷新就能看到「积分快用完」。
//   - SavingExhausted 统一判断 (账号) 是否已耗尽/低于保底线：以最近权威余额快照为
//     基准减去 spentSinceRefresh；余额未知（creditsTotal==0，未采样/旧状态）时不误判。

// NoteCreditSpent 累加本请求/本刷新周期内该账号的实际积分消耗。
// credit 可以是小数；非正/NaN/Inf 忽略。
func (p *Pool) NoteCreditSpent(uid string, credit float64) {
	if uid == "" || math.IsNaN(credit) || math.IsInf(credit, 0) || credit <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.creditSpentSinceRefresh += credit
	}
}

// SavingExhausted 报告账号按本地估算余额是否已到/低于 floor。
//   - floor <= 0：仅 estRemain <= 0 才算耗尽；
//   - floor > 0：estRemain <= floor 即算；
//   - 余额未知（creditsTotal <= 0，未采样/旧状态）→ 恒 false，避免误杀。
func (p *Pool) SavingExhausted(uid string, floor int64) bool {
	if uid == "" {
		return false
	}
	if floor < 0 {
		floor = 0
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok || e.creditsTotal <= 0 {
		return false
	}
	est := e.creditSnapshotRemain - e.creditSpentSinceRefresh
	if floor <= 0 {
		return est <= 0
	}
	return est <= float64(floor)
}
