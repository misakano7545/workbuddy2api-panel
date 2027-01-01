package pool

import (
	"sort"
	"time"
)

// 权重可观测性：把「选号时会算出什么」透出给面板。
//
// 定位：**纯只读**，不参与任何决策。权重本身仍由 weightOfScaled 现算，这里只是
// 用同一套公式复算一次给运维看。
//
// ⚠️ 必须标注「理论值」：真实抽签还受成本分层（costTier 硬过滤）、top5 短名单截断、
// 账号占比、优先级层等因素影响。Share 字段已把 top5 截断算进去，但成本分层与优先级
// 层依赖当前请求的运行态，快照层面无法复现 —— 所以仍叫理论值。

// WeightView 单个账号的权重拆解（面板展示用）。
//
// 为什么拆开而不是只给一个总分：运维真正要回答的是「**为什么**它没被选中」，
// 一个总分答不了，必须知道是哪一项把它压下去的。
type WeightView struct {
	Total         float64 `json:"total"`                    // 理论权重 = Base × LatencyFactor
	Base          float64 `json:"base"`                     // 加性部分（1 + 余额项 + 闲置项）
	CreditPart    float64 `json:"credit_part"`              // 余额项贡献
	IdlePart      float64 `json:"idle_part"`                // 闲置补偿贡献
	LatencyFactor float64 `json:"latency_factor"`           // 延迟乘数（1.0 = 未降权）
	LatencyRefMs  int64   `json:"latency_ref_ms,omitempty"` // 延迟基准（本批中位 EWMA）

	// 以下为**计算输入快照**：点开账号要能回答「这个数怎么来的」，光有结果答不了。
	Credits     int64   `json:"credits"`                // 分子：本单位积分
	MaxCredits  int64   `json:"max_credits"`            // 分母：本批次大积分（secondCredits）
	LatencyEWMA int64   `json:"latency_ewma,omitempty"` // 本号 EWMA（0 = 无样本）
	IdleHours   float64 `json:"idle_hours"`             // 闲置小时（lastUsed 起算）

	// Share 预计被选中概率（0~1）。
	//
	// 为什么不直接 weight/总权重：真实选号先按权重取 **top5 短名单**，之后只在 5 个
	// 里抽签。第 6 名之后实际概率是 0，而非「按权重算出来的那点小份额」。不体现这
	// 一点，面板上的数会误导人（看着有 6%，实际选不到）。
	Share float64 `json:"share"`
	// Candidates 实际参与抽签的候选数（top5 截断后），便于面板解释分母。
	Candidates int `json:"candidates"`
}

// WeightSnapshot 计算当前所有**健康候选**的理论权重（uid → 拆解）。
//
// 口径：maxCredits 取健康候选的次大值（与 pick 的 secondCredits 一致），
// 延迟基准取这些候选的中位 EWMA。于是面板看到的相对关系与真实选号同一基准。
//
// 只统计 selectable 的号：冷却/禁用/在途满的不参与，它们本来就不在这次抽签里。
// 借调号也会出现——如果它健康，它就是候选之一，这是对的。
func (p *Pool) WeightSnapshot(reqModel string) map[string]WeightView {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()

	cands := make([]*entry, 0, len(p.byUID))
	for _, e := range p.byUID {
		if !p.selectable(e, now, reqModel, false) {
			continue
		}
		cands = append(cands, e)
	}
	if len(cands) == 0 {
		return nil
	}

	maxCredits := secondCredits(cands)
	latRef := latencyRefLocked(cands)

	out := make(map[string]WeightView, len(cands))
	for _, e := range cands {
		creditPart := 0.0
		if maxCredits > 0 {
			cred := e.credits
			if cred > maxCredits {
				cred = maxCredits
			}
			creditPart = float64(cred) / float64(maxCredits) * 10
		}
		idlePart := 0.0
		if e.lastUsed.IsZero() {
			idlePart = p.idleWeightMax
		} else {
			idlePart = now.Sub(e.lastUsed).Hours() * p.idleWeightPerHour
			if idlePart > p.idleWeightMax {
				idlePart = p.idleWeightMax
			}
			if idlePart < 0 {
				idlePart = 0
			}
		}
		base := 1.0 + creditPart + idlePart
		lf := p.latencyFactor(e, latRef)
		idleHours := 0.0
		if !e.lastUsed.IsZero() {
			idleHours = now.Sub(e.lastUsed).Hours()
		}
		out[e.a.UID] = WeightView{
			Total:         base * lf,
			Base:          base,
			CreditPart:    creditPart,
			IdlePart:      idlePart,
			LatencyFactor: lf,
			LatencyRefMs:  int64(latRef),
			Credits:       e.credits,
			MaxCredits:    maxCredits,
			LatencyEWMA:   latencySnapshot(e),
			IdleHours:     idleHours,
		}
	}
	fillShare(out)
	return out
}

// shareTopN 真实选号的短名单长度（见 pick.go 的 Top5 截断）。
// 与 pick 保持一致是本文件的硬约束：这里算的占比必须是「实际会发生的事」。
const shareTopN = 5

// fillShare 按 top5 截断后的权重归一，填 Share / Candidates。
//
// 口径：按 Total 降序取前 shareTopN 名，仅这些号分 100%；其余 Share 为 0。
// 不模拟成本分层/优先级层 —— 它们依赖当前请求的 reqModel 与运行态，快照层面无法
// 准确复现（见 WeightView 的「理论值」说明）。
func fillShare(out map[string]WeightView) {
	type kv struct {
		uid string
		w   float64
	}
	list := make([]kv, 0, len(out))
	for uid, v := range out {
		list = append(list, kv{uid, v.Total})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].w != list[j].w {
			return list[i].w > list[j].w
		}
		return list[i].uid < list[j].uid // 同权重按 uid 稳定
	})
	n := len(list)
	if n > shareTopN {
		n = shareTopN
	}
	var sum float64
	for i := 0; i < n; i++ {
		sum += list[i].w
	}
	for uid, v := range out {
		v.Share = 0
		v.Candidates = n
		out[uid] = v
	}
	if sum <= 0 {
		return
	}
	for i := 0; i < n; i++ {
		v := out[list[i].uid]
		v.Share = list[i].w / sum
		out[list[i].uid] = v
	}
}
