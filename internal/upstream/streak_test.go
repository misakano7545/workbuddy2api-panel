package upstream

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
)

// TestGrowthStreakParsesDays 解析 data.streak.days（probe_active.py 同口径）。
func TestGrowthStreakParsesDays(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/activity/growth/streak" {
			t.Errorf("path=%s want /activity/growth/streak", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("method=%s want GET", r.Method)
		}
		w.Write([]byte(`{"code":0,"msg":"ok","data":{"streak":{"days":3,"total_rewards":1}}}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	days, err := c.GrowthStreak(&auth.Auth{AccessToken: "at", UID: "u1"})
	if err != nil {
		t.Fatalf("GrowthStreak: %v", err)
	}
	if days != 3 {
		t.Errorf("days=%d want 3", days)
	}
}

// TestGrowthStreakDefaultZero 缺 streak/days 字段 → 0（days==0 即自检告警信号）。
func TestGrowthStreakDefaultZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	days, err := c.GrowthStreak(&auth.Auth{AccessToken: "at", UID: "u1"})
	if err != nil {
		t.Fatalf("GrowthStreak: %v", err)
	}
	if days != 0 {
		t.Errorf("days=%d want 0（缺字段零值）", days)
	}
}

// TestGrowthStreakServerError HTTP 非 2xx → *Error。
func TestGrowthStreakServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`boom`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	if _, err := c.GrowthStreak(&auth.Auth{AccessToken: "at", UID: "u1"}); err == nil {
		t.Fatal("want error on 500")
	}
}

// TestGrowthStreakBusinessCode 业务 code 非 0 → 错误（非 2xx 之外的静默失败也要能被观测）。
func TestGrowthStreakBusinessCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`{"code":12000,"msg":"internal"}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	if _, err := c.GrowthStreak(&auth.Auth{AccessToken: "at", UID: "u1"}); err == nil {
		t.Fatal("want error on non-zero business code")
	}
}

// heatmapBroken 用一台只回 heatmap 的服务器跑一次 HeatmapBrokenDates；
// cells 是 data.cells 的原文，madeUp 直接塞进连登状态的 streak.makeup_dates。
func heatmapBroken(t *testing.T, today, cells, launch string, madeUp []string) ([]string, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/activity/growth/heatmap" {
			t.Errorf("path=%s want /activity/growth/heatmap", r.URL.Path)
		}
		w.Write([]byte(`{"code":0,"msg":"ok","data":{"today":{"date":"` + today + `"},"cells":` + cells + `}}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	full := &StreakFull{LaunchDate: launch}
	full.Streak.MakeupDates = madeUp
	return c.HeatmapBrokenDates(&auth.Auth{AccessToken: "at", UID: "u1"}, full)
}

// TestHeatmapBrokenDates 补签窗口：同月、今天之前、不早于 max(月初, launch_date, 2026-06-17)，
// 且排除已补登日期（makeup_dates 是历史，不是待办）。
func TestHeatmapBrokenDates(t *testing.T) {
	cases := []struct {
		name   string
		today  string
		cells  string
		launch string
		madeUp []string
		want   []string
	}{
		{"月末常规窗口", "2026-10-11",
			`[{"date":"2026-09-29","score":5},{"date":"2026-10-05","score":0},` +
				`{"date":"2026-10-06","score":0},{"date":"2026-10-07","score":0},` +
				`{"date":"2026-10-08","score":2},{"date":"2026-10-11","score":0}]`,
			"2026-06-17", nil, []string{"2026-10-05", "2026-10-06", "2026-10-07"}},
		{"已补登日期排除", "2026-10-11",
			`[{"date":"2026-10-05","score":0},{"date":"2026-10-06","score":0},` +
				`{"date":"2026-10-07","score":0}]`,
			"2026-06-17", []string{"2026-10-06"}, []string{"2026-10-05", "2026-10-07"}},
		{"launch_date 晚于月初", "2026-10-11",
			`[{"date":"2026-10-05","score":0},{"date":"2026-10-06","score":0},` +
				`{"date":"2026-10-07","score":0}]`,
			"2026-10-06", nil, []string{"2026-10-06", "2026-10-07"}},
		{"活动上线硬地板 2026-06-17", "2026-06-20",
			`[{"date":"2026-06-05","score":0},{"date":"2026-06-18","score":0}]`,
			"2026-06-01", nil, []string{"2026-06-18"}},
		{"带时间的 cell 按前 10 位取日", "2026-10-11",
			`[{"date":"2026-10-06T00:00:00+08:00","score":0}]`,
			"2026-06-17", nil, []string{"2026-10-06"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := heatmapBroken(t, c.today, c.cells, c.launch, c.madeUp)
			if err != nil {
				t.Fatalf("HeatmapBrokenDates: %v", err)
			}
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Fatalf("broken=%v want %v", got, c.want)
			}
		})
	}
}

// TestHeatmapBrokenDatesStopsOnBadContract 契约不全（launch_date 缺失/格式错、makeup_dates 里
// 有垃圾）→ 返回错误且**一次 heatmap 都不打**：先校验窗口，再花请求。
func TestHeatmapBrokenDatesStopsOnBadContract(t *testing.T) {
	cases := []struct {
		name   string
		launch string
		madeUp []string
	}{
		{"launch_date 缺失", "", nil},
		{"launch_date 格式错", "2026-6-1", nil},
		{"makeup_dates 格式错", "2026-06-17", []string{"x"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Write([]byte(`{"code":0,"msg":"ok","data":{"today":{"date":"2026-10-11"},"cells":[]}}`))
			}))
			defer srv.Close()
			cl := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
			full := &StreakFull{LaunchDate: c.launch}
			full.Streak.MakeupDates = c.madeUp

			if _, err := cl.HeatmapBrokenDates(&auth.Auth{AccessToken: "at", UID: "u1"}, full); err == nil {
				t.Fatal("want error on incomplete contract")
			}
			if n := hits.Load(); n != 0 {
				t.Errorf("heatmap 请求=%d want 0（先校验后请求）", n)
			}
		})
	}
	if _, err := (&Client{}).HeatmapBrokenDates(&auth.Auth{}, nil); err == nil {
		t.Error("full=nil 应返回错误（不猜窗口）")
	}
}

// TestInNightWindow 夜猫子计数窗口按 CST 判定（23:00–08:00），
// 不受宿主时区影响：UTC 容器里必须显式转 cst.Loc，否则窗口整体错 8 小时。
func TestInNightWindow(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 9, h, m, 0, 0, cst.Loc) }
	for _, c := range []struct {
		at   time.Time
		want bool
	}{
		{at(22, 59), false},
		{at(23, 0), true},
		{at(0, 0), true},
		{at(7, 59), true},
		{at(8, 0), false},
		{at(12, 0), false},
	} {
		if got := InNightWindow(c.at); got != c.want {
			t.Errorf("InNightWindow(%s) = %v, want %v", c.at.Format("15:04"), got, c.want)
		}
	}
	// 同一瞬间换宿主时区（UTC 16:00 = CST 次日 00:00）仍在窗口内。
	if !InNightWindow(time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC)) {
		t.Error("16:00Z（CST 00:00）应落在计数窗口内")
	}
}
