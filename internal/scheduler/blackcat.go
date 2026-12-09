// blackcat.go 夜猫子任务执行器：23:00–08:00 窗口内对池内账号补足 glm-5.2
// 对话并上报事件链（black_cat 判据）。窗口外触发直接跳过（只观察，不报错）。
package scheduler

import (
	"context"
	"log"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// blackcatEligible 夜猫子候选资格：禁用与暂停选号的账号都不跑。
func blackcatEligible(st pool.Status) bool { return !st.Disabled && !st.Paused }

// nowForNightWindow 夜猫子窗口判定时钟（生产恒为 time.Now）。
// 留可替换点是为了让窗口守卫的单测不受运行环境墙钟影响。
var nowForNightWindow = time.Now

// RunBlackcatNow 对所有可用账号执行夜猫子对话补足（窗口外跳过）。
func (s *Scheduler) RunBlackcatNow() {
	s.runBlackcat(context.Background(), false)
}

// runBlackcat 夜猫子遍历。spread=true（排程路径）时按账号级偏移错开。
func (s *Scheduler) runBlackcat(ctx context.Context, spread bool) {
	if !upstream.InNightWindow(nowForNightWindow()) {
		log.Printf("blackcat: 当前不在 23:00–08:00 计数窗口，跳过")
		return
	}
	plan := s.spreadPlan(taskBlackcat, spread, cst.Now())
	// 夜间参与上限（schedule.night_account_cap）：夜猫子是唯一「整任务都是真实
	// 模型对话」的任务，指纹最重。>0 时候选收窄为积分最高的前 N 个。
	list := capByCredits(s.cfg.Pool.List(), s.NightAccountCap())
	for _, st := range plan.order(list) {
		if !blackcatEligible(st) {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.AccessTokenValue() == "" {
			continue
		}
		if a.IsGlobal() {
			continue // global 无 CN 任务体系，不发起任何上游调用
		}
		if !a.SupportsPersonalGrowth() {
			continue // 企业版 / 静态 API Key 无个人成长体系
		}
		if !plan.wait(ctx, st.UID) {
			return // ctx 取消：剩余账号下轮再补
		}
		need, err := s.cfg.Upstream.BlackcatNeed(a)
		if err != nil {
			log.Printf("WARN: blackcat %s: %v", logfmt.Label(a.UID, a.Nickname), err)
			continue
		}
		if need <= 0 {
			continue
		}
		ok, err := s.cfg.Upstream.RunNightChats(a, int(need))
		if err != nil {
			log.Printf("WARN: blackcat %s: %d/%d 完成，中断: %v", logfmt.Label(a.UID, a.Nickname), ok, need, err)
			continue
		}
		log.Printf("blackcat %s: 完成 %d 次夜间对话", logfmt.Label(a.UID, a.Nickname), ok)
		if !sleepCtx(ctx, activityAccountDelay) {
			return
		}
	}
}
