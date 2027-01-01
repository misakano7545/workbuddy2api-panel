package pool

import (
	"sync"
	"time"
)

// 跨域池合并：把其它 realm 的账号借调进本 realm 的选号候选。
//
// 定位：**默认关闭的可选功能**。默认行为与没有本文件时逐字节一致。
//
// 为什么需要（20261206 用户需求）：global 域虽有独立积分，但它的**并发槽位/RPM**
// 是 cn 域拿不到的另一种资源。cn 池吃紧时（号少、某模型集中限流），借调 global 号
// 能直接放大可用并发——这不是积分问题，是容量问题。
//
// ⚠️ 三条必须知道的代价（故默认关闭，需显式开启）：
//
//  1. **积分账跨域**：cn 的请求消耗 global 号的 global 积分。若按本 realm 记账，
//     /status 的 credits.available 会虚高（消耗记在了别的账上）；若按实际记账，
//     本 realm 的余额曲线会混进它域消耗。两种都不完美——所以本功能只做「借号」，
//     **不改任何现有统计口径**：积分仍记在账号真实所属的 realm（见 NoteTokenUsage
//     路径不变），面板看到的是「这笔消耗在 global 账上」，属实。
//
//  2. **额度不对等**：借调号通常额度小（实测 global 号 1,029 分 / 日发 30）。
//     cn 流量灌进去会很快耗尽，反过来饿死它自己 realm 的正常请求。
//     ⇒ 必须配合 credit_floor 设定借调号的保底线（本文件不代替该判定）。
//
//  3. **上游区域绑定**：请求仍按**选中账号的 realm** 发往对应上游（见 handler 的
//     路由），不由请求侧的 realm 决定。这是既有行为，本功能不改变。

// RealmJoinRule 一条跨域借调规则：把 FromRealm 的账号借给 ToRealm 的选号候选。
type RealmJoinRule struct {
	// ToRealm 借用方（通常是 "cn"）：这个 realm 的请求可以使用借调号。
	ToRealm string
	// FromRealm 出借方（通常是 "global"）。
	FromRealm string
	// Models 限定只对这些模型生效（裸模型名，不含域前缀）。
	// 空 = 对所有模型生效（不推荐：额度会被非目标模型吃掉）。
	Models []string
	// MaxShare 借调号在候选里的最大权重份额（0 = 用默认 0.15）。
	// 为什么要限份额：借调号额度小，让它在候选里占满权重会挤掉本域账号，
	// 变成「替别人烧自己的钱」。默认只给 15% 的份额上限。
	MaxShare float64
}

// SetRealmJoin 注入跨域借调规则（config 的 pool.realm_pool_join）。
// 传 nil / 空切片 = 关闭（默认）。规则按 ToRealm 索引。
func (p *Pool) SetRealmJoin(rules []RealmJoinRule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(rules) == 0 {
		p.realmJoin = nil
		return
	}
	m := make(map[string][]RealmJoinRule, len(rules))
	for _, r := range rules {
		if r.ToRealm == "" || r.FromRealm == "" || r.ToRealm == r.FromRealm {
			continue // 自借/空域无意义，静默跳过（配置笔误不该让进程起不来）
		}
		if r.MaxShare <= 0 || r.MaxShare > 1 {
			r.MaxShare = defaultRealmJoinShare
		}
		m[r.ToRealm] = append(m[r.ToRealm], r)
	}
	p.realmJoin = m
}

// defaultRealmJoinShare 借调号的默认权重份额上限。
//
// 0.15 的依据：与本仓延迟降权的下限同源——「可以有，但不超过本域账号的绝对主导」。
// 借调号是**补充容量**，不是主力；份额放开等于让它替本域烧额度。
const defaultRealmJoinShare = 0.15

// realmJoinFor 返回适用于 (realm, model) 的借调规则（无 → nil）。
// 调用方须持锁。
func (p *Pool) realmJoinFor(realm, model string) []RealmJoinRule {
	if len(p.realmJoin) == 0 || realm == "" {
		return nil
	}
	all := p.realmJoin[realm]
	if len(all) == 0 {
		return nil
	}
	out := make([]RealmJoinRule, 0, len(all))
	for _, r := range all {
		if len(r.Models) == 0 {
			out = append(out, r)
			continue
		}
		for _, m := range r.Models {
			if m == model {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// joinedCandidatesLocked 收集可借调的账号（ToRealm 借用方视角）。
//
// 只返回**可正常接单**的号：健康、未禁用/暂停、在途未满、未保底拦截。
// 借调号同样要过 realm 与模型健康口径——借出去一个病号毫无意义。
// 调用方须持锁。
func (p *Pool) joinedCandidatesLocked(rules []RealmJoinRule, tried map[string]bool, reqModel string, now time.Time) []*entry {
	if len(rules) == 0 {
		return nil
	}
	from := make(map[string]bool, len(rules))
	for _, r := range rules {
		from[r.FromRealm] = true
	}
	var out []*entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !from[e.a.Realm()] {
			continue
		}
		if !p.selectable(e, now, reqModel, false) {
			continue
		}
		// 借调号也必须过保底：它自己的额度更少，触底了就别再借出去。
		if p.floorBlockedForRealmModel(e, reqModel, e.a.Realm(), now) {
			continue
		}
		// reviewer 补的闸门：借调号不在请求域的 quota 行里，必须按**借调号自己的域**
		// 查本地 token 配额（AccountQuotaExceeded）和 exclusive（免费号调不通）模型闸门；
		// 否则借调号会吃到流量但躲开本域网关闸。
		realm := e.a.Realm()
		if p.accountQuotaExceeded != nil && p.accountQuotaExceeded(realm, reqModel, e.a.UID) {
			continue
		}
		if p.exclusiveBlockedForRealmModel(e, reqModel, realm) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// RealmJoinFromRealms 返回 (toRealm, model) 命中的借调来源域（去重、保持规则顺序）。
// handler 计算换号预算（RoutableAccounts）时要把这些域的可路由账号也算进去。
func (p *Pool) RealmJoinFromRealms(toRealm, model string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	rules := p.realmJoinFor(toRealm, model)
	if len(rules) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(rules))
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		if seen[r.FromRealm] {
			continue
		}
		seen[r.FromRealm] = true
		out = append(out, r.FromRealm)
	}
	return out
}

// capBorrowedWeightsLocked 把 (cands, ws) 里的借调（非本域）候选权重按规则 MaxShare
// **原地**封顶，返回是否发生缩放。ws 与 cands 等长同序；调用方须持 p.mu。
//
// 语义（「借调号权重份额 ≤ max_share」的落地）：一次选号里借调候选的**总权重**份额
// 不超过 s。形式化：本域候选权重和 L、借调候选权重和 B、份额上限 s，当
// B > L*s/(1-s) 时把该借调组的权重同比例缩到 B' = L*s/(1-s)
// （等价总份额 B'/(L+B') = s），组内各借调号的相对权重保持不变。
//
// 边界与实现选择：
//   - **本域没有任何候选（L<=0）时不压**：借调就是补充容量，压到 0 等于让请求失败；
//     此时借调照常 100% 参与（借调号是补充容量，不是被限流的对象）。
//   - **多条规则命中同一 fromRealm 取最小 MaxShare**（最严者胜）。
//   - **多个借调 realm 分别封顶**：按候选所属 fromRealm 各自取自己规则的最严 s，
//     每个 fromRealm 组独立缩放（组内总份额 ≤ 自己的 s；N 个借调域合计上限
//     Σs/(1+Σs)，如两域各 0.15 → 最多 ~23%）。不采用「全局统一按最严上限」。
//   - 规则查找走 realmJoinFor(realm, model)（先按 (to_realm, model) 过滤）：
//     realm 为空、未配置规则、model 不匹配 → 查不到规则 → 直接返回 false，
//     ws 逐字节不变（= 默认关闭零回归，既有测试/分布不受影响）。
//   - 借调判据 = 候选 e.a.Realm() 落在规则 fromRealm 集合里（非本域 = 借调）。
//   - 只读 p.realmJoin，不写任何 Pool 状态。
//
// 不覆盖的路径（有意保持原语义）：
//   - expiring 硬路由：expiringCands 在 join 之前收集，借调号本就不在其中；
//   - pickByStrategyLocked（round_robin / sequential）：纯顺序语义，不做加权抽签；
//   - sharePoolLocked / pickByShare（account_share 显式占比）、prioritizeLocked
//     （account_priority 优先层）：显式配置的硬语义优先，不吃本封顶；
//   - top5 全在 minPickGap 内时的 LRU 兜底（按 usedSeq 最旧选，不按权重）：突发并发
//     超过 top5 容量时该兜底按轮转摊，借调号在大突发下占比会高于 MaxShare。
//     已知边界，不在本函数职责内（改它会动既有防惊群语义）。
func (p *Pool) capBorrowedWeightsLocked(realm, model string, cands []*entry, ws []float64) bool {
	rules := p.realmJoinFor(realm, model)
	if len(rules) == 0 {
		return false
	}
	n := len(cands)
	if len(ws) < n {
		n = len(ws)
	}
	if n == 0 {
		return false
	}
	// fromRealm → 该域最严的份额上限（多条规则命中同一 fromRealm 取最小）。
	shareOf := make(map[string]float64, len(rules))
	for _, r := range rules {
		s := r.MaxShare
		if s <= 0 || s > 1 {
			s = defaultRealmJoinShare // 防御：绕过 SetRealmJoin 直接构造规则时的归一
		}
		if cur, ok := shareOf[r.FromRealm]; !ok || s < cur {
			shareOf[r.FromRealm] = s
		}
	}
	// 权重求和：本域（含任何非借调 realm，如 realm 为空的历史调用）vs 各借调 fromRealm。
	var local float64
	borrowed := make(map[string]float64, len(shareOf))
	for i := 0; i < n; i++ {
		w := ws[i]
		if w <= 0 {
			continue
		}
		rm := cands[i].a.Realm()
		if _, ok := shareOf[rm]; ok {
			borrowed[rm] += w
		} else {
			local += w
		}
	}
	if local <= 0 || len(borrowed) == 0 {
		return false // 本域无可用候选：借调不压（压到 0 = 请求失败）
	}
	scaled := false
	for rm, b := range borrowed {
		s := shareOf[rm]
		if s >= 1 || b <= 0 {
			continue // s>=1 = 不限制
		}
		limit := local * s / (1 - s)
		if b <= limit {
			continue // 未超上限，不动（保证未触发封顶时权重逐字节不变）
		}
		factor := limit / b
		for i := 0; i < n; i++ {
			if cands[i].a.Realm() == rm {
				ws[i] *= factor
			}
		}
		scaled = true
	}
	return scaled
}

// realmJoinLogEvery 借调命中日志的节流窗口：同一 (realm, model) 窗口内最多打一条。
// 为什么必须节流：开启借调后**每笔请求**都命中该分支，逐条 log.Printf 会在几小时内
// 把 5MB×3 的日志轮转刷穿。首次命中立即打（排障看得见「借调确实生效」），之后按
// key 节流。包级变量便于测试缩短（测试须 t.Cleanup 还原）。
var realmJoinLogEvery = time.Minute

// realmJoinLog 节流状态表：key = realm + "\x1f" + model → 上次打印时刻。
// 键空间 = 配置里的 (realm, model) 组合数（很小，不做清理）。
var realmJoinLog = struct {
	mu   sync.Mutex
	last map[string]time.Time
}{last: map[string]time.Time{}}

// realmJoinLogAllowed 报告 key 在 now 此刻是否允许打一条借调命中日志；允许则记下时刻。
// 并发安全（包级互斥锁，不依赖 Pool 锁）；realmJoinLogEvery<=0 时不节流（恒 true）。
func realmJoinLogAllowed(key string, now time.Time) bool {
	if realmJoinLogEvery <= 0 {
		return true
	}
	realmJoinLog.mu.Lock()
	defer realmJoinLog.mu.Unlock()
	if last, ok := realmJoinLog.last[key]; ok && now.Sub(last) < realmJoinLogEvery {
		return false
	}
	realmJoinLog.last[key] = now
	return true
}
