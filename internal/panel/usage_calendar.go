// usage_calendar.go 用量页「使用日历」（GitHub contribution 风格）的数据接口：
// 固定拉最近 N 天（默认 365=近一年，GitHub contribution 风格）按本地日历日汇总的 requests/tokens/credits。
//
// 与 /panel/api/usage 的区别：usage 按用户选择的窗口（小时/今天/自定义）聚合；
// 日历固定看长期趋势，不受窗口下拉影响，所以单独一个轻量端点输出按日聚合。
package panel

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/usage"
)

// UsageCalendarDay 使用日历里的一天（JSON snake_case，前端直接消费）。
type UsageCalendarDay struct {
	Day              string  `json:"day"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	CacheHitTokens   int64   `json:"cache_hit_tokens"`
	CacheMissTokens  int64   `json:"cache_miss_tokens"`
	Credits          float64 `json:"credits"`
}

// usageCalendarDays 纯函数：把 usage snapshot 的 series（小时桶/日桶混合）按
// 日期（T 前 10 位）聚合，只保留 [fromDay, toDay] 内的天，按日期升序返回。
//
// 小时桶 T 形如 "2026-12-27T18"，日桶 T 形如 "2026-12-27"；两者取前 10 位
// 都是 YYYY-MM-DD，同一天的小时桶与日桶会正确相加。
func usageCalendarDays(series []usage.Point, fromDay, toDay string) []UsageCalendarDay {
	byDay := make(map[string]*UsageCalendarDay)
	for _, p := range series {
		t := strings.TrimSpace(p.T)
		if len(t) < 10 {
			continue
		}
		day := t[:10]
		if day < fromDay || day > toDay {
			continue
		}
		row := byDay[day]
		if row == nil {
			row = &UsageCalendarDay{Day: day}
			byDay[day] = row
		}
		row.Requests += p.Requests
		row.Errors += p.Errors
		row.PromptTokens += p.PromptTokens
		row.CompletionTokens += p.CompletionTok
		row.TotalTokens += p.TotalTokens
		row.CacheHitTokens += p.CacheHitTok
		row.CacheMissTokens += p.CacheMissTok
		row.Credits += p.Credits
	}
	days := make([]string, 0, len(byDay))
	for day := range byDay {
		days = append(days, day)
	}
	sort.Strings(days)
	out := make([]UsageCalendarDay, 0, len(days))
	for _, day := range days {
		out = append(out, *byDay[day])
	}
	return out
}

// usageCalendar 返回最近 days 天（默认 365=近一年，clamp 7..400）的每日用量聚合。
//
// 查询参数：
//   - days：天数（默认 365，clamp 7..400）；
//   - to：可选上界（unix 秒/毫秒或 RFC3339，parseTimeParam 兼容），缺省 now。
//
// from = 本地今天零点 −(days−1) 天；窗口用 SnapshotWindow 走与 usage 同一份聚合
// 口径（含旧日桶），历史长度受 recorder 保留期限制（实测可回溯约 103 天）。
func (p *Panel) usageCalendar(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	q := r.URL.Query()
	days := 365
	if v := strings.TrimSpace(q.Get("days")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			days = n
		}
	}
	if days < 7 {
		days = 7
	}
	if days > 400 {
		days = 400
	}
	now := time.Now()
	if v := strings.TrimSpace(q.Get("to")); v != "" {
		if t := parseTimeParam(v); !t.IsZero() {
			now = t
		} else if d, err := time.ParseInLocation("2006-01-02", v, time.Local); err == nil {
			// 也接受纯日期（脚本/手工调接口常见）：取当天 23:59:59.999999999，整天入窗。
			now = d.Add(24*time.Hour - time.Nanosecond)
		}
	}
	localNow := now.In(time.Local)
	toDayTime := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, time.Local)
	from := toDayTime.AddDate(0, 0, -(days - 1))
	fromDay := from.Format("2006-01-02")
	toDay := toDayTime.Format("2006-01-02")

	nicks := p.nicknames()
	var currentRate func(realm, model string) string
	if p.cfg.Upstream != nil {
		currentRate = p.cfg.Upstream.ModelRate
	}
	snap := p.cfg.Usage.SnapshotWindow(usage.Window{From: from, To: now}, nicks, currentRate)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"days":      usageCalendarDays(snap.Series, fromDay, toDay),
		"from":      fromDay,
		"to":        toDay,
		"since":     snap.Since,
		"generated": snap.Generated,
	})
}
