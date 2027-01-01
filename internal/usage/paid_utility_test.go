package usage

import (
	"math"
	"testing"
	"time"
)

// TestPaidUtilityExcludesFree 免费/限免（credit=0）请求保留在总 token/请求数里，
// 但不进入积分效用分母/分子（平均积分/1M Token、100 积分≈官网价、1 亿 Token 折算）。
// 同一小时同一账号里混有计费请求与免费请求时，也必须按请求粒度分开（靠 PCH/PCM/PCO/PCT）。
func TestPaidUtilityExcludesFree(t *testing.T) {
	oldLocal := time.Local
	time.Local = dsCST
	defer func() { time.Local = oldLocal }()

	now := time.Date(2026, 12, 31, 13, 30, 0, 0, dsCST) // 谷价小时
	toks := Delta{
		PromptTokens: 2_000_000, HasPromptTokens: true,
		CompletionTokens: 1_000_000, HasCompletion: true,
		TotalTokens: 3_000_000, HasTotal: true,
		CacheHitTokens: 1_000_000, CacheMissTokens: 1_000_000, HasCache: true,
	}
	paid := toks
	paid.Credit, paid.HasCredit = 10, true
	free := toks
	free.Credit, free.HasCredit = 0, true

	rec := New("")
	rec.Add(now, "cn", "u1", "deepseek-v4.1-flash", paid, true)
	rec.Add(now, "cn", "u1", "deepseek-v4.1-flash", free, true)
	snap := rec.SnapshotWindow(Window{}, nil, nil)
	tot := snap.Totals
	if math.Abs(tot.Credits-10) > 1e-9 || tot.CreditSamples != 2 || tot.CreditTokens != 6_000_000 {
		t.Fatalf("raw credit totals=%+v want credits=10 samples=2 tokens=6M", tot)
	}
	if tot.PaidCreditSamples != 1 || tot.PaidCreditTokens != 3_000_000 {
		t.Fatalf("paid credit totals=%+v want paid samples=1 tokens=3M", tot)
	}
	wantRatio := 10.0 / 3_000_000 * 1_000_000
	if math.Abs(tot.PaidCreditsPer1MTokens-wantRatio) > 1e-6 {
		t.Errorf("paid ratio=%v want %v", tot.PaidCreditsPer1MTokens, wantRatio)
	}
	if snap.DeepSeekRef == nil || len(snap.DeepSeekRef.Models) != 2 {
		t.Fatalf("DeepSeekRef=%+v", snap.DeepSeekRef)
	}
	if snap.DeepSeekRef.PaidTokens != 3_000_000 || snap.DeepSeekRef.CreditSamples != 1 {
		t.Errorf("ref paid tokens/samples=%d/%d want 3M/1", snap.DeepSeekRef.PaidTokens, snap.DeepSeekRef.CreditSamples)
	}
	// 全量 CNY 仍含免费 token（官网等效价值）；计费 CNY/每 100 积分只算 paid 请求。
	allBucket := &bucket{PT: 2_000_000, CT: 1_000_000, TT: 3_000_000, CH: 1_000_000, CM: 1_000_000}
	paidBucket := &bucket{PT: 2_000_000, CT: 1_000_000, TT: 3_000_000, CH: 1_000_000, CM: 1_000_000}
	wantAll := 2 * dsCostOf(&dsPrices[0], allBucket, now, true)
	wantPaid := dsCostOf(&dsPrices[0], paidBucket, now, true)
	fl := snap.DeepSeekRef.Models[0]
	if math.Abs(fl.CNY-wantAll) > 1e-6 || math.Abs(fl.PaidCNY-wantPaid) > 1e-6 {
		t.Errorf("ref CNY=%v paid=%v want all=%v paid=%v", fl.CNY, fl.PaidCNY, wantAll, wantPaid)
	}
	if math.Abs(fl.Per100CNY-dsRound(wantPaid*100/10, 4)) > 1e-6 {
		t.Errorf("per100=%v want paid-only %v", fl.Per100CNY, dsRound(wantPaid*100/10, 4))
	}
	// 分时点同样剔除；只有免费请求时不产出 per_100_cny（credits=0）。
	for i, s := range snap.DeepSeekRefSeries {
		if len(s.Points) != 1 {
			t.Fatalf("series %s points=%+v want 1", s.ID, s.Points)
		}
		p := s.Points[0]
		wantPaidI := dsCostOf(&dsPrices[i], paidBucket, now, true)
		if math.Abs(p.PaidCNY-wantPaidI) > 1e-6 || p.Credits != 10 || p.CreditSamples != 1 {
			t.Errorf("series %s point=%+v want paidCNY=%v credits=10 samples=1", s.ID, p, wantPaidI)
		}
	}

	// 纯免费：积分与积分效用为 0/无值，但全量 CNY 仍 > 0（证明免费流量仍在官网等效成本里）。
	recFree := New("")
	recFree.Add(now, "cn", "u1", "deepseek-v4.1-flash", free, true)
	sf := recFree.SnapshotWindow(Window{}, nil, nil)
	if sf.Totals.Credits != 0 || sf.Totals.PaidCreditSamples != 0 || sf.Totals.PaidCreditTokens != 0 {
		t.Errorf("free-only paid totals=%+v want zeros", sf.Totals)
	}
	if sf.DeepSeekRef == nil || sf.DeepSeekRef.PaidTokens != 0 || sf.DeepSeekRef.Models[0].Per100CNY != 0 || sf.DeepSeekRef.Models[0].PaidCNY != 0 {
		t.Errorf("free-only ref=%+v want no paid utility", sf.DeepSeekRef)
	}
	if sf.DeepSeekRef.Models[0].CNY <= 0 {
		t.Errorf("free-only all-token CNY should stay > 0: %+v", sf.DeepSeekRef.Models[0])
	}
}

// TestPaidUtilityLegacyBucket 旧 usage.json（无 PCH/PCM/PCO/PCT/CRPN）在 CR>0 时
// 仍按整桶 token 参与积分效用，不因升级把历史数据全算成免费。
func TestPaidUtilityLegacyBucket(t *testing.T) {
	now := time.Date(2026, 12, 31, 13, 30, 0, 0, dsCST)
	rec := New("")
	scope := "h:" + now.In(time.Local).Format(hourLayout)
	b := &bucket{Scope: scope, Realm: "cn", UID: "u1", Model: "deepseek-v4.1-flash",
		PT: 2_000_000, CT: 1_000_000, TT: 3_000_000, CH: 1_000_000, CM: 1_000_000, CR: 5, CRN: 1, CRT: 3_000_000}
	rec.buckets[scope+"|cn|u1|deepseek-v4.1-flash|"] = b
	snap := rec.SnapshotWindow(Window{}, nil, nil)
	if snap.Totals.PaidCreditSamples != 1 || snap.Totals.PaidCreditTokens != 3_000_000 {
		t.Errorf("legacy paid totals=%+v want 1/3M", snap.Totals)
	}
	if snap.DeepSeekRef == nil || snap.DeepSeekRef.PaidTokens != 3_000_000 || snap.DeepSeekRef.Models[0].Per100CNY <= 0 {
		t.Errorf("legacy ref=%+v want paid tokens & per100", snap.DeepSeekRef)
	}
}
