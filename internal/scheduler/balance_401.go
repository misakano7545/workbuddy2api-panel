package scheduler

// 余额探测 401 的「登录态求证」（借鉴 fork Albert-PZY 9f264ca + c6a3900 / issue #215）：
// 余额刷新是池内唯一的分钟级健康观测量，但拿到错误此前只写一行日志、不碰池状态——
// 上游批量注销会话后，号在 billing/chat 两侧都已 401，面板仍显示「可用」，要等每日
// 22:00 的保活连败满阈（≈3 天）才转 disabled，运维期间看不到任何信号。
//
// 不能把 401 直接当 session dead 计罚：401 有两种成因，
//  1. 会话被上游注销（refresh 回 12153）→ 需重登，应计罚；
//  2. 降级 token（issue #215 评论实测：billing 恒 401、chat 仍可用）→ 号还能干活，计罚会误杀。
// 用 refresh 做一次权威求证即可分开。非 401 不参与：5xx/限流/传输层各有既有惩罚路径。

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

func (s *Scheduler) noteBalanceAuthFailure(a *auth.Auth, uid string, probeErr error) {
	var ue *upstream.Error
	if !errors.As(probeErr, &ue) || ue.Status != http.StatusUnauthorized {
		return
	}
	// 没有 RT 无从求证（静态 key / 企业号等形态）：保持「只记日志」的旧语义。
	if a.RefreshTokenValue() == "" {
		return
	}
	label := logfmt.Label(uid, a.Nickname)
	// 退避只记「refresh 成功」：真死号每轮 refresh 都回 12153 且不轮换 RT，必须每轮都
	// 试，连续计数才能按预期在阈值内判死；把失败也记进退避会让死号永远停在 1/阈。
	if !s.allowAuthHeal(uid) {
		if s.logAuthSkipOnce(uid) {
			log.Printf("balance %s: 401（%s 内已求证过登录态，本轮起跳过 refresh）", label, authHealBackoff)
		}
		return
	}
	rerr := s.cfg.Upstream.RefreshToken(a)
	if rerr == nil {
		if serr := a.SaveAtomic(); serr != nil {
			log.Printf("balance %s: 401 后刷新成功但落盘失败: %v", label, serr)
		}
		s.noteAuthHeal(uid)
		s.cfg.Pool.ClearSessionDead(uid)
		log.Printf("balance %s: 401 经 refresh 求证为降级 token（会话仍活），已换新 token 并清 session dead 计数", label)
		return
	}
	// 频控类失败不是「session 死亡」：RT 没失效，只是被上游限流。计死会在连续 3 轮
	// 余额探测（5 分钟一轮）后禁用健康账号；MarkRenewDead 还会让面板误报「不可续期」。
	// 不计罚、不记 authHeal 退避——下一轮 5 分钟后正好再试，频控窗口一过就自愈。
	if upstream.IsRefreshThrottled(rerr) {
		log.Printf("balance %s: 401 但 refresh 被频控，不计 session dead（%v）", label, rerr)
		return
	}
	var re *upstream.Error
	// Kind 之外再看一次 code=12153：doJSON 只用 env.Msg 做分类，而上游的 12153 文案
	// 不总是英文原文（本地化后不含 marker 就会落成 ErrClient，死号便永远不计罚）。
	if errors.As(rerr, &re) && (re.Kind == upstream.ErrSessionDead || strings.Contains(re.Msg, "12153")) {
		// refresh token 失效 ≠ 账号不可用：AT 未过期时 chat 仍正常（issue #83，
		// 与 keepalive 同一判据）。计死会在连续 3 轮后禁用掉一个健康账号。
		// SessionDeadFails>0 例外：chat 侧已真打过 401 且 refresh 求证死亡，此时
		// JWT 的 exp 不代表可用（#296 实测被提前 15 天拉黑）。
		usable := upstream.SessionDeadButUsable(a)
		if st, ok := s.cfg.Pool.Status(uid); ok && st.SessionDeadFails > 0 {
			usable = false
		}
		if usable {
			s.cfg.Pool.MarkRenewDead(uid)
			// Access token is still valid, so this is not a session-dead
			// count. Back off the refresh probe: the RT is already known
			// dead, and probing it every 5-minute balance cycle only burns
			// upstream requests and log lines. A real recovery is still
			// picked up within authHealBackoff.
			s.noteAuthHeal(uid)
			log.Printf("balance %s: refresh token 已失效（%s）但 access token 仍有效，不计 session dead", label, upstream.RefreshDeadKind(re))
			return
		}
		if s.cfg.Pool.NoteSessionDead(uid) {
			log.Printf("balance %s: 连续 %d 次 401 且 refresh 判死 — 禁用（需重新登录）", label, pool.SessionDeadThreshold())
			return
		}
		if st, ok := s.cfg.Pool.Status(uid); ok {
			log.Printf("balance %s: 401 且 refresh 判死（session dead 计数 %d/%d）", label, st.SessionDeadFails, pool.SessionDeadThreshold())
		}
		return
	}
	log.Printf("balance %s: 401 但 refresh 失败（非 session dead，不计罚）: %v", label, rerr)
}

// authHealBackoff 同一账号 401→refresh 求证的最小间隔。降级 token 每轮探测都会 401，
// 若每轮都刷新，一天会轮换 288 次 RT。
const authHealBackoff = 30 * time.Minute

// allowAuthHeal 退避窗口判定。
func (s *Scheduler) allowAuthHeal(uid string) bool {
	s.authHealMu.Lock()
	defer s.authHealMu.Unlock()
	if t, ok := s.authHealAt[uid]; ok && time.Since(t) < authHealBackoff {
		return false
	}
	return true
}

// noteAuthHeal 记录一次「refresh 成功」的求证时刻。
func (s *Scheduler) noteAuthHeal(uid string) {
	s.authHealMu.Lock()
	defer s.authHealMu.Unlock()
	if s.authHealAt == nil {
		s.authHealAt = make(map[string]time.Time)
	}
	s.authHealAt[uid] = time.Now()
}

// logAuthSkipOnce 同一退避窗口只允许打印一条「跳过 refresh」，避免每轮余额探测刷屏。
func (s *Scheduler) logAuthSkipOnce(uid string) bool {
	s.authHealMu.Lock()
	defer s.authHealMu.Unlock()
	if s.authHealLogAt == nil {
		s.authHealLogAt = make(map[string]time.Time)
	}
	if t, ok := s.authHealLogAt[uid]; ok && time.Since(t) < authHealBackoff {
		return false
	}
	s.authHealLogAt[uid] = time.Now()
	return true
}
