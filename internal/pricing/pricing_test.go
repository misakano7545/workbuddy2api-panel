package pricing

import (
	"testing"
	"time"
)

// 北京时间构造（不依赖宿主 tzdata，与实现里的固定 +8 时区同一口径）。
func bj(y int, m time.Month, d, hh int) time.Time {
	return time.Date(y, m, d, hh, 0, 0, 0, beijing)
}

// TestPeakAt 高峰判定：工作日两段（9-12、14-18）为高峰，其余时段、周末、
// 法定节假日全天为闲时。这是费用换算唯一的口径源，错一小时整张卡就错。
func TestPeakAt(t *testing.T) {
	// 2026-12-08 是周二；2026-12-12 是周六。
	cases := []struct {
		name string
		ts   time.Time
		want bool
	}{
		{"工作日 08:00 前", bj(2026, 12, 8, 8), false},
		{"工作日 09:00 起点算高峰", bj(2026, 12, 8, 9), true},
		{"工作日 11:00 仍在高峰", bj(2026, 12, 8, 11), true},
		{"工作日 12:00 午间休息是闲时", bj(2026, 12, 8, 12), false},
		{"工作日 13:00 午间休息是闲时", bj(2026, 12, 8, 13), false},
		{"工作日 14:00 回到高峰", bj(2026, 12, 8, 14), true},
		{"工作日 17:00 仍在高峰", bj(2026, 12, 8, 17), true},
		{"工作日 18:00 之后闲时", bj(2026, 12, 8, 18), false},
		{"周六全闲时", bj(2026, 12, 12, 10), false},
		{"周日全闲时", bj(2026, 12, 13, 15), false},
	}
	for _, c := range cases {
		if got := PeakAt(c.ts, nil); got != c.want {
			t.Errorf("%s: PeakAt(%s)=%v want %v", c.name, c.ts.Format("2006-01-02 15:04"), got, c.want)
		}
	}
}

// TestPeakAtHoliday 法定节假日优先于星期几：调休上班的周六仍按闲时算（官方口径
// 「法定节假日全天」与工作日窗无关），节假日表里的工作日也一样全闲时。
func TestPeakAtHoliday(t *testing.T) {
	holidays := map[string]bool{"2026-10-01": true}
	if PeakAt(bj(2026, 10, 1, 10), holidays) {
		t.Error("法定节假日 10:00 应判闲时")
	}
	// 同一小时没有节假日表就该是高峰——证明上一条不是被其它条件顺手判掉的。
	if !PeakAt(bj(2026, 10, 1, 10), nil) {
		t.Error("无节假日表时工作日 10:00 应为高峰")
	}
}

// TestPeakAtZeroTime 零值时间不是高峰（调用方拿不到请求时间时不该倒扣折扣）。
func TestPeakAtZeroTime(t *testing.T) {
	if PeakAt(time.Time{}, nil) {
		t.Error("零值时间应判闲时（无法判定 ≠ 高峰）")
	}
}

// TestCostParts 分量计费 + 未计价模型不按 0 元记账。
//
// 数值取自官方「模型 & 价格」页（元/百万 tokens，高峰时段）：
// deepseek-flash 命中 0.04 / 未命中 2.00 / 输出 8.00。
func TestCostParts(t *testing.T) {
	tbl := Default()
	hit, miss, out, priced, official := tbl.CostParts("cn:deepseek-v4.1-flash", 2_000_000, 500_000, 100_000)
	if !priced {
		t.Fatal("deepseek-v4.1-flash 应已计价")
	}
	// 命中 2M×0.04=0.08；未命中 0.5M×2=1.00；输出 0.1M×8=0.80
	if want := 0.08; hit != want {
		t.Errorf("命中分量=%v want %v", hit, want)
	}
	if want := 1.00; miss != want {
		t.Errorf("未命中分量=%v want %v", miss, want)
	}
	if want := 0.80; out != want {
		t.Errorf("输出分量=%v want %v", out, want)
	}
	if official != "deepseek-flash" {
		t.Errorf("官方价目名=%q want deepseek-flash", official)
	}

	if _, _, _, priced, _ := tbl.CostParts("glm-5.3", 1, 1, 1); priced {
		t.Error("未配价的模型必须返回 priced=false（不能按 0 元混进合计）")
	}
}

// TestRatio 闲时比值归一化：0/负数/>=1 都回落官方 0.5。
func TestRatio(t *testing.T) {
	cases := []struct {
		in   float64
		want float64
	}{
		{0, 0.5}, {-1, 0.5}, {1, 0.5}, {1.5, 0.5}, {0.3, 0.3},
	}
	for _, c := range cases {
		tbl := &Table{OffPeakRatio: c.in}
		if got := tbl.Ratio(); got != c.want {
			t.Errorf("Ratio(%v)=%v want %v", c.in, got, c.want)
		}
	}
	// nil 表也要给默认值，否则调用方要处处判空。
	var nilTbl *Table
	if got := nilTbl.Ratio(); got != 0.5 {
		t.Errorf("nil.Ratio()=%v want 0.5", got)
	}
}

// TestLookupBareModel 带域前缀/大小写/空白的模型名都能查到同一档价。
func TestLookupBareModel(t *testing.T) {
	tbl := Default()
	for _, name := range []string{"deepseek-v4-pro", "cn:deepseek-v4-pro", "GLOBAL:DeepSeek-V4-Pro", " deepseek-v4-pro "} {
		if _, _, ok := tbl.Lookup(name); !ok {
			t.Errorf("%q 应命中 deepseek-v4-pro 的价目", name)
		}
	}
}

// TestHolidaySet 节假日表：空列表给 nil（判定期直接跳过），带空白的条目被剔掉。
func TestHolidaySet(t *testing.T) {
	if got := Default().HolidaySet(); got != nil {
		t.Errorf("缺省节假日表应为 nil，得到 %v", got)
	}
	tbl := &Table{Holidays: []string{" 2026-10-01 ", "", "2026-10-02"}}
	got := tbl.HolidaySet()
	if len(got) != 2 || !got["2026-10-01"] || !got["2026-10-02"] {
		t.Errorf("节假日集合=%v want 两条且去掉空白", got)
	}
}
