// streak.go 连登管家：签到排程后自动检查连登兑换档位 → 可兑换即兑换 → 按抽奖次数抽奖。
//
// 背景（2026-09-12）：成长中心连登档位（7d/14d/28d）按连续登录天数解锁，兑换发
// credit/energy/补签卡/抽奖次数；抽奖次数只能从兑换获得。兑换按钮在 UI 上恒可点，
// 但未解锁时服务端 403「连续登录天数不足」——所以放在每日签到后跑一遍（幂等），
// 到天数那天自动完成「兑换 → 抽奖」闭环，无需人工盯。
package scheduler

import (
	"encoding/json"
	"log"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
)

// RunStreakBonusNow 对所有可用账号执行连登兑换 + 抽奖（幂等：locked/无次数自动跳过）。
// 由签到排程（RunCheckinNow）末尾调用；也可面板手动触发。
func (s *Scheduler) RunStreakBonusNow() {
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.AccessTokenValue() == "" {
			continue
		}
		if a.IsGlobal() {
			// D4 门控只覆盖 CN 成长体系（连登/补签/兑换/抽奖走 CN web base）。礼包是
			// billing 域、按 realm 走 base，国际号实测 200——一并跳过就会静默漏领国际区活动。
			s.claimGiftQuiet(a)
			continue
		}
		if !a.SupportsPersonalGrowth() {
			continue // 企业版 / 静态 API Key 门控：无个人成长体系
		}
		s.streakBonusAccount(a)
	}
}

// streakBonusAccount 单账号：补签保连登 → 礼包 → 兑换所有已解锁档位 → 抽完所有 chances。
func (s *Scheduler) streakBonusAccount(a *auth.Auth) {
	// 0. 补签保连登：本月漏签且有补签卡则从最近一天往回补（连续天数一断就要重攒 7 天）。
	s.makeupMissed(a)
	// 0.5 礼包：走「先查状态 → 待领才领」（见 benefit.go）。
	// 盲领会把「无活动/已领过」打成假的「+0c」成功行，真失败反倒无痕。
	s.claimGiftQuiet(a)

	full, err := s.cfg.Upstream.GrowthStreakFull(a)
	if err != nil {
		log.Printf("WARN: streak-bonus %s: %v", logfmt.Label(a.UID, a.Nickname), err)
		return
	}
	statuses := map[string]string{
		"7d":  full.RedemptionStatus.Tier7dStatus,
		"14d": full.RedemptionStatus.Tier14dStatus,
		"28d": full.RedemptionStatus.Tier28dStatus,
	}
	for _, tier := range full.RedemptionStatus.Tiers {
		status := statuses[tier.Tier]
		if status == "locked" || status == "claimed" {
			continue
		}
		if err := s.cfg.Upstream.GrowthRedeemTier(a, tier.Tier); err != nil {
			// 未解锁（403）属预期，静默；其余记日志。
			log.Printf("WARN: streak-bonus %s: redeem %s: %v", logfmt.Label(a.UID, a.Nickname), tier.Tier, err)
			continue
		}
		log.Printf("streak-bonus %s: ★ 兑换 %s 档（+%dc +%de 卡×%d 抽奖×%d）",
			a.UID, tier.Tier, tier.Credit, tier.Energy, tier.Cards, tier.Chances)
	}
	// 抽奖：按当前 chances 全抽完（兑换刚发的次数已在服务端累加）。
	chances, err := s.cfg.Upstream.LotteryChances(a)
	if err != nil {
		log.Printf("WARN: streak-bonus %s: lottery summary: %v", logfmt.Label(a.UID, a.Nickname), err)
		return
	}
	for i := 0; i < chances; i++ {
		raw, err := s.cfg.Upstream.LotteryDraw(a)
		if err != nil {
			log.Printf("WARN: streak-bonus %s: draw: %v", logfmt.Label(a.UID, a.Nickname), err)
			return
		}
		log.Printf("streak-bonus %s: 🎲 第%d抽 %s", logfmt.Label(a.UID, a.Nickname), i+1, compactJSON(raw))
	}
	if chances > 0 {
		log.Printf("streak-bonus %s: 抽奖完成 %d 次", logfmt.Label(a.UID, a.Nickname), chances)
	}
}

// compactJSON 裁剪奖品载荷（日志单行可读）。
func compactJSON(raw json.RawMessage) string {
	// logfmt.Truncate 回退到 UTF-8 rune 边界：奖品名是中文，按字节切会打出半个字。
	s := logfmt.Truncate(string(raw), 220)
	if len(raw) > 220 {
		s += "…"
	}
	return s
}

// makeupMissed 本月漏签且有补签卡时自动补签（保住连登连续天数）。
// 从最近一天往回补（最近的最值钱），最多补到卡用光。
// 补签窗口由连登状态定：不早于 max(月初, launch_date, 2026-06-17)，且跳过已补登日期
// （streak.makeup_dates）——否则最近那个已补过的断点会被反复提交，被上游拒绝后
// 按「拒绝即停」把真正可补的更早断点一起挡掉。
// 无卡 / 无漏签 / 查询失败 / 契约缺字段均静默（不影响主流程）。
func (s *Scheduler) makeupMissed(a *auth.Auth) {
	// 先读连登：无卡就不必打 heatmap（少一次只读请求）；同时把补签窗口需要的
	// launch_date / makeup_dates 一并取回来交给 HeatmapBrokenDates。
	full, err := s.cfg.Upstream.GrowthStreakFull(a)
	if err != nil || full.MakeupCards.Balance <= 0 {
		return
	}
	// 已补登日期、活动上线日都在 HeatmapBrokenDates 里排除；
	// launch_date 缺失时它返回错误，这里静默跳过（不花卡），保持「查询失败不猜」的约定。
	broken, err := s.cfg.Upstream.HeatmapBrokenDates(a, full)
	if err != nil || len(broken) == 0 {
		return
	}
	for i, n := 0, min(full.MakeupCards.Balance, len(broken)); i < n; i++ {
		// 每轮上限（schedule.makeup_cards_per_round，0 = 不限）：补签是改账号历史的写操作，
		// 保守部署可以一轮只补一张，剩下的交给次日签到再补。
		if cap := s.MakeupCardsPerRound(); cap > 0 && i >= cap {
			log.Printf("streak-bonus %s: 本轮已用 %d 张补签卡（schedule.makeup_cards_per_round 上限），剩余漏签下一轮继续",
				logfmt.Label(a.UID, a.Nickname), i)
			return
		}
		d := broken[len(broken)-1-i]
		if err := s.cfg.Upstream.UseMakeupCard(a, d); err != nil {
			log.Printf("WARN: streak-bonus %s: 补签 %s 失败: %v", logfmt.Label(a.UID, a.Nickname), d, err)
			return
		}
		log.Printf("streak-bonus %s: ★ 已用补签卡补签 %s（保连登）", logfmt.Label(a.UID, a.Nickname), d)
	}
}
