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
