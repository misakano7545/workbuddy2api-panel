package panel

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/usage"
)

// 纯函数：小时桶跨天按 T 前 10 位聚合、日桶兼容、窗口过滤、各字段求和、credits 浮点。
func TestUsageCalendarDaysAgg(t *testing.T) {
	series := []usage.Point{
		{T: "2026-12-24T23", Scope: "hour", Agg: usage.Agg{Requests: 1, Errors: 1, TotalTokens: 10, Credits: 0.25}},
		{T: "2026-12-25T09", Scope: "hour", Agg: usage.Agg{Requests: 2, Errors: 0, PromptTokens: 100, CompletionTok: 20, TotalTokens: 120, CacheHitTok: 60, CacheMissTok: 40, Credits: 1.5}},
		{T: "2026-12-25T23", Scope: "hour", Agg: usage.Agg{Requests: 3, Errors: 1, PromptTokens: 200, CompletionTok: 30, TotalTokens: 230, CacheHitTok: 10, CacheMissTok: 90, Credits: 0.75}},
		{T: "2026-12-26", Scope: "day", Agg: usage.Agg{Requests: 5, Errors: 2, PromptTokens: 500, CompletionTok: 50, TotalTokens: 550, CacheHitTok: 100, CacheMissTok: 0, Credits: 2.25}},
		{T: "2026-12-27T01", Scope: "hour", Agg: usage.Agg{Requests: 9, TotalTokens: 999}},
	}
	got := usageCalendarDays(series, "2026-12-25", "2026-12-26")
	if len(got) != 2 {
		t.Fatalf("days=%d want 2: %+v", len(got), got)
	}
	d25, d26 := got[0], got[1]
	if d25.Day != "2026-12-25" || d26.Day != "2026-12-26" {
		t.Fatalf("排序/日期不对: %+v", got)
	}
	if d25.Requests != 5 || d25.Errors != 1 || d25.PromptTokens != 300 ||
		d25.CompletionTokens != 50 || d25.TotalTokens != 350 ||
		d25.CacheHitTokens != 70 || d25.CacheMissTokens != 130 || d25.Credits != 2.25 {
		t.Fatalf("12-25 聚合不对: %+v", d25)
	}
	if d26.Requests != 5 || d26.Errors != 2 || d26.TotalTokens != 550 || d26.Credits != 2.25 {
		t.Fatalf("12-26 日桶聚合不对: %+v", d26)
	}
	// 全被窗口过滤掉时返回非 nil 空切片（JSON 为 [] 而非 null）。
	if empty := usageCalendarDays(series, "2027-01-01", "2027-01-31"); empty == nil || len(empty) != 0 {
		t.Fatalf("空结果应为非 nil 空切片: %#v", empty)
	}
}

// HTTP：接口用 SnapshotWindow 聚合 recorder 里的桶并按天返回。
func TestUsageCalendarHandler(t *testing.T) {
	rec := usage.New("")
	now := time.Now().Truncate(time.Hour).Add(15 * time.Minute)
	rec.Add(now, "cn", "u1", "glm-5.2", usage.Delta{
		PromptTokens: 1000, HasPromptTokens: true,
		CompletionTokens: 200, HasCompletion: true,
		TotalTokens: 1200, HasTotal: true,
		CacheHitTokens: 800, CacheMissTokens: 200, HasCache: true,
		Credit: 1.25, HasCredit: true,
	}, true)
	rec.Add(now, "cn", "u1", "glm-5.2", usage.Delta{
		PromptTokens: 50, HasPromptTokens: true,
		TotalTokens: 50, HasTotal: true,
	}, false)

	p := New(Config{Version: "test", APIKey: "k", Usage: rec, Pool: pool.New("")})
	req := httptest.NewRequest("GET", "/panel/api/usage_calendar?days=7&to="+strconv.FormatInt(now.Unix(), 10), nil)
	req.Header.Set("Authorization", "Bearer k")
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		OK        bool               `json:"ok"`
		Days      []UsageCalendarDay `json:"days"`
		From      string             `json:"from"`
		To        string             `json:"to"`
		Since     string             `json:"since"`
		Generated string             `json:"generated"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, rr.Body.String())
	}
	if !resp.OK || len(resp.Days) != 1 {
		t.Fatalf("resp=%+v", resp)
	}
	day := resp.Days[0]
	today := now.Format("2006-01-02")
	if day.Day != today || resp.To != today {
		t.Fatalf("day=%s to=%s want %s", day.Day, resp.To, today)
	}
	if resp.From == "" || resp.Since == "" || resp.Generated == "" {
		t.Fatalf("缺 from/since/generated: %+v", resp)
	}
	if day.Requests != 2 || day.Errors != 1 || day.PromptTokens != 1050 ||
		day.CompletionTokens != 200 || day.TotalTokens != 1250 ||
		day.CacheHitTokens != 800 || day.CacheMissTokens != 200 || day.Credits != 1.25 {
		t.Fatalf("day 聚合不对: %+v", day)
	}

	// Usage 未注入 → 501。
	pNil := New(Config{Version: "test", APIKey: "k"})
	req2 := httptest.NewRequest("GET", "/panel/api/usage_calendar?days=7", nil)
	req2.Header.Set("Authorization", "Bearer k")
	rr2 := httptest.NewRecorder()
	pNil.ServeHTTP(rr2, req2)
	if rr2.Code != 501 {
		t.Fatalf("nil usage code=%d want 501 body=%s", rr2.Code, rr2.Body.String())
	}
}
