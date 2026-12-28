package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
	"github.com/misakano7545/workbuddy2api-panel/internal/taskhist"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// checkinRetryDelays 瞬时失败后的延后补签节奏：从本批结束起算的**绝对偏移**。
//
// 为什么需要独立于 DailyCheckin 的内联重试：后者只等 2s/4s（retryBillingTransient），
// 而线上实测的上游形态是 500 + code 10001「签到失败，请稍后重试」——这类要求「稍后」
// 的失败需要分钟级沉降，6 秒内三次全败，之后要等 21:00 的下一轮排程（12 小时后），
// 中间这段时间账号当天的签到就是没有的（漏一天就是断连登）。
//
// 为什么只有两轮：21:00 的正式排程是天然的第二次机会，再加轮次收益递减、而每轮都是
// 真实写调用。10 分钟覆盖「刚结算完的抖动」，40 分钟覆盖「上游处理慢」，两轮之后仍失败
// 基本是账号或上游的系统性问题，靠重试解决不了，落 WARN 让运维看见。
//
// 变量而非常量：测试要把它压到毫秒级，避免真等 40 分钟。
var checkinRetryDelays = []time.Duration{10 * time.Minute, 40 * time.Minute}

// checkinRetryMinGap 补签时账号之间的最小间隔（schedule.account_spread_min_gap_seconds 未配时用它）：
// 与主循环一样不让一批号在同一秒打上游。实际间隔是 [gap, 2×gap) 里的随机值，等距也是可识别的节拍。
// 变量：测试压到零。
var checkinRetryMinGap = 2 * time.Second

// errCheckinActivityClosed 上游活动已明确结束、本次一个写请求都没发。不是失败：
// 调用方不该排补签（重试不会有不同结果），也不该落 taskhist（该包只记真实尝试）。
var errCheckinActivityClosed = errors.New("签到活动已结束")

// checkinActivityClosed 报告上游签到活动是否「可证明已经结束」：active=false 且
// end_time 能解析成时刻并早于 now。只认这种确定性证据，其余一律 fail-open：
//   - end_time 为空（老上游 / 活动未配置）：分不清「没开」还是「字段缺失」，照常签到；
//   - end_time 在未来（尚未开始 / 状态滞后）：照常签到；
//   - 解析失败（格式或时区变了）：照常签到。
//
// end_time 是上游的无时区墙钟（"2006-01-02 15:04:05"），按 cst.Loc 解读；纯日期
// 口径按「当天有效」算到 23:59:59，否则最后一天 00:00 就被判成已结束。
func checkinActivityClosed(act upstream.CheckinActivity, now time.Time) bool {
	if act.Active {
		return false
	}
	end := strings.TrimSpace(act.EndTime)
	if end == "" {
		return false
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02"} {
		t, err := time.ParseInLocation(layout, end, cst.Loc)
		if err != nil {
			continue
		}
		if layout == "2006-01-02" {
			t = t.Add(24*time.Hour - time.Second)
		}
		return now.In(cst.Loc).After(t)
	}
	return false
}

// checkinRetryable 报告一次签到失败是否值得排进延后补签。
//
// 判据 = 计费类瞬时错误（5xx / 网络 / 429「请求处理中」）**或** 429 软限流。
//
// 为什么把 429 软限流也算进来（2026-12-08 实案）：09:00 那一轮 36 个号是准点齐发的
// （schedule.account_spread_minutes=0），上游对「第 2 个号」直接回了
// 429 {"error_msg":"Too Many Requests"}。这属于**突发打热**，不是账号被真限流——
// 但 IsTransientBilling 明确把真·限流归为「不可重试」，于是这个号当天就漏签了，
// 要等 12 小时后的 21:00 排程。补签只有两轮（10m / 40m）、每轮都是单次写调用，
// 对真限流的代价可以忽略，对突发 429 却能救回当天的签到（断一天就是断连登）。
func checkinRetryable(err error) bool {
	if err == nil {
		return false
	}
	if upstream.IsTransientBilling(err) {
		return true
	}
	var ue *upstream.Error
	return errors.As(err, &ue) && ue.Kind == upstream.ErrSoftRate
}

// checkinOne 对单个 CN 账号执行签到（不含余额查询）。返回 done 表示今天确实已签
// （成功、上游显示已签、幂等拒绝三种都算），err 是真实失败原因供调用方判断可否重试。
//
// 抽出来是为了让「排程主循环」与「延后补签」共用同一份判据——两处各写一遍必然漂移，
// 而漂移的表现就是补签把幂等拒绝当成失败、或者把真失败当成已签。
func (s *Scheduler) checkinOne(a *auth.Auth, uid string) (bool, error) {
	label := logfmt.Label(uid, a.Nickname)
	// 先查活动状态（只读）：本机 checkin_done 只记录我们自己发起的签到，用户从手机 /
	// 官方客户端签过就看不到；上游 today_checked_in 才是权威事实。已签则直接记账跳过
	// （省掉 21:00 那一轮注定被幂等拒绝的写调用），顺带把连登与活动截止落进日志；
	// 活动可证明已结束（active=false 且 end_time 已过）时直接跳过、不发写请求——
	// 那种情况下每天盲发必得 10001，补签跨过截止还会再撞一次。其余含混情形
	// （end_time 缺失 / 在未来 / 解析失败）与查询失败一律 fail-open——照常签到
	// （签到自身的幂等错误标记仍是兜底判据）。
	act, actErr := s.cfg.Upstream.GetCheckinActivityStatus(a)
	if actErr != nil {
		log.Printf("WARN: checkin %s: 活动状态查询失败（照常签到）: %v", label, actErr)
	}
	if actErr == nil && act.TodayCheckedIn {
		s.cfg.Pool.NoteCheckinDone(uid)
		log.Printf("checkin %s: 上游显示今天已签到（连登 %d 天，活动至 %s）", label, act.StreakDays, act.EndTime)
		// 这是「事实查询」得到的既成状态，不是本次发起的写操作：用 RecordOnce
		// 保证同一天多轮巡检只留一行，否则 9:00/21:00 各刷一条同样的记录。
		_ = s.cfg.Tasks.RecordOnce(taskhist.Entry{
			UID: uid, Nickname: a.Nickname, Realm: a.Realm(), Task: taskhist.TaskCheckin,
			Trigger: taskhist.TriggerSchedule, OK: true, Status: "already",
			Note: fmt.Sprintf("上游显示今天已签到（连登 %d 天）", act.StreakDays),
		})
		return true, nil
	}
	// 活动已证明结束：写请求必然被上游拒绝（10001），不再打。补签跨过截止也走这里。
	if actErr == nil && checkinActivityClosed(act, cst.Now()) {
		log.Printf("checkin %s: 上游签到活动已于 %s 结束，跳过（不发写请求）", label, act.EndTime)
		return false, errCheckinActivityClosed
	}
	// active=false 但截止时间未到/不可解析：可能只是还没开始，照常签到（幂等错误兜底）。
	if actErr == nil && !act.Active {
		log.Printf("WARN: checkin %s: 上游签到活动当前不生效（截止 %s），仍尝试签到", label, act.EndTime)
	}
	if err := s.cfg.Upstream.DailyCheckin(a); err != nil {
		// "今天已签到"是幂等成功（上游对重复签到返回 code!=0），不再当失败打 error 行。
		if upstream.IsAlreadyCheckin(err) {
			s.cfg.Pool.NoteCheckinDone(uid)
			log.Printf("checkin %s: 今天已签到（幂等）", label)
			_ = s.cfg.Tasks.RecordOnce(taskhist.Entry{
				UID: uid, Nickname: a.Nickname, Realm: a.Realm(), Task: taskhist.TaskCheckin,
				Trigger: taskhist.TriggerSchedule, OK: true, Status: "already",
				Note: "上游返回今天已签到（幂等）",
			})
			return true, nil
		}
		log.Printf("WARN: checkin %s: %v", label, err)
		// 每一次失败都记（不用 RecordOnce）：失败次数本身就是信号，
		// 一天失败三次和失败一次是两件事。
		_ = s.cfg.Tasks.Record(taskhist.Entry{
			UID: uid, Nickname: a.Nickname, Realm: a.Realm(), Task: taskhist.TaskCheckin,
			Trigger: taskhist.TriggerSchedule, OK: false, Status: "failed",
			Note: taskhist.SanitizeNote(err.Error()),
		})
		return false, err
	}
	// 首次签到成功此前静默——排查「签到到底跑没跑」时无迹可循（幂等行只在重复触发时
	// 出现），成功也落一行。
	s.cfg.Pool.NoteCheckinDone(uid)
	log.Printf("checkin %s: 签到成功", label)
	_ = s.cfg.Tasks.Record(taskhist.Entry{
		UID: uid, Nickname: a.Nickname, Realm: a.Realm(), Task: taskhist.TaskCheckin,
		Trigger: taskhist.TriggerSchedule, OK: true, Status: "ok", Note: "签到成功",
	})
	return true, nil
}

// startCheckinRetry 把本轮瞬时失败的账号排进后台补签队列。
//
// 不阻塞调用方（runCheckin 在排程 goroutine 里跑，摊开启用时 spreadRunning 标记要
// 等它返回才清，阻塞会让下一个时点整批被跳过）；ctx 取消时立即退出，不拖住优雅停机。
func (s *Scheduler) startCheckinRetry(ctx context.Context, uids []string) {
	// 去重：手动签到与排程签到各自失败时会各排一次补签，同一个号不能被两条补签队列重复打。
	s.retryMu.Lock()
	if s.retryPending == nil {
		s.retryPending = map[string]bool{}
	}
	var pending []string
	for _, uid := range uids {
		if !s.retryPending[uid] {
			s.retryPending[uid] = true
			pending = append(pending, uid)
		}
	}
	s.retryMu.Unlock()
	if len(pending) == 0 {
		return
	}
	log.Printf("[checkin] %d 个账号本轮瞬时失败，将在 %s、%s 后各补签一次（期间 21:00 排程照常）",
		len(pending), checkinRetryDelays[0], checkinRetryDelays[len(checkinRetryDelays)-1])
	// 节奏在这里快照、作参数传进 goroutine：不在后台循环里读包级变量。
	go s.checkinRetryLoop(ctx, pending, checkinRetryDelays, checkinRetryMinGap)
}

func (s *Scheduler) checkinRetryLoop(ctx context.Context, pending []string, delays []time.Duration, minGap time.Duration) {
	all := append([]string(nil), pending...) // 退出时整批出队（pending 会逐轮缩短）
	defer func() {
		s.retryMu.Lock()
		for _, uid := range all {
			delete(s.retryPending, uid)
		}
		s.retryMu.Unlock()
	}()
	prev := time.Duration(0)
	for round := 0; round < len(delays); round++ {
		// 偏移是绝对的（10m、40m），所以这里睡的是与上一轮的差值。
		if !sleepCtx(ctx, delays[round]-prev) {
			return // ctx 取消：停机，不补
		}
		prev = delays[round]

		_, gap := s.spreadParams()
		if gap <= 0 {
			gap = minGap
		}
		var still []string
		called := false
		for _, uid := range pending {
			if ctx.Err() != nil {
				return
			}
			// 已签（含用户在手机上签了、或上一轮补签成功）就不再打上游。
			if s.cfg.Pool.CheckinDoneToday(uid) {
				continue
			}
			a := s.cfg.Pool.AuthByUID(uid)
			if a == nil || a.IsGlobal() || !a.SupportsPersonalEndpoints() {
				continue
			}
			// 与主循环同一条禁用规则：禁用只关选号、不停保号，但要看开关。
			if st, ok := s.cfg.Pool.Status(uid); ok && st.Disabled && !s.includeDisabledInTasks() {
				continue
			}
			if called && gap > 0 && !sleepCtx(ctx, gap+rand.N(gap)) {
				return
			}
			called = true
			done, err := s.checkinOne(a, uid)
			switch {
			case done:
				log.Printf("[checkin] 补签成功 %s（第 %d 轮 / 共 %d 轮）",
					logfmt.Label(uid, a.Nickname), round+1, len(delays))
			case errors.Is(err, errCheckinActivityClosed):
				// 截止后重试不会有不同结果；checkinOne 已经打过一行日志，这里不重复。
				// 不放进 still：本轮队列到此结束。
			case err != nil && checkinRetryable(err):
				still = append(still, uid)
			default:
				// 非瞬时错误（业务拒绝等）：重试不会有不同结果，本轮就放弃它。
				log.Printf("[checkin] %s 补签遇到不可重试的错误，放弃补签（%v）",
					logfmt.Label(uid, a.Nickname), err)
			}
		}
		pending = still
		if len(pending) == 0 {
			return
		}
	}
	log.Printf("WARN: [checkin] 补签 %d 轮后仍有 %d 个账号失败（等 21:00 排程再试）：%s",
		len(delays), len(pending), joinUIDs(pending))
}

// joinUIDs 只打 uid 前 8 位：日志里出现完整 uuid 没有额外信息，短前缀与面板一致。
func joinUIDs(uids []string) string {
	out := ""
	for i, u := range uids {
		if i > 0 {
			out += ", "
		}
		if len(u) > 8 {
			u = u[:8]
		}
		out += u
	}
	return out
}
