package session

import (
	"context"
	"time"
)

// 省积分模式（saving_mode）：一号一会话独占 + 单值绑定 + 耗尽才换号。
//
// 设计要点：
//   - 独占：账号只有未被任何未过期 entry 的 lead 占用才算空闲可分配；byUID 维护
//     lead uid → key 反向索引（Bind/Unbind/Demote/GC/加载后重建/维护）。
//   - 单值：saving 模式下 HistoryDepth 强制 1（entry.uids 只保留 lead）。
//   - 无空闲号时按 BusyPolicy：wait 轮询等待（最长 WaitSeconds）、error 立即 busy、
//     share 退化全池哈希（允许一账号多会话）。
//   - 非 saving 模式原逻辑逐字节不变（ResolveForModel 走 resolveLegacy）。

const (
	SavingBusyWait  = "wait"
	SavingBusyError = "error"
	SavingBusyShare = "share"

	SavingCooldownWait   = "wait"
	SavingCooldownSwitch = "switch"

	defaultSavingWaitSeconds = 60
	defaultSavingIdleRelease = 30 * time.Minute
)

// SavingConfig 省积分模式运行配置（由 config session_sticky.saving_* 映射，SetSaving 热更新）。
type SavingConfig struct {
	Enabled     bool
	CreditFloor int64
	BusyPolicy  string
	WaitSeconds int
	OnCooldown  string
	// IdleRelease 省积分模式的空闲释放窗口：entry.lastActive 超过它即视为空闲释放，
	// 不再占用账号（有效 TTL = min(模型 TTL, IdleRelease)）。<=0 归一为 30m。
	IdleRelease time.Duration
}

// savingWaitTick 等待空闲号时的轮询间隔（Unbind/GC 还会通过 notify 立即唤醒）。
// 包级 var 便于测试加速；默认 50ms。
var savingWaitTick = 50 * time.Millisecond

func normalizeSavingConfig(c SavingConfig) SavingConfig {
	switch c.BusyPolicy {
	case SavingBusyWait, SavingBusyError, SavingBusyShare:
	default:
		c.BusyPolicy = SavingBusyWait
	}
	switch c.OnCooldown {
	case SavingCooldownWait, SavingCooldownSwitch:
	default:
		c.OnCooldown = SavingCooldownWait
	}
	if c.WaitSeconds <= 0 {
		c.WaitSeconds = defaultSavingWaitSeconds
	}
	if c.CreditFloor < 0 {
		c.CreditFloor = 0
	}
	if c.IdleRelease <= 0 {
		c.IdleRelease = defaultSavingIdleRelease
	}
	return c
}

// SetSaving 热更新省积分模式配置（面板保存/启动装配共用）。
func (r *Router) SetSaving(cfg SavingConfig) {
	cfg = normalizeSavingConfig(cfg)
	r.mu.Lock()
	was := r.saving.Enabled
	r.saving = cfg
	trimmed := false
	if cfg.Enabled {
		for key, e := range r.entries {
			if len(e.uids) > 1 {
				e.uids = e.uids[:1]
				r.entries[key] = e
				trimmed = true
			}
		}
	}
	r.rebuildByUIDLocked()
	r.broadcastLocked()
	r.mu.Unlock()
	if trimmed || was != cfg.Enabled {
		r.schedulePersist()
	}
}

// SavingEnabled 报告省积分模式是否开启。
func (r *Router) SavingEnabled() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.saving.Enabled
}

// SavingBusyPolicy 返回无空闲号时的策略（wait/error/share）。
func (r *Router) SavingBusyPolicy() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.saving.BusyPolicy
}

// SavingWaitSeconds 返回等待空闲号的最长秒数。
func (r *Router) SavingWaitSeconds() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.saving.WaitSeconds
}

// SavingOnCooldown 返回账号临时不可用（429 软冷却/在途占满）时的策略（wait/switch）。
func (r *Router) SavingOnCooldown() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.saving.OnCooldown
}

// SavingCreditFloor 返回省积分模式积分保底线。
func (r *Router) SavingCreditFloor() int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.saving.CreditFloor
}

// SavingIdleRelease 返回省积分模式的空闲释放窗口。
func (r *Router) SavingIdleRelease() time.Duration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.saving.IdleRelease
}

// effectiveTTL 返回 entry 的有效 TTL：saving 模式下取 min(模型 TTL, IdleRelease)，
// 正常模式完全沿用模型 TTL（非 saving 行为不受 IdleRelease 影响）。
// 调用方必须持有 r.mu（读锁或写锁）。
func (r *Router) effectiveTTL(model string) time.Duration {
	ttl := r.ttlForModel(model)
	if r.saving.Enabled && r.saving.IdleRelease > 0 && r.saving.IdleRelease < ttl {
		return r.saving.IdleRelease
	}
	return ttl
}

// occupancyAndEarliestLocked 统计当前有效占用（saving 模式下按 min(模型 TTL, IdleRelease)
// 判定过期，旧会话空闲释放后不再占用）。调用方必须持有 r.mu（读锁或写锁）。
func (r *Router) occupancyAndEarliestLocked(now time.Time) (occupied int, earliestFree time.Duration) {
	seen := make(map[string]bool, len(r.entries))
	var earliest time.Time
	for _, e := range r.entries {
		lead := e.lead()
		if lead == "" {
			continue
		}
		ttl := r.effectiveTTL(e.model)
		if expired(e, now, ttl) {
			continue
		}
		seen[lead] = true
		until := e.lastActive.Add(ttl)
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	occupied = len(seen)
	if earliest.IsZero() {
		return occupied, 0
	}
	d := earliest.Sub(now)
	if d < 0 {
		d = 0
	}
	return occupied, d
}

// Occupancy 返回当前活跃 entry 的 lead 去重数（供面板 overview 展示）。
func (r *Router) Occupancy() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n, _ := r.occupancyAndEarliestLocked(time.Now())
	return n
}

// BusyInfo 返回当前有效占用账号数与最早释放倒计时（基于有效 TTL 到期时刻；
// 无占用时 earliestFree=0）。供 handler 生成友好的 saving_busy 文案/Retry-After。
func (r *Router) BusyInfo() (occupied int, earliestFree time.Duration) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.occupancyAndEarliestLocked(time.Now())
}

// ClearAllBindings 清空所有会话绑定（含 byUID 反向索引与持久化/Redis 镜像），
// 唤醒等待空闲号的请求，返回清除条数。供面板「手动清空占用」使用。
func (r *Router) ClearAllBindings() int {
	r.mu.Lock()
	keys := make([]string, 0, len(r.entries))
	for key := range r.entries {
		keys = append(keys, key)
	}
	r.entries = map[string]entry{}
	r.byUID = map[string]string{}
	r.broadcastLocked()
	r.mu.Unlock()
	for _, key := range keys {
		r.cfg.Store.DelBind(key)
	}
	if len(keys) > 0 {
		r.flushPersist()
	}
	return len(keys)
}

// rebuildByUIDLocked 从 entries 重建 lead→key 反向索引。调用方须持有 r.mu 写锁。
func (r *Router) rebuildByUIDLocked() {
	now := time.Now()
	m := make(map[string]string, len(r.entries))
	for key, e := range r.entries {
		lead := e.lead()
		if lead == "" || expired(e, now, r.effectiveTTL(e.model)) {
			continue
		}
		if _, exists := m[lead]; !exists {
			m[lead] = key
		}
	}
	r.byUID = m
}

// evictStaleLeadLocked 删除所有 lead==uid 且已空闲释放（过期）的旧 entry，返回被删 key
// （调用方解锁后对这些 key 做 Store.DelBind）。保证新 key 接管 uid 时不会留下两个
// key 同 lead，旧会话回来时按正常重新分配处理。调用方必须持有 r.mu 写锁。
func (r *Router) evictStaleLeadLocked(uid string, now time.Time) []string {
	var stale []string
	for key, e := range r.entries {
		if e.lead() != uid {
			continue
		}
		if !expired(e, now, r.effectiveTTL(e.model)) {
			continue
		}
		delete(r.entries, key)
		stale = append(stale, key)
		r.broadcastLocked()
	}
	if len(stale) > 0 {
		if _, ok := r.byUID[uid]; ok {
			if _, exists := r.entries[r.byUID[uid]]; !exists {
				delete(r.byUID, uid)
			}
		}
		if _, ok := r.byUID[uid]; !ok {
			for key, e := range r.entries {
				if e.lead() == uid {
					r.byUID[uid] = key
					break
				}
			}
		}
	}
	return stale
}

// broadcastLocked 唤醒所有等待空闲号的请求。调用方须持有 r.mu 写锁。
func (r *Router) broadcastLocked() {
	if r.notify != nil {
		close(r.notify)
	}
	r.notify = make(chan struct{})
}

func (r *Router) waitNotifyCh() <-chan struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.notify == nil {
		return nil
	}
	return r.notify
}

// removeEntryLocked 删除 key 并同步 byUID（若 lead 被释放则广播唤醒等待者）。
// 调用方须持有 r.mu 写锁。
func (r *Router) removeEntryLocked(key string) (entry, bool) {
	e, ok := r.entries[key]
	if !ok {
		return entry{}, false
	}
	delete(r.entries, key)
	if lead := e.lead(); lead != "" && r.byUID[lead] == key {
		delete(r.byUID, lead)
		// share 模式下同一 uid 可能仍被其它 entry 用作 lead：找回一条映射。
		for k2, e2 := range r.entries {
			if e2.lead() == lead {
				r.byUID[lead] = k2
				break
			}
		}
	}
	r.broadcastLocked()
	return e, true
}

// putEntryLocked 写入 key 并同步 byUID；lead 变化释放旧号时广播唤醒等待者。
// 调用方须持有 r.mu 写锁。
func (r *Router) putEntryLocked(key string, e entry) {
	old, existed := r.entries[key]
	oldLead := old.lead()
	newLead := e.lead()
	r.entries[key] = e
	if existed && oldLead != "" && oldLead != newLead && r.byUID[oldLead] == key {
		delete(r.byUID, oldLead)
		for k2, e2 := range r.entries {
			if e2.lead() == oldLead {
				r.byUID[oldLead] = k2
				break
			}
		}
		r.broadcastLocked()
	}
	if newLead != "" {
		r.byUID[newLead] = key
	}
}

// isOccupiedLocked 报告 uid 是否被其它未过期 entry 的 lead 占用。
// 调用方须持有 r.mu。
func (r *Router) isOccupiedLocked(uid, excludeKey string, now time.Time) bool {
	key, ok := r.byUID[uid]
	if !ok || key == excludeKey {
		return false
	}
	e, exists := r.entries[key]
	if !exists || e.lead() != uid {
		return false
	}
	return !expired(e, now, r.effectiveTTL(e.model))
}

// ResolveForModelCtx 省积分模式粘性解析：
//   - 已有活跃绑定且 lead 在 available 内 → 直接返回（快路径）。
//   - 绑定失效/lead 不可用 → 清掉旧绑定（释放 byUID）后从空闲可用号哈希分配。
//   - 无空闲号 → 按 saving_busy_policy：wait 轮询等待（最长 WaitSeconds，超时 busy=true）、
//     error 立即 busy=true、share 退化全池哈希。
//   - ctx 取消 → ("", false, false)；非 saving 模式走原逻辑且 busy 恒 false。
func (r *Router) ResolveForModelCtx(ctx context.Context, key, model string) (uid string, ok bool, busy bool) {
	return r.ResolveForModelCtxExcluding(ctx, key, model, nil)
}

// ResolveForModelCtxExcluding 同 ResolveForModelCtx，但额外排除 exclude 中的 uid
// （调用方用于「积分耗尽/免费额度已用尽」的硬不可用账号，避免解绑后哈希又选回同一号）。
func (r *Router) ResolveForModelCtxExcluding(ctx context.Context, key, model string, exclude map[string]bool) (uid string, ok bool, busy bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !r.SavingEnabled() {
		uid, ok = r.resolveLegacy(key, model)
		return uid, ok, false
	}
	deadline := time.Now().Add(time.Duration(r.SavingWaitSeconds()) * time.Second)
	for {
		uid, ok, busy = r.resolveSavingOnce(key, model, exclude)
		if ok || !busy {
			if ctx.Err() != nil {
				return "", false, false
			}
			return uid, ok, false
		}
		policy := r.SavingBusyPolicy()
		if policy != SavingBusyWait {
			return "", false, true
		}
		if ctx.Err() != nil {
			return "", false, false
		}
		if !time.Now().Before(deadline) {
			return "", false, true
		}
		ch := r.waitNotifyCh()
		d := savingWaitTick
		if rem := time.Until(deadline); rem < d {
			d = rem
			if d <= 0 {
				return "", false, true
			}
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false, false
		case <-timer.C:
		case <-ch:
			timer.Stop()
		}
	}
}

// resolveSavingOnce 单次尝试（不等待）。busy=true 表示可用池非空但无空闲号，
// 需由调用方按策略等待/拒绝。
func (r *Router) resolveSavingOnce(key, model string, exclude map[string]bool) (uid string, ok bool, busy bool) {
	now := time.Now()
	avail := r.availableSlice(model)
	availSet := make(map[string]bool, len(avail))
	for _, u := range avail {
		availSet[u] = true
	}

	// ── Fast path: RLock 快查（已有活跃绑定且 lead 可用 → touch 返回） ──
	r.mu.RLock()
	e, found := r.entries[key]
	ttl := r.effectiveTTL(model)
	r.mu.RUnlock()
	if found && !expired(e, now, ttl) {
		lead := e.lead()
		if lead != "" && availSet[lead] && !exclude[lead] {
			r.touch(key, lead, now, model)
			return lead, true, false
		}
	}

	// ── Slow path: 写锁 re-check 后分配 ──
	r.mu.Lock()
	ttl = r.effectiveTTL(model)
	now = time.Now()
	avail = r.availableSlice(model)
	availSet = make(map[string]bool, len(avail))
	for _, u := range avail {
		availSet[u] = true
	}
	cleared := false
	if e2, found2 := r.entries[key]; found2 {
		if !expired(e2, now, ttl) {
			lead := e2.lead()
			if lead != "" && availSet[lead] && !exclude[lead] {
				if len(e2.uids) > 1 {
					e2.uids = e2.uids[:1]
				}
				e2.lastActive = now
				e2.model = model
				r.putEntryLocked(key, e2)
				r.cfg.Store.SetBind(key, lead, ttl)
				r.schedulePersistLocked()
				r.mu.Unlock()
				return lead, true, false
			}
		}
		// 绑定失效 / lead 不可用 / 被排除：清掉旧绑定并释放 byUID。
		r.removeEntryLocked(key)
		cleared = true
	}
	filtered := make([]string, 0, len(avail))
	for _, u := range avail {
		if !exclude[u] {
			filtered = append(filtered, u)
		}
	}
	if len(avail) == 0 {
		r.mu.Unlock()
		if cleared {
			r.cfg.Store.DelBind(key)
			r.schedulePersist()
		}
		return "", false, false
	}
	var idle []string
	for _, u := range filtered {
		if !r.isOccupiedLocked(u, key, now) {
			idle = append(idle, u)
		}
	}
	if len(idle) > 0 {
		uid = idle[hashIndex(key, len(idle))]
		staleKeys := r.evictStaleLeadLocked(uid, now)
		r.putEntryLocked(key, entry{uids: []string{uid}, lastActive: now, model: model})
		r.cfg.Store.SetBind(key, uid, ttl)
		r.schedulePersistLocked()
		r.mu.Unlock()
		for _, k := range staleKeys {
			r.cfg.Store.DelBind(k)
		}
		return uid, true, false
	}
	policy := r.saving.BusyPolicy
	if len(filtered) == 0 {
		// 可用号全部被调用方排除（硬不可用）：按 wait/error 报忙，share 无候选可退。
		r.mu.Unlock()
		if cleared {
			r.cfg.Store.DelBind(key)
			r.schedulePersist()
		}
		if policy == SavingBusyWait || policy == SavingBusyError {
			return "", false, true
		}
		return "", false, false
	}
	if policy == SavingBusyShare {
		uid = filtered[hashIndex(key, len(filtered))]
		staleKeys := r.evictStaleLeadLocked(uid, now)
		r.putEntryLocked(key, entry{uids: []string{uid}, lastActive: now, model: model})
		r.cfg.Store.SetBind(key, uid, ttl)
		r.schedulePersistLocked()
		r.mu.Unlock()
		for _, k := range staleKeys {
			r.cfg.Store.DelBind(k)
		}
		return uid, true, false
	}
	r.mu.Unlock()
	if cleared {
		r.cfg.Store.DelBind(key)
		r.schedulePersist()
	}
	return "", false, true
}
