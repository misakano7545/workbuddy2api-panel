// Package pricing 官方价目表与「日常/闲时」费用换算。
//
// 用途：把网关记到的 token 分量（缓存命中输入 / 未命中输入 / 输出）按 DeepSeek
// 官方价折算成人民币，供面板「费用换算」与「运行日志」逐条展示。
//
// 口径三条（写死在这里，别在各处再解释一遍）：
//  1. 单价单位是**元 / 百万 tokens**，直接取官方「模型 & 价格」页的高峰时段价；
//  2. 闲时价 = 高峰价 × OffPeakRatio（官方规则是半数，默认 0.5，可配）；
//  3. 时段按**北京时间**判定：周一至周五 9:00-12:00、14:00-18:00 为高峰，
//     其余时段（含周末与法定节假日全天）为闲时。
//
// 这里只做纯计算，不读文件、不持锁、不碰网络：价格表由 cmd/server 从配置注入，
// 未配置的模型一律「未计价」（CostParts 返回 priced=false），绝不按 0 元记账——
// 把「没配价」当「免费」会让整张卡的数字失真且看不出来。
package pricing

import (
	"strings"
	"time"
)

// beijing 官方计价时段所在时区。固定 UTC+8（不依赖宿主 tzdata：容器精简镜像
// 可能没有 zoneinfo，time.LoadLocation 会失败并回退 UTC，导致时段整体错 8 小时）。
var beijing = time.FixedZone("CST", 8*3600)

// Price 单模型高峰时段单价（元 / 百万 tokens）。
type Price struct {
	CacheHit  float64 `json:"cache_hit"`  // 缓存命中输入
	CacheMiss float64 `json:"cache_miss"` // 缓存未命中输入
	Output    float64 `json:"output"`     // 输出
}

// offPeakRatioDefault 官方规则：空闲时段价为高峰时段价的一半。
const offPeakRatioDefault = 0.5

// Table 价目表。键是**网关侧的模型裸名**（小写，不带 cn:/global: 前缀）。
type Table struct {
	// Models 网关模型名 → 高峰价。只配了官方价可查的模型，其余留空。
	Models map[string]Price `json:"models"`
	// Aliases 网关模型名 → 官方价目名，仅用于展示「按哪条官方价算的」。
	Aliases map[string]string `json:"aliases,omitempty"`
	// OffPeakRatio 闲时价相对高峰价的比值；<=0 或 >=1 时回落 0.5。
	OffPeakRatio float64 `json:"off_peak_ratio"`
	// Holidays 法定节假日（"2006-01-02"，北京时间）：全天按闲时计价。
	Holidays []string `json:"holidays,omitempty"`
}

// Default 内置价目：只覆盖 DeepSeek 两条（其余模型未计价）。
//
// 数据来源：DeepSeek 官方文档「模型 & 价格」页（元/百万 tokens）。
//
//	deepseek-flash      缓存命中 0.04 / 未命中 2.00 / 输出 8.00
//	deepseek-v4-pro     缓存命中 0.30 / 未命中 9.00 / 输出 27.00
func Default() *Table {
	return &Table{
		Models: map[string]Price{
			"deepseek-v4.1-flash": {CacheHit: 0.04, CacheMiss: 2.00, Output: 8.00},
			"deepseek-v4-pro":     {CacheHit: 0.30, CacheMiss: 9.00, Output: 27.00},
		},
		Aliases: map[string]string{
			"deepseek-v4.1-flash": "deepseek-flash",
			"deepseek-v4-pro":     "deepseek-v4-pro",
		},
		OffPeakRatio: offPeakRatioDefault,
	}
}

// Ratio 归一化后的闲时比值。
func (t *Table) Ratio() float64 {
	if t == nil || t.OffPeakRatio <= 0 || t.OffPeakRatio >= 1 {
		return offPeakRatioDefault
	}
	return t.OffPeakRatio
}

// Lookup 查模型价。model 可带 cn:/global: 前缀（网关模型名两种写法都收）。
func (t *Table) Lookup(model string) (Price, string, bool) {
	if t == nil || len(t.Models) == 0 {
		return Price{}, "", false
	}
	name := bareModel(model)
	if p, ok := t.Models[name]; ok {
		return p, t.Aliases[name], true
	}
	return Price{}, "", false
}

// CostParts 按三个 token 分量算**高峰时段**的费用（元），未计价时 priced=false 且全零。
//
// 为什么要分量：缓存命中与未命中差 50 倍（0.04 vs 2.00），只存总价的话
// 「钱花在哪一段」就永远答不上来；这也是上游参考实现的做法（分量费用 + 合计）。
func (t *Table) CostParts(model string, cacheHit, cacheMiss, output int64) (hit, miss, out float64, priced bool, official string) {
	p, official, ok := t.Lookup(model)
	if !ok {
		return 0, 0, 0, false, ""
	}
	const perMillion = 1e6
	return float64(cacheHit) / perMillion * p.CacheHit,
		float64(cacheMiss) / perMillion * p.CacheMiss,
		float64(output) / perMillion * p.Output,
		true, official
}

// PeakAt 报告 ts 是否落在高峰时段。
//
// 判定顺序：法定节假日 → 周末 → 工作日小时窗。节假日优先，因为官方口径里
// 「法定节假日全天」是闲时，与星期几无关（调休上班的周六也不改判）。
func PeakAt(ts time.Time, holidays map[string]bool) bool {
	if ts.IsZero() {
		return false
	}
	local := ts.In(beijing)
	if len(holidays) > 0 && holidays[local.Format("2006-01-02")] {
		return false
	}
	switch local.Weekday() {
	case time.Saturday, time.Sunday:
		return false
	}
	h := local.Hour()
	return (h >= 9 && h < 12) || (h >= 14 && h < 18)
}

// HolidaySet 把配置里的日期列表转成判定集合（空列表 → nil，判定期直接跳过）。
func (t *Table) HolidaySet() map[string]bool {
	if t == nil || len(t.Holidays) == 0 {
		return nil
	}
	out := make(map[string]bool, len(t.Holidays))
	for _, d := range t.Holidays {
		d = strings.TrimSpace(d)
		if d != "" {
			out[d] = true
		}
	}
	return out
}

// IsPeak 便捷入口：用本表的节假日表判定 ts。
func (t *Table) IsPeak(ts time.Time) bool { return PeakAt(ts, t.HolidaySet()) }

// bareModel 剥掉 cn:/global: 前缀并小写，与网关 resolveModel 的口径一致。
func bareModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, p := range []string{"cn:", "global:"} {
		if strings.HasPrefix(m, p) {
			return m[len(p):]
		}
	}
	return m
}
