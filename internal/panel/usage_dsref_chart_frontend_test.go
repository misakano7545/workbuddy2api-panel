package panel

// 「官网价折算 时序（近 30 天）」折线图的前端切片测试（node + vm，仿 usage_speed_gap_frontend_test.go）。
// 钉住：30 个日点铺满时间轴、MM-DD 日标签、无样本日断线、正常/空日 tooltip 字段、
// 切换模型跟随对应 series、旧字段（deepseek_ref_series）兜底、卡片标题与位置。

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const usDsRefChartScript = `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function parsePointTime');
const end = src.indexOf('function fmtTokTip');
if (start < 0 || end < 0) throw new Error('dsref chart slice not found');
const els = {};
const $ = id => (els[id] || (els[id] = { innerHTML: '', textContent: '', title: '' }));
const ctx = { Date, Number, String, Math, RegExp, isNaN, Infinity, Set, Array, $ };
vm.createContext(ctx);
vm.runInContext(
  'function esc(s){ return String(s == null ? "" : s); }' +
  'function smoothPath(seg){ return "M" + seg.map(function(p){ return p.x + "," + p.y; }).join(" L"); }' +
  src.slice(start, end) + '\nthis.renderUsageDeepSeekRefChart=renderUsageDeepSeekRefChart;', ctx);
const dayStr = k => {
  const d = new Date(2026, 11, 1 + k); // 2026-12-01 起连续 30 天
  return d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0');
};
const pt = (k, cny, per, cr, n) => ({ t: dayStr(k), scope: 'day', cny: cny, credits: cr, credit_samples: n, per_100_cny: per });
const zero = k => pt(k, 0, 0, 0, 0);
const make = (vals) => vals.map((v, k) => v ? pt(k, v[0], v[1], v[2], v[3]) : zero(k));
const flashVals = { 0: [10.04, 40, 5, 1], 1: [10.04, 40, 5, 1], 3: [5.02, 80, 5, 1], 4: [5.02, 80, 5, 1], 29: [5.02, 40, 5, 1] };
const proVals = { 0: [36.3, 145.2, 5, 1], 1: [36.3, 145.2, 5, 1] };
const series = [
  { id: 'deepseek-v4-flash', label: 'V4 Flash', points: make(Array.from({ length: 30 }, (_, k) => flashVals[k])) },
  { id: 'deepseek-v4-pro', label: 'V4 Pro', points: make(Array.from({ length: 30 }, (_, k) => proVals[k])) },
];
const flash = { id: 'deepseek-v4-flash', label: 'V4 Flash' };
const pro = { id: 'deepseek-v4-pro', label: 'V4 Pro' };
const run = (fs, model) => {
  els.usDsRefChart = { innerHTML: '', textContent: '', title: '' };
  els.usDsRefNote = { innerHTML: '', textContent: '', title: '' };
  ctx.renderUsageDeepSeekRefChart(fs, model);
  const host = els.usDsRefChart;
  const html = host.innerHTML;
  const count = re => (html.match(re) || []).length;
  const meta = host._chartHover || null;
  return {
    html: html,
    note: els.usDsRefNote.textContent,
    svg: html.indexOf('<svg') >= 0,
    paths: count(/class="dsrefline"/g),
    dots: count(/class="dsrefdot"/g),
    avg: html.indexOf('class="avg"') >= 0,
    hoverline: html.indexOf('class="hoverline"') >= 0,
    bound: !!host.onmousemove && !!host.onmouseleave && !!meta,
    xs: meta ? meta.xs.length : 0,
    tip0: meta ? String(meta.tipHtml(0)) : '',
    tip2: meta ? String(meta.tipHtml(2)) : '',
  };
};
const f = run(series, flash);
const p = run(series, pro);
const noSample = run([{ id: 'deepseek-v4-flash', label: 'V4 Flash', points: make(Array.from({ length: 30 }, (_, k) => null)) }], flash);
const empty = run([], flash);
const unknown = run(series, null);
console.log(JSON.stringify({
  flash: { svg: f.svg, paths: f.paths, dots: f.dots, avg: f.avg, hoverline: f.hoverline, bound: f.bound, xs: f.xs, note: f.note, tip0: f.tip0, tip2: f.tip2, html: f.html },
  pro: { svg: p.svg, paths: p.paths, dots: p.dots, bound: p.bound, xs: p.xs, note: p.note, tip0: p.tip0 },
  noSample: noSample.html,
  noSampleNote: noSample.note,
  empty: empty.html,
  unknown: unknown.html,
}));
`

func TestUsageDeepSeekRefChart(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; usage dsref chart test skipped")
	}
	f, err := os.CreateTemp(t.TempDir(), "us-dsref-chart-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(usDsRefChartScript); err != nil {
		t.Fatal(err)
	}
	f.Close()
	raw, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("dsref chart node test failed: %v\n%s", err, raw)
	}
	var out struct {
		Flash struct {
			Svg       bool   `json:"svg"`
			Paths     int    `json:"paths"`
			Dots      int    `json:"dots"`
			Avg       bool   `json:"avg"`
			Hoverline bool   `json:"hoverline"`
			Bound     bool   `json:"bound"`
			Xs        int    `json:"xs"`
			Note      string `json:"note"`
			Tip0      string `json:"tip0"`
			Tip2      string `json:"tip2"`
			Html      string `json:"html"`
		} `json:"flash"`
		Pro struct {
			Svg   bool   `json:"svg"`
			Paths int    `json:"paths"`
			Dots  int    `json:"dots"`
			Bound bool   `json:"bound"`
			Xs    int    `json:"xs"`
			Note  string `json:"note"`
			Tip0  string `json:"tip0"`
		} `json:"pro"`
		NoSample     string `json:"noSample"`
		NoSampleNote string `json:"noSampleNote"`
		Empty        string `json:"empty"`
		Unknown      string `json:"unknown"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析 node 输出失败: %v\n%s", err, raw)
	}
	// Flash：30 个日点；有效点 0,1 / 3,4 各成一段（2 段折线），29 单独成点；无样本日断线。
	fl := out.Flash
	if !fl.Svg || fl.Paths != 2 || fl.Dots != 5 || !fl.Avg || !fl.Hoverline || !fl.Bound || fl.Xs != 30 {
		t.Fatalf("flash 30 天 chart structure wrong: paths=%d dots=%d xs=%d svg=%v bound=%v",
			fl.Paths, fl.Dots, fl.Xs, fl.Svg, fl.Bound)
	}
	if !strings.Contains(fl.Html, ">12-01<") || !strings.Contains(fl.Html, ">12-30<") {
		t.Fatalf("x 轴应使用 MM-DD 日标签（12-01 / 12-30）")
	}
	if !strings.Contains(fl.Note, "近 30 天 · 按天 · V4 Flash 官价") ||
		!strings.Contains(fl.Note, "5 个样本点") || !strings.Contains(fl.Note, "均值 ¥56.00") {
		t.Fatalf("flash note 前缀/统计不对: %q", fl.Note)
	}
	if !strings.Contains(fl.Tip0, "2026-12-01") || !strings.Contains(fl.Tip0, "¥40.00") ||
		!strings.Contains(fl.Tip0, "¥10.04") || !strings.Contains(fl.Tip0, "5（1 条样本）") {
		t.Fatalf("flash tooltip[0] 缺字段: %s", fl.Tip0)
	}
	// 空样本日：100 积分与官网价都显示占位 —，积分 0 / 0 条样本。
	if !strings.Contains(fl.Tip2, "2026-12-03") || strings.Count(fl.Tip2, "—") != 2 ||
		!strings.Contains(fl.Tip2, "0（0 条样本）") || strings.Contains(fl.Tip2, "¥0.00") {
		t.Fatalf("flash tooltip[2]（空样本日）应双占位 —: %s", fl.Tip2)
	}
	// 切到 Pro：取 pro 那条 daily series（值不同 → note/tooltip 跟着换）。
	pr := out.Pro
	if !pr.Svg || pr.Paths != 1 || pr.Dots != 2 || !pr.Bound || pr.Xs != 30 {
		t.Fatalf("pro 30 天 chart structure wrong: %+v", pr)
	}
	if !strings.Contains(pr.Note, "V4 Pro") {
		t.Fatalf("pro note 应带模型名: %q", pr.Note)
	}
	if !strings.Contains(pr.Tip0, "¥145.20") || !strings.Contains(pr.Tip0, "¥36.30") ||
		strings.Contains(pr.Tip0, "¥40.00") {
		t.Fatalf("pro tooltip 未切到 pro series: %s", pr.Tip0)
	}
	for name, html := range map[string]string{
		"noSample": out.NoSample, "empty": out.Empty, "unknown": out.Unknown,
	} {
		if !strings.Contains(html, "us-empty") || !strings.Contains(html, "暂无积分样本") {
			t.Fatalf("%s 应显示空态「暂无积分样本」: %s", name, html)
		}
	}
	if out.NoSampleNote != "—" {
		t.Fatalf("空态 note 应为 —，得 %q", out.NoSampleNote)
	}
}

// 静态检查：卡片标题含「近 30 天」并位于 TTFT 之后、使用日历之前；
// renderUsage 优先取 deepseek_ref_daily 并以 deepseek_ref_series 兜底，传当前选中模型 drefCur。
func TestUsageDeepSeekRefChartWiring(t *testing.T) {
	htmlRaw, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlRaw)
	iTtft := strings.Index(html, `id="usTtftChart"`)
	iChart := strings.Index(html, `id="usDsRefChart"`)
	iCal := strings.Index(html, `id="usCal"`)
	if iTtft < 0 || iChart < 0 || iCal < 0 {
		t.Fatalf("缺少图表容器：ttft=%d dsref=%d cal=%d", iTtft, iChart, iCal)
	}
	if !(iTtft < iChart && iChart < iCal) {
		t.Fatalf("官网价折算图应位于 TTFT 之后、使用日历之前：ttft=%d dsref=%d cal=%d", iTtft, iChart, iCal)
	}
	if !strings.Contains(html, `id="usDsRefNote"`) {
		t.Fatal("缺少 #usDsRefNote")
	}
	if !strings.Contains(html, "官网价折算 时序（近 30 天）") {
		t.Fatal("卡片标题应含「官网价折算 时序（近 30 天）」")
	}
	jsRaw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsRaw)
	if !strings.Contains(js, "renderUsageDeepSeekRefChart(usageData.deepseek_ref_daily || usageData.deepseek_ref_series || [], drefCur)") {
		t.Fatal("renderUsage 应优先取 deepseek_ref_daily、旧字段 deepseek_ref_series 兜底，并传 drefCur")
	}
}
