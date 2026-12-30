// 持久化：本地 state.json 落盘/加载、Redis 快照镜像（StoreSnapshotter）、
// 后台 flusher、择新恢复（RestoreFromSnapshot）。
package pool

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
)

var flushInterval = 5 * time.Second

// persistLogEvery 连续落盘失败每 N 次打一条提醒（flusher 5s 一把 ≈ 1 分钟一次），
// 避免磁盘持续满/权限丢失时日志刷屏。
const persistLogEvery = 12

// snapshot 池状态快照（Redis 镜像用）。与本地 state.json 同源（stateFile），
// 额外带 savedAt 时间戳供"择新恢复"（比较本地与 Redis 快照的新旧）。
type snapshot struct {
	stateFile
	SavedAt time.Time `json:"saved_at"`
}

// Pool 账号池。
type StoreSnapshotter interface {
	SaveState(data []byte)
	LoadState() ([]byte, bool)
}

// RestoreFromSnapshot 择新恢复：比较本地 state.json 与 Redis 快照，采用较新者。
//
// 本地**可用**时按新旧择一（快照不早于本地 → 采用快照，否则本地优先）；本地**不可用**
// （state.json 缺失或不可读，典型为首次在新卷/新节点启动）时**采用快照**——此时本地根本
// 没有可"优先"的状态，快照是本轮唯一的运行态来源，这正是快照作为「启动恢复备份」的核心
// 场景。分支情形：无快照 / 快照无 savedAt → 本地优先（无判据可比）。
//
// 每种情形都打一条对应的恢复来源日志，便于对账。必须在 SyncToDir 之前调用
// （SyncToDir 只增删不入值：值只能来自本地 load 或本函数采用快照）。
func (p *Pool) RestoreFromSnapshot() {
	store := p.store
	if store == nil || p.stateFp == "" {
		return
	}
	localInfo, localErr := os.Stat(p.stateFp)
	raw, ok := store.LoadState()
	if !ok {
		if localErr == nil {
			log.Printf("pool: 恢复来源=本地 state.json（无 Redis 快照）")
		}
		return
	}
	var snap snapshot
	if json.Unmarshal(raw, &snap) != nil || snap.SavedAt.IsZero() {
		// 快照无 savedAt：无法比较新旧，本地优先。
		log.Printf("pool: 恢复来源=本地 state.json（Redis 快照无 saved_at）")
		return
	}
	if localErr != nil {
		// 本地不可用 → 采用快照（本地没有可"优先"的状态）。
		//
		// 旧实现把该情形与「本地较新」合并成同一个 fall-through：既不改内存、不置 dirty
		//（有效快照被静默丢弃），又打出"本地 state.json（较新于 Redis 快照 …）"——一次
		// 从未发生过的比较，把排障引向根本不存在的本地文件；随后 SyncToDir 只增删不入值，
		// 全池运行态（credits/冷却/熔断计数/usedSeq/lastUsed）被清零。
		p.adoptSnapshot(snap)
		log.Printf("pool: 恢复来源=Redis 快照 (saved_at=%s)（本地 state.json 不可用: %v）",
			snap.SavedAt.Format(time.RFC3339), localErr)
		return
	}
	if !localInfo.ModTime().After(snap.SavedAt) {
		// 快照不早于本地 → 采用快照。
		p.adoptSnapshot(snap)
		log.Printf("pool: 恢复来源=Redis 快照 (saved_at=%s)", snap.SavedAt.Format(time.RFC3339))
		return
	}
	// 走到这里必然是「本地存在且严格新于快照」，日志结论属实。
	log.Printf("pool: 恢复来源=本地 state.json（较新于 Redis 快照 %s）", snap.SavedAt.Format(time.RFC3339))
}

// Acquire 为账号占一个在途名额；false 表示该账号已达上限（或不存在）。
// 必须在成功 Pick 后调用；调用方负责 defer Release。
func (p *Pool) startFlusher() {
	stopCh := make(chan struct{})
	// 在启动 goroutine 前同步写入（避免与测试对 flushInterval 的恢复写竞争）；
	// stopCh 同步登记，Close 才能可靠停止（New 与 startFlusher 之间无并发窗口）。
	p.stopCh = stopCh
	interval := flushInterval
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				p.mu.Lock()
				// 落盘失败 → 把 dirty 置回：变更仍待写，下一 tick 重试（失败日志由
				// notePersistFail 节流）。此前 dirty 在写盘前就被清掉，一败即永久搁置。
				if p.dirty.Swap(false) && !p.saveLocked() {
					p.dirty.Store(true)
				}
				p.mu.Unlock()
			case <-stopCh:
				return
			}
		}
	}()
}

// Flush 同步把内存状态落盘（幂等：无变更不写盘）。供进程退出前调用。
func (p *Pool) Flush() {
	p.mu.Lock()
	if p.dirty.Swap(false) && !p.saveLocked() {
		p.dirty.Store(true) // 同上：失败置回，留给下一次 Flush/后台 tick 重试
	}
	p.mu.Unlock()
}

// Add 加入账号；已存在则保留原状态、更新凭证（upsert 单账号，不影响其他账号）。
func (p *Pool) load() {
	// safefile.Read：正文坏（掉电留全 0、被截断）时回退 state.json.bak，两边都坏
	// 才放弃。文件不存在是首次启动，保持静默。
	raw, err := safefile.Read(p.stateFp, nil)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("pool: state.json 不可用（%v），跳过本地状态恢复: %s", err, p.stateFp)
		}
		return
	}
	var sf stateFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		// 损坏/截断的 state.json（写盘中途崩溃、磁盘满、手工改坏）此前被静默丢弃：
		// 池子以 0 账号启动、credits/冷却/熔断计数全丢，而日志里一个字都没有——运维
		// 只能看到"账号全没了"。原文件保留（供人工恢复），但必须留一条痕迹；
		// 与 credithist 对同类解析失败的处理对齐。
		log.Printf("pool: state.json 解析失败（%v），跳过本地状态恢复，原文件保留待人工处理: %s", err, p.stateFp)
		return
	}
	p.applyAccountsLocked(sf.Accounts)
	p.applyRulesLocked(sf.ModelRules)
	p.loadParkedLocked(sf.Parked)
	p.loadWindowsLocked(sf.Windows, time.Now())
}

// loadParkedLocked 恢复暂存的号：复用 applyAccountsLocked 的整套清洗，再把结果挪进 parked。
// 同一个 uid 若也在 accounts 里（异常数据），以池里的为准。调用方持 p.mu。
func (p *Pool) loadParkedLocked(parked map[string]stateAccount) {
	if len(parked) == 0 {
		return
	}
	live := p.byUID
	p.byUID = map[string]*entry{}
	p.applyAccountsLocked(parked)
	restored := p.byUID
	p.byUID = live
	for uid, e := range restored {
		if _, inPool := live[uid]; inPool || len(p.parked) >= maxParked {
			continue
		}
		if p.parked == nil {
			p.parked = map[string]*entry{}
		}
		p.parked[uid] = e
	}
}

// applyRulesLocked 装载规则表并重算每个账号的运行态集合。调用方必须已持有 p.mu。
// 顺序上必须在 applyAccountsLocked 之后（账号引用先落地，再展开），但展开时不改写
// e.ruleIDs——否则「规则还没装载」会被当成「规则已被删除」，重启一次就丢引用。
func (p *Pool) applyRulesLocked(rules []ModelRule) {
	if p.rules == nil {
		p.rules = map[string]ModelRule{}
	}
	for _, r := range rules {
		if r.ID == "" || len(r.Models) == 0 {
			continue
		}
		if r.Mode != RuleModeAllow {
			r.Mode = RuleModeDeny
		}
		p.rules[r.ID] = r
	}
	p.recomputeRulesLocked()
}

// applyAccountsLocked 用持久化账号状态覆盖/插入 byUID（placeholder 凭证，Add 时换全）。
// 本地 load() 与 Redis 快照恢复共用；调用方必须已持有 p.mu。
func (p *Pool) applyAccountsLocked(accounts map[string]stateAccount) {
	now := time.Now()
	migratedState := false
	for uid, s := range accounts {
		// err_total 优先；旧文件的 err_count（连续错误）作一次性迁移源映射进来（二者取较大者，
		// 尽最大可能保留历史观测信号——旧语义下 err_count 也真实发生过错误，不应丢）。
		errTotal := s.ErrTotal
		if int64(s.ErrCount) > errTotal {
			errTotal = int64(s.ErrCount)
		}
		e := &entry{
			a:                        &auth.Auth{UID: uid}, // placeholder，Add 时会换成完整凭证
			credits:                  s.Credits,
			creditsRemainder:         s.CreditsRemainder,
			creditsTotal:             s.CreditsTotal,
			creditSnapshotRemain:     float64(s.Credits) + s.CreditsRemainder,
			creditsExpiring:          s.CreditsExpiring,
			creditsEarliestExpiry:    s.CreditsEarliestExpiry,
			creditsEarliestRemaining: s.CreditsEarliestRemaining,
			disabled:                 s.Disabled,
			paused:                   s.Paused,
			group:                    s.Group,
			remark:                   s.Remark,
			ruleIDs:                  append([]string(nil), s.ModelRules...),
			reason:                   s.Reason,
			disabledAt:               s.DisabledAt,
			until:                    s.Until,
			coolKind:                 s.CoolKind,
			successCount:             s.SuccessCount,
			errTotal:                 errTotal,
			lastErr:                  s.LastErr,
			lastSuccess:              s.LastSuccess,
			lastCheckinDay:           s.LastCheckinDay,
			tokenUsage:               s.TokenUsage,
			softStreak:               s.SoftStreak,
			sessionDeadFails:         s.SessionDeadFails,
			consecutiveFails:         s.ConsecutiveFails,
		}
		// 每账号每日积分预算：只恢复「当日」的计数；跨天的旧账丢弃。
		if s.DailyCreditDay == cst.Day(now) && s.DailyCreditSpent > 0 {
			e.dailyDay = s.DailyCreditDay
			e.dailySpent = s.DailyCreditSpent
		}
		// 亚积分余量合法性：越界/非有限值（旧数据或手改）清 0，保守回退整数口径。
		if math.IsNaN(e.creditsRemainder) || math.IsInf(e.creditsRemainder, 0) || e.creditsRemainder < -0.5 || e.creditsRemainder >= 0.5 {
			e.creditsRemainder = 0
			migratedState = true
		}
		// 到期快照按当前时刻惰性清洗：已过期、零剩余或超出总余额的脏数据不恢复。
		if e.creditsExpiring < 0 {
			e.creditsExpiring = 0
		}
		if e.creditsExpiring > e.credits {
			e.creditsExpiring = e.credits
		}
		if e.creditsEarliestRemaining < 0 || e.creditsEarliestRemaining > e.credits {
			e.creditsEarliestRemaining = 0
		}
		if e.creditsEarliestRemaining == 0 || e.creditsEarliestExpiry.IsZero() || !now.Before(e.creditsEarliestExpiry) {
			e.creditsEarliestExpiry = time.Time{}
			e.creditsEarliestRemaining = 0
		}
		// 按日到期批次：惰性剔除已过期/零剩余条目；有批次时以批次为准同步最早批次，
		// 保证重启后首页快照与明细仍同口径。
		e.expiryBuckets = sanitizeExpiryBuckets(s.CreditsExpiryBuckets, now)
		if len(e.expiryBuckets) > 0 {
			e.creditsEarliestExpiry = e.expiryBuckets[0].ExpireAt
			e.creditsEarliestRemaining = e.expiryBuckets[0].Remain
		}
		// 熔断器持久化恢复：breakerUntil 未过期才恢复（过期不复活），retryCount 仅在
		// 熔断仍有效时保留（否则归零，不保留无用退避指数）。
		if s.BreakerUntil != nil && now.Before(*s.BreakerUntil) {
			e.breakerUntil = *s.BreakerUntil
			e.retryCount = s.RetryCount
		}
		// 连败降权：未过期才恢复（过期/零值不写不复活）。
		if s.DegradeUntil != nil && now.Before(*s.DegradeUntil) {
			e.degradeUntil = *s.DegradeUntil
		}
		// 模型级独立冷却（6004 重置墙钟 / 11102 负缓存）：惰性过滤已过期条目。
		if len(s.ModelCooldowns) > 0 {
			for m, mc := range s.ModelCooldowns {
				if mc.Until.IsZero() || !now.Before(mc.Until) {
					continue
				}
				if e.modelCooldowns == nil {
					e.modelCooldowns = map[string]modelCooldown{}
				}
				e.modelCooldowns[m] = modelCooldown{Until: mc.Until, ResetAt: mc.ResetAt, Reason: mc.Reason, AuditOnly: mc.AuditOnly}
			}
		}
		// 手动关闭 (账号, 模型)：**无过期过滤**——它是永久语义，
		// 与冷却（过期即弃）不同，不得被惰性清理顺手删掉。
		if len(s.ModelOff) > 0 {
			e.modelOff = map[string]modelOff{}
			for m, o := range s.ModelOff {
				e.modelOff[m] = modelOff{Since: o.Since, Note: o.Note}
			}
		}
		// 成本账本：惰性过滤过期（modelCostTTL 外不恢复）+ 剔除结构破损条目
		// （负/非有限 per1k / 零 LastSeen）。旧版缺失 credit 与真实 0 混为同一
		// 记录形态；仅对「缺少可信标记的零价条目」降为未知（迁移一次），
		// 正价旧记录保持可用（迁移上游 PR #104）。
		if len(s.ModelCosts) > 0 {
			for m, mc := range s.ModelCosts {
				if mc.LastSeen.IsZero() || now.Sub(mc.LastSeen) > modelCostTTL || mc.CostPer1k < 0 || math.IsNaN(mc.CostPer1k) || math.IsInf(mc.CostPer1k, 0) {
					continue
				}
				if mc.CostPer1k == 0 && !mc.CreditVerified {
					migratedState = true
					continue
				}
				if e.modelCost == nil {
					e.modelCost = map[string]modelCostEntry{}
				}
				e.modelCost[m] = modelCostEntry{CostPer1k: mc.CostPer1k, LastSeen: mc.LastSeen, Samples: mc.Samples, CreditVerified: mc.CreditVerified}
			}
		}
		p.byUID[uid] = e
	}
	// 账号引用先落地，再按规则本体展开（顺序反了会把引用当成脏数据）。
	p.recomputeRulesLocked()
	if migratedState {
		p.dirty.Store(true)
	}
}

// applySnapshotLocked 用 Redis 快照覆盖内存状态（已在择新判定后采用）。调用方必须已持有 p.mu。
// adoptSnapshot 采用 Redis 快照为当前池状态，并置 dirty 让下一次落盘把它物化回本地
// state.json（否则快照只在内存生效，下次崩溃恢复又回到旧本地文件）。
func (p *Pool) adoptSnapshot(s snapshot) {
	p.mu.Lock()
	p.applySnapshotLocked(s)
	p.mu.Unlock()
	p.dirty.Store(true)
}
func (p *Pool) applySnapshotLocked(s snapshot) {
	p.byUID = map[string]*entry{}
	p.parked = nil
	p.windows = nil
	p.applyAccountsLocked(s.Accounts)
	p.applyRulesLocked(s.ModelRules)
	p.loadParkedLocked(s.Parked)
	p.loadWindowsLocked(s.Windows, time.Now())
}

// saveLocked 落盘当前状态（调用方须持 p.mu）。返回是否成功：调用方在"先清 dirty
// 再写盘"的路径上必须依据返回值把 dirty 置回，否则写盘失败后 dirty 已被清掉、磁盘
// 恢复也不会补写，这段内存变更要等到下一次状态变更才碰巧落盘（进程在此期间退出就丢）。
func (p *Pool) saveLocked() bool {
	if p.stateFp == "" {
		return true
	}
	sf := p.stateOverviewLocked()
	raw, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		p.notePersistFail(err)
		return false
	}
	if dir := filepath.Dir(p.stateFp); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	// safefile：fsync 后 rename（掉电不会留下全 0 的 state.json），并把上一份
	// 有效内容留成 .bak —— 读到坏文件时兜底，冷却/停牌状态不至于一次掉电全丢。
	if err := safefile.WriteKeep(p.stateFp, raw, 0o600); err != nil {
		p.notePersistFail(err)
		return false
	}
	if p.persistFails > 0 {
		// 从连续失败中恢复：打一条恢复日志，避免"错误打完却无人知道已恢复"。
		log.Printf("pool: state.json 落盘恢复（此前连续失败 %d 次）", p.persistFails)
		p.persistFails = 0
	}
	// 同步镜像一份快照到 Redis（fire-and-forget），与本地 state.json 并存作恢复备份。
	if p.store != nil {
		snapRaw, err := json.Marshal(snapshot{stateFile: sf, SavedAt: time.Now()})
		if err == nil {
			p.store.SaveState(snapRaw)
		}
	}
	return true
}

// notePersistFail 记录一次本地 state.json 落盘失败，并按节流规则决定是否打日志：
// 首败（状态成功→失败）打完整错误、每 persistLogEvery 次连续失败打一条提醒、
// 其余连续失败静默（flusher 5s 一把，磁盘持续满时不刷屏）。
// 恢复成功的日志由 saveLocked 在成功路径统一打。与 redisstore 三处异步写的
// "失败仅打日志、不向上抛"范式对齐，但落盘失败对运维是盲区，故多一层节流（notification）。
func (p *Pool) notePersistFail(err error) {
	if p.persistFails == 0 {
		log.Printf("pool: state.json 落盘失败: %v", err)
	} else if p.persistFails%persistLogEvery == 0 {
		log.Printf("pool: state.json 连续落盘失败 %d 次: %v", p.persistFails, err)
	}
	p.persistFails++
}

// stateOverviewLocked 收集当前内存状态为 stateFile（供落盘 + 快照镜像复用）。调用方必须已持 p.mu。
func (p *Pool) stateOverviewLocked() stateFile {
	now := time.Now()
	sf := stateFile{Accounts: map[string]stateAccount{}}
	for uid, e := range p.byUID {
		sf.Accounts[uid] = stateOf(e, now)
	}
	// 热重载暂存的号也落盘：进程在文件缺席期间重启，文件回来时禁用、暂停、分组照样复活。
	for uid, e := range p.parked {
		if sf.Parked == nil {
			sf.Parked = map[string]stateAccount{}
		}
		sf.Parked[uid] = stateOf(e, now)
	}
	sf.Windows = p.windowsStateLocked(now)
	// 规则表整体写出：规则本体 + 每个账号的引用都在一张 state.json 里，
	// 单文件快照才不会出现「账号指向了不存在的规则」。
	if len(p.rules) > 0 {
		ids := make([]string, 0, len(p.rules))
		for id := range p.rules {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		sf.ModelRules = make([]ModelRule, 0, len(ids))
		for _, id := range ids {
			sf.ModelRules = append(sf.ModelRules, p.rules[id])
		}
	}
	return sf
}

// stateOf 一个条目的持久化形态（落盘与快照镜像共用）。调用方持 p.mu。
func stateOf(e *entry, now time.Time) stateAccount {
	s := stateAccount{
		Credits:                  e.credits,
		CreditsRemainder:         e.creditsRemainder,
		CreditsTotal:             e.creditsTotal,
		Disabled:                 e.disabled,
		Paused:                   e.paused,
		Group:                    e.group,
		Remark:                   e.remark,
		SuccessCount:             e.successCount,
		ErrTotal:                 e.errTotal,
		LastSuccess:              e.lastSuccess,
		LastErr:                  e.lastErr,
		LastCheckinDay:           e.lastCheckinDay,
		TokenUsage:               e.tokenUsage,
		SoftStreak:               e.softStreak,
		SessionDeadFails:         e.sessionDeadFails,
		ConsecutiveFails:         e.consecutiveFails,
		CreditsExpiring:          e.creditsExpiring,
		CreditsEarliestExpiry:    e.creditsEarliestExpiry,
		CreditsEarliestRemaining: e.creditsEarliestRemaining,
		CreditsExpiryBuckets:     append([]ExpiryBucket(nil), e.expiryBuckets...),
		ModelRules:               append([]string(nil), e.ruleIDs...),
	}
	// 日预算计数：只落当天的数（跨天不落，重启时同口径丢弃）。
	if e.dailyDay == cst.Day(now) && e.dailySpent > 0 {
		s.DailyCreditSpent = e.dailySpent
		s.DailyCreditDay = e.dailyDay
	}
	// 账号级冷却字段：仅禁用或仍在冷却时限内落盘（与熔断/降权同款惰性清洗）。
	// 软冷却按墙钟到期、字段本身不清理，无条件落盘会让过期 reason 在 state.json 里
	// 长生不老并被重启原样拾回（issue #207-4）。
	if e.disabled || (!e.until.IsZero() && now.Before(e.until)) {
		s.Reason, s.Until, s.CoolKind = e.reason, e.until, e.coolKind
		s.DisabledAt = e.disabledAt
	}
	// 熔断截止：仅未过期才落盘（指针 nil 才能被 omitempty 真省略）。
	if !e.breakerUntil.IsZero() && now.Before(e.breakerUntil) {
		u := e.breakerUntil
		s.BreakerUntil = &u
		s.RetryCount = e.retryCount
	}
	// 连败降权截止：仅未过期才落盘。
	if !e.degradeUntil.IsZero() && now.Before(e.degradeUntil) {
		u := e.degradeUntil
		s.DegradeUntil = &u
	}
	// 模型级独立冷却：惰性过滤已过期条目（Hits 不落盘，重启后 11102 退避从基数重学）。
	if len(e.modelCooldowns) > 0 {
		for m, mc := range e.modelCooldowns {
			if mc.Until.IsZero() || !now.Before(mc.Until) {
				continue
			}
			if s.ModelCooldowns == nil {
				s.ModelCooldowns = map[string]stateModelCooldown{}
			}
			s.ModelCooldowns[m] = stateModelCooldown{Until: mc.Until, ResetAt: mc.ResetAt, Reason: mc.Reason, AuditOnly: mc.AuditOnly}
		}
	}
	// 手动关闭：全量写出（无过期概念，永久保留）。
	if len(e.modelOff) > 0 {
		s.ModelOff = map[string]stateModelOff{}
		for m, o := range e.modelOff {
			s.ModelOff[m] = stateModelOff{Since: o.Since, Note: o.Note}
		}
	}
	// 成本账本：惰性过滤过期观测（modelCostTTL 外不写——陈旧价格不复活）。
	if len(e.modelCost) > 0 {
		for m, mc := range e.modelCost {
			if mc.LastSeen.IsZero() || now.Sub(mc.LastSeen) > modelCostTTL {
				continue
			}
			if s.ModelCosts == nil {
				s.ModelCosts = map[string]stateModelCost{}
			}
			s.ModelCosts[m] = stateModelCost{CostPer1k: mc.CostPer1k, LastSeen: mc.LastSeen, Samples: mc.Samples, CreditVerified: mc.CreditVerified}
		}
	}
	return s
}
