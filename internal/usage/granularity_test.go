package usage

import (
	"math"
	"testing"
	"time"
)

// TestSnapshotDayGranularity 按天视图：小时桶合并到本地日历日（series 与
// tps_by_account 都只出日点），均值按样本数加权（不是各桶均值再平均）。
func TestSnapshotDayGranularity(t *testing.T) {
	loc := time.Local
	d1 := time.Date(2026, 12, 30, 0, 0, 0, 0, loc)
	d2 := d1.AddDate(0, 0, 1)
	rec := New("")
	add := func(ts time.Time, pt, ct int64, credit float64, ttfbMs int64, tps float64) {
		rec.Add(ts, "cn", "u1", "m1", Delta{
			PromptTokens: pt, HasPromptTokens: true,
			CompletionTokens: ct, HasCompletion: true,
			TotalTokens: pt + ct, HasTotal: true,
			Credit: credit, HasCredit: true,
			TTFBMs: ttfbMs, HasTTFB: true,
			TokensPerSecond: tps, HasTPS: true,
		}, true)
	}
	add(d1.Add(10*time.Hour+5*time.Minute), 100, 10, 1, 100, 100)
	add(d1.Add(10*time.Hour+15*time.Minute), 200, 20, 2, 300, 200)
	add(d1.Add(11*time.Hour+5*time.Minute), 300, 30, 3, 900, 500)
	add(d2.Add(9*time.Hour+5*time.Minute), 400, 40, 4, 400, 400)

	// 默认小时粒度：3 个小时桶（同一小时两次请求合并）。
	hr := rec.SnapshotWindow(Window{}, nil, nil)
	if len(hr.Series) != 3 {
		t.Fatalf("hour series=%d want 3", len(hr.Series))
	}
	// 按天粒度：2 个日点，字段聚合正确、均值加权正确。
	day := rec.SnapshotWindow(Window{Day: true}, nil, nil)
	if len(day.Series) != 2 {
		t.Fatalf("day series=%+v want 2", day.Series)
	}
	if day.Series[0].Scope != "day" || day.Series[0].T != "2026-12-30" || day.Series[1].T != "2026-12-31" {
		t.Fatalf("day series points=%+v", day.Series)
	}
	p := day.Series[0].Agg
	if p.Requests != 3 || p.TotalTokens != 660 || p.PromptTokens != 600 || p.CompletionTok != 60 {
		t.Errorf("day agg=%+v want req=3 tokens=660 prompt=600 completion=60", p)
	}
	if math.Abs(p.Credits-6) > 1e-9 {
		t.Errorf("day credits=%v want 6", p.Credits)
	}
	if math.Abs(p.AvgTTFBMs-(100+300+900)/3.0) > 0.01 {
		t.Errorf("day avg ttfb=%v want weighted %v", p.AvgTTFBMs, (100.0+300+900)/3)
	}
	if math.Abs(p.AvgTPS-(100+200+500)/3.0) > 0.01 {
		t.Errorf("day avg tps=%v want weighted %v", p.AvgTPS, (100.0+200+500)/3)
	}
	if len(day.TPSByAccount) != 1 || len(day.TPSByAccount[0].Points) != 2 {
		t.Fatalf("day tps_by_account=%+v want 1 account/2 points", day.TPSByAccount)
	}
	tp := day.TPSByAccount[0].Points[0]
	if tp.Scope != "day" || tp.T != "2026-12-30" || tp.VN != 3 || math.Abs(tp.V-800) > 1e-6 {
		t.Errorf("day tps point=%+v want day/2026-12-30 VN=3 V=800", tp)
	}
	// 卡片汇总不受粒度影响（同一窗口 totals 一致）。
	if math.Abs(hr.Totals.Credits-day.Totals.Credits) > 1e-9 || hr.Totals.TotalTokens != day.Totals.TotalTokens {
		t.Errorf("totals should not change: hour=%+v day=%+v", hr.Totals, day.Totals)
	}
}
