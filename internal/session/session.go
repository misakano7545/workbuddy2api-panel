// Package session 会话粘性路由：同一会话（conversationId / metadata 键）尽量绑定同一账号。
//
// 设计参考 antigravityProxyGo internal/session（fast-path RLock / 双段分配 / TTL / 持久化），
// 但改为纯内存 + redisstore 异步镜像：
//   - 命中走 RLock 快查（绝大多数请求已绑定）；
//   - 未命中/失效走写锁 re-check 后分配，避免同 key 并发重复分配（TOCTOU 防护）；
//   - 分配优先"空闲账号"（未绑定任何会话的可用号）哈希，其次全池哈希（双段策略）；
//   - LastActive 滚动续期，TTL 过期由后台 GC 或快路径惰性过期清理；
//   - 每次绑定变更 fire-and-forget 镜像到 redisstore（防重启丢粘性）。
package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/jsonscan"
	"github.com/misakano7545/workbuddy2api-panel/internal/redisstore"
)

// entry 单条会话绑定。
//
// uids 是**有序的候选列表**（MRU：最近成功服务过该会话的号在前），不是单值。
// 为什么不是单值：上游 prompt cache 按账号隔离，被降级的号只是「此刻不可用」
// （429 软冷却 600s / 在途占满 / 该模型被 6004 限额），冷却结束后它仍然握着这段
// 会话的前缀缓存。单值绑定 + 一刀切删除会让下一个请求按哈希落到一个从没见过
// 的号上，整段前缀 100% miss。保留历史后，降级只把该号后移（Demote），等它恢复
// 就能原地复用缓存。
//
// 列表长度受 Config.HistoryDepth 限制（默认 3；1 = 单值，与历史行为一致）。
type entry struct {
	uids       []string
	lastActive time.Time
	// model 最近一次使用该绑定时的模型键（规范化 "cn:x"/"global:x"）。按模型 TTL
	// 判过期/GC 时用它选对应模型的 TTL；空 = 未知（老绑定/测试），回落全局 TTL。
	model string
}

// lead 返回列表首位的 uid（无绑定时空串）。单值语义的调用方（touch 的 CAS 校验、
// 观测日志）用它，避免到处写 uids[0]。
func (e entry) lead() string {
	if len(e.uids) == 0 {
		return ""
	}
	return e.uids[0]
}

// has 报告 uid 是否在候选列表内。
func (e entry) has(uid string) bool {
	for _, u := range e.uids {
		if u == uid {
			return true
		}
	}
	return false
}

// Config 路由依赖；Available 返回"可用账号"（healthy 且未占满在途）的有序 uid 列表，
// 由 pool.AvailableUIDs 提供。Store 可为 redisstore.Noop（纯内存）。
type Config struct {
	TTL time.Duration
	// TTLFor 按模型返回粘性 TTL（如按模型缓存有效期自动调参）；nil 或返回 <=0
	// 时回落 TTL。可在运行期经 SetTTLFor 热替换。
	TTLFor     func(model string) time.Duration
	GCInterval time.Duration
	Store      redisstore.Store
	Available  func() []string
	// AvailableForModel 按请求模型返回"在该模型上可用"的账号（healthy 且未占满在途，
	// 且未被该模型限流/限额）。nil 时回落 Available（无模型维度，行为与引入前一致）。
	//
	// 为什么粘性需要模型维度：绑定只记 uid，而同一个会话可能换模型。账号被 6004
	// 模型级限额后对**其他模型**仍可用（issue #31 豁免），此时若只按账号级可用性
	// 校验，会话会被钉在这个号上反复失败——正是"限额后换不动号"的观感来源。
	AvailableForModel func(model string) []string

	// PersistPath 非空时把绑定快照落盘到该 JSON 文件（重启恢复用；redisstore 未配
	// 时的本地兜底）。空 = 不落盘。见 persist.go。
	PersistPath string

	// Saving 省积分模式配置（saving_mode 等，session_sticky 节）。
	// Enabled 时一号一会话独占、单值绑定，由 SetSaving 热更新。
	Saving SavingConfig
	// HistoryDepth 每个会话保留的候选账号数量（MRU 列表长度）。
	// 0 或负数取默认 3；1 = 退回单值绑定（与引入本字段之前的行为逐字一致）。
	//
	// 为什么要 >1：绑定号只是「此刻不可用」（429 软冷却 / 在途占满 / 6004 模型限额）
	// 时，它仍握着这段会话的上游前缀缓存。保留历史后降级只把该号后移（Demote），
	// 冷却结束可原地复用缓存，而不是重新哈希到一个从未见过的号上（整段前缀 miss）。
	HistoryDepth int
}

// Router 会话粘性路由器。
type Router struct {
	mu           sync.RWMutex
	entries      map[string]entry
	byUID        map[string]string // lead uid → 占用它的 key（反向索引，维护在 Bind/Unbind/Demote/GC/加载后重建）
	saving       SavingConfig      // 省积分模式运行配置（SetSaving 热更新）
	notify       chan struct{}     // 绑定释放/配置变化广播（等待空闲号的请求被唤醒）
	cfg          Config
	stop         chan struct{}
	persistTimer *time.Timer // 本地落盘去抖定时器（见 persist.go）
}

// New 构建路由器。若 cfg.Store 为 nil 则用 Noop（纯内存）；cfg.Available 为 nil 视为空池。
// TTL/GCInterval 非正取默认（30m / 5m）——main 从 config 解析后传入，这里兜底。
func New(cfg Config) *Router {
	if cfg.Store == nil {
		cfg.Store = redisstore.Noop{}
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 30 * time.Minute
	}
	if cfg.GCInterval <= 0 {
		cfg.GCInterval = 5 * time.Minute
	}
	if cfg.HistoryDepth <= 0 {
		cfg.HistoryDepth = DefaultHistoryDepth
	}
	saving := normalizeSavingConfig(cfg.Saving)
	cfg.Saving = saving
	return &Router{
		entries: map[string]entry{},
		byUID:   map[string]string{},
		saving:  saving,
		notify:  make(chan struct{}),
		cfg:     cfg,
	}
}

// DefaultHistoryDepth 每个会话默认保留的候选账号数（MRU 列表长度）。
// 3 是经验值：够覆盖「当前号冷却中 + 一个已失败的号」的常见情形，又不至于让
// 池小的部署（2~3 个号）把所有号都当成"暖号"而失去降级意义。
const DefaultHistoryDepth = 3

// StartGC 启动后台 GC goroutine（幂等）。进程退出时调 StopGC。
//
// stop channel 必须在启 goroutine 前捕获到**局部变量**：goroutine 在 select 里
// 每轮重新求值 r.stop 是无锁读，而 StopGC 持写锁把它置 nil——既是数据竞争
// （-race 可复现），又会在读到 nil 后让该 case 永久阻塞（nil channel 永不就绪），
// 于是关停彻底失效：goroutine 再也不会退出，ticker 无限触发 gcOnce（goroutine
// 泄漏 + 关停后仍持续 GC）。捕获局部变量后，close(stop) 与 select 观测的是同一个
// channel，StopGC 一定能让 goroutine 退出。
func (r *Router) StartGC() {
	r.mu.Lock()
	if r.stop != nil {
		r.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	r.stop = stop
	r.mu.Unlock()

	go func() {
		t := time.NewTicker(r.cfg.GCInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				r.gcOnce(time.Now())
			}
		}
	}()
}

// StopGC 停止后台 GC（幂等），并同步冲一次粘性绑定落盘（升级/重启不丢粘性）。
func (r *Router) StopGC() {
	r.mu.Lock()
	stop := r.stop
	r.stop = nil
	r.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	r.flushPersist()
}

// LoadFromStore 启动时从 redisstore 恢复绑定（内存覆盖本地，读操作仅此处发生）。
// 已有本地绑定被保留——Redis 仅为恢复备份，本地一旦建立即为权威。
func (r *Router) LoadFromStore() {
	binds := r.cfg.Store.LoadBinds()
	if len(binds) == 0 {
		return
	}
	now := time.Now()
	r.mu.Lock()
	loaded := 0
	for key, uid := range binds {
		if _, exists := r.entries[key]; exists {
			continue
		}
		r.entries[key] = entry{uids: []string{uid}, lastActive: now}
		loaded++
	}
	r.rebuildByUIDLocked()
	r.mu.Unlock()
	if loaded > 0 {
		log.Printf("[session] 从 Redis 恢复 %d 条粘性会话绑定", loaded)
	}
}

// Resolve 返回会话 key 应绑定的账号 uid，ok=false 表示当前无可用账号。
// 无模型维度（等价于 ResolveForModel(key, "")），保留给不关心模型的调用方。
func (r *Router) Resolve(key string) (string, bool) {
	return r.ResolveForModel(key, "")
}

// SetTTLFor 替换按模型 TTL 解析函数（热更新；nil = 回落固定 TTL）。
func (r *Router) SetTTLFor(fn func(model string) time.Duration) {
	r.mu.Lock()
	r.cfg.TTLFor = fn
	r.mu.Unlock()
}

// ttlForModel 按模型取 TTL。调用方必须持有 r.mu（读锁或写锁）。
func (r *Router) ttlForModel(model string) time.Duration {
	if r.cfg.TTLFor != nil {
		if d := r.cfg.TTLFor(model); d > 0 {
			return d
		}
	}
	return r.cfg.TTL
}

// ModelKey 把粘性路由使用的模型名归一化为 "cn:x" / "global:x"。
// 裸名按 cn（与 handler 的 resolveModel 默认域一致）；已带合法域前缀的原样返回。
func ModelKey(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if strings.HasPrefix(m, "cn:") || strings.HasPrefix(m, "global:") {
		return m
	}
	return "cn:" + m
}

// ResolveForModel 返回会话 key 在该模型上应绑定的账号 uid。
// 命中且账号在该模型可用 → 滚动 lastActive 并直接返回；否则（绑定号已冷却/占满/
// 被该模型限流）走重新分配。
//
// 为什么必须带模型：绑定只记 uid，同一个会话可能换模型；账号被 6004 模型级限额后
// 对其他模型仍可用（见 pool.healthyForModel 的 softRateModel 豁免）。若只按账号级
// 可用性校验，会话会被钉在一个"对当前模型不可用"的号上反复失败。
func (r *Router) ResolveForModel(key, model string) (string, bool) {
	if r.SavingEnabled() {
		uid, ok, _ := r.ResolveForModelCtx(context.Background(), key, model)
		return uid, ok
	}
	return r.resolveLegacy(key, model)
}

// resolveLegacy 是引入省积分模式前的原 ResolveForModel 实现（非 saving 模式逐字节保持）。
func (r *Router) resolveLegacy(key, model string) (string, bool) {
	now := time.Now()
	available := r.availableSet(model)

	// ── Fast path: RLock 快查 ──────────────────────────────
	r.mu.RLock()
	e, found := r.entries[key]
	ttl := r.ttlForModel(model)
	r.mu.RUnlock()
	if found && !expired(e, now, ttl) {
		if lead := e.lead(); lead != "" && available[lead] {
			r.touch(key, lead, now, model)
			return lead, true
		}
		// 首位不可用 → 落入慢路径，按 MRU 历史依次探测其余号（降级回暖号）。
	}

	// ── Slow path: 写锁 re-check 后分配 ────────────────────
	r.mu.Lock()
	defer r.mu.Unlock()
	ttl = r.ttlForModel(model)

	// fallbackUids 非空 = 上一个 entry 的候选全不可用；新选中的号前置、老候选后置保留。
	var fallbackUids []string
	// re-check：并发同 key 可能已被其他 goroutine 分配好。
	if e2, found2 := r.entries[key]; found2 && !expired(e2, now, ttl) {
		// 按 MRU 顺序探测历史候选：首位不可用时，后面的号可能还握着这段会话的
		// 前缀缓存（只是刚才被软冷却/占满）。命中谁就把谁提到首位——原首位留在
		// 列表里当 fallback，等它恢复后仍可原地复用缓存。
		for _, uid := range e2.uids {
			if !available[uid] {
				continue
			}
			promoted := promote(e2.uids, uid)
			r.putEntryLocked(key, entry{uids: promoted, lastActive: now, model: model})
			r.cfg.Store.SetBind(key, promoted[0], ttl)
			r.schedulePersistLocked()
			return uid, true
		}
		// 全部候选「此刻」都不可用（典型：2~3 个暖号同时 inFlightFull，或一起落在
		// 软冷却里）——这是瞬时状态，不是账号消失。★不删 entry：删掉等于把整段 MRU
		// 历史清零，容量一恢复也只能哈希到一个从没见过这段前缀的号，恰好抵消本特性
		// 要解决的问题（codex review P0）。下文按普通轮换挑一个号，但把老候选整体
		// 后置保留（clampDepth 截断），等它们复活后仍可原地复用缓存。
		fallbackUids = e2.uids
	}

	uids := r.availableSlice(model)
	if len(uids) == 0 {
		return "", false
	}

	// 双段策略：优先"空闲账号"（未被任何会话绑定的可用号），其次全池。
	// 只把各会话的 lead 算作"已占用"：候选尾巴上的暖号只是 fallback，不是正在服务
	// 的号。若按全部候选统计，池小（3~5 个号）时几个会话就让 idle 恒空，新会话全退化
	// 到全池哈希、重新堆到正在服务暖会话的号上——双段分配就失效了（codex review）。
	bound := map[string]bool{}
	for _, v := range r.entries {
		if lead := v.lead(); lead != "" {
			bound[lead] = true
		}
	}
	var idle []string
	for _, u := range uids {
		if !bound[u] {
			idle = append(idle, u)
		}
	}
	pool2 := idle
	if len(pool2) == 0 {
		pool2 = uids
	}
	uid := pool2[hashIndex(key, len(pool2))]

	// SetBind 会覆盖旧值，无需先 DelBind（DelBind+SetBind 两个异步写无顺序保证，
	// 反序执行会让 Redis 最终没有绑定 —— codex review）。
	next := []string{uid}
	for _, u := range fallbackUids {
		if u != uid {
			next = append(next, u)
		}
	}
	// 老候选仍握着可能的前缀缓存，保留到 HistoryDepth 上限即可。
	if len(fallbackUids) > 0 {
		next = r.clampDepth(next)
	}
	r.putEntryLocked(key, entry{uids: next, lastActive: now, model: model})
	r.cfg.Store.SetBind(key, uid, ttl)
	r.schedulePersistLocked()
	return uid, true
}

// HasBindingForModel 报告会话当前是否存在（未过期的）绑定记录，不分配、不写状态。
// 仅供需要区分「已有会话」与「首次出现的新会话」的调用方使用（如硬路由默认不抢旧会话
// 粘性，但允许新会话走硬路由）；没有 binding 时不要调用 ResolveForModel，否则会提前
// 把新会话哈希绑定到某个号上，绕过选号层。
func (r *Router) HasBindingForModel(key, model string) bool {
	now := time.Now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, found := r.entries[key]
	if !found {
		return false
	}
	return !expired(e, now, r.ttlForModel(model))
}

// promote 把 uid 移到列表首位（MRU 语义），其余顺序保持不变。
// uid 不在列表内时前置插入（调用方只在命中列表时调用，此处为防御）。
func promote(uids []string, uid string) []string {
	out := make([]string, 0, len(uids)+1)
	out = append(out, uid)
	for _, u := range uids {
		if u != uid {
			out = append(out, u)
		}
	}
	return out
}

// clampDepth 把候选列表截断到 HistoryDepth（超出部分是最久未用的号）。
func (r *Router) clampDepth(uids []string) []string {
	// saving 模式单值绑定：HistoryDepth 强制 1，不保留 fallback 暖号。
	depth := r.cfg.HistoryDepth
	if r.saving.Enabled {
		depth = 1
	} else if depth <= 0 {
		depth = DefaultHistoryDepth
	}
	if len(uids) <= depth {
		return uids
	}
	return uids[:depth]
}

// touch 滚动 lastActive 并异步镜像（只在快路径命中时写最后一次）。
// CAS 语义：写锁内先核对绑定仍是入参 uid 才滚动。快路径从 RUnlock 到加写锁的
// 窗口里，同一会话 key 的失败路径 Unbind、成功路径 Bind（粘性跟随最终成功号）、
// 慢路径重分配都可能已改写绑定——无条件回写会把刚解绑的失败号复活、把粘性跟
// 随的成功号冲回旧号，且镜像进 Redis 后连重启都恢复成错误绑定。uid 不匹配时
// 放弃本次 touch（以先落地的显式操作为准）。
func (r *Router) touch(key, uid string, now time.Time, model string) {
	r.mu.Lock()
	e, found := r.entries[key]
	// CAS 只认"首位"：迟到 touch 携带的是被降级/被替换掉的旧号时，必须整体放弃。
	// 若这里用 e.has(uid) 放行，虽然不会改 MRU 顺序，但下面会把旧号 SetBind 镜像
	// 进 Redis——重启后内存与镜像不一致，旧号被复活。
	if !found || e.lead() != uid {
		r.mu.Unlock()
		return
	}
	// 用当前时刻而不是调用方的 now：now 在 ResolveForModel 入口取，持锁窗口内可能
	// 比并发 Bind 写入的 lastActive 更早，直接赋值会把时间戳回拨、缩短 TTL（codex review）。
	if t := time.Now(); t.After(e.lastActive) {
		e.lastActive = t
	}
	e.model = model
	if r.saving.Enabled && len(e.uids) > 1 {
		e.uids = e.uids[:1]
	}
	r.putEntryLocked(key, e)
	ttl := r.effectiveTTL(model)
	r.mu.Unlock()
	r.cfg.Store.SetBind(key, uid, ttl)
	r.schedulePersist()
}

// Bind 显式把会话 key 绑定到 uid（幂等覆盖旧值），并异步镜像到 redisstore。
// 供"粘性跟随最终成功号"用：请求成功返回前，把会话重绑到实际成功的账号，让多轮对话下一跳稳定
// 收敛到"对该会话持续成功的号"（对齐 antigravity 语义）。空 key 直接返回（无会话则不绑）。
//
// uid 已在候选列表内时提升为 MRU 首位而不是重建列表——保住其余暖号，
// 否则每次成功都退化成单值绑定，刚降级的号就再也回不来了。
func (r *Router) Bind(key, uid string) {
	r.BindForModel(key, uid, "")
}

// BindForModel 与 Bind 相同，但记录本次使用的模型，用于按模型取 TTL。
func (r *Router) BindForModel(key, uid, model string) {
	if key == "" || uid == "" {
		return
	}
	now := time.Now()
	r.mu.Lock()
	ttl := r.effectiveTTL(model)
	prev, found := r.entries[key]
	if found && prev.lead() == uid {
		// 已经是 lead：只滚动时间戳，跳过切片分配 + promote（每请求都会走到这里）。
		prev.lastActive = now
		prev.model = model
		if r.saving.Enabled && len(prev.uids) > 1 {
			prev.uids = prev.uids[:1]
		}
		r.putEntryLocked(key, prev)
		r.mu.Unlock()
		r.cfg.Store.SetBind(key, uid, ttl)
		r.schedulePersist()
		return
	}
	var uids []string
	if found && prev.has(uid) {
		uids = r.clampDepth(promote(prev.uids, uid))
	} else if found {
		// 新号（此前没服务过本会话）：置于首位，旧候选保留作 fallback。
		uids = r.clampDepth(append([]string{uid}, prev.uids...))
	} else {
		uids = []string{uid}
	}
	// saving 模式下若该 uid 的旧占用已空闲释放（stale），先删掉旧 key，避免两个 key 同 lead。
	var staleKeys []string
	if r.saving.Enabled {
		staleKeys = r.evictStaleLeadLocked(uid, now)
	}
	r.putEntryLocked(key, entry{uids: uids, lastActive: now, model: model})
	r.mu.Unlock()
	r.cfg.Store.SetBind(key, uid, ttl)
	for _, k := range staleKeys {
		r.cfg.Store.DelBind(k)
	}
	r.schedulePersist()
}

// Demote 把 uid 从会话的 MRU 首位降级（后移），但**保留在候选列表里**。
//
// 这是 Unbind 的替代品，用在「号只是此刻不可用」的场景：429 软冷却、在途占满、
// 该模型被 6004 限额、realm 不符。这些情况冷却结束后该号仍握着这段会话的上游
// 前缀缓存，直接 Unbind 会让下次请求哈希到一个从没见过这段前缀的号，整段 miss。
//
// 与 Unbind 的区别：
//   - Demote：列表非空 → 移到最后；列表只有它一个 → 保留原样（没有更好的选择，
//     留着等它恢复，比删掉后乱分配更划算）。
//   - Unbind：直接删（用于「绑定本身已无意义」：会话结束、号已失效）。
//
// 返回降级后是否仍有绑定。
func (r *Router) Demote(key, uid string) bool {
	if key == "" || uid == "" {
		return false
	}
	if r.SavingEnabled() {
		// saving 模式单值绑定：Demote 等同 Unbind（不保留历史暖号）。
		return r.Unbind(key)
	}
	now := time.Now()
	r.mu.Lock()
	e, found := r.entries[key]
	if !found || !e.has(uid) {
		r.mu.Unlock()
		return found
	}
	// CAS（与 touch 对称）：只降级当前 lead。并发里 R1 解析到 A 失败、R2 在同一 key 上
	// 重试 A 成功并 Bind(A) 回到首位、R1 迟到的 Demote(A) 才落地——若无 CAS 会把刚成功
	// 的 A 移到队尾，下一轮领到冷号，白丢一轮前缀缓存；对非 lead 候选也会被旧失败信号
	// 污染 MRU 顺序。不是 lead 就原样返回（以先落地的操作为准）。
	if e.lead() != uid {
		r.mu.Unlock()
		return true
	}
	if len(e.uids) <= 1 {
		// 唯一候选：保留（删了下次也是哈希到它附近），只刷新时间戳。
		e.lastActive = now
		r.putEntryLocked(key, e)
		lead := e.lead()
		ttl := r.ttlForModel(e.model)
		r.mu.Unlock()
		r.cfg.Store.SetBind(key, lead, ttl)
		r.schedulePersist()
		return true
	}
	demoted := make([]string, 0, len(e.uids))
	for _, u := range e.uids[1:] {
		demoted = append(demoted, u)
	}
	demoted = append(demoted, uid)
	r.putEntryLocked(key, entry{uids: demoted, lastActive: now, model: e.model})
	lead := demoted[0]
	ttl := r.ttlForModel(e.model)
	// 新首位此刻如果本身也不可用（典型：两个暖号同时进软冷却），就别把它镜像成
	// "该用的号"——否则 Redis 里存着一个死号，且下一个请求的 Resolve 又会把真正的
	// 可用号提回首位再写一次，一个请求两次 SetBind，列表在 Redis 里来回抖。
	// 内存里的顺序照常后移（无害），只是不落镜像。
	mirror := true
	if r.cfg.Available != nil {
		avail := r.availableSet("")
		if !avail[lead] {
			mirror = false
		}
	}
	r.mu.Unlock()
	if mirror {
		r.cfg.Store.SetBind(key, lead, ttl)
	}
	r.schedulePersist()
	return true
}

// Unbind 解除会话绑定（请求失败时调用，让该会话下次重新分配）。返回是否存在。
func (r *Router) Unbind(key string) bool {
	r.mu.Lock()
	_, found := r.removeEntryLocked(key)
	r.mu.Unlock()
	if found {
		r.cfg.Store.DelBind(key)
		r.schedulePersist()
	}
	return found
}

// Count 返回当前绑定数（供 /status 观测）。
func (r *Router) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.entries)
}

// TTL 返回会话绑定的有效期（New 已把非正值兜底为 30m）。
// 供缓存重算归因比较「同一会话两次请求的间隔」与粘性有效期。
func (r *Router) TTL() time.Duration { return r.cfg.TTL }

// gcOnce 清理 TTL 过期的绑定，并镜像删除。
func (r *Router) gcOnce(now time.Time) int {
	r.mu.Lock()
	var expiredKeys []string
	for key, e := range r.entries {
		if now.Sub(e.lastActive) > r.effectiveTTL(e.model) {
			expiredKeys = append(expiredKeys, key)
		}
	}
	for _, key := range expiredKeys {
		r.removeEntryLocked(key)
	}
	r.rebuildByUIDLocked()
	r.mu.Unlock()
	for _, key := range expiredKeys {
		r.cfg.Store.DelBind(key)
	}
	if len(expiredKeys) > 0 {
		r.schedulePersist()
	}
	return len(expiredKeys)
}

// availableSet 把 AvailableForModel(model) 的有序列表转集合（快路径命中校验用）。
func (r *Router) availableSet(model string) map[string]bool {
	uids := r.availableSlice(model)
	set := make(map[string]bool, len(uids))
	for _, u := range uids {
		set[u] = true
	}
	return set
}

// availableSlice 安全调用 AvailableForModel；未注入时回落 Available（nil 视空池）。
func (r *Router) availableSlice(model string) []string {
	if r.cfg.AvailableForModel != nil {
		return r.cfg.AvailableForModel(model)
	}
	if r.cfg.Available == nil {
		return nil
	}
	return r.cfg.Available()
}

func expired(e entry, now time.Time, ttl time.Duration) bool {
	return now.Sub(e.lastActive) > ttl
}

// hashIndex FNV-1a 哈希取模（antigravity 双段分配的稳定散列）。
func hashIndex(key string, n int) int {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h % uint32(n))
}

// ExtractKey 从请求体提取会话键；按下列顺序依次尝试，找不到时回退到
// 内容派生的稳定键（见 deriveKey），仍为空则返回空串（绝不失败）。
//  1. metadata.conversation_id
//  2. metadata.conversationId
//  3. conversation_id
//  4. conversationId
//  5. prompt_cache_key（OpenAI 前缀缓存键，见下）
//  6. 派生键：system 提示词 + 首条用户消息的哈希（客户端不发会话 id 时的回退，
//     带 user_id 的请求不派生——见下方契约说明）
//
// 前 5 项均为 conversation 维度（对话级）。metadata.user_id 不再作为粘性键
// （P1-anti-monopoly 剔除）：user 维度粒度过粗——一个 user 的全部并行对话
// 会钉同一账号（粘性范围远大于上游 prompt cache 的对话级边界），且曾抢占顶层
// conversation_id 的优先级。剔除后发 user_id 的客户端回落加权轮换（与无标识
// 客户端同路径），旧 user_id 绑定靠 TTL 自然过期，键消失不产生脏绑定。
//
// issue #35：客户端实际发 camelCase 的 conversationId，此前只识别 snake_case，
// 导致粘性路由不命中、同对话轮转不同账号、上游上下文缓存 miss。现两种命名均识别，
// snake_case 优先级高于 camelCase（同值不同名命中同一对话时返回相同值，天然不混用）。
//
// 第 5 项 prompt_cache_key：pi-ai 驱动的客户端（dsh 等）把会话 ID 放在这个 OpenAI
// 前缀缓存字段里（而非 conversation_id），网关在 upstream 侧本就认它（见
// InjectPromptCacheKey 优先级 1：客户端自带则原值保留）。纳入识别后，这类客户端
// 无需改配置即可命中粘性。置于显式会话键之后、派生键之前，绝不抢占 conversation
// 维度的优先级。
//
// 派生键的 user_id 抑制（P1-anti-monopoly 契约在 fallback 路径的延伸）：body 携带
// metadata.user_id 或顶层 user_id 时**不派生**。ExtractKey 有意剔除 user_id 作粘性键
// （user 维度粒度过粗——一个 user 的全部并行对话会被钉到同一账号），若派生路径不设
// 此闸，只发 user_id 的请求会借内容哈希重新获得粘性，使该契约在 fallback 路径失效
// （上游 #169 同款回归修正）。这类客户端回落加权轮换。
// TooLongForStick 报告该请求是否「太长，不该参与会话粘性绑定」。
// max<=0 表示不启用（恒 false）。
//
// 为什么要把超长对话排除在粘性之外：超长 body 在长连接上更易断连，重试若仍钉在
// 同一个号、同一条上游路径上会重演失败；改走池内轮换可以把风险摊开。代价是这类
// 对话每轮都 miss 前缀缓存，所以默认关闭（max=0），只给「超大 body 稳定复现断连」
// 的部署留开关。
func TooLongForStick(body []byte, max int) bool {
	if max <= 0 {
		return false
	}
	n, ok := jsonscan.CountMessages(body, max)
	if !ok {
		return false // 数不清就不做判断，保持原行为
	}
	return n > max
}

// SessionHeader 客户端声明的会话 ID 请求头（对齐上游 BuddyHub 的 X-BuddyHub-Session-ID）。
//
// 为什么需要它：ExtractKey 的派生键取 system + 首条 user，客户端（Hermes 等）压缩上下文
// 后这两个位置的内容都会被改写，派生键随之漂移——压缩前后被分配到不同账号，上游
// prompt cache 按账号隔离（cache_key 掺 uid），整段前缀直接 miss。
// 显式声明的会话 ID 不随压缩变化，是压缩前后仍是「同一会话」的唯一稳定来源。
const SessionHeader = "X-BuddyHub-Session-ID"

// headerKeyPrefix 头派生键的命名空间：与显式会话 id（原值）和内容派生键（"d-"）隔离，
// 避免客户端头值恰好长得像另一类键时被混用。
const headerKeyPrefix = "h-"

// ExtractKeyWithHeader 与 ExtractKey 相同，但优先采用客户端声明的会话头。
//
// 头非空即视为「客户端明确说这就是同一会话」，优先于 body 里的任何键和内容派生键
// （对齐上游 RequestContext::new：session_hint 非空时直接以它为会话键）。
// 头值做 sha256 派生而不是原值入键：客户端字符串长度/字符集不受控，直接进内存 map
// 与 Redis 键既无界也可能带分隔符；派生后恒为定长 hex，且同一头值恒得同值。
//
// 空 body 也认头（上游同样只看 hint）：纯工具续写/无 messages 的请求仍要保持会话。
func ExtractKeyWithHeader(body []byte, sessionID string) string {
	if sessionID = strings.TrimSpace(sessionID); sessionID != "" {
		sum := sha256.Sum256([]byte(sessionID))
		return headerKeyPrefix + hex.EncodeToString(sum[:16])
	}
	return ExtractKey(body)
}

func ExtractKey(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	// 快路径：单遍扫描读显式会话键（线上这条占 chat 请求 CPU 的 ~10%——此前
	// 为了读 1~2 个短字符串，要把整个 100~500KB body 解析成 map）。
	// 未命中时只有派生键一条路，那需要读消息内容，回落整树解析。
	if key, hasUser, ok := explicitSessionKey(body); ok {
		if key != "" {
			return key
		}
		if hasUser {
			// user 维度标识存在 → 不派生（anti-monopoly 契约），不必再看消息内容。
			return ""
		}
	}
	bodyParses.Add(1)
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return ""
	}
	if meta, ok := obj["metadata"].(map[string]any); ok {
		if v := strOrEmpty(meta["conversation_id"]); v != "" {
			return v
		}
		if v := strOrEmpty(meta["conversationId"]); v != "" {
			return v
		}
	}
	if v := strOrEmpty(obj["conversation_id"]); v != "" {
		return v
	}
	if v := strOrEmpty(obj["conversationId"]); v != "" {
		return v
	}
	// 5. prompt_cache_key：OpenAI 系的会话级前缀缓存键，语义就是"同一会话复用同一
	//    前缀"，与粘性诉求同源。放显式会话键之后、派生键之前，不抢占优先级。
	if v := strOrEmpty(obj["prompt_cache_key"]); v != "" {
		return v
	}
	// 派生回退闸：带 user 维度标识的请求不派生（契约见上）。
	if hasUserIDKey(obj) {
		return ""
	}
	return deriveKey(obj)
}

// explicitSessionKey 单遍扫描读 5 个显式会话键（顺序与 ExtractKey 一致：
// metadata 优先、snake 优先于 camel，prompt_cache_key 最后）。
// ok=false 表示扫描器走不通，调用方必须回落整树解析。
// 顺带读出 user_id 是否存在——派生回退闸要它，省掉一次整树解析。
func explicitSessionKey(body []byte) (key string, hasUser bool, ok bool) {
	res := jsonscan.Lookup(body, jsonscan.Query{
		Top:        []string{"conversation_id", "conversationId", "prompt_cache_key", "user_id"},
		Nested:     "metadata",
		NestedKeys: []string{"conversation_id", "conversationId", "user_id"},
	})
	if !res.Ok {
		return "", false, false
	}
	hasUser = res.Get("user_id") != "" || res.GetNested("user_id") != ""
	switch {
	case res.GetNested("conversation_id") != "":
		return res.GetNested("conversation_id"), hasUser, true
	case res.GetNested("conversationId") != "":
		return res.GetNested("conversationId"), hasUser, true
	case res.Get("conversation_id") != "":
		return res.Get("conversation_id"), hasUser, true
	case res.Get("conversationId") != "":
		return res.Get("conversationId"), hasUser, true
	case res.Get("prompt_cache_key") != "":
		return res.Get("prompt_cache_key"), hasUser, true
	}
	return "", hasUser, true
}

// hasUserIDKey 报告已解析 body 是否携带 user 维度标识（metadata.user_id 或顶层
// user_id，非空字符串才算）。只用于派生回退闸（ExtractKey）；解析失败按无处理。
func hasUserIDKey(obj map[string]any) bool {
	if meta, ok := obj["metadata"].(map[string]any); ok {
		if strOrEmpty(meta["user_id"]) != "" {
			return true
		}
	}
	return strOrEmpty(obj["user_id"]) != ""
}

// derivedKeyPrefix 派生键前缀，与显式会话 id 的命名空间隔离：
// 即便客户端恰好传了形如 "d-<hex>" 的显式 id 也不至于与派生键混淆（显式 id 优先返回）。
const derivedKeyPrefix = "d-"

// IsDerivedKey 报告 key 是不是 DeriveCacheKey（内部 deriveKey）产出的内容派生键（d- 前缀）。
// 归档的对话归集要标来源：派生键是网关按内容推测的，不能和客户端声明的会话键
// 混成一类——同一句开场白开两个对话会被并成一笔，面板得能看出这一点。
func IsDerivedKey(key string) bool {
	return strings.HasPrefix(key, derivedKeyPrefix)
}

// DeriveCacheKey 仅供 prompt_cache_key / X-Conversation-ID 的会话段使用：与
// ExtractKey 的第 6 项同源（system + 首条 user 的哈希），但**不设 user_id 闸**。
//
// 为什么需要它：ExtractKey 对带 user_id 的请求返回空串，那是「不把 user 钉到某个账号」
// 的契约（user 维度太粗）；但空串会让 prompt_cache_key 退化成**每账号一个常量槽**
// （buildCacheKey(uid, "")），同一账号上所有对话互相覆盖前缀缓存——交错对话时每个
// 切换点都是一次大前缀全 miss（实测上报：glm-5.3 120k 上下文周期性命中 0.2%）。
// 缓存槽按对话隔离与账号绑定是两件事：本函数只影响前者，粘性绑定仍看 ExtractKey。
func DeriveCacheKey(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	bodyParses.Add(1)
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return ""
	}
	return deriveKey(obj)
}

// deriveKey 从消息内容派生稳定会话键：SHA-256(system 文本 + 首条 user 文本) 前 16 字节。
//
// 为什么用「system + 首条 user」而不是全部消息：
//   - 多轮对话里历史消息每轮追加，全量哈希会每轮变化 → 粘性完全失效；
//   - system 与首条 user 在一次对话中恒定，足以区分不同对话；
//   - 同一会话多轮请求 → 同一键 → 稳定粘住同一账号（上游 prompt 缓存命中）。
//
// 取不到用户文本（纯图片等）时返回空串：不粘性，退回普通轮换（安全降级）。
func deriveKey(obj map[string]any) string {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return ""
	}
	systemText, firstUserText := "", ""
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		text := messageText(msg["content"])
		switch strOrEmpty(msg["role"]) {
		case "system", "developer":
			if systemText == "" {
				systemText = text
			}
		case "user":
			if firstUserText == "" {
				// 首条 user 用内容签名（ids.go contentSignature）而非纯文本提取：
				// 纯图片轮（无 text part）在 messageText 下恒空串 → 派生键失效
				//（首图会话的粘性盲区）；签名口径下图片 part 以 [type:摘要] 入键。
				firstUserText = userContentSignature(msg["content"])
			}
		}
		if firstUserText != "" && systemText != "" {
			break // 都已拿到：停止遍历长历史
		}
	}
	if firstUserText == "" {
		return "" // 无用户消息：无从归属会话
	}
	// 掺入调用方（user_id）：键只由 system + 首条 user 决定时，不同下游用户的开场白
	// 相同就会撞同一个键、被钉到同一个账号（#234）。掺入后不同用户不再合并，同一用户
	// 的同一段对话仍然稳定 —— 这是把维度**加细**，不是退回「user 一维」。
	sum := sha256.Sum256([]byte(callerIDOf(obj) + "\x00" + systemText + "\x00" + firstUserText))
	return derivedKeyPrefix + hex.EncodeToString(sum[:16])
}

// callerIDOf 请求侧能拿到的「谁在发」：metadata.user_id 优先，其次顶层 user_id。
// 都没有返回空串（键与掺入前一致，老客户端零回归）。
func callerIDOf(obj map[string]any) string {
	if meta, ok := obj["metadata"].(map[string]any); ok {
		if v := strOrEmpty(meta["user_id"]); v != "" {
			return v
		}
	}
	return strOrEmpty(obj["user_id"])
}

// userContentSignature 把已解析的 content（any）转回 RawMessage 后取**会话级稳定**
// 签名，供 deriveKey（粘性键）专用。与 TurnKey 的 contentSignature（全文摘）不同：
// 文本 part 照常拼接；非文本 part 只入 "[type]" 占位**不入内容摘要**——同一逻辑
// 图片的 URL 逐轮变化（签名 URL/重编码 base64）是真实场景，内容摘要入键会让
// 派生键随轮漂移、粘性名存实亡（fork 既有契约：image url changes must not
// break derived key stability）。占位仍能区分"有无图片/图片数量"，纯图片首条
// 消息（无 text part）由此可派生非空键（首图会话粘性盲区修复，对齐上游 G1
// 的目标语义而保留 fork 的稳定性口径）。marshal 失败按无内容处理（不伪造）。
func userContentSignature(content any) string {
	raw, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	st := strings.TrimSpace(string(raw))
	if st == "" || st == "null" {
		return ""
	}
	if st[0] == '"' {
		var str string
		if json.Unmarshal(raw, &str) != nil {
			return ""
		}
		return str
	}
	if st[0] != '[' {
		return ""
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	hasNonText := false
	for _, pr := range parts {
		var p struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(pr, &p) != nil {
			return ""
		}
		if p.Type == "" || p.Type == "text" {
			b.WriteString(p.Text)
			continue
		}
		hasNonText = true
		b.WriteString("\n[" + p.Type + "]\n")
	}
	out := b.String()
	if !hasNonText {
		return out
	}
	return strings.TrimSpace(out)
}

// messageText 提取消息 content 的文本表示。
// 兼容：字符串 / [{type:"text",text:"..."}] 数组（OpenAI 多模态）；其他类型取空。
func messageText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, part := range v {
			if p, ok := part.(map[string]any); ok {
				sb.WriteString(strOrEmpty(p["text"]))
			}
		}
		return sb.String()
	}
	return ""
}

// strOrEmpty 把 JSON 字符串字段安全转 string（非字符串类型返回空）。
func strOrEmpty(v any) string {
	s, _ := v.(string)
	return s
}

// bodyParses 本包对请求体做整树 JSON 解析的次数（观测/回归用）。
// ExtractKey / ResolveConversationID 在有显式会话键时必须 0 次——那时它们只需
// 读一两个短字符串，整树解析 100~500KB 的 body 是纯浪费（线上占 chat CPU ~19%）。
var bodyParses atomic.Int64

// ParseCount 返回本包累计的整树解析次数（供测试与面板观测）。
func ParseCount() int64 { return bodyParses.Load() }

// ResetParseCount 归零计数（供测试）。
func ResetParseCount() { bodyParses.Store(0) }
