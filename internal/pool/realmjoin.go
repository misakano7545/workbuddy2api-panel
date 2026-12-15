package pool

import "time"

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
		out = append(out, e)
	}
	return out
}
