package panel

// 「官网价折算 时序」折线图（近 30 天 / 近一年 可切换）的前端切片测试（node + vm）。
// 钉住：默认 30 天数据源与 note；切「近一年」后取 deepseek_ref_year（note/xs=365/断线/tooltip/
// MM-DD 日标签）；点回 30 天切回；模型切换保持当前范围；旧字段 deepseek_ref_series 兜底；
// index.html 含 #usDsRefRange 两个按钮。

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
  'let usDsRefDays = 30; let usDsRefIdx = 0; let usageData = null;' +
  // 真实 renderUsage 的等价桩：按 usDsRefDays 选数据源、按 usDsRefIdx 选模型后画图。
  'function renderUsage(d) { usageData = d;' +
  '  const ref = (d && d.deepseek_ref) || {};' +
  '  const ms = Array.isArray(ref.models) ? ref.models : [];' +
  '  const cur = ms[usDsRefIdx] || null;' +
  '  renderUsageDeepSeekRefChart(usDsRefRangeSeries(d, usDsRefDays), cur, usDsRefDays);' +
  ' }' +
  src.slice(start, end) +
  '\nthis.renderUsageDeepSeekRefChart=renderUsageDeepSeekRefChart;' +
  'this.usDsRefRangeSeries=usDsRefRangeSeries;' +
  'this.usDsRefApplyRange=usDsRefApplyRange;' +
  'this.setUsDsRefIdx=function(i){ usDsRefIdx=i; };' +
  'this.state=function(){ return { days: usDsRefDays, idx: usDsRefIdx }; };', ctx);
const mkDays = (n) => {
  const out = [];
  for (let k = n - 1; k >= 0; k--) {
    const d = new Date(2026, 11, 30 - k); // 截至 2026-12-30，往前 n 天
    out.push(d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0'));
  }
  return out;
};
const mkSeries = (id, label, n, vals) => ({
  id: id, label: label,
  points: mkDays(n).map((t, k) => {
    const v = vals[k];
    return { t: t, scope: 'day', cny: v ? v[0] : 0, per_100_cny: v ? v[1] : 0, credits: v ? v[2] : 0, credit_samples: v ? v[3] : 0 };
  }),
});
const dailyFlash = mkSeries('deepseek-v4-flash', 'V4 Flash', 30, { 0: [10.04, 40, 5, 1], 1: [10.04, 40, 5, 1], 3: [5.02, 80, 5, 1], 4: [5.02, 80, 5, 1], 29: [5.02, 40, 5, 1] });
const dailyPro = mkSeries('deepseek-v4-pro', 'V4 Pro', 30, { 0: [36.3, 145.2, 5, 1], 1: [36.3, 145.2, 5, 1] });
const yearFlash = mkSeries('deepseek-v4-flash', 'V4 Flash', 365, { 0: [10.04, 40, 5, 1], 1: [10.04, 40, 5, 1], 364: [5.02, 80, 5, 1] });
const yearPro = mkSeries('deepseek-v4-pro', 'V4 Pro', 365, { 0: [36.3, 145.2, 5, 1], 1: [36.3, 145.2, 5, 1] });
const models = [
  { id: 'deepseek-v4-flash', label: 'V4 Flash', unit_hit: 0.02, unit_miss: 1, unit_out: 4 },
  { id: 'deepseek-v4-pro', label: 'V4 Pro', unit_hit: 0.15, unit_miss: 4.5, unit_out: 13.5 },
];
const data = {
  deepseek_ref: { models: models },
  deepseek_ref_daily: [dailyFlash, dailyPro],
  deepseek_ref_year: [yearFlash, yearPro],
};
const oldData = {
  deepseek_ref: { models: models },
  deepseek_ref_series: [{ id: 'deepseek-v4-flash', label: 'V4 Flash', points: [{ t: '2026-12-30T10', scope: 'hour', cny: 5.02, per_100_cny: 40, credits: 5, credit_samples: 1 }] }],
};
const mkBtn = (days, on) => { const b = { dataset: { days: String(days) }, on: !!on }; b.classList = { toggle(k, v) { if (k === 'on') b.on = !!v; } }; return b; };
const buttons = [mkBtn(30, true), mkBtn(365, false)];
els.usDsRefRange = { querySelectorAll: () => buttons };
const snap = () => {
  const host = els.usDsRefChart;
  const html = host.innerHTML;
  const count = re => (html.match(re) || []).length;
  const meta = host._chartHover || null;
  return {
    html: html, note: els.usDsRefNote.textContent,
    paths: count(/class="dsrefline"/g), dots: count(/class="dsrefdot"/g),
    r1: html.indexOf('r="1"') >= 0, r18: html.indexOf('r="1.8"') >= 0,
    avg: html.indexOf('class="avg"') >= 0,
    xs: meta ? meta.xs.length : 0,
    tip0: meta ? String(meta.tipHtml(0)) : '',
    tip2: meta ? String(meta.tipHtml(2)) : '',
  };
};
ctx.renderUsage(data);
const d30 = snap(); const st30 = ctx.state(); const on30a = [buttons[0].on, buttons[1].on];
ctx.usDsRefApplyRange(365);
const d365 = snap(); const st365 = ctx.state(); const on365 = [buttons[0].on, buttons[1].on];
ctx.setUsDsRefIdx(1); ctx.renderUsage(data); // 切模型：范围保持 365
const d365pro = snap(); const st365pro = ctx.state();
ctx.usDsRefApplyRange(30);
const back30 = snap(); const stBack = ctx.state(); const onBack = [buttons[0].on, buttons[1].on];
const fb30 = ctx.usDsRefRangeSeries(oldData, 30);
const fb365 = ctx.usDsRefRangeSeries(oldData, 365);
console.log(JSON.stringify({
  d30: d30, st30: st30, on30a: on30a,
  d365: d365, st365: st365, on365: on365,
  d365pro: { note: d365pro.note, xs: d365pro.xs, tip0: d365pro.tip0 }, st365pro: st365pro,
  back30: { note: back30.note, xs: back30.xs, paths: back30.paths, dots: back30.dots }, stBack: stBack, onBack: onBack,
  fb30: fb30, fb365: fb365,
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
	type chartSnap struct {
		Html  string `json:"html"`
		Note  string `json:"note"`
		Paths int    `json:"paths"`
		Dots  int    `json:"dots"`
		R1    bool   `json:"r1"`
		R18   bool   `json:"r18"`
		Avg   bool   `json:"avg"`
		Xs    int    `json:"xs"`
		Tip0  string `json:"tip0"`
		Tip2  string `json:"tip2"`
	}
	type state struct {
		Days int `json:"days"`
		Idx  int `json:"idx"`
	}
	var out struct {
		D30  chartSnap `json:"d30"`
		St30 state     `json:"st30"`
		On30 []bool    `json:"on30a"`
		D365 struct {
			Html  string `json:"html"`
			Note  string `json:"note"`
			Paths int    `json:"paths"`
			Dots  int    `json:"dots"`
			R1    bool   `json:"r1"`
			R18   bool   `json:"r18"`
			Avg   bool   `json:"avg"`
			Xs    int    `json:"xs"`
			Tip0  string `json:"tip0"`
			Tip2  string `json:"tip2"`
		} `json:"d365"`
		St365   state  `json:"st365"`
		On365   []bool `json:"on365"`
		D365Pro struct {
			Note string `json:"note"`
			Xs   int    `json:"xs"`
			Tip0 string `json:"tip0"`
		} `json:"d365pro"`
		St365Pro state `json:"st365pro"`
		Back30   struct {
			Note  string `json:"note"`
			Xs    int    `json:"xs"`
			Paths int    `json:"paths"`
			Dots  int    `json:"dots"`
		} `json:"back30"`
		StBack state  `json:"stBack"`
		OnBack []bool `json:"onBack"`
		Fb30   []struct {
			ID string `json:"id"`
		} `json:"fb30"`
		Fb365 []struct {
			ID string `json:"id"`
		} `json:"fb365"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析 node 输出失败: %v\n%s", err, raw)
	}
	// 默认近 30 天：deepseek_ref_daily，note 前缀「近 30 天 · 按天 ·」。
	if out.St30.Days != 30 || out.D30.Xs != 30 || out.D30.Paths != 2 || out.D30.Dots != 5 || !out.D30.Avg || !out.D30.R18 {
		t.Fatalf("默认 30 天结构不对: state=%+v xs=%d paths=%d dots=%d r18=%v",
			out.St30, out.D30.Xs, out.D30.Paths, out.D30.Dots, out.D30.R18)
	}
	if !strings.Contains(out.D30.Note, "近 30 天 · 按天 · V4 Flash 官价") ||
		!strings.Contains(out.D30.Note, "5 个样本点") || !strings.Contains(out.D30.Note, "均值 ¥56.00") {
		t.Fatalf("30 天 note 不对: %q", out.D30.Note)
	}
	if !strings.Contains(out.D30.Html, ">12-01<") || !strings.Contains(out.D30.Html, ">12-30<") {
		t.Fatalf("30 天 x 轴应为 MM-DD 标签（12-01 / 12-30）")
	}
	if out.On30[0] != true || out.On30[1] != false {
		t.Fatalf("初始按钮 on 态不对: %v", out.On30)
	}
	// 点「近一年」：切到 deepseek_ref_year，365 点、note 含「近一年」、日标签仍 MM-DD。
	if out.St365.Days != 365 || out.D365.Xs != 365 || out.D365.Paths != 1 || out.D365.Dots != 3 || !out.D365.Avg || !out.D365.R1 {
		t.Fatalf("近一年结构不对: state=%+v xs=%d paths=%d dots=%d r1=%v",
			out.St365, out.D365.Xs, out.D365.Paths, out.D365.Dots, out.D365.R1)
	}
	if out.On365[0] != false || out.On365[1] != true {
		t.Fatalf("切近一年后按钮 on 态不对: %v", out.On365)
	}
	if !strings.Contains(out.D365.Note, "近一年 · 按天 · V4 Flash 官价") ||
		!strings.Contains(out.D365.Note, "3 个样本点") {
		t.Fatalf("近一年 note 不对: %q", out.D365.Note)
	}
	if !strings.Contains(out.D365.Html, ">12-31<") || !strings.Contains(out.D365.Html, ">12-30<") {
		t.Fatalf("近一年 x 轴首尾应为 MM-DD（12-31 / 12-30）")
	}
	if !strings.Contains(out.D365.Tip0, "2025-12-31") || !strings.Contains(out.D365.Tip0, "¥40.00") ||
		!strings.Contains(out.D365.Tip0, "¥10.04") || !strings.Contains(out.D365.Tip0, "5（1 条样本）") {
		t.Fatalf("近一年 tooltip[0] 缺字段: %s", out.D365.Tip0)
	}
	if !strings.Contains(out.D365.Tip2, "2026-01-02") || strings.Count(out.D365.Tip2, "—") != 2 ||
		!strings.Contains(out.D365.Tip2, "0（0 条样本）") || strings.Contains(out.D365.Tip2, "¥0.00") {
		t.Fatalf("近一年空样本日 tooltip[2] 应双占位 —: %s", out.D365.Tip2)
	}
	// 切模型后范围保持近一年（365），且取 Pro 的 year series。
	if out.St365Pro.Days != 365 || out.St365Pro.Idx != 1 || out.D365Pro.Xs != 365 {
		t.Fatalf("切模型应保持范围 365: state=%+v xs=%d", out.St365Pro, out.D365Pro.Xs)
	}
	if !strings.Contains(out.D365Pro.Note, "近一年 · 按天 · V4 Pro 官价") ||
		!strings.Contains(out.D365Pro.Tip0, "¥145.20") || !strings.Contains(out.D365Pro.Tip0, "¥36.30") {
		t.Fatalf("切模型后 note/tooltip 不对: note=%q tip0=%s", out.D365Pro.Note, out.D365Pro.Tip0)
	}
	// 点回「近30天」：切回 daily（xs=30），模型仍为 Pro，按钮 on 态复位。
	// （模型仍为 Pro，所以是 Pro 的 daily：2 个有效点连 1 段。）
	if out.StBack.Days != 30 || out.Back30.Xs != 30 || out.Back30.Paths != 1 || out.Back30.Dots != 2 {
		t.Fatalf("点回 30 天不对: state=%+v xs=%d paths=%d dots=%d", out.StBack, out.Back30.Xs, out.Back30.Paths, out.Back30.Dots)
	}
	if !strings.Contains(out.Back30.Note, "近 30 天 · 按天 · V4 Pro 官价") {
		t.Fatalf("点回 30 天 note 不对: %q", out.Back30.Note)
	}
	if out.OnBack[0] != true || out.OnBack[1] != false {
		t.Fatalf("点回 30 天后按钮 on 态不对: %v", out.OnBack)
	}
	// 旧字段兜底：daily/year 缺失时 30 / 365 都退回 deepseek_ref_series。
	if len(out.Fb30) != 1 || out.Fb30[0].ID != "deepseek-v4-flash" ||
		len(out.Fb365) != 1 || out.Fb365[0].ID != "deepseek-v4-flash" {
		t.Fatalf("旧字段兜底失败: fb30=%+v fb365=%+v", out.Fb30, out.Fb365)
	}
}

// 静态检查：卡片含 #usDsRefRange 两个按钮（近30天/近一年）并位于 TTFT 后、日历前；
// renderUsage 用 usDsRefRangeSeries 选 daily/year（按 usDsRefDays），模型/范围切换各自保留。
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
	if !strings.Contains(html, `id="usDsRefNote"`) || !strings.Contains(html, `id="usDsRefRange"`) {
		t.Fatal("缺少 #usDsRefNote / #usDsRefRange")
	}
	if !strings.Contains(html, `<button type="button" data-days="30" class="on">近30天</button>`) ||
		!strings.Contains(html, `<button type="button" data-days="365">近一年</button>`) {
		t.Fatal("#usDsRefRange 应含 近30天(data-days=30) / 近一年(data-days=365) 两个按钮")
	}
	jsRaw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsRaw)
	if !strings.Contains(js, "let usDsRefDays = 30;") {
		t.Fatal("缺少范围状态 let usDsRefDays = 30;")
	}
	if !strings.Contains(js, "renderUsageDeepSeekRefChart(usDsRefRangeSeries(usageData, usDsRefDays), drefCur, usDsRefDays)") {
		t.Fatal("renderUsage 应按 usDsRefDays 选数据源并传 drefCur/usDsRefDays")
	}
	if !strings.Contains(js, "data.deepseek_ref_year || data.deepseek_ref_daily || data.deepseek_ref_series") ||
		!strings.Contains(js, "data.deepseek_ref_daily || data.deepseek_ref_series") {
		t.Fatal("usDsRefRangeSeries 应优先 year/daily 并以 deepseek_ref_series 兜底")
	}
	if !strings.Contains(js, "usDsRefApplyRange(Number(b.dataset.days))") ||
		!strings.Contains(js, "$('usDsRefRange')") {
		t.Fatal("#usDsRefRange 点击应调用 usDsRefApplyRange")
	}
	if !strings.Contains(js, "if (changed && usageData) renderUsage(usageData);") {
		t.Fatal("范围切换应使用缓存 usageData 重画（不发请求）")
	}
}
