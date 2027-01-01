package pool

import "time"

// 免费额度用尽标记（free quota mark）。
//
// 用途：免费线模型（如 global deepseek-v4.1-flash）撞 6004/14003 后，给
// (账号, 免费模型) 记一个 AuditOnly 的 modelCooldowns 条目，作为「该账号对这条
// 免费线已用尽 → 后续直接走账号域的付费 fallback」的路由依据，有效期到标记到期
// （默认 12h，上游 resetAt 可解析时用它）。
//
// 为什么不复用普通模型冷却：普通 modelCooldowns 会进 modelCooled/healthyForModel
// 拦截选号，带标记的账号会被踢出原模型候选池，借调/换号都选不到它，反而没法用
// 它走付费线。AuditOnly 条目不拦截选号（entry.go modelCooled 直接忽略），但仍随
// modelCooldowns 持久化、并出现在 Status 的 RateLimitedModels 台账里，重启不丢、
// 运维可见；到期由 pruneExpiredModelCooldowns 惰性清理。

// MarkFreeQuotaExhausted 写入/续期 (账号, 模型) 的免费额度用尽标记。
//
//   - AuditOnly=true：只作路由/展示依据，不拦截该模型选号。
//   - 已有条目取更晚的 Until 合并（不缩短更晚的既有截止）；已有正在生效的普通
//     模型冷却（AuditOnly=false）时保留其路由拦截语义，不把它降级成只审计。
//   - 不碰账号级 until，也不改 softStreak。
//   - 空 uid / model 或账号不存在时无操作。
func (p *Pool) MarkFreeQuotaExhausted(uid, model string, until, resetAt time.Time, reason string) {
	if uid == "" || model == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	now := time.Now()
	if e.modelCooldowns == nil {
		e.modelCooldowns = map[string]modelCooldown{}
	}
	mc := modelCooldown{
		Until:     until,
		ResetAt:   resetAt,
		Reason:    reason,
		AuditOnly: true,
	}
	if old, exists := e.modelCooldowns[model]; exists {
		if old.Until.After(mc.Until) {
			mc.Until = old.Until
		}
		if old.ResetAt.After(mc.ResetAt) {
			mc.ResetAt = old.ResetAt
		}
		// 已有正在生效的真冷却：保留非 AuditOnly 语义（否则会解除路由拦截）。
		if !old.AuditOnly && old.Until.After(now) {
			mc.AuditOnly = false
			mc.Hits = old.Hits
			if old.Reason != "" {
				mc.Reason = old.Reason
			}
		}
	}
	e.modelCooldowns[model] = mc
	p.dirty.Store(true)
}

// FreeQuotaMarked 报告 (账号, 模型) 是否带未过期的免费额度用尽标记，返回标记 Until。
// 仅 AuditOnly 且 Until 非零未过期才算；空 uid/model 或账号不存在返回 false。
func (p *Pool) FreeQuotaMarked(uid, model string, now time.Time) (until time.Time, ok bool) {
	if uid == "" || model == "" {
		return time.Time{}, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, exists := p.byUID[uid]
	if !exists {
		return time.Time{}, false
	}
	mc, found := e.modelCooldowns[model]
	if !found || !mc.AuditOnly || mc.Until.IsZero() || !now.Before(mc.Until) {
		return time.Time{}, false
	}
	return mc.Until, true
}
