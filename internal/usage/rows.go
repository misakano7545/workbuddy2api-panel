// rows.go 对外暴露「窗口内的原始小时/日桶行」。
//
// 为什么单独一份而不是复用 Snapshot：Snapshot 是**面板视图的成品**（按域/账号/
// 模型聚合好、时序点也算好），聚合过程中把 token 分量（缓存命中/未命中）加在了
// 一起，「这一小时是高峰还是闲时」这个逐桶信息随之丢失。费用换算必须逐桶看时段
// （同一模型的高峰价与闲时价是两个价），所以在聚合之前先取原始行。
//
// 只读：不改桶结构、不落盘、不影响既有 Snapshot 口径。
package usage

import (
	"sort"
	"time"
)

// Row 一个时间桶（小时桶或折叠后的日桶）的原始累计量。
type Row struct {
	// Scope "h" 或 "d"：小时桶可精确判定时段，日桶只能给到日期（费用侧按粗粒度处理）。
	Scope string
	Hour  time.Time
	Realm string
	// UID 账号 uid（费用按账号汇总要用；Nickname 属当前属性，读取时另行映射）。
	UID   string
	Model string
	Rate  string

	Requests int64
	Errors   int64
	Prompt   int64
	Compl    int64
	CacheHit int64
	CacheMis int64
	Credits  float64
}

// Rows 返回窗口内的全部桶行，按 时间 → realm → model 排序。
//
// 窗口语义与 Snapshot 完全一致（复用同一个 bounds）：显式 From/To 优先，否则
// Hours>0 走滚动窗口，否则全部历史；日桶按日起点入窗。
func (r *Recorder) Rows(w Window) []Row {
	if r == nil {
		return nil
	}
	from, to := w.bounds()
	r.mu.Lock()
	out := make([]Row, 0, len(r.buckets))
	for _, b := range r.buckets {
		ts, ok := bucketTime(b.Scope)
		if !ok {
			continue
		}
		if !from.IsZero() && ts.Before(from) {
			continue
		}
		if !to.IsZero() && ts.After(to) {
			continue
		}
		out = append(out, Row{
			Scope:    b.Scope[:1],
			Hour:     ts,
			Realm:    b.Realm,
			UID:      b.UID,
			Model:    b.Model,
			Rate:     b.Rate,
			Requests: b.Req,
			Errors:   b.Err,
			Prompt:   b.PT,
			Compl:    b.CT,
			CacheHit: b.CH,
			CacheMis: b.CM,
			Credits:  b.CR,
		})
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Hour.Equal(out[j].Hour) {
			return out[i].Hour.Before(out[j].Hour)
		}
		if out[i].Realm != out[j].Realm {
			return out[i].Realm < out[j].Realm
		}
		return out[i].Model < out[j].Model
	})
	return out
}
