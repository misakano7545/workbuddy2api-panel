// 选号：Pick 簇（healthy 成本分层 + 快过期虚拟实例权重 + 全冷却兜底 + 在途占满过滤）。
package pool

import (
	"log"
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
)

// Pick 单一选号入口（无请求级轮换、无 realm 过滤，模型感知缺省账号级）。
// 需要请求级轮换（tried）或分池（realm）时用 PickExcludingForRealm。
func (p *Pool) Pick() *auth.Auth {
	return p.pick(nil, "", "")
}

// PickExcluding 同上，但跳过 tried 中的 uid（请求级轮换）。
// 挑选策略：healthy 账号中按权重取前 5 名，再在 Top5 内按同一权重加权随机抽签，
// 意图是打散热点，避免永远打同一个账号。
func (p *Pool) PickExcluding(tried map[string]bool) *auth.Auth {
	return p.pick(tried, "", "")
}

// PickExcludingForModel 模型感知选号：等同 PickExcluding，但对「6004 模型级冷却中的
// 账号」进行模型豁免——请求模型与其 trigger 模型不同时视为可用（issue #31）。
// reqModel 为空时即普通 PickExcluding（不影响既有调用语义）。
func (p *Pool) PickExcludingForModel(tried map[string]bool, reqModel string) *auth.Auth {
	return p.pick(tried, reqModel, "")
}

// PickExcludingForRealm 模型感知 + 分池选号：候选集先按 Realm()==realm 过滤
// （realm 空 = 不过滤，退化为 PickExcludingForModel），再按模型健康口径判定。
// 供 handler 在 global/cn 双域下分流（global 模型请求只路由 global 账号）。
func (p *Pool) PickExcludingForRealm(tried map[string]bool, reqModel, realm string) *auth.Auth {
	return p.pick(tried, reqModel, realm)
}

// PickExcludingForRealmCost 媒体派发选号：同 PickExcludingForRealm，但候选还须满足
// 「余额 − 本次预估 cost ≥ 该号保留线」（免费档 / 余额未知 / 保留线 0 不拦）。
// 上游 hub 96085081f：账户级 reserveBlocked 只比「当前余额」，一条 103 积分的视频
// 能把余额 150、保留线 100 的号一次打到 47。
func (p *Pool) PickExcludingForRealmCost(tried map[string]bool, reqModel, realm string, cost float64) *auth.Auth {
	return p.pickCost(tried, reqModel, realm, cost)
}

// pick 在 healthy 候选集中按权重加权随机选出账号，并记录 lastUsed（防并发撞号）。
// reqModel 非空时把健康口径换成 healthyForModel（6004 模型豁免生效）。
// realm 非空时候选过滤叠加 Realm()==realm 谓词（分池选号域）。
func (p *Pool) pick(tried map[string]bool, reqModel, realm string) *auth.Auth {
	return p.pickCost(tried, reqModel, realm, 0)
}

// pickCost 是 pick 的实现；cost > 0 时叠加「扣完本次预估不跌破保留线」的候选过滤。
func (p *Pool) pickCost(tried map[string]bool, reqModel, realm string, cost float64) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	realmOK := func(e *entry) bool { return realm == "" || e.a.Realm() == realm }
	// 不健康 / 在途占满 / 保留积分停牌：都不接单（判据统一在 Pool.selectable；
	// reqModel 非空时用 healthyForModel 口径）。
	selectableOf := func(e *entry) bool { return realmOK(e) && p.selectable(e, now, reqModel, false) }
	// floorBlocked 积分保底拦截判定（实现在 floorBlockedForRealmModel，与粘性路径共用）：
	// 触底 + 收费（本地实测台账 或 上游目录倍率）即拦；免费/未知倍率不受限。
	floorBlocked := func(e *entry) bool { return p.floorBlockedForRealmModel(e, reqModel, realm, now) }
	var cands []*entry
	// exclusiveHeld 只因为「模型免费号调不通」被挡下的号（见下方 relaxation）。
	var exclusiveHeld []*entry
	// expiringCands 到期积分优先清仓硬路由候选（仅硬路由开启时收集）：
	// 必须先满足健康/模型可用/在途未满/当日预算/tried；然后只临时跳过保留积分、
	// 积分保底与媒体保留线，允许把窗口内即将过期的积分烧穿。锁定目标即使 S<H
	// 仍继续入选到 S=0。硬路由在 priority/costTier/share/strategy/weighted 之前返回。
	var expiringCands []expiringFirstCandidate
	// 当前硬路由窗口天数（0 = 关闭）；锁内读取一次，候选循环与选号使用同一快照。
	expiringDays := 0
	if p.expiringFirstEnabled {
		expiringDays = clampExpiringFirstDays(p.expiringFirstDays)
	}
	lockKey := expiringFirstLockKey(reqModel, realm)
	lockedUID := ""
	lockStillEligible := false
	if expiringDays > 0 {
		lockedUID = p.expiringFirstLocks[lockKey]
		if lockedUID != "" {
			if le := p.byUID[lockedUID]; le != nil {
				// 锁是否继续保留看“账号本身是否仍合格”， temporarily in-flight full 不释放：
				// 在途满只是本次请求换替补，不能把全局锁改写到别的号（否则并发下锁抖动）。
				lockStillEligible = p.expiringFirstLockRetains(le, now, expiringDays, reqModel, realm)
			}
		}
	}
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		// 惰性清理过期的模型级冷却与成本台账（两者的 map 都不无限膨胀；
		// status 只读遍历天然跳过过期项，但内存条目必须在此真正删除）。
		e.pruneExpiredModelCooldowns(now)
		e.pruneExpiredModelCosts(now)
		// 到期积分硬路由候选：与常规候选并行收集（常规候选仍用于无窗口目标时的回退）。
		// 用窗口内到期总额 S、紧迫度 U 与最低总额 H 判定；锁定目标可低于 H 继续服务。
		if expiringDays > 0 {
			if st, ok := p.expiringFirstCandidateFor(e, now, expiringDays, lockedUID, reqModel, realm); ok {
				expiringCands = append(expiringCands, expiringFirstCandidate{e: e, stats: st})
			}
		}
		if !selectableOf(e) {
			continue
		}
		if floorBlocked(e) {
			continue // 积分保底：触底号不接实测收费模型（tier 0/1 不受限）
		}
		if p.exclusiveBlockedForRealmModel(e, reqModel, realm) {
			exclusiveHeld = append(exclusiveHeld, e)
			continue // 模型免费号调不通：已知免费的号不接这一单
		}
		if p.mediaReserveBlocked(e, reqModel, cost) {
			continue // 本次扣完会跌破保留线：媒体派发前的硬下限
		}
		cands = append(cands, e)
	}
	// 到期积分优先清仓（硬路由）：只要窗口内存在合格候选，就锁定一个目标号持续烧，
	// 直到其窗口内到期积分 S=0 或目标不可用才换下一个；全池烧完才回退既有路径。
	// 排序按 U（每批剩余 ÷ 距今天数之和）降序，平手最早到期、UID；H 只做入场门槛。
	if expiringDays > 0 {
		if selected := p.pickExpiringFirstLocked(expiringCands, now, expiringDays, reqModel, realm, lockedUID, lockStillEligible); selected != nil {
			selected.lastUsed = now // 锁内即时标记：下一个进入 pick 的 goroutine 立即看到本号已用
			p.pickSeq++
			selected.usedSeq = p.pickSeq
			return selected.a
		}
	}
	// 池里只剩「已知免费」的号：放行。宁可撞一次 11158（随后进模型级负缓存），
	// 也好过把「有号但都没订阅」变成「无号可用」。
	// 跨域借调（realmjoin.go，**默认关闭**）：把借调号并入本域候选集。
	//
	// 与「溢出兜底」的区别：借调号是**始终参与**的正常候选，与本域账号一样按同一套
	// 权重抽签（余额、闲置补偿、延迟、成本分层全部生效）——它只是多了一个来源，
	// 不是低人一等的备胎。规则未配置时 nil，本段不执行（零回归）。
	if joinRules := p.realmJoinFor(realm, reqModel); len(joinRules) > 0 {
		if js := p.joinedCandidatesLocked(joinRules, tried, reqModel, now); len(js) > 0 {
			// 命中日志按 (realm, model) 节流（realmJoinLogAllowed）：开启借调后每笔请求都走
			// 这里，逐条打印会在几小时内刷穿 5MB×3 日志轮转。格式保持原样。
			if realmJoinLogAllowed(realm+"\x1f"+reqModel, now) {
				log.Printf("INFO: [pool] 跨域借调 realm=%s model=%s 本域=%d 借入=%d", realm, reqModel, len(cands), len(js))
			}
			cands = append(cands, js...)
		}
	}
	if len(cands) == 0 && len(exclusiveHeld) > 0 {
		cands = exclusiveHeld
	}
	if len(cands) == 0 {
		// 全冷却兜底：无 healthy 候选时，从冷却账号里选 until 最早到期的一个
		// （熔断/冷却共用 expiry 口径，取较早截止者）。禁用的账号永不参与兜底。
		return p.pickEarliestExpiryLocked(tried, now, realm, reqModel, cost)
	}
	// 账号优先级（issue #62）：配了优先级的号构成「先烧层」，层内有号可用时其余号一律
	// 不接单——「优先消耗某个账号的余额」是一条硬语义，加权排序做不到（排序只改抽签
	// 次序，高优先级号仍会被抽到）。放在成本分层之前：人的显式配置压过自动启发式。
	// 零配置时 prioritizeLocked 原样返回，本行无副作用。冷却/停牌/在途满的号已在上面的
	// 候选循环里被逐出，所以层内号烧空/冻结后本层自动让位给下一层。
	cands = p.prioritizeLocked(cands)
	// top5 短名单按权重降序截断（而非 credits 单纯降序）：否则闲置补偿根本进不了
	// 短名单决策，低 credits 但久置的账号会永远排不进 top5。
	// maxCredits 统一用**全集口径**（tier 过滤前的全部 healthy 候选）：截断排序与
	// 抽签权重共享同一基准，两个阶段权重可比。
	maxCredits := secondCredits(cands)
	// 成本分层（reqModel 非空时）：按该模型的实测扣费把候选分层，只保留最优层。
	//   0 = 已实测免费（限免期/夜间免费的号，最强偏好）
	//   1 = 无观测（含观测过期）
	//   2 = 已实测收费
	// 为什么"无观测"排在"已实测收费"之前：新号的限免状态只能靠实测发现，
	// 若已知收费的号恒压过未知号，那台免费的号永远轮不到，也就永远学不到。
	// 为什么用硬过滤而非仅排序：pickWeighted 会在候选内加权随机，只排序的话
	// 收费号仍有机会抽中，达不到"优先免费"的语义。
	costTier := func(e *entry) (int, float64) {
		mc, ok := e.modelCostOf(reqModel, now)
		if !ok {
			return 1, 0
		}
		if mc.CostPer1k <= 0 {
			return 0, 0
		}
		return 2, mc.CostPer1k
	}
	bestTier := 2
	hasTier1 := false
	explored := false // 本次 pick 是否切了探索层（事件日志在选中号确定后打）
	for _, e := range cands {
		if ti, _ := costTier(e); ti < bestTier {
			bestTier = ti
		}
	}
	// 条件探索（issue #136 方案 a′）：tier 0 垄断层存在（bestTier==0 且 reqModel
	// 非空）且候选含 tier 1（冻结存在）且距上次探索 ≥ 窗口（零值 timer=从未探索
	// →首次满足即探）时，本次 pick 生效层切 tier 1-only——探索=搭车改道，把一个
	// 既有真实用户请求改道给未知号（零新增上游请求；IP 维度零增量，WAF 友好）。
	// 成功 → NoteModelCost 首观测 → 毕业（tier 0/2，下一轮 pick 立即生效）；
	// 失败 → 既有错误策略照常，无探测风暴。
	// hasTier1 复用本循环上方 costTier 的预计算口径（每候选一次的契约不变）。
	// timer 同锁写入：并发 pick 串行进入写锁，只有一个进入者能通过窗口判定
	//（天然防重复探索）。key = realm + "\x1f" + reqModel：同模型名可跨域，
	// 探索节奏按 (域, 模型) 独立；realm==""（Pick 老语义）单独成键。
	if p.costExploreInterval > 0 && bestTier == 0 && reqModel != "" {
		for _, e := range cands {
			if ti, _ := costTier(e); ti == 1 {
				hasTier1 = true
				break
			}
		}
		key := realm + "\x1f" + reqModel
		if hasTier1 && now.Sub(p.exploreLast[key]) >= p.costExploreInterval {
			p.exploreLast[key] = now
			p.costExploreEvents++
			bestTier = 1
			explored = true
		}
	}
	// 权重只算一次：顶 5 截断要排序，若在 sort 比较器里现算 weightOf 会翻成 O(n log n) 次
	// 冗余浮点计算（46 账号约 500 次）。先做 O(n) 预计算，再按 (权重, uid) 排序。
	// costTier/modelCostOf 同样每候选只算一次（存入 tier/cost1k），比较器只读缓存字段。
	type weighted struct {
		e      *entry
		w      float64
		tier   int
		cost1k float64
	}
	ws := make([]weighted, 0, len(cands))
	for _, e := range cands {
		ti, ci := costTier(e)
		if ti == bestTier {
			ws = append(ws, weighted{e: e, tier: ti, cost1k: ci})
		}
	}
	// 窗口用量调度（issue #112）：按 (账号, 模型) 在本窗口内已花的 token 反比降权，
	// 权重 /= 1 + used/mean。分母取**同层均值**而不是固定阈值：量纲自洽，换池子规模、
	// 换模型倍率都不用调参；全员 0 用量时除数恒 1，行为与旧版逐字节一致。
	// 两处都要套（top5 排序 + 实际抽签），否则 penalty 只影响谁进短名单、不影响抽签概率。
	// 只降权不排除——本功能是「打散热点」，不是限流；保底/优先级/占比的硬语义不受影响。
	// shortcut: 翻滚窗口（从窗口内首次记账起算），不是滑动窗口——跨窗口边界的最初
	// 一段会短暂少算用量；要精确滑窗得存每秒桶，收益不值得这份复杂度。
	var uctx usageCtx
	if p.balanceWindow > 0 {
		uctx = usageCtx{realm: realm, model: reqModel, n: len(ws)}
		for _, w := range ws {
			uctx.sum += w.e.windowTokens(reqModel, p.balanceWindow, now)
		}
	} else {
		// realm 无论如何都要带上：pickWeighted 的跨域借调份额封顶靠它查规则。
		uctx = usageCtx{realm: realm, model: reqModel}
	}
	latEntries := make([]*entry, len(ws))
	for i := range ws {
		latEntries[i] = ws[i].e
	}
	latRef := latencyRefLocked(latEntries)
	layer2RMaxValue := 0.0
	if p.preferExpiring && p.expiringWindow > 0 {
		entries := make([]*entry, len(ws))
		for i := range ws {
			entries[i] = ws[i].e
		}
		layer2RMaxValue = layer2RMaxOf(entries, now, p.expiringWindow)
	}
	for i := range ws {
		ws[i].w = p.routingWeightOfWithLayer2(ws[i].e, maxCredits, now, latRef, layer2RMaxValue) / p.usageDiv(ws[i].e, uctx, now)
	}
	// 跨域借调份额封顶（realmjoin.go capBorrowedWeightsLocked）：借调候选的总权重份额
	// 不超过规则 MaxShare（默认 15%）。**必须在这里（排序截 top5 之前）套**——否则借调
	// 号凭高余额/闲置满分进短名单并霸占抽签。权重求和口径 = 成本分层后的 ws（实际参与
	// 本轮抽签的集合）。未配置借调规则时 len(p.realmJoin)==0，本段不执行（零回归、零分配）。
	// 注：expiring 硬路由在 join 之前收集（expiringCands 不含借调号）、策略路径
	// （pickByStrategyLocked 的轮询/顺序是纯顺序语义，不按权重抽签）、以及账号占比/优先级
	// （sharePoolLocked / prioritizeLocked）均不走这套权重份额，保持原逻辑。
	if len(p.realmJoin) > 0 {
		capEnts := make([]*entry, len(ws))
		capWs := make([]float64, len(ws))
		for i := range ws {
			capEnts[i] = ws[i].e
			capWs[i] = ws[i].w
		}
		if p.capBorrowedWeightsLocked(realm, reqModel, capEnts, capWs) {
			for i := range ws {
				ws[i].w = capWs[i]
			}
		}
	}
	// 等权重洗牌：仅当存在权重相等且候选数超过 top5 时，才对 ws 做 Fisher-Yates
	// 洗牌（且**不消耗 p.randInt64N 注入源**，避免改变 pickWeighted 的确定性语义，
	// 见 TestPickDeterministicViaSetRandomSource）。权重全等或存在并列时，按字典序
	// 截断会让 uid 靠后的账号永远进不了 top5（等权重账号被字典序饿死、LRU 兜底
	// 又只在 top5 内转——惊群集中单号的根因）。洗牌用独立的 time-seeded 源，
	// 只在截断边界制造等权重随机次序，不影响加权抽签本身的确定性。
	if len(ws) > 5 {
		eq := false
		for i := 1; i < len(ws); i++ {
			if ws[i].w == ws[0].w {
				eq = true
				break
			}
		}
		if eq {
			shuf := rand.New(rand.NewPCG(uint64(now.UnixNano()), uint64(len(ws))))
			shuf.Shuffle(len(ws), func(i, j int) { ws[i], ws[j] = ws[j], ws[i] })
		}
	}
	sort.SliceStable(ws, func(i, j int) bool {
		// costTier 硬过滤后 ws 全员同层，但仍按 cost1k 升序排（tier 2 层内单价低者
		// 在前；tier 0/1 层 cost1k 恒 0，本比较退化为权重比较）——读缓存字段不现算。
		if ws[i].cost1k != ws[j].cost1k {
			return ws[i].cost1k < ws[j].cost1k // 收费层：单价低的在前
		}
		if ws[i].w != ws[j].w {
			return ws[i].w > ws[j].w
		}
		return ws[i].e.a.UID < ws[j].e.a.UID // 稳定兜底（洗牌后此项几乎不触发）
	})
	cands = cands[:0]
	for _, c := range ws {
		cands = append(cands, c.e)
	}
	// candsAll 保留截断前的全候选（权重降序），供 LRU 兜底在全量范围选最旧者，
	// 避免 top5 字典序截断把等权重靠后账号饿死（惊群根因之一）。
	// top5 截断移到 weighted 分支内（issue #435）：需求分档必须先于截断，否则队尾号
	// 会占掉短名单名额；share/strategy 仍看全量 candsAll，行为不变。
	candsAll := cands
	var e *entry
	// 账号占比（issue #62）：本层内配了占比的号独占抽签，按 share 归一化分流量
	// （70/30 与 7/3 同义）。两条次序要求：
	//   1. 先于「快过期虚拟实例加权」——后者是自动启发式，显式占比压在它之前；
	//   2. 不走 top5 截断——截断按权重取前 5，低占比号会永远进不了短名单，占比无从生效。
	// 配了占比的号全不可用（冷却/在途满/停牌已被逐出）时本分支自动让位，回到既有
	// 加权路由：占比是分配偏好，不是排他锁，不会把请求饿死。
	if sp := p.sharePoolLocked(candsAll); len(sp) > 0 {
		e = p.pickByShare(sp)
	}
	// 防并发撞号：在持锁内基于「上次选中时刻」过滤，但同一批并发 goroutine 会串行进入
	// 本函数（写锁），每个进入者都把 lastUsed 置为 now —— 于是同一瞬间的第 2..N 个
	// 进入者看到前一个账号 lastUsed==now（距今 0 < minPickGap），被自然挤向其他账号。
	// 关键：lastUsed 在锁内赋值，使时间窗口判定在并发下可重入。
	// 选号策略（见 strategy.go）：weighted 返回 nil 继续走下面的既有加权随机路径；
	// 轮询/顺序耗尽在 **candsAll**（不受 top5 截断）上选，否则环只有 5 个号，
	// 「用完一个再用下一个」对第 6 个号永远不成立。
	if e == nil {
		// 策略路径（round_robin / sequential）是纯顺序语义、不做加权抽签，
		// 跨域借调的 MaxShare 权重份额不作用于它（策略只决定"下一个用谁"）。
		if picked := p.pickByStrategyLocked(candsAll, reqModel, realm, now); picked != nil {
			e = picked
		}
	}
	if e == nil {
		// 普通加权路径：第二层（prefer_expiring）的 max(u1,u2) 已在权重计算里生效；
		// 这里只做原有 top5 截断，不再有 hot/quota/tail 硬分档。
		top := candsAll
		if len(top) > 5 {
			top = top[:5]
		}
		eligible := make([]*entry, 0, len(top))
		for _, c := range top {
			if now.Sub(c.lastUsed) >= minPickGap {
				eligible = append(eligible, c)
			}
		}
		if len(eligible) == 0 {
			// top5 全部刚被用过：LRU 兜底，在**全候选 candsAll**（非仅 top5）里选最旧者。
			// 用 usedSeq 单调序号而非 lastUsed 墙钟比较：Windows 等平台 time.Now() 精度
			// ~0.5ms，快速连续选号时所有 lastUsed 完全相等，Before 全 false 会恒选
			// candsAll[0] 导致集中。usedSeq 严格全序，与时间精度无关。
			// 兜底仍扫全量（含队尾档）：并发短时间挤在同一档时可以溢出到下一档，
			// 避免高档唯一账号被 minPickGap 锁死时请求无号可用/全部堆在一个人上。
			e = candsAll[0]
			for _, c := range candsAll[1:] {
				if c.usedSeq < e.usedSeq {
					e = c
				}
			}
		} else {
			e = p.pickWeighted(eligible, uctx) // eligible 保序 = 最优档 top5 降序子集
		}
	}
	if explored {
		// 探索事件日志（可观测性）：选中号此时才确定，故在选中点打出。
		// 毕业结果由相邻的既有日志闭环（免费号无日志、收费号走 NoteModelCost
		// 常规路径）。
		log.Printf("[pool] cost explore model=%s realm=%q acct=%s window=%s",
			reqModel, realm, logfmt.Label(e.a.UID, e.a.Nickname), p.costExploreInterval)
	}
	e.lastUsed = now // 锁内即时标记：下一个进入 pick 的 goroutine 立即看到本号已用
	p.pickSeq++
	e.usedSeq = p.pickSeq // 单调序号：保证 usedSeq 严格全序（防惊群/LRU 的权威依据）
	return e.a
}

// floorBlockedForModel 积分保底拦截判定（pick 普通轮换与 PickByUIDForModel 粘性
// 路径的单一事实来源）：floor>0 且账号触底（credits < floor）且该模型**收费**
// 时为真。
//
// 收费判据两级（任一成立即判收费 → 拦）：
//  1. 本地实测台账（e.modelCostOf）：该号在该模型上实测 cost>0（tier 2）。
//  2. 上游目录倍率（p.modelRateOf）：本地无观测/观测过期（tier 1）时的兜底。
//     只看实测会让「无观测」恒等于「放行」——而高价新模型恰恰全池无观测
//     （kimi-k3-1 实案：x1.62、223 分/百万 token，两笔打穿 100 分的号并触发
//     硬冷却到次日 04:00）。倍率由上游随模型目录下发，请求前即已知，不必付学费。
//
// 不拦的情形：
//   - 模型免费：本地实测 cost<=0（tier 0），或目录倍率为 0/"0.00"。保底的目的
//     正是「留余额给免费模型用」——但若账号已归零，上游仍会 402（余额门禁是
//     账号级的，与模型无关），此时由 ErrHardCredit 冷却承接，与本判定无关。
//   - 模型倍率未知（台账无观测且目录未下发该模型）：无法判收费，按放行处理。
//     这是有意的保守选择——目录未覆盖的模型多为内部/别名模型，拦了会让号
//     永久失联；风险由「未知」本身承担，但已知收费的一律拦。
//   - model 为空（无模型上下文）不拦：无成本维度，floor 无从判收费。
//
// 余额用本地插值口径（签到权威值 - 每笔 usage.credit 实扣，见 NoteModelCost）：
// 只会偏低不会偏高（官方对账延迟方向安全），正是保底需要的安全方向。
// 调用方必须已持有 p.mu（读 e.credits / e.modelCost / p.modelRateOf）。
func (p *Pool) floorBlockedForModel(e *entry, model string, now time.Time) bool {
	return p.floorBlockedForRealmModel(e, model, "", now)
}

// floorBlockedForRealmModel 同上，但带 realm 上下文（倍率按 (realm, 模型) 分桶，
// 同名模型在 CN / global 两域倍率可不同）。realm 为空时按倍率表的空域键查。
func (p *Pool) floorBlockedForRealmModel(e *entry, model, realm string, now time.Time) bool {
	if p.creditFloor <= 0 || model == "" || e.exactCredits() >= float64(p.creditFloor) {
		return false
	}
	// 1) 本地实测台账：最权威（真实扣费证据）。
	if mc, ok := e.modelCostOf(model, now); ok {
		return mc.CostPer1k > 0
	}
	// 2) 上游目录倍率兜底：无实测观测时用牌价判收费，堵住「无观测 = 全放行」漏洞
	//    （kimi-k3-1 实案：x1.62 的模型两笔打穿 100 分的号）。
	//    但全额拦会把便宜的新模型也锁死（issue #30/PR #2：x0.11 的新模型在触底号上
	//    永远跑不出第一笔账本 → 账本永远学不回来）。故按倍率分档：≤
	//    creditFloorMaxRate 放行（允许入账），> 该值仍拦；上限 0 = 严格模式（旧行为）。
	if p.modelRateOf == nil {
		return false
	}
	rate := p.modelRateOf(realm, model)
	if rate == "" {
		return false // 目录未覆盖：未知，放行（见上方注释）
	}
	v, err := strconv.ParseFloat(rate, 64)
	if err != nil {
		return false // 倍率非数值（异常形态）：不据此惩罚账号
	}
	return v > p.creditFloorMaxRate
}

// exclusiveBlockedForRealmModel 该号是否因为「这个模型免费号调不通」而不该接这一单。
//
// 判据只有一条：目录里的 modelTiers 给了 accessMode=exclusive（海外 Pro Only 的机器可读
// 口径），且这个号的付费状态**已知为免费**。付费状态不知道就放行——缺数据不能变成「把
// 能用的号排掉」，宁可按现状打一次上游（撞 11158 后进模型级负缓存）。
//
// 粘性路径不受这条约束：绑定的号如果调不通，11158 的确定性负缓存会让下一次 Resolve
// 换号，代价是多一次失败请求，不影响正确性。
func (p *Pool) exclusiveBlockedForRealmModel(e *entry, model, realm string) bool {
	if p.exclusiveModelOf == nil || p.exclusivePaidOf == nil || model == "" {
		return false
	}
	if realm == "" {
		realm = e.a.Realm()
	}
	if !p.exclusiveModelOf(realm, model) {
		return false
	}
	paid, known := p.exclusivePaidOf(e.a.UID)
	return known && !paid
}

// pickEarliestExpiryLocked 全冷却兜底：在非禁用的软冷却/熔断账号中选截止最早的一个。
// 分级：disabled 永不参与；CoolHard（余额耗尽，等签到的号）同样排除——调了必 402，浪费轮换并产生噪音日志；
// CoolSoft 与熔断号允许参与（可能已恢复，失败成本仅一轮换）。
// 被 tried 排除、在途占满的账号同样跳过（维持请求级轮换 + 租约语义）。无任何可用返回 nil。
//
// 积分保底同样在此生效（model 非空时）：floor 把健康号全部拦掉后 cands 为空会走到
// 这里，若兜底不看保底，触底号会被「捞回来」继续接收费模型——表现为同一条
// floor WARN 反复刷同一个号（实测：credits=1 < floor=150 仍持续中选）。
// 兜底是**最后一道**选号路径，保底在它之前挡不住就等于没挡。
func (p *Pool) pickEarliestExpiryLocked(tried map[string]bool, now time.Time, realm, model string, cost float64) *auth.Auth {
	var best *entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if realm != "" && e.a.Realm() != realm {
			continue // 域过滤：池内跨 realm 的冷却账号不参与本 realm 兜底
		}
		if e.disabled || e.paused {
			continue // 禁用/暂停选号的账号永不参与兜底
		}
		if e.modelCooled(now, model) {
			continue // 兜底也不能绕过模型冷却或手动模型停牌。
		}
		if e.coolKind == CoolHard && !e.until.IsZero() && now.Before(e.until) {
			continue // 余额耗尽号（处于有效 hard 冷却期）不参与兜底：等签到恢复，调了必 402
		}
		if p.floorBlockedForRealmModel(e, model, realm, now) {
			continue // 积分保底：触底号不接收费模型（兜底路径同判据）
		}
		// 保留积分停牌（reserve）：与正常路径 selectable 的第一判据同源。兜底是
		// **最后一道**选号路径——上面那段注释怎么论证 floor 必须在这里生效，reserve
		// 就是同一回事：健康候选被 reserve 全拦净后 cands 为空，兜底若不看 reserve，
		// 就会把刚停牌的号捞回来继续接付费模型，reserve 形同虚设（且 ServableForRealm
		// 是按 reserve 判「不可服务」的，会出现 healthz 报不可用、真请求却还能选到的
		// 口径裂缝）。免费档豁免复用 reserveBlocked 的 modelFree 口径（modelFreeOf 查
		// 上游目录倍率 == 0），保证余额见底的号最后一点额度仍能服务于免费模型。
		if p.reserveBlocked(e, p.modelFreeOf(e, model), false) {
			continue
		}
		if p.mediaReserveBlocked(e, model, cost) {
			continue // 媒体派发前的硬下限：落完本次预估会跌破保留线的号，兜底也不捞
		}
		if p.dailyCapped(e, now) {
			continue // 当日预算用完：兜底是最后一道选号路径，同 reserve/floor 口径不能把它捞回来
		}
		if p.inFlightFull(e) {
			continue
		}
		exp := e.expiry(now)
		if exp.IsZero() {
			continue
		}
		if best == nil || exp.Before(best.expiry(now)) {
			best = e
		}
	}
	if best == nil {
		return nil
	}
	log.Printf("WARN: [pool] fallback_earliest_expiry acct=%s until=%s kind=%s", logfmt.Label(best.a.UID, best.a.Nickname), best.expiry(now).Format(time.RFC3339), best.fallbackKind(now))
	best.lastUsed = time.Now()
	// 兜底同样是「选中」，必须与 pick() 正常路径、粘性命中路径（PickByUIDForModel）
	// 一样推进 usedSeq/pickSeq：否则被兜底反复选中的账号 usedSeq 恒为 0，在 pick 的
	// LRU 兜底（按 usedSeq 取最旧）眼里永远是「最旧」，刚被用过就被立刻再选——
	// 防集中/防惊群失效（entry.usedSeq 契约：每次被选中时取 p.pickSeq 自增值）。
	p.pickSeq++
	best.usedSeq = p.pickSeq
	return best.a
}

// inFlightFull 报告账号是否已占满在途名额（上限按 realm 分档，见 inFlightLimit；
// limit=0 不限 → 恒 false）。调用方需已持 p.mu（读锁或写锁均可，本方法只读上限）。
func (p *Pool) inFlightFull(e *entry) bool {
	limit := p.inFlightLimit(e)
	if limit <= 0 {
		return false
	}
	return e.inFlight.Load() >= int64(limit)
}

// usageCtx 一次 pick 的窗口用量归一上下文（同一成本层内的均值口径）。
// sum = 层内 token 用量总和，n = 层内账号数；sum 为 0 表示本层本窗口无用量账。
type usageCtx struct {
	// realm 选号所属 realm（pickCost 赋值）。仅供跨域借调份额封顶查规则用
	// （capBorrowedWeightsLocked）；realm 空 / 无规则时封顶是 no-op，其余逻辑不读它。
	realm string
	model string
	sum   int64
	n     int
}

// usageDiv 窗口用量降权除数 = 1 + used/mean（mean = sum/n）。调用方用**除**：权重
// 除以它即「用得越多权重越低」。未开启调度或本层零用量时恒 1（恒等元，权重与旧版
// 逐字节一致）。
// shortcut: 只降权不排除——极端热点（用量远超同层）权重会趋近 0 但永不为 0，
// 需要硬隔离请用账号优先级/占比。调用方必须已持有 p.mu。
func (p *Pool) usageDiv(e *entry, u usageCtx, now time.Time) float64 {
	if u.sum <= 0 || u.n <= 0 {
		return 1
	}
	used := float64(e.windowTokens(u.model, p.balanceWindow, now))
	return 1 + used*float64(u.n)/float64(u.sum)
}

// minPickGap 防并发撞号窗口：同一账号在该窗口内不重复被选中（除非 top5 全部刚被用过）。
// 生产默认 100ms；纯加权分布测试可临时置 0 关闭防撞号。
var minPickGap = 100 * time.Millisecond

// pickWeighted 加权随机（claude-api selectWeightedRandom 参考口径）：
//
//		weight = credits 比例 × 10 + idleWeight
//
//	  - credits 比例 = 该号 credits / 候选集内最大 credits（避免量纲爆炸）
//	  - idleWeight = min(距 lastUsed 小时数 × idleWeightPerHour, idleWeightMax)；从未使用给满分
//
// credits 全 0 时仍按 idleWeight 加权（不退化均匀随机）。
// 权重为浮点，用 int64 定点（×1e6）抽签可保持确定性随机源注入（randInt64N 语义不变）。
// 随机源优先用 p.randInt64N（仅供测试注入确定性），nil 时回退 math/rand/v2 全局源。
func (p *Pool) pickWeighted(cands []*entry, uctx usageCtx) *entry {
	now := time.Now()
	maxCredits := secondCredits(cands)
	const scale = 1_000_000 // 定点放大：int64 累加权重大整数抽签
	latRef := latencyRefLocked(cands)
	layer2RMaxValue := 0.0
	if p.preferExpiring && p.expiringWindow > 0 {
		layer2RMaxValue = layer2RMaxOf(cands, now, p.expiringWindow)
	}
	fw := make([]float64, len(cands))
	for i, e := range cands {
		fw[i] = p.routingWeightOfWithLayer2(e, maxCredits, now, latRef, layer2RMaxValue) / p.usageDiv(e, uctx, now)
	}
	// 跨域借调份额封顶（与 pickCost 截 top5 前那次是同一个函数）：这里对 eligible
	// 子集**重新算**权重，不重新封顶的话排序用封顶权重、实际抽签却回到原始权重，封顶
	// 白做。uctx.realm 空 / 无规则 / 非借调场景 → no-op，fw 与旧实现逐字节一致。
	p.capBorrowedWeightsLocked(uctx.realm, uctx.model, cands, fw)
	weights := make([]int64, len(cands))
	var total int64
	for i, w := range fw {
		weights[i] = int64(w * scale)
		total += weights[i]
	}
	rnd := rand.Int64N
	if p.randInt64N != nil {
		rnd = p.randInt64N
	}
	if total <= 0 {
		return cands[int(rnd(int64(len(cands))))]
	}
	r := rnd(total)
	var acc int64
	for i, e := range cands {
		acc += weights[i]
		if r < acc {
			return e
		}
	}
	return cands[len(cands)-1]
}

// weightOf 计算单个账号的普通加权分值。
func (p *Pool) weightOf(e *entry, maxCredits int64, now time.Time) float64 {
	return p.weightOfScaled(e, maxCredits, now, 1, 0)
}

// sentinelCredits 企业版「不限量」在池内的哨兵剩余量，与
// upstream.enterpriseUnlimitedRemain 同值（pool 不 import upstream，故重复一次常量）。
const sentinelCredits int64 = 1 << 40

// secondCredits 返回权重分母：正常情况下就是最大余额；最大余额是哨兵时取第二大。
//
// 哨兵当分母会把其余账号的 credits 项压到 0 → 不限量号独吞流量（issue #222）。
// shortcut: 只按哨兵值本身判，不按倍数——100000 对 10 也是 1e4 倍，但那是真实余额差。
func secondCredits(cands []*entry) int64 {
	var first, second int64
	for _, e := range cands {
		switch {
		case e.credits > first:
			second, first = first, e.credits
		case e.credits > second:
			second = e.credits
		}
	}
	if first >= sentinelCredits {
		return second
	}
	return first
}

// weightOfScaled 同 weightOf，但 credits 项乘 creditScale（1 = 原口径）。
// 窗口内账号传 expiringCreditScale，把余额从主轴降为次轴（见该常量）。
func (p *Pool) weightOfScaled(e *entry, maxCredits int64, now time.Time, creditScale float64, latencyRef float64) float64 {
	w := 1.0
	// 1. credits 比例 ×10（会计入 mid-credit 锚点，避免全员 0 时 credits 项为 0）。
	// 超分母的余额钳到满权重。分母已排除哨兵，所以这里只可能命中企业「不限量」
	// （1<<40）；正常余额差（哪怕 1e4 倍）不会被钳，「余额最多优先」照旧（issue #222）。
	if maxCredits > 0 {
		cred := e.credits
		if cred > maxCredits {
			cred = maxCredits
		}
		w += float64(cred) / float64(maxCredits) * 10 * creditScale
	}
	// 2. 闲置补偿。
	if e.lastUsed.IsZero() {
		w += p.idleWeightMax // 从未使用 → 满分
	} else {
		hours := now.Sub(e.lastUsed).Hours()
		idleW := hours * p.idleWeightPerHour
		if idleW > p.idleWeightMax {
			idleW = p.idleWeightMax
		}
		if idleW < 0 {
			idleW = 0 // lastUsed 在未来（时钟回拨）时钳 0
		}
		w += idleW
	}
	// 3.（原「成功率 ×3」因子已删，对齐上游 success-ema-review：errTotal 是终身
	// 累计、只增不减，成功率 = successCount/(successCount+errTotal) 会让早期出过错
	// 的号被永久压权且永不恢复；瞬时健康信号已由冷却/熔断/连败降权承接。）
	//
	// 4. 延迟乘数（20261127）。用**乘性**而非加性项：上面两项是"加分"，若在此处做
	// 加法，余额差 10 倍带来的优势会直接淹没延迟信号；乘法按比例缩放，快号慢号
	// 在各余额档位下都能维持相对差距。
	w *= p.latencyFactor(e, latencyRef)
	return w
}

// expiringNow 报告账号是否存在当前仍有效的快过期积分批次。
func expiringNow(e *entry, now time.Time) bool {
	return e.creditsExpiring > 0 &&
		e.creditsEarliestRemaining > 0 &&
		!e.creditsEarliestExpiry.IsZero() &&
		e.creditsEarliestExpiry.After(now)
}

// expiringDeadlineWithin 返回账号当前仍有效的「窗口内到期」批次的最早到期时刻。
// days = 含今天在内的连续 CST 自然日数（1 = 仅今日，2 = 今日+明日，……）：
// 条件为批次 Remain > 0、ExpireAt 未过、且 cst.Day(ExpireAt) 落在
// [今天, 今天+days-1] 的闭区间内。没有则 ok=false。
//
// 优先读 expiryBuckets（与面板「积分到期提醒」同口径）；只有旧状态/测试未写
// buckets 时才回落 creditsEarliestExpiry/CreditsEarliestRemaining，避免陈旧旧字段
// 与已更新的 buckets 打架（例如今日桶已从 buckets 扣掉、旧字段还残留）。
func expiringDeadlineWithin(e *entry, now time.Time, days int) (time.Time, bool) {
	days = clampExpiringFirstDays(days)
	nowCST := now.In(cst.Loc)
	firstDay := cst.Day(nowCST)
	lastDay := cst.Day(nowCST.AddDate(0, 0, days-1))
	inWindow := func(at time.Time) bool {
		d := cst.Day(at)
		return d >= firstDay && d <= lastDay
	}
	if len(e.expiryBuckets) > 0 {
		var best time.Time
		for _, b := range e.expiryBuckets {
			if b.Remain <= 0 || !b.ExpireAt.After(now) || !inWindow(b.ExpireAt) {
				continue
			}
			if best.IsZero() || b.ExpireAt.Before(best) {
				best = b.ExpireAt
			}
		}
		if !best.IsZero() {
			return best, true
		}
		return time.Time{}, false
	}
	if e.creditsEarliestRemaining > 0 && e.creditsEarliestExpiry.After(now) &&
		inWindow(e.creditsEarliestExpiry) {
		return e.creditsEarliestExpiry, true
	}
	return time.Time{}, false
}

// pickExpiringWithin 在到期硬候选里按 (到期时刻升序, UID 升序) 选唯一目标。
// 同到期时刻用稳定 UID 而不是动态余量排序：余量一扣减就变化，会令流量在两个号间
// 来回抖动；UID 序稳定且可复现。
func pickExpiringWithin(cands []*entry, now time.Time, days int) *entry {
	var best *entry
	var bestAt time.Time
	for _, e := range cands {
		at, ok := expiringDeadlineWithin(e, now, days)
		if !ok {
			continue
		}
		if best == nil || at.Before(bestAt) || (at.Equal(bestAt) && e.a.UID < best.a.UID) {
			best, bestAt = e, at
		}
	}
	return best
}

// HasExpiringFirstCandidate 报告当前是否存在「到期积分优先清仓」硬路由候选（只读）。
// 供 handler 判断本次请求是否需要绕过会话粘性：只有 pickCost 确实会走硬路由时才
// 绕过；窗口内无候选时会回退普通加权/策略路由，粘性照常解析/生效。
// 判定与 pickCost 收集 expiringCands 同口径：候选须通过 realm、exactCredits、窗口内
// 到期总额 S（>= H，或为已锁定目标且 S>0）、selectableIgnoringBalance（健康/模型/
// 在途/当日预算，忽略保留积分）与非 exclusive 拦截。不写 lastUsed/usedSeq。
func (p *Pool) HasExpiringFirstCandidate(reqModel, realm string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.expiringFirstEnabled {
		return false
	}
	days := clampExpiringFirstDays(p.expiringFirstDays)
	now := time.Now()
	lockedUID := p.expiringFirstLocks[expiringFirstLockKey(reqModel, realm)]
	for _, e := range p.byUID {
		if _, ok := p.expiringFirstCandidateFor(e, now, days, lockedUID, reqModel, realm); ok {
			return true
		}
	}
	return false
}

// ShouldBypassStickyForExpiringFirst 报告 handler 是否应跳过会话粘性解析：
// 需要硬路由目标存在且显式开启 expiring_first_bypass_sticky；默认 false 时旧会话
// 保持粘性，硬路由只影响新会话/无粘性请求。
func (p *Pool) ShouldBypassStickyForExpiringFirst(reqModel, realm string) bool {
	p.mu.RLock()
	bypass := p.expiringFirstBypassSticky
	p.mu.RUnlock()
	if !bypass {
		return false
	}
	return p.HasExpiringFirstCandidate(reqModel, realm)
}

// selectableIgnoringBalance 与 selectable 同口径，但跳过保留积分停牌（reserveBlocked，
// 含软线）：仅供到期积分硬路由使用——目标是把窗口内要过期的积分烧掉，允许用穿保留线。
// 禁用/暂停/冷却/熔断/连败降权/模型规则/在途上限/当日积分预算仍然生效。
func (p *Pool) selectableIgnoringBalance(e *entry, now time.Time, model string) bool {
	return p.selectableIgnoringBalanceMode(e, now, model, false)
}

// selectableIgnoringBalanceForLock 与 selectableIgnoringBalance 相同，但忽略
// inFlightFull：在途满只是当前请求的瞬时准入问题，不代表第一层锁定目标失效。
// 当日预算/健康/模型可用性仍然生效（这些属于账号级不可用，需释放锁）。
func (p *Pool) selectableIgnoringBalanceForLock(e *entry, now time.Time, model string) bool {
	return p.selectableIgnoringBalanceMode(e, now, model, true)
}

func (p *Pool) selectableIgnoringBalanceMode(e *entry, now time.Time, model string, ignoreInFlight bool) bool {
	if !ignoreInFlight && p.inFlightFull(e) {
		return false
	}
	if p.dailyCapped(e, now) {
		return false
	}
	if model != "" {
		return e.healthyForModel(now, model)
	}
	return e.healthy(now)
}

// expiringUrgency 快过期账号的紧迫度倍率（1 = 不加权）。
//
// 与固定倍率（expiringVirtualSlots）的差别：刚进窗口只有 expiringUrgencyMin，
// 越逼近到期越接近 expiringUrgencyMax —— 「今天到期」因此真正优先于「下周到期」，而
// 不是两者等价（灵感：上游 issue #140 第 1、2 点）。
//
// 形状用 sqrt(T/W) 而非 T/W（线性）：窗口默认 168h，线性下「还剩 6 天」已走到 86% 的
// 紧迫度，「还剩 1 天」是 99% —— 两者只差 1.16 倍，永远翻不过 credits 基数（实测：线性
// 下把 Max 调到 100 也压不过）。sqrt 让最后几小时才陡升：6 天 → 7% 行程、1 天 → 92%，差距
// 拉到 ~12 倍，才够压过「余量 10 倍差」。
//
// 软偏好语义不变：始终只是权重上的一个有限倍率（≤ Max），不会把流量全压到单一账号。
// 未注入窗口（expiringWindow <= 0，如单测/嵌入方未给第二参）时退回旧的固定倍率，
// 结果与旧实现逐字节一致。
func (p *Pool) expiringUrgency(e *entry, now time.Time) float64 {
	if e == nil || !expiringNow(e, now) {
		return 1
	}
	if p.expiringWindow <= 0 {
		return expiringVirtualSlots // ponytail: 无窗口信息 → 保持旧口径
	}
	remain := e.creditsEarliestExpiry.Sub(now)
	if remain >= p.expiringWindow {
		return expiringUrgencyMin
	}
	frac := math.Sqrt(float64(remain) / float64(p.expiringWindow)) // T/W ∈ (0,1)
	return expiringUrgencyMin + (expiringUrgencyMax-expiringUrgencyMin)*(1-frac)
}

// routingWeightOf 在普通账号权重上叠加紧迫度倍率。prefer_expiring=false 或账号无
// 有效快过期批次时，结果与旧 weightOf 完全一致（不降权、不叠倍率）。
//
// 开启到期加权**永不低于关闭时的权重**——这是本函数的第一条不变量。梯度生效时
// 余额项被压到 expiringCreditScale（credits 项 10 → 2），基础权重最多降到约 1/3.7；
// 而窗口边缘的紧迫度只有 expiringUrgencyMin(1.5)，两者相乘 (1+2)×1.5=4.5 远低于
// 原权重 (1+10)=11。结果就是「只要落在窗口最后 22% 里，开了比不开还差」——勾了
// 「快过期积分优先」反而更少被选中。取 max 把它收口成「只加不减」的纯增益。
// routingWeightOf 是单账号测试/旧调用兼容入口：候选集只有该账号时，按自身 R 做 Rmax。
// 生产路径（pickCost / pickWeighted / WeightedAvailableUIDs）必须用带 Rmax 的
// routingWeightOfWithLayer2，保证同一轮候选的金额维度可比较。
func (p *Pool) routingWeightOf(e *entry, maxCredits int64, now time.Time, latencyRef float64) float64 {
	rmax := 0.0
	if e != nil && p.preferExpiring && p.expiringWindow > 0 {
		rmax = layer2Remaining(e, now, p.expiringWindow)
	}
	return p.routingWeightOfWithLayer2(e, maxCredits, now, latencyRef, rmax)
}

// routingWeightOfWithLayer2 在普通权重上叠加第二层快过期倍率（issue #435）。
// 倍率 = max(金额维度 u1, 时间维度 u2)，仅 R>0 且窗口内有到期批时生效；
// 组合公式固定为 max(normal, weightOfScaled(creditScale=0.2) × u)：
// weightOfScaled 只缩放 credits 项（0.2×余额项），其余基础项/闲置补偿/延迟因子
// 照常参与；不是把整个权重乘以 0.2。保证开启后永不低于关闭时的权重。
// 未注入窗口时保持旧的固定虚拟实例倍率兼容口径。
func (p *Pool) routingWeightOfWithLayer2(e *entry, maxCredits int64, now time.Time, latencyRef, rmax float64) float64 {
	normal := p.weightOfScaled(e, maxCredits, now, 1, latencyRef)
	if !p.preferExpiring {
		return normal
	}
	if p.expiringWindow <= 0 {
		// 兼容口径：未注入 expiring_soon 窗口时旧的固定虚拟实例倍率（3x）。
		u := p.expiringUrgency(e, now)
		if u == 1 {
			return normal
		}
		return normal * u
	}
	u := p.layer2Boost(e, now, rmax)
	if u == 1 {
		return normal
	}
	// 金额/时间维度生效：余额退为次轴，但不低于基线。
	return math.Max(normal, p.weightOfScaled(e, maxCredits, now, expiringCreditScale, latencyRef)*u)
}

// weightScale 权重定点放大：int64 累加后抽签，保持随机源注入（randInt64N）语义不变。
const weightScale = 1_000_000

// pickByShare 在配了占比的账号里按 share 抽签（issue #62）：权重 = share，归一化后即比例。
// 不套 minPickGap：占比的语义就是「流量按这个比例分给这几号」，硬压间隔会让比例失真；
// 而在途上限/冷却/停牌已逐出不可用号，占满的号自动退出本次抽签，请求不会堆在单号上。
// share 极小（< 1/weightScale）时钳到最小权重，避免整轮权重归零退化成均匀随机——
// 那会让「1% 的号」和「99% 的号」一样多。
func (p *Pool) pickByShare(cands []*entry) *entry {
	weights := make([]int64, len(cands))
	for i, e := range cands {
		w := int64(p.shareOf(e.a.UID) * weightScale)
		if w <= 0 {
			w = 1
		}
		weights[i] = w
	}
	return p.drawWeighted(cands, weights)
}

// drawWeighted 定点权重抽签（weights 与 cands 等长、同序）。权重和 <= 0 时退化为均匀随机。
// 随机源优先用 p.randInt64N（仅供测试注入确定性），nil 时回退 math/rand/v2 全局源。
func (p *Pool) drawWeighted(cands []*entry, weights []int64) *entry {
	var total int64
	for _, w := range weights {
		total += w
	}
	rnd := rand.Int64N
	if p.randInt64N != nil {
		rnd = p.randInt64N
	}
	if total <= 0 {
		return cands[int(rnd(int64(len(cands))))]
	}
	r := rnd(total)
	var acc int64
	for i, e := range cands {
		acc += weights[i]
		if r < acc {
			return e
		}
	}
	return cands[len(cands)-1]
}

// SetCredits 更新账号余额。
