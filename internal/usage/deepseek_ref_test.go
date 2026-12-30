package usage

import (
	"math"
	"testing"
	"time"
)

func TestDSIsPeak(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	cases := []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, 12, 24, 10, 0, 0, 0, cst), true},  // 周三 10:00 峰
		{time.Date(2026, 12, 24, 12, 0, 0, 0, cst), false}, // 12:00 起谷
		{time.Date(2026, 12, 24, 13, 59, 0, 0, cst), false},
		{time.Date(2026, 12, 24, 14, 0, 0, 0, cst), true},  // 14:00 起峰
		{time.Date(2026, 12, 24, 18, 0, 0, 0, cst), false}, // 18:00 起谷
		{time.Date(2026, 12, 26, 10, 0, 0, 0, cst), false}, // 周六全谷
		{time.Date(2026, 12, 27, 10, 0, 0, 0, cst), false}, // 周日全谷
		{time.Date(2026, 10, 1, 10, 0, 0, 0, cst), false},  // 国庆全谷
	}
	for _, c := range cases {
		if got := dsIsPeak(c.at); got != c.want {
			t.Errorf("dsIsPeak(%s)=%v want %v", c.at.Format(time.RFC3339), got, c.want)
		}
	}
}

func TestDSCostOf(t *testing.T) {
	b := &bucket{CH: 1_000_000, CM: 1_000_000, CT: 1_000_000, PT: 2_000_000}
	cst := time.FixedZone("CST", 8*3600)
	peak := time.Date(2026, 12, 24, 10, 0, 0, 0, cst)
	if got := dsCostOf(&dsPrices[0], b, peak, true); math.Abs(got-10.04) > 1e-6 {
		t.Errorf("flash peak cost=%v want 10.04", got)
	}
	off := time.Date(2026, 12, 24, 13, 0, 0, 0, cst)
	if got := dsCostOf(&dsPrices[0], b, off, true); math.Abs(got-5.02) > 1e-6 {
		t.Errorf("flash offPeak cost=%v want 5.02", got)
	}
	if got := dsCostOf(&dsPrices[0], b, peak, false); math.Abs(got-5.02) > 1e-6 {
		t.Errorf("day bucket cost=%v want 5.02 (谷价下界)", got)
	}
	// Pro 峰价：(0.15+4.5+13.5)*2 = 36.3
	if got := dsCostOf(&dsPrices[1], b, peak, true); math.Abs(got-36.3) > 1e-6 {
		t.Errorf("pro peak cost=%v want 36.3", got)
	}
	// 老桶没有缓存区分：整段 prompt 按未命中
	old := &bucket{PT: 1_000_000, CT: 0}
	if got := dsCostOf(&dsPrices[0], old, off, true); math.Abs(got-1) > 1e-6 {
		t.Errorf("old bucket (no cache split) cost=%v want 1", got)
	}
}

func TestDSModelPriceFor(t *testing.T) {
	if p := dsModelPriceFor("deepseek-v4.1-flash"); p == nil || p.ID != "deepseek-v4-flash" {
		t.Errorf("v4.1-flash should map to flash price")
	}
	if p := dsModelPriceFor("cn:deepseek-v4-pro"); p == nil || p.ID != "deepseek-v4-pro" {
		t.Errorf("prefixed pro should map to pro price")
	}
	if p := dsModelPriceFor("glm-5.2"); p != nil {
		t.Errorf("unknown model must not get a price")
	}
}

// TestDeepSeekRefDaily 钉住「官网价折算 时序（近 30 天）」：固定 30 个日点（含今天，
// 无数据日补零点）、小时桶按各自时刻算峰/谷价并合并到同一天、日桶按谷价、积分累加与
// per_100_cny 的有无、旧桶（30 天外）被忽略、且不随窗口参数变化。
func TestDeepSeekRefDaily(t *testing.T) {
	oldLocal := time.Local
	time.Local = dsCST
	defer func() { time.Local = oldLocal }()

	now := time.Now().In(dsCST)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, dsCST)
	at := func(daysAgo, hour int) time.Time {
		return today.AddDate(0, 0, -daysAgo).Add(time.Duration(hour) * time.Hour)
	}
	rec := New("")
	toks := Delta{
		PromptTokens: 2_000_000, HasPromptTokens: true,
		CompletionTokens: 1_000_000, HasCompletion: true,
		TotalTokens: 3_000_000, HasTotal: true,
		CacheHitTokens: 1_000_000, CacheMissTokens: 1_000_000, HasCache: true,
	}
	// 今天两个不同小时桶（10:00 与 13:00，峰谷按各自时刻判），积分分别 10 / 2。
	off1 := toks
	off1.Credit, off1.HasCredit = 10, true
	rec.Add(at(0, 10), "cn", "u1", "deepseek-v4.1-flash", off1, true)
	off2 := toks
	off2.Credit, off2.HasCredit = 2, true
	rec.Add(at(0, 13), "cn", "u1", "deepseek-v4.1-flash", off2, true)
	// 5 天前：有 token 无积分样本。
	rec.Add(at(5, 10), "cn", "u1", "deepseek-v4.1-flash", toks, true)
	// 2 天前：手工注入一条日桶（真实日桶来自 90 天前 Rollup，但日内口径应能直接消费）。
	dayBucket := &bucket{
		Scope: "d:" + at(2, 0).Format(dayLayout), Realm: "cn", UID: "u1", Model: "deepseek-v4-pro",
		PT: 2_000_000, CT: 1_000_000, TT: 3_000_000, CH: 1_000_000, CM: 1_000_000, CR: 5, CRN: 1,
	}
	rec.buckets[dayBucket.Scope+"|cn|u1|deepseek-v4-pro|"] = dayBucket
	// 40 天前：超出近 30 天，应被忽略。
	rec.Add(at(40, 10), "cn", "u1", "deepseek-v4.1-flash", toks, true)

	// 窗口故意收窄到 1 小时：近 30 天序列不随窗口变化。
	snap := rec.SnapshotWindow(Window{Hours: 1}, nil, nil)
	daily := snap.DeepSeekRefDaily
	if len(daily) != 2 {
		t.Fatalf("daily models=%d want 2", len(daily))
	}
	for i, p := range dsPrices {
		if daily[i].ID != p.ID || daily[i].Label != p.Label {
			t.Errorf("daily[%d]=%s/%s want %s/%s", i, daily[i].ID, daily[i].Label, p.ID, p.Label)
		}
		if len(daily[i].Points) != dsRefDays30 {
			t.Fatalf("daily[%d] points=%d want %d", i, len(daily[i].Points), dsRefDays30)
		}
		for k, pt := range daily[i].Points {
			wantDay := today.AddDate(0, 0, -(dsRefDays30 - 1 - k)).Format(dayLayout)
			if pt.T != wantDay || pt.Scope != "day" {
				t.Fatalf("daily[%d].Points[%d]=%s/%s want %s/day", i, k, pt.T, pt.Scope, wantDay)
			}
		}
	}

	find := func(s DeepSeekRefSeries, daysAgo int) DeepSeekRefPoint {
		key := at(daysAgo, 0).Format(dayLayout)
		for _, pt := range s.Points {
			if pt.T == key {
				return pt
			}
		}
		t.Fatalf("daily %s 缺少 %s", s.ID, key)
		return DeepSeekRefPoint{}
	}
	// 今天：两个小时桶合并为同一个日点，峰谷各自计价、积分累加（10+2=12 / 2 条样本）。
	b := &bucket{PT: 2_000_000, CT: 1_000_000, TT: 3_000_000, CH: 1_000_000, CM: 1_000_000}
	wantTodayFlash := dsCostOf(&dsPrices[0], b, at(0, 10), true) + dsCostOf(&dsPrices[0], b, at(0, 13), true)
	fl := daily[0]
	ptToday := find(fl, 0)
	if math.Abs(ptToday.CNY-wantTodayFlash) > 1e-6 || ptToday.Credits != 12 ||
		ptToday.CreditSamples != 2 || math.Abs(ptToday.Per100CNY-dsRound(wantTodayFlash*100/12, 4)) > 1e-6 {
		t.Errorf("today flash=%+v want CNY=%v credits=12 samples=2 per100=%v",
			ptToday, wantTodayFlash, dsRound(wantTodayFlash*100/12, 4))
	}
	// 5 天前：有 token 无积分 → CNY>0、无 per_100_cny。
	pt5 := find(fl, 5)
	if math.Abs(pt5.CNY-dsCostOf(&dsPrices[0], b, at(5, 10), true)) > 1e-6 ||
		pt5.Credits != 0 || pt5.CreditSamples != 0 || pt5.Per100CNY != 0 {
		t.Errorf("5d-ago flash=%+v want CNY at hour price, no credits/per100", pt5)
	}
	// 2 天前：日桶按谷价（hour=false）计，积分 5 / 1 条样本。
	pt2 := find(fl, 2)
	wantDayFlash := dsCostOf(&dsPrices[0], dayBucket, at(2, 0), false)
	if math.Abs(pt2.CNY-wantDayFlash) > 1e-6 || pt2.Credits != 5 || pt2.CreditSamples != 1 ||
		math.Abs(pt2.Per100CNY-dsRound(wantDayFlash*100/5, 4)) > 1e-6 {
		t.Errorf("2d-ago flash(day bucket)=%+v want CNY=%v（谷价）/credits=5/samples=1", pt2, wantDayFlash)
	}
	// 没有任何桶的日期（10 天前）：补零点，per_100_cny 省略（为 0）。
	pt10 := find(fl, 10)
	if pt10.CNY != 0 || pt10.Credits != 0 || pt10.CreditSamples != 0 || pt10.Per100CNY != 0 {
		t.Errorf("10d-ago flash 应补零点: %+v", pt10)
	}
	// 40 天前不计入（更早的日期不在 30 天列表里，这里确认模型点数仍为 30 且总量不漂移）。
	sumFlash := 0.0
	for _, pt := range fl.Points {
		sumFlash += pt.CNY
	}
	if math.Abs(sumFlash-(wantTodayFlash+dsCostOf(&dsPrices[0], b, at(5, 10), true)+wantDayFlash)) > 1e-5 {
		t.Errorf("flash 30 天 CNY 合计=%v，40 天前的桶不应计入", sumFlash)
	}
	// Pro 模型：同样的桶按 Pro 官价折算（日桶/小时桶数值不同，但积分是桶级实测值）。
	pr := daily[1]
	ptProToday := find(pr, 0)
	wantTodayPro := dsCostOf(&dsPrices[1], b, at(0, 10), true) + dsCostOf(&dsPrices[1], b, at(0, 13), true)
	if math.Abs(ptProToday.CNY-wantTodayPro) > 1e-6 || ptProToday.Credits != 12 || ptProToday.CreditSamples != 2 {
		t.Errorf("today pro=%+v want CNY=%v credits=12", ptProToday, wantTodayPro)
	}
	ptPro10 := find(pr, 10)
	if ptPro10.CNY != 0 || ptPro10.CreditSamples != 0 || ptPro10.Per100CNY != 0 {
		t.Errorf("10d-ago pro 应补零点: %+v", ptPro10)
	}
}

// TestDeepSeekRefYear 钉住「官网价折算 时序」近一年口径：365 个日点、边界
// today-364d 计入 / today-365d 不计入、无数据日零值、最近一天含数据、与 daily
// 同一天数值一致、两个模型，且不随窗口参数变化。
func TestDeepSeekRefYear(t *testing.T) {
	oldLocal := time.Local
	time.Local = dsCST
	defer func() { time.Local = oldLocal }()

	now := time.Now().In(dsCST)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, dsCST)
	at := func(daysAgo, hour int) time.Time {
		return today.AddDate(0, 0, -daysAgo).Add(time.Duration(hour) * time.Hour)
	}
	rec := New("")
	toks := Delta{
		PromptTokens: 2_000_000, HasPromptTokens: true,
		CompletionTokens: 1_000_000, HasCompletion: true,
		TotalTokens: 3_000_000, HasTotal: true,
		CacheHitTokens: 1_000_000, CacheMissTokens: 1_000_000, HasCache: true,
	}
	todayD := toks
	todayD.Credit, todayD.HasCredit = 4, true
	rec.Add(at(0, 10), "cn", "u1", "deepseek-v4.1-flash", todayD, true) // 今天：有 token + 1 条积分
	rec.Add(at(10, 10), "cn", "u1", "deepseek-v4.1-flash", toks, true)  // 10 天前：仅 token
	rec.Add(at(364, 10), "cn", "u1", "deepseek-v4.1-flash", toks, true) // 边界：计入
	edge := toks
	edge.Credit, edge.HasCredit = 9, true
	rec.Add(at(365, 10), "cn", "u1", "deepseek-v4.1-flash", edge, true) // 边界外：不计入

	// 窗口故意收窄到 1 小时：近一年序列不随窗口变化。
	snap := rec.SnapshotWindow(Window{Hours: 1}, nil, nil)
	year := snap.DeepSeekRefYear
	if len(year) != 2 {
		t.Fatalf("year models=%d want 2", len(year))
	}
	for i, p := range dsPrices {
		if year[i].ID != p.ID || year[i].Label != p.Label {
			t.Errorf("year[%d]=%s/%s want %s/%s", i, year[i].ID, year[i].Label, p.ID, p.Label)
		}
		if len(year[i].Points) != dsRefDays365 {
			t.Fatalf("year[%d] points=%d want %d", i, len(year[i].Points), dsRefDays365)
		}
		if year[i].Points[0].T != at(364, 0).Format(dayLayout) ||
			year[i].Points[dsRefDays365-1].T != today.Format(dayLayout) {
			t.Fatalf("year[%d] 首尾=%s..%s want %s..%s", i, year[i].Points[0].T,
				year[i].Points[dsRefDays365-1].T, at(364, 0).Format(dayLayout), today.Format(dayLayout))
		}
		for k, pt := range year[i].Points {
			wantDay := today.AddDate(0, 0, -(dsRefDays365 - 1 - k)).Format(dayLayout)
			if pt.T != wantDay || pt.Scope != "day" {
				t.Fatalf("year[%d].Points[%d]=%s/%s want %s/day", i, k, pt.T, pt.Scope, wantDay)
			}
		}
	}

	find := func(s DeepSeekRefSeries, daysAgo int) DeepSeekRefPoint {
		key := at(daysAgo, 0).Format(dayLayout)
		for _, pt := range s.Points {
			if pt.T == key {
				return pt
			}
		}
		t.Fatalf("year %s 缺少 %s", s.ID, key)
		return DeepSeekRefPoint{}
	}
	b := &bucket{PT: 2_000_000, CT: 1_000_000, TT: 3_000_000, CH: 1_000_000, CM: 1_000_000}
	wantTodayFlash := dsCostOf(&dsPrices[0], b, at(0, 10), true)
	fl := year[0]
	// 今天有数据，且与 daily 口径同一天数值一致。
	ptToday := find(fl, 0)
	if math.Abs(ptToday.CNY-wantTodayFlash) > 1e-6 || ptToday.Credits != 4 ||
		ptToday.CreditSamples != 1 || math.Abs(ptToday.Per100CNY-dsRound(wantTodayFlash*100/4, 4)) > 1e-6 {
		t.Errorf("year today flash=%+v want CNY=%v credits=4 samples=1", ptToday, wantTodayFlash)
	}
	if len(snap.DeepSeekRefDaily) != 2 || len(snap.DeepSeekRefDaily[0].Points) != dsRefDays30 {
		t.Fatalf("daily 应保持 30 天不变: %+v", snap.DeepSeekRefDaily)
	}
	var dailyToday DeepSeekRefPoint
	for _, pt := range snap.DeepSeekRefDaily[0].Points {
		if pt.T == today.Format(dayLayout) {
			dailyToday = pt
		}
	}
	if dailyToday != ptToday {
		t.Errorf("daily today=%+v want 与 year today=%+v 一致", dailyToday, ptToday)
	}
	// 无数据日（200 天前）补零且无 per_100_cny。
	ptEmpty := find(fl, 200)
	if ptEmpty.CNY != 0 || ptEmpty.Credits != 0 || ptEmpty.CreditSamples != 0 || ptEmpty.Per100CNY != 0 {
		t.Errorf("200d-ago 应补零点: %+v", ptEmpty)
	}
	// 边界 today-364d 计入（首点），today-365d 不计入（不在列表，且合计不漂移）。
	ptEdge := find(fl, 364)
	wantEdge := dsCostOf(&dsPrices[0], b, at(364, 10), true)
	if math.Abs(ptEdge.CNY-wantEdge) > 1e-6 || ptEdge.CreditSamples != 0 {
		t.Errorf("today-364d=%+v want CNY=%v（边界计入）", ptEdge, wantEdge)
	}
	sum := 0.0
	for _, pt := range fl.Points {
		sum += pt.CNY
	}
	wantSum := wantTodayFlash + dsCostOf(&dsPrices[0], b, at(10, 10), true) + wantEdge
	if math.Abs(sum-wantSum) > 1e-5 {
		t.Errorf("year flash CNY 合计=%v want %v（today-365d 不应计入）", sum, wantSum)
	}
	// Pro 模型同口径。
	pr := year[1]
	ptProToday := find(pr, 0)
	wantProToday := dsCostOf(&dsPrices[1], b, at(0, 10), true)
	if math.Abs(ptProToday.CNY-wantProToday) > 1e-6 || ptProToday.Credits != 4 || ptProToday.CreditSamples != 1 {
		t.Errorf("year pro today=%+v want CNY=%v credits=4", ptProToday, wantProToday)
	}
	if ptProEmpty := find(pr, 200); ptProEmpty.CNY != 0 || ptProEmpty.Per100CNY != 0 {
		t.Errorf("year pro 200d-ago 应补零点: %+v", ptProEmpty)
	}
}

// TestDeepSeekRefSeries 钉住「100 积分 ≈ 官网价」时序：小时峰/谷价、日桶按谷价、
// 有/无积分样本时 per_100_cny 的有无、点数/排序/模型数量，以及无 token 无积分的桶被过滤。
func TestDeepSeekRefSeries(t *testing.T) {
	oldLocal := time.Local
	time.Local = dsCST // scope 用本地时钟格式化、bucketTime 按本地解析，固定时区保证峰谷可断言
	defer func() { time.Local = oldLocal }()

	rec := New("")
	toks := Delta{
		PromptTokens: 2_000_000, HasPromptTokens: true,
		CompletionTokens: 1_000_000, HasCompletion: true,
		TotalTokens: 3_000_000, HasTotal: true,
		CacheHitTokens: 1_000_000, CacheMissTokens: 1_000_000, HasCache: true,
	}
	// 1) 谷价小时桶（13:00）+ 积分样本
	off := toks
	off.Credit, off.HasCredit = 12.5, true
	rec.Add(time.Date(2026, 12, 24, 13, 0, 0, 0, dsCST), "cn", "u1", "deepseek-v4.1-flash", off, true)
	// 2) 峰价小时桶（10:00, 周四）无积分样本
	rec.Add(time.Date(2026, 12, 24, 10, 0, 0, 0, dsCST), "cn", "u1", "deepseek-v4.1-flash", toks, true)
	// 3) 90 天前的桶 → Rollup 折成日桶（无小时信息 → 谷价），无积分样本
	old := time.Date(2026, 8, 20, 10, 0, 0, 0, dsCST)
	rec.Add(old, "cn", "u1", "deepseek-v4-pro", toks, true)
	// 4) 只有积分、没有 token 的桶：保留（CreditSamples>0），但 per_100_cny 无值
	rec.Add(time.Date(2026, 12, 24, 15, 0, 0, 0, dsCST), "cn", "u1", "deepseek-v4-flash",
		Delta{Credit: 2, HasCredit: true}, true)
	// 5) 既无 token 又无积分的桶：不产出点
	rec.Add(time.Date(2026, 12, 24, 16, 0, 0, 0, dsCST), "cn", "u1", "deepseek-v4-flash", Delta{}, true)
	rec.Rollup(time.Date(2026, 12, 24, 12, 0, 0, 0, dsCST))

	snap := rec.SnapshotWindow(Window{}, nil, nil)
	ser := snap.DeepSeekRefSeries
	if len(ser) != 2 {
		t.Fatalf("series models=%d want 2: %+v", len(ser), ser)
	}
	if snap.DeepSeekRef == nil || len(snap.DeepSeekRef.Models) != 2 {
		t.Fatalf("DeepSeekRef missing models: %+v", snap.DeepSeekRef)
	}
	for i := range ser {
		if ser[i].ID != snap.DeepSeekRef.Models[i].ID || ser[i].Label != snap.DeepSeekRef.Models[i].Label {
			t.Errorf("series[%d] id/label=%s/%s want %s/%s", i, ser[i].ID, ser[i].Label,
				snap.DeepSeekRef.Models[i].ID, snap.DeepSeekRef.Models[i].Label)
		}
	}

	fl := ser[0]
	if fl.ID != "deepseek-v4-flash" || len(fl.Points) != 4 {
		t.Fatalf("flash series=%+v want 4 points", fl)
	}
	// 顺序：日桶在前，小时桶升序；16:00 空桶被过滤。
	wantFlash := []struct {
		t, scope string
		cny, cr  float64
		samples  int64
		per100   float64
	}{
		{"2026-08-20", "day", 6.05, 0, 0, 0},            // 日桶按谷价；8/20 早于 9/10 调价 → 旧价 0.05+1.5+4.5
		{"2026-12-24T10", "hour", 10.04, 0, 0, 0},       // 峰价 ×2，无积分样本 → per_100_cny 无值
		{"2026-12-24T13", "hour", 5.02, 12.5, 1, 40.16}, // 谷价 + 1 条积分样本 → 5.02*100/12.5
		{"2026-12-24T15", "hour", 0, 2, 1, 0},           // 仅积分无 token：保留但无 per_100_cny
	}
	for i, w := range wantFlash {
		pt := fl.Points[i]
		if pt.T != w.t || pt.Scope != w.scope || math.Abs(pt.CNY-w.cny) > 1e-6 ||
			math.Abs(pt.Credits-w.cr) > 1e-6 || pt.CreditSamples != w.samples ||
			math.Abs(pt.Per100CNY-w.per100) > 1e-6 {
			t.Errorf("flash points[%d]=%+v want %+v", i, pt, w)
		}
	}

	pro := ser[1]
	if pro.ID != "deepseek-v4-pro" || len(pro.Points) != 4 {
		t.Fatalf("pro series=%+v want 4 points", pro)
	}
	// 积分是桶级实测值：同一桶在 Pro 序列里也带着（per_100_cny 按 Pro 官价折算）。
	wantPro := []struct {
		cny, cr float64
		samples int64
		per100  float64
	}{
		{18.15, 0, 0, 0},        // 日桶谷价 0.15+4.5+13.5
		{36.3, 0, 0, 0},         // 峰价 ×2
		{18.15, 12.5, 1, 145.2}, // 18.15*100/12.5
		{0, 2, 1, 0},            // 仅积分无 token
	}
	for i, w := range wantPro {
		pt := pro.Points[i]
		if math.Abs(pt.CNY-w.cny) > 1e-6 || math.Abs(pt.Credits-w.cr) > 1e-6 ||
			pt.CreditSamples != w.samples || math.Abs(pt.Per100CNY-w.per100) > 1e-6 {
			t.Errorf("pro points[%d]=%+v want %+v", i, pt, w)
		}
	}
	// 有 token 的桶与 snap.Series 的日/小时顺序一致（日点在前，小时升序）。
	if len(snap.Series) != 5 || snap.Series[0].Scope != "day" {
		t.Fatalf("series baseline=%+v want day + 4 hours", snap.Series)
	}
	for i := 0; i < 3; i++ {
		if fl.Points[i].T != snap.Series[i].T || fl.Points[i].Scope != snap.Series[i].Scope {
			t.Errorf("points[%d]=%s/%s want match series %s/%s", i, fl.Points[i].T, fl.Points[i].Scope,
				snap.Series[i].T, snap.Series[i].Scope)
		}
	}
}

func TestDeepSeekRefSnapshot(t *testing.T) {
	rec := New("")
	at := time.Date(2026, 12, 24, 10, 30, 0, 0, time.Local)
	rec.Add(at, "cn", "u1", "deepseek-v4.1-flash", Delta{
		PromptTokens: 2_000_000, HasPromptTokens: true,
		CompletionTokens: 1_000_000, HasCompletion: true,
		TotalTokens: 3_000_000, HasTotal: true,
		CacheHitTokens: 1_000_000, CacheMissTokens: 1_000_000, HasCache: true,
		Credit: 12.5, HasCredit: true,
	}, true)
	snap := rec.SnapshotWindow(Window{}, nil, nil)
	if snap.DeepSeekRef == nil {
		t.Fatalf("DeepSeekRef missing")
	}
	if snap.DeepSeekRef.Credits != 12.5 || len(snap.DeepSeekRef.Models) != 2 {
		t.Errorf("ref=%+v want credits=12.5 and 2 models", snap.DeepSeekRef)
	}
	fl := snap.DeepSeekRef.Models[0]
	if fl.ID != "deepseek-v4-flash" || fl.CNY <= 0 {
		t.Errorf("flash model=%+v", fl)
	}
	if math.Abs(fl.Per100CNY-fl.CNY*100/12.5) > 0.01 {
		t.Errorf("flash per100=%v want ~%v", fl.Per100CNY, fl.CNY*100/12.5)
	}
	// 官价单价（元 / 1M tokens，谷价；峰价 ×2）：前端「1 亿 Token ≈」卡直接展示。
	if fl.UnitHit != 0.02 || fl.UnitMiss != 1 || fl.UnitOut != 4 {
		t.Errorf("flash unit=%v/%v/%v want 0.02/1/4", fl.UnitHit, fl.UnitMiss, fl.UnitOut)
	}
	pro := snap.DeepSeekRef.Models[1]
	if pro.ID != "deepseek-v4-pro" || pro.UnitHit != 0.15 || pro.UnitMiss != 4.5 || pro.UnitOut != 13.5 {
		t.Errorf("pro unit=%v/%v/%v want 0.15/4.5/13.5", pro.UnitHit, pro.UnitMiss, pro.UnitOut)
	}
	if len(snap.DeepSeekRefByModel) != 1 {
		t.Fatalf("by model rows=%+v want 1", snap.DeepSeekRefByModel)
	}
	row := snap.DeepSeekRefByModel[0]
	if row.Key != "deepseek-v4.1-flash" || !row.HasPrice || row.Credits != 12.5 || row.CNY <= 0 {
		t.Errorf("row=%+v", row)
	}
}
