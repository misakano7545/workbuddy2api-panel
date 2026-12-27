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
