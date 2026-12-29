// cost.go 面板「费用换算」：把窗口内的 token 分量按官方价折算成人民币。
//
// 三个口径同时给出，别混成一个数：
//   - daily   日常价：全部按高峰价（不打折），是这段用量「白天全额」的上限；
//   - offpeak 闲时价：全部按闲时价（默认半价），是下限；
//   - actual  实际价：按每个小时桶真正落在高峰还是闲时分别计价。
//
// daily-actual 就是时段折扣省下来的钱。另外并列**上游实扣积分**（credits）——
// 积分是上游口径、人民币是按官方价折算，两者来源不同，谁也不顶替谁。
package panel

import (
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/usage"
)

// costModelRow 单模型在窗口内的费用构成。
type costModelRow struct {
	Model    string  `json:"model"`
	Official string  `json:"official,omitempty"`
	Daily    float64 `json:"daily"`
	OffPeak  float64 `json:"offpeak"`
	Actual   float64 `json:"actual"`
	Requests int64   `json:"requests"`
	Hit      int64   `json:"hit_tokens"`
	Miss     int64   `json:"miss_tokens"`
	Out      int64   `json:"out_tokens"`
	Priced   bool    `json:"priced"`
}

// costPoint 时序点：按小时的实际费用（供前端画曲线/表格）。
type costPoint struct {
	T      string  `json:"t"`
	Actual float64 `json:"actual"`
	Peak   bool    `json:"peak"`
}

// cost 返回窗口内的费用换算结果。
//
//	GET /panel/api/cost?hours=24 | ?from=…&to=…
//
// 窗口语义与 /panel/api/usage 完全一致（同一个 usage.Window 解析），这样「用量页
// 选了 7 天」和「费用卡选了 7 天」覆盖的是同一批桶，不会出现两个页面各算一段。
func (p *Panel) cost(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	if p.cfg.Pricing == nil {
		writeErr(w, http.StatusNotImplemented, "pricing table not configured")
		return
	}
	tbl := p.cfg.Pricing
	win, ok := usageWindow(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid window")
		return
	}
	rows := p.cfg.Usage.Rows(win)

	type agg struct {
		daily, offpeak, actual   float64
		requests, hit, miss, out int64
		credits                  float64
		official                 string
	}
	per := make(map[string]*agg)
	series := make(map[string]*costPoint)
	var tot agg
	var unpricedTokens int64
	unpriced := make(map[string]int64)
	coarse := false

	for _, row := range rows {
		price, official, priced := tbl.Lookup(row.Model)
		peak := tbl.IsPeak(row.Hour)
		ratio := tbl.Ratio()
		var hit, miss, out float64
		if priced {
			const perMillion = 1e6
			hit = float64(row.CacheHit) / perMillion * price.CacheHit
			miss = float64(row.CacheMis) / perMillion * price.CacheMiss
			out = float64(row.Compl) / perMillion * price.Output
		}
		base := hit + miss + out
		daily := base
		offpeak := base * ratio
		actual := base
		if !peak {
			actual = base * ratio
		}
		// 日桶（90 天前折叠）没有小时精度，无法判高峰/闲时：只进日常价口径并标记
		// coarse，绝不假装知道它落在哪个时段。
		if row.Scope == "d" {
			actual = base
			coarse = true
		}

		if priced {
			a := per[row.Model]
			if a == nil {
				a = &agg{official: official}
				per[row.Model] = a
			}
			a.daily += daily
			a.offpeak += offpeak
			a.actual += actual
			a.requests += row.Requests
			a.hit += row.CacheHit
			a.miss += row.CacheMis
			a.out += row.Compl
			a.credits += row.Credits
			tot.daily += daily
			tot.offpeak += offpeak
			tot.actual += actual
			tot.requests += row.Requests
			tot.hit += row.CacheHit
			tot.miss += row.CacheMis
			tot.out += row.Compl
			tot.credits += row.Credits

			key := row.Hour.Format(hourPointLayout)
			if row.Scope == "d" {
				key = row.Hour.Format("2006-01-02")
			}
			pt := series[key]
			if pt == nil {
				pt = &costPoint{T: key, Peak: peak && row.Scope == "h"}
				series[key] = pt
			}
			pt.Actual += actual
		} else if row.Prompt+row.Compl > 0 || row.Requests > 0 {
			// 未计价模型：token 单独列出来，让「这张卡没覆盖多少流量」可见，
			// 但绝不按 0 元混进合计（那会让合计看起来比真实便宜）。
			unpriced[row.Model] += row.Prompt + row.Compl
			unpricedTokens += row.Prompt + row.Compl
		}
	}

	models := make([]costModelRow, 0, len(per))
	for m, a := range per {
		models = append(models, costModelRow{
			Model: m, Official: a.official,
			Daily: round4(a.daily), OffPeak: round4(a.offpeak), Actual: round4(a.actual),
			Requests: a.requests, Hit: a.hit, Miss: a.miss, Out: a.out, Priced: true,
		})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Actual > models[j].Actual })

	points := make([]costPoint, 0, len(series))
	for _, pt := range series {
		pt.Actual = round4(pt.Actual)
		points = append(points, *pt)
	}
	sort.Slice(points, func(i, j int) bool { return points[i].T < points[j].T })

	unRows := make([]costModelRow, 0, len(unpriced))
	for m, tok := range unpriced {
		unRows = append(unRows, costModelRow{Model: m, Priced: false, Hit: tok})
	}
	sort.Slice(unRows, func(i, j int) bool { return unRows[i].Hit > unRows[j].Hit })

	from, to := usageWindowLabel(win)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"window_from":   from,
		"window_to":     to,
		"currency":      "CNY",
		"unit":          "元/百万 tokens（官方价，高峰口径）",
		"offpeak_ratio": tbl.Ratio(),
		"coarse":        coarse,
		"totals": map[string]any{
			"daily":           round4(tot.daily),
			"offpeak":         round4(tot.offpeak),
			"actual":          round4(tot.actual),
			"saved":           round4(tot.daily - tot.actual),
			"credits":         round4(tot.credits),
			"requests":        tot.requests,
			"hit_tokens":      tot.hit,
			"miss_tokens":     tot.miss,
			"out_tokens":      tot.out,
			"unpriced_tokens": unpricedTokens,
		},
		"by_model":  models,
		"unpriced":  unRows,
		"series":    points,
		"generated": time.Now().Format(time.RFC3339),
	})
}

// hourPointLayout 时序点的时间标签（与 usage 的小时桶对齐）。
const hourPointLayout = "2006-01-02T15:00"

// round4 金额保留 4 位（元级金额 2 位够看，但桶级小数值累加时 4 位能避免
// 「每桶都显示 0.00」这种看不出趋势的显示）。
func round4(v float64) float64 {
	return float64(int64(v*1e4+0.5)) / 1e4
}

// usageWindow 解析 hours/from/to 为 usage.Window。
//
// 与 /panel/api/usage 同口径：from/to 任一存在走显式区间；否则 hours（缺省 72，
// 0 = 全部历史，上限 60 天）。集中在这里，避免两个端点各写一份导致「同一个筛选
// 两个数」（issue #121 的形态）。
func usageWindow(r *http.Request) (usage.Window, bool) {
	q := r.URL.Query()
	win := usage.Window{From: parseTimeParam(q.Get("from")), To: parseTimeParam(q.Get("to"))}
	if win.From.IsZero() && win.To.IsZero() {
		win.Hours = 72
		if v := q.Get("hours"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return usage.Window{}, false
			}
			win.Hours = n
		}
		if win.Hours > 1440 {
			win.Hours = 1440
		}
	}
	return win, true
}

// usageWindowLabel 回显实际生效的区间（用户在「自定义」下必须能确认服务端按哪段算）。
func usageWindowLabel(win usage.Window) (string, string) {
	if !win.From.IsZero() || !win.To.IsZero() {
		f, t := "", ""
		if !win.From.IsZero() {
			f = win.From.Format(time.RFC3339)
		}
		if !win.To.IsZero() {
			t = win.To.Format(time.RFC3339)
		}
		return f, t
	}
	if win.Hours <= 0 {
		return "", ""
	}
	end := time.Now().Truncate(time.Hour)
	start := end.Add(-time.Duration(win.Hours-1) * time.Hour)
	return start.Format(time.RFC3339), end.Format(time.RFC3339)
}
