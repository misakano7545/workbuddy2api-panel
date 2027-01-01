package usage

import (
	"math"
	"sort"
	"strings"
	"time"
)

// DeepSeek 官网页价参考：把窗口内消耗的 token 按 DeepSeek 官方定价折算成人民币，
// 供面板展示「100 积分 ≈ 官网多少钱」与各模型的等效成本。
//
// 口径对齐 DeepSeek 官方定价页（与 dsh-cost-meter pricing.js 同表，2026-12 核对）：
//   - V4 Flash（含 v4.1-flash / deepseek-flash 等别名）：
//     元 / 1M tokens，谷价 cache 命中 0.02 / 未命中 1 / 输出 4，峰价 ×2；
//     北京时间 2026-09-10 12:00 前为旧价 0.05 / 1.5 / 4.5（峰价 ×2）。
//   - V4 Pro：谷价 0.15 / 4.5 / 13.5，峰价 ×2（本次调价不涉及 Pro）。
//   - 峰时：北京时间 09:00–12:00、14:00–18:00（UTC 01–04、06–10）。
//   - 周末（北京时间周六/周日，含调休上班的周末）与法定节假日全天谷价
//     （2026-08-23 00:00 北京时间起生效）。
//
// 这里只回答「同样的 token 量在 DeepSeek 官网要花多少钱」——与实际扣了多少
// 积分无关；有积分样本时再换算成「100 积分等价多少元」。日桶（90 天前折叠）
// 没有小时信息，一律按谷价计（下界）。

const (
	dsFlashRevisedAtUTC = "2026-09-10T04:00:00Z" // 北京时间 2026-09-10 12:00
	dsWeekendOffPeakUTC = "2026-08-22T16:00:00Z" // 北京时间 2026-08-23 00:00
)

var (
	dsCST        = dsZone()
	dsFlashNewAt = dsMustTime(dsFlashRevisedAtUTC)
	dsWeekendAt  = dsMustTime(dsWeekendOffPeakUTC)
)

func dsZone() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

func dsMustTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// dsHolidays 中国法定节假日（北京时间日期），与 dsh-cost-meter 的
// DEFAULT_PEAK_HOLIDAYS 同表（2026 年峰谷规则生效后的剩余假期）。
// 后续年度官方公布后需补表；漏列只会少一次谷价折扣，不会把普通日错算成峰价。
var dsHolidays = map[string]bool{
	"2026-09-25": true, "2026-09-26": true, "2026-09-27": true,
	"2026-10-01": true, "2026-10-02": true, "2026-10-03": true, "2026-10-04": true,
	"2026-10-05": true, "2026-10-06": true, "2026-10-07": true,
}

// dsPrice 一条 DeepSeek 官价定义（元 / 1M tokens）。
type dsPrice struct {
	ID    string
	Label string
	// 当前价（谷价）；峰价 = 谷价 ×2。
	Hit, Miss, Out float64
	// 旧价（仅调过价的模型有）；OldBefore 为生效时刻，早于它用旧价。
	OldHit, OldMiss, OldOut float64
	OldBefore               time.Time
}

// at 返回该时刻适用的（谷价）三元组。
func (p dsPrice) at(ts time.Time) (hit, miss, out float64) {
	if !p.OldBefore.IsZero() && ts.Before(p.OldBefore) {
		return p.OldHit, p.OldMiss, p.OldOut
	}
	return p.Hit, p.Miss, p.Out
}

// dsPrices 可切换的 DeepSeek 参考模型表（顺序即前端切换顺序，默认第一个）。
// 新增模型只需在这里加一行；前端按接口返回的 models 动态渲染/切换。
var dsPrices = []dsPrice{
	{ID: "deepseek-v4-flash", Label: "V4 Flash", Hit: 0.02, Miss: 1, Out: 4,
		OldHit: 0.05, OldMiss: 1.5, OldOut: 4.5, OldBefore: dsFlashNewAt},
	{ID: "deepseek-v4-pro", Label: "V4 Pro", Hit: 0.15, Miss: 4.5, Out: 13.5},
}

// dsModelPriceFor 把实际模型名映射到对应官价条目（忽略大小写与 cn:/global: 前缀）。
// 认不出官方价的模型返回 nil（前端显示 —，绝不套用别的模型价）。
func dsModelPriceFor(model string) *dsPrice {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(m, ":"); i >= 0 {
		m = m[i+1:]
	}
	if !strings.Contains(m, "deepseek") {
		return nil
	}
	if strings.Contains(m, "pro") {
		return &dsPrices[1]
	}
	if strings.Contains(m, "flash") {
		return &dsPrices[0]
	}
	return nil
}

// dsBucketTokens 取桶的 cache 命中 / 未命中 / 输出 token。
// v4 之前的老桶没有缓存区分（CH/CM 皆 0）：整段 prompt 按未命中价算，不漏算。
func dsBucketTokens(b *bucket) (hit, miss, out int64) {
	hit, miss, out = b.CH, b.CM, b.CT
	if hit == 0 && miss == 0 && b.PT > 0 {
		miss = b.PT
	}
	return
}

// dsCostOf 单个桶按某官价折算的人民币费用（元）。hour=false（日桶）按谷价（下界）。
func dsCostOf(p *dsPrice, b *bucket, ts time.Time, hour bool) float64 {
	hit, miss, out := dsBucketTokens(b)
	mult := 1.0
	if hour && dsIsPeak(ts) {
		mult = 2
	}
	ph, pm, po := p.at(ts)
	return (float64(hit)*ph + float64(miss)*pm + float64(out)*po) / 1e6 * mult
}

// dsPaidTokens 桶内真正扣费（credit>0）请求的 cache 命中 / 未命中 / 输出 / total token。
// 新桶用 Add 单独累计的 PCH/PCM/PCO/PCT；旧桶缺失这些字段时，仅当 CR>0 才回退整桶
// token（历史上没有免费/限免流量）；免费桶（credit=0）返回全 0 → 积分效用不掺免费量。
func dsPaidTokens(b *bucket) (hit, miss, out, total int64) {
	if b.PCH != 0 || b.PCM != 0 || b.PCO != 0 || b.PCT != 0 {
		return b.PCH, b.PCM, b.PCO, b.PCT
	}
	if b.CR > 0 {
		h, m, o := dsBucketTokens(b)
		if b.CRT > 0 {
			return h, m, o, b.CRT
		}
		return h, m, o, h + m + o
	}
	return 0, 0, 0, 0
}

// dsPaidCostOf 与 dsCostOf 同价表，但只按计费请求（credit>0）的 token 折算。
func dsPaidCostOf(p *dsPrice, b *bucket, ts time.Time, hour bool) float64 {
	hit, miss, out, _ := dsPaidTokens(b)
	if hit == 0 && miss == 0 && out == 0 {
		return 0
	}
	mult := 1.0
	if hour && dsIsPeak(ts) {
		mult = 2
	}
	ph, pm, po := p.at(ts)
	return (float64(hit)*ph + float64(miss)*pm + float64(out)*po) / 1e6 * mult
}

// DeepSeekRefPrice 单个可选参考模型的折算结果（顶部「100 积分 ≈ 官网价」卡片切换用）。
type DeepSeekRefPrice struct {
	ID        string  `json:"id"`
	Label     string  `json:"label"`
	CNY       float64 `json:"cny"`         // 全量 token 的官网等效成本（含免费/限免）
	PaidCNY   float64 `json:"paid_cny"`    // 仅计费请求（credit>0）的官网等效成本
	Per100CNY float64 `json:"per_100_cny"` // 计费等效*100/积分；0 = 无计费积分样本（前端显示 —）
	// 官网单价（元 / 1M tokens）：cache 命中 / 未命中 / 输出，取当前谷价；
	// 峰价 = 谷价 ×2（前端文案说明）。供面板「1 亿 Token ≈」卡展示官方价目。
	UnitHit  float64 `json:"unit_hit"`
	UnitMiss float64 `json:"unit_miss"`
	UnitOut  float64 `json:"unit_out"`
}

// DeepSeekRef 窗口内 token 按 DeepSeek 官网价折算的参考结果。
type DeepSeekRef struct {
	Credits       float64            `json:"credits"`
	CreditSamples int64              `json:"credit_samples"` // 计费积分样本（credit>0）
	PaidTokens    int64              `json:"paid_tokens"`    // 计费请求的 token 合计
	Models        []DeepSeekRefPrice `json:"models"`
}

// DeepSeekRefSeries 单个参考模型的「100 积分 ≈ 官网价」时序（用量页折线图用）。
// 每个 dsPrices 模型一条，顺序与 DeepSeekRef.Models 相同。
type DeepSeekRefSeries struct {
	ID     string             `json:"id"`
	Label  string             `json:"label"`
	Points []DeepSeekRefPoint `json:"points"`
}

// DeepSeekRefPoint 某参考模型在某个时间桶的官网价折算与实测积分。
type DeepSeekRefPoint struct {
	T             string  `json:"t"`                  // 与 Snapshot.Series 的 Point.T 同格式
	Scope         string  `json:"scope"`              // "hour" | "day"
	CNY           float64 `json:"cny"`                // 该桶全量 token 按该参考模型官价折算的人民币（元）
	PaidCNY       float64 `json:"paid_cny,omitempty"` // 仅计费请求（credit>0）的官网等效
	Credits       float64 `json:"credits"`            // 该桶实测积分（b.CR，仅计费样本时累计）
	CreditSamples int64   `json:"credit_samples"`
	Per100CNY     float64 `json:"per_100_cny,omitempty"` // CNY*100/Credits；仅 Credits>0 且有样本时有值
}

// dsRefSeriesAcc 按 (参考模型, 时间桶) 累计官网价与实测积分，口径与 dsRefAcc 一致：
// 小时桶按桶起点判峰谷价，日桶无小时信息按谷价（下界）。
type dsRefSeriesAcc struct {
	// points[模型下标][桶 scope 原串（"d:YYYY-MM-DD" / "h:YYYY-MM-DDTHH"）]
	points []map[string]*dsRefSeriesPointAcc
}

type dsRefSeriesPointAcc struct {
	cost     float64
	paidCost float64
	credits  float64
	samples  int64
}

func newDSRefSeriesAcc() dsRefSeriesAcc {
	pts := make([]map[string]*dsRefSeriesPointAcc, len(dsPrices))
	for i := range pts {
		pts[i] = map[string]*dsRefSeriesPointAcc{}
	}
	return dsRefSeriesAcc{points: pts}
}

// add 把一个桶计进每个参考模型；无官网价也无积分样本的桶不建点。
func (a *dsRefSeriesAcc) add(b *bucket, ts time.Time, hour bool) {
	samples := paidSampleCount(b)
	for i := range dsPrices {
		cost := dsCostOf(&dsPrices[i], b, ts, hour)
		paidCost := dsPaidCostOf(&dsPrices[i], b, ts, hour)
		var credits float64
		if samples > 0 {
			credits = b.CR
		}
		if cost <= 0 && samples == 0 {
			continue
		}
		pa := a.points[i][b.Scope]
		if pa == nil {
			pa = &dsRefSeriesPointAcc{}
			a.points[i][b.Scope] = pa
		}
		pa.cost += cost
		pa.paidCost += paidCost
		pa.credits += credits
		pa.samples += samples
	}
}

// finish 输出每个参考模型的时序：日桶在前、小时桶在后，各按时间升序
// （与 Snapshot.Series 同序，scope 字典序 "d:" < "h:" 且同前缀内即时间序）。
// 只保留 (CNY>0 || CreditSamples>0) 的桶；数值统一 dsRound 精度。
func (a *dsRefSeriesAcc) finish() []DeepSeekRefSeries {
	out := make([]DeepSeekRefSeries, 0, len(dsPrices))
	for i, p := range dsPrices {
		m := a.points[i]
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		ser := DeepSeekRefSeries{ID: p.ID, Label: p.Label, Points: make([]DeepSeekRefPoint, 0, len(keys))}
		for _, k := range keys {
			pa := m[k]
			pt := DeepSeekRefPoint{
				Scope:         "hour",
				T:             strings.TrimPrefix(k, "h:"),
				CNY:           dsRound(pa.cost, 6),
				PaidCNY:       dsRound(pa.paidCost, 6),
				Credits:       dsRound(pa.credits, 4),
				CreditSamples: pa.samples,
			}
			if strings.HasPrefix(k, "d:") {
				pt.Scope = "day"
				pt.T = strings.TrimPrefix(k, "d:")
			}
			if pt.CNY <= 0 && pt.CreditSamples == 0 {
				continue
			}
			// 与 dsRefAcc.finish 同口径：用未取整的累计费用算 100 积分等价官价。
			if pa.credits > 0 && pa.samples > 0 {
				pt.Per100CNY = dsRound(pa.paidCost*100/pa.credits, 4)
			}
			ser.Points = append(ser.Points, pt)
		}
		out = append(out, ser)
	}
	return out
}

// DeepSeekRefRow 按实际模型（与 Snapshot.ByModel 的 key 同口径）的官网价折算。
type DeepSeekRefRow struct {
	Key           string  `json:"key"`
	HasPrice      bool    `json:"has_price"` // false = 不在官方价表内，CNY 不可用
	CNY           float64 `json:"cny"`       // 全量 token 官网等效成本（含免费/限免）
	PaidCNY       float64 `json:"paid_cny"`  // 仅计费请求（credit>0）的官网等效成本
	Credits       float64 `json:"credits"`
	CreditSamples int64   `json:"credit_samples"`
	Per100CNY     float64 `json:"per_100_cny"`
}

// dsRefAcc 窗口内逐桶累计各参考模型的等效费用（元）。
type dsRefAcc struct {
	costs      []float64
	paidCosts  []float64
	paidTokens int64
}

func newDSRefAcc() dsRefAcc {
	return dsRefAcc{costs: make([]float64, len(dsPrices)), paidCosts: make([]float64, len(dsPrices))}
}

// add 累计一个桶。hour=false（日桶）无小时信息 → 按谷价（下界）。
// costs 为全量 token 等效；paidCosts 只折算 credit>0 的计费请求（积分效用分子）。
func (a *dsRefAcc) add(b *bucket, ts time.Time, hour bool) {
	_, _, _, pt := dsPaidTokens(b)
	a.paidTokens += pt
	for i := range dsPrices {
		a.costs[i] += dsCostOf(&dsPrices[i], b, ts, hour)
		a.paidCosts[i] += dsPaidCostOf(&dsPrices[i], b, ts, hour)
	}
}

func (a *dsRefAcc) finish(credits float64, samples int64) *DeepSeekRef {
	r := &DeepSeekRef{
		Credits:       credits,
		CreditSamples: samples,
		PaidTokens:    a.paidTokens,
		Models:        make([]DeepSeekRefPrice, 0, len(dsPrices)),
	}
	for i, p := range dsPrices {
		m := DeepSeekRefPrice{
			ID: p.ID, Label: p.Label, CNY: dsRound(a.costs[i], 6),
			PaidCNY: dsRound(a.paidCosts[i], 6),
			UnitHit: p.Hit, UnitMiss: p.Miss, UnitOut: p.Out,
		}
		if credits > 0 && samples > 0 {
			m.Per100CNY = dsRound(a.paidCosts[i]*100/credits, 4)
		}
		r.Models = append(r.Models, m)
	}
	return r
}

// 「官网价折算 时序」支持的按天范围：近 30 天 / 近一年（均含今天）。
const (
	dsRefDays30  = 30
	dsRefDays365 = 365
)

// dsRefDaysAcc 按本地日历日聚合的官网价折算，供用量页「官网价折算 时序」折线图
// （可切近 30 天 / 近一年）。同一次桶扫描把近一年内的桶归集到 points（按天），
// finish(days) 再按所选范围产出完整日序列：范围与所选窗口无关（不随 hours/from/to
// 变化）；小时桶按各自时刻判峰谷价，日桶按谷价；无数据的日期保留零点（前端时间轴
// 固定铺满、无样本日断线）。
type dsRefDaysAcc struct {
	today    time.Time // 本地日历日 00:00（含当天）
	firstDay string    // today-364d 的日期串（最小可计入日期）
	lastDay  string    // today 的日期串
	points   []map[string]*dsRefSeriesPointAcc
}

func newDSRefDaysAcc(today time.Time) *dsRefDaysAcc {
	t := today.In(time.Local)
	t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
	pts := make([]map[string]*dsRefSeriesPointAcc, len(dsPrices))
	for i := range pts {
		pts[i] = map[string]*dsRefSeriesPointAcc{}
	}
	return &dsRefDaysAcc{
		today:    t,
		firstDay: t.AddDate(0, 0, -(dsRefDays365 - 1)).Format(dayLayout),
		lastDay:  t.Format(dayLayout),
		points:   pts,
	}
}

// add 把一个桶计入它的本地日历日；近一年范围外的桶忽略。与窗口过滤无关。
func (a *dsRefDaysAcc) add(b *bucket, ts time.Time, hour bool) {
	day := ts.In(time.Local).Format(dayLayout)
	if day < a.firstDay || day > a.lastDay {
		return
	}
	for i := range dsPrices {
		pa := a.points[i][day]
		if pa == nil {
			pa = &dsRefSeriesPointAcc{}
			a.points[i][day] = pa
		}
		pa.cost += dsCostOf(&dsPrices[i], b, ts, hour)
		pa.paidCost += dsPaidCostOf(&dsPrices[i], b, ts, hour)
		if n := paidSampleCount(b); n > 0 {
			pa.credits += b.CR
			pa.samples += n
		}
	}
}

// finish 输出每个参考模型的完整 days 天序列（含今天、日期升序；无数据的日期为零点，
// Per100CNY 仅在 credits>0 且有样本时给出，其余省略）。days 上限为近一年。
func (a *dsRefDaysAcc) finish(days int) []DeepSeekRefSeries {
	if days < 1 {
		days = dsRefDays30
	}
	if days > dsRefDays365 {
		days = dsRefDays365
	}
	dayKeys := make([]string, 0, days)
	start := a.today.AddDate(0, 0, -(days - 1))
	for d := start; !d.After(a.today); d = d.AddDate(0, 0, 1) {
		dayKeys = append(dayKeys, d.Format(dayLayout))
	}
	out := make([]DeepSeekRefSeries, 0, len(dsPrices))
	for i, p := range dsPrices {
		m := a.points[i]
		ser := DeepSeekRefSeries{ID: p.ID, Label: p.Label, Points: make([]DeepSeekRefPoint, 0, len(dayKeys))}
		for _, day := range dayKeys {
			pt := DeepSeekRefPoint{T: day, Scope: "day"}
			if pa := m[day]; pa != nil {
				pt.CNY = dsRound(pa.cost, 6)
				pt.PaidCNY = dsRound(pa.paidCost, 6)
				pt.Credits = dsRound(pa.credits, 4)
				pt.CreditSamples = pa.samples
				if pa.credits > 0 && pa.samples > 0 {
					pt.Per100CNY = dsRound(pa.paidCost*100/pa.credits, 4)
				}
			}
			ser.Points = append(ser.Points, pt)
		}
		out = append(out, ser)
	}
	return out
}

// dsModelAcc 按实际模型累计的官网等效费用与积分。
type dsModelAcc struct {
	cost     float64
	paidCost float64
	credits  float64
	samples  int64
}

// addBucket 累计一个桶：命中官价才记费用；积分效用只累计 credit>0 的计费样本。
func (a *dsModelAcc) addBucket(b *bucket, ts time.Time, hour bool, p *dsPrice) {
	if p != nil {
		a.cost += dsCostOf(p, b, ts, hour)
		a.paidCost += dsPaidCostOf(p, b, ts, hour)
	}
	if n := paidSampleCount(b); n > 0 {
		a.credits += b.CR
		a.samples += n
	}
}

// dsModelRows 把按模型的累计结果转成稳定排序（按 key 升序）的切片。
func dsModelRows(m map[string]*dsModelAcc) []DeepSeekRefRow {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rows := make([]DeepSeekRefRow, 0, len(keys))
	for _, k := range keys {
		a := m[k]
		row := DeepSeekRefRow{
			Key:           k,
			HasPrice:      dsModelPriceFor(k) != nil,
			CNY:           dsRound(a.cost, 6),
			PaidCNY:       dsRound(a.paidCost, 6),
			Credits:       dsRound(a.credits, 4),
			CreditSamples: a.samples,
		}
		if row.HasPrice && a.credits > 0 && a.samples > 0 {
			row.Per100CNY = dsRound(a.paidCost*100/a.credits, 4)
		}
		rows = append(rows, row)
	}
	return rows
}

// dsIsPeak 某时刻是否为 DeepSeek 峰时（周末/节假日全天谷价）。
func dsIsPeak(ts time.Time) bool {
	t := ts.In(dsCST)
	if !ts.Before(dsWeekendAt) {
		if wd := t.Weekday(); wd == time.Saturday || wd == time.Sunday {
			return false
		}
		if dsHolidays[t.Format("2006-01-02")] {
			return false
		}
	}
	h := t.Hour()
	return (h >= 9 && h < 12) || (h >= 14 && h < 18)
}

func dsRound(v float64, digits int) float64 {
	p := math.Pow10(digits)
	return math.Round(v*p) / p
}
