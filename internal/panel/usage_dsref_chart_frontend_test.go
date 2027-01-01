package panel

// 「官网价折算 时序」折线图（近 30 天/近一年、100/4000 积分可切换）的前端切片测试（node + vm）。
// 钉住：默认 30 天 / 100 积分数据源与 note/legend；切「近一年」与「4000 积分」后
// 数据源/倍率（×40）与 tooltip/均值/最高/按钮 on 态；切范围或切模型保持额度；点回 100 恢复；
// 旧字段 deepseek_ref_series 兜底；index.html 含 #usDsRefRange / #usDsRefUnit / #usDsRefLegendLb。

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
  'let usDsRefDays = 30; let usDsRefCredits = 100; let usDsRefIdx = 0; let usageData = null;' +
  // 真实 renderUsage 的等价桩：按 usDsRefDays 选数据源、按 usDsRefIdx 选模型后画图（额度由 chart 读全局）。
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
  'this.usDsRefApplyCredits=usDsRefApplyCredits;' +
  'this.setUsDsRefIdx=function(i){ usDsRefIdx=i; };' +
  'this.state=function(){ return { days: usDsRefDays, credits: usDsRefCredits, idx: usDsRefIdx }; };', ctx);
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
const mkDataBtn = (key, val, on) => {
  const b = { dataset: {}, on: !!on }; b.dataset[key] = String(val);
  b.classList = { toggle(k, v) { if (k === 'on') b.on = !!v; } };
  return b;
};
const buttons = [mkDataBtn('days', 30, true), mkDataBtn('days', 365, false)];
const unitButtons = [mkDataBtn('credits', 100, true), mkDataBtn('credits', 4000, false)];
els.usDsRefRange = { querySelectorAll: () => buttons };
els.usDsRefUnit = { querySelectorAll: () => unitButtons };
const snap = () => {
  const host = els.usDsRefChart;
  const html = host.innerHTML;
  const count = re => (html.match(re) || []).length;
  const meta = host._chartHover || null;
  const lb = els.usDsRefLegendLb ? els.usDsRefLegendLb.textContent : '';
  return {
    html: html, note: els.usDsRefNote.textContent, legend: lb,
    paths: count(/class="dsrefline"/g), dots: count(/class="dsrefdot"/g),
    r1: html.indexOf('r="1"') >= 0, r18: html.indexOf('r="1.8"') >= 0,
    avg: html.indexOf('class="avg"') >= 0,
    xs: meta ? meta.xs.length : 0,
    tip0: meta ? String(meta.tipHtml(0)) : '',
    tip2: meta ? String(meta.tipHtml(2)) : '',
    unitOn: [unitButtons[0].on, unitButtons[1].on],
  };
};
ctx.renderUsage(data);
const d30 = snap(); const st30 = ctx.state(); const on30a = [buttons[0].on, buttons[1].on];
ctx.usDsRefApplyCredits(4000);
const c4000 = snap(); const st4000 = ctx.state();
ctx.usDsRefApplyRange(365);
const d365y4000 = snap(); const st365y4000 = ctx.state(); const on365 = [buttons[0].on, buttons[1].on];
ctx.usDsRefApplyCredits(100);
const d365 = snap();
ctx.usDsRefApplyCredits(4000);
ctx.setUsDsRefIdx(1); ctx.renderUsage(data); // 切模型：范围 365 与额度 4000 均保持
const d365pro = snap(); const st365pro = ctx.state();
ctx.usDsRefApplyRange(30);
const back30 = snap(); const stBack = ctx.state(); const onBack = [buttons[0].on, buttons[1].on];
ctx.usDsRefApplyCredits(100);
const back100 = snap(); const stBack100 = ctx.state();
const fb30 = ctx.usDsRefRangeSeries(oldData, 30);
const fb365 = ctx.usDsRefRangeSeries(oldData, 365);
console.log(JSON.stringify({
  d30: d30, st30: st30, on30a: on30a,
  c4000: c4000, st4000: st4000,
  d365y4000: { note: d365y4000.note, xs: d365y4000.xs, tip0: d365y4000.tip0, legend: d365y4000.legend }, st365y4000: st365y4000, on365: on365,
  d365: d365,
  d365pro: { note: d365pro.note, xs: d365pro.xs, tip0: d365pro.tip0 }, st365pro: st365pro,
  back30: { note: back30.note, xs: back30.xs, paths: back30.paths, dots: back30.dots }, stBack: stBack, onBack: onBack,
  back100: { note: back100.note, xs: back100.xs, tip0: back100.tip0, legend: back100.legend, unitOn: back100.unitOn }, stBack100: stBack100,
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
		Html   string `json:"html"`
		Note   string `json:"note"`
		Legend string `json:"legend"`
		Paths  int    `json:"paths"`
		Dots   int    `json:"dots"`
		R1     bool   `json:"r1"`
		R18    bool   `json:"r18"`
		Avg    bool   `json:"avg"`
		Xs     int    `json:"xs"`
		Tip0   string `json:"tip0"`
		Tip2   string `json:"tip2"`
		UnitOn []bool `json:"unitOn"`
	}
	type state struct {
		Days    int `json:"days"`
		Credits int `json:"credits"`
		Idx     int `json:"idx"`
	}
	type miniSnap struct {
		Note   string `json:"note"`
		Xs     int    `json:"xs"`
		Paths  int    `json:"paths"`
		Dots   int    `json:"dots"`
		Tip0   string `json:"tip0"`
		Legend string `json:"legend"`
		UnitOn []bool `json:"unitOn"`
	}
	var out struct {
		D30        chartSnap `json:"d30"`
		St30       state     `json:"st30"`
		On30       []bool    `json:"on30a"`
		C4000      chartSnap `json:"c4000"`
		St4000     state     `json:"st4000"`
		D365Y4000  miniSnap  `json:"d365y4000"`
		St365Y4000 state     `json:"st365y4000"`
		On365      []bool    `json:"on365"`
		D365       chartSnap `json:"d365"`
		D365Pro    miniSnap  `json:"d365pro"`
		St365Pro   state     `json:"st365pro"`
		Back30     miniSnap  `json:"back30"`
		StBack     state     `json:"stBack"`
		OnBack     []bool    `json:"onBack"`
		Back100    miniSnap  `json:"back100"`
		StBack100  state     `json:"stBack100"`
		Fb30       []struct {
			ID string `json:"id"`
		} `json:"fb30"`
		Fb365 []struct {
			ID string `json:"id"`
		} `json:"fb365"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析 node 输出失败: %v\n%s", err, raw)
	}
	// 默认近 30 天 / 100 积分：deepseek_ref_daily，值按 ×1 展示。
	if out.St30.Days != 30 || out.St30.Credits != 100 || out.D30.Xs != 30 || out.D30.Paths != 2 ||
		out.D30.Dots != 5 || !out.D30.Avg || !out.D30.R18 {
		t.Fatalf("默认 30 天/100 积分结构不对: state=%+v xs=%d paths=%d dots=%d r18=%v",
			out.St30, out.D30.Xs, out.D30.Paths, out.D30.Dots, out.D30.R18)
	}
	if !strings.Contains(out.D30.Note, "近 30 天 · 按天 · 已剔除免费/限免 · 100 积分 ≈ 官网价 · V4 Flash 官价") ||
		!strings.Contains(out.D30.Note, "5 个样本点") || !strings.Contains(out.D30.Note, "最高 ¥80.00") ||
		!strings.Contains(out.D30.Note, "均值 ¥56.00") {
		t.Fatalf("30 天/100 积分 note 不对: %q", out.D30.Note)
	}
	if out.D30.Legend != "100 积分 ≈ 官网价" || out.D30.UnitOn[0] != true || out.D30.UnitOn[1] != false {
		t.Fatalf("默认 legend/按钮不对: legend=%q unitOn=%v", out.D30.Legend, out.D30.UnitOn)
	}
	if !strings.Contains(out.D30.Html, ">12-01<") || !strings.Contains(out.D30.Html, ">12-30<") {
		t.Fatalf("30 天 x 轴应为 MM-DD 标签（12-01 / 12-30）")
	}
	if out.On30[0] != true || out.On30[1] != false {
		t.Fatalf("初始范围按钮 on 态不对: %v", out.On30)
	}
	if !strings.Contains(out.D30.Tip0, "100 积分 ≈") || !strings.Contains(out.D30.Tip0, "¥40.00") ||
		!strings.Contains(out.D30.Tip0, "¥10.04") || !strings.Contains(out.D30.Tip0, "5（1 条计费样本）") {
		t.Fatalf("默认 tooltip[0] 缺字段: %s", out.D30.Tip0)
	}
	if !strings.Contains(out.D30.Tip2, "2026-12-03") || strings.Count(out.D30.Tip2, "—") != 2 ||
		!strings.Contains(out.D30.Tip2, "0（0 条计费样本）") || strings.Contains(out.D30.Tip2, "¥0.00") {
		t.Fatalf("空样本日 tooltip[2] 应双占位 —: %s", out.D30.Tip2)
	}
	// 切「4000 积分」：xs/paths/dots 不变，y 刻度/均值/最高/点 title/tooltip 主行 ×40；
	// 「该桶官网价」「该桶积分」保持桶原始口径；legend/按钮 on 态同步。
	if out.St4000.Credits != 4000 || out.C4000.Xs != 30 || out.C4000.Paths != 2 || out.C4000.Dots != 5 {
		t.Fatalf("4000 积分结构不对: state=%+v xs=%d paths=%d dots=%d",
			out.St4000, out.C4000.Xs, out.C4000.Paths, out.C4000.Dots)
	}
	if out.C4000.Legend != "4000 积分 ≈ 官网价" || out.C4000.UnitOn[0] != false || out.C4000.UnitOn[1] != true {
		t.Fatalf("4000 积分 legend/按钮不对: legend=%q unitOn=%v", out.C4000.Legend, out.C4000.UnitOn)
	}
	if !strings.Contains(out.C4000.Note, "近 30 天 · 按天 · 已剔除免费/限免 · 4000 积分 ≈ 官网价 · V4 Flash 官价") ||
		!strings.Contains(out.C4000.Note, "最高 ¥3200.00") || !strings.Contains(out.C4000.Note, "均值 ¥2240.00") {
		t.Fatalf("4000 积分 note 不对: %q", out.C4000.Note)
	}
	if !strings.Contains(out.C4000.Html, ">¥3584.00<") || !strings.Contains(out.C4000.Html, "¥1600.00") {
		t.Fatalf("4000 积分 y 轴刻度/点 title 未 ×40")
	}
	if !strings.Contains(out.C4000.Tip0, "4000 积分 ≈") || !strings.Contains(out.C4000.Tip0, "¥1600.00") ||
		!strings.Contains(out.C4000.Tip0, "¥10.04") || !strings.Contains(out.C4000.Tip0, "5（1 条计费样本）") {
		t.Fatalf("4000 积分 tooltip[0] 不对（主行 ×40，桶口径不变）: %s", out.C4000.Tip0)
	}
	// 切近一年：保持 4000 积分；365 点、note 含近一年 + 4000 积分，tooltip 主行仍 ×40。
	if out.St365Y4000.Days != 365 || out.St365Y4000.Credits != 4000 || out.D365Y4000.Xs != 365 {
		t.Fatalf("切近一年应保持 4000 积分: state=%+v xs=%d", out.St365Y4000, out.D365Y4000.Xs)
	}
	if !strings.Contains(out.D365Y4000.Note, "近一年 · 按天 · 已剔除免费/限免 · 4000 积分 ≈ 官网价 · V4 Flash 官价") {
		t.Fatalf("近一年/4000 积分 note 不对: %q", out.D365Y4000.Note)
	}
	if !strings.Contains(out.D365Y4000.Tip0, "2025-12-31") || !strings.Contains(out.D365Y4000.Tip0, "4000 积分 ≈") ||
		!strings.Contains(out.D365Y4000.Tip0, "¥1600.00") || out.D365Y4000.Legend != "4000 积分 ≈ 官网价" {
		t.Fatalf("近一年/4000 积分 tooltip/legend 不对: tip0=%s legend=%q", out.D365Y4000.Tip0, out.D365Y4000.Legend)
	}
	if out.On365[0] != false || out.On365[1] != true {
		t.Fatalf("切近一年后范围按钮 on 态不对: %v", out.On365)
	}
	// 近一年 / 100 积分（原有断言）：365 点结构、断线、空样本日双占位。
	if out.D365.Xs != 365 || out.D365.Paths != 1 || out.D365.Dots != 3 || !out.D365.Avg || !out.D365.R1 {
		t.Fatalf("近一年/100 积分结构不对: xs=%d paths=%d dots=%d r1=%v",
			out.D365.Xs, out.D365.Paths, out.D365.Dots, out.D365.R1)
	}
	if !strings.Contains(out.D365.Note, "近一年 · 按天 · 已剔除免费/限免 · 100 积分 ≈ 官网价 · V4 Flash 官价") ||
		!strings.Contains(out.D365.Note, "3 个样本点") || out.D365.Legend != "100 积分 ≈ 官网价" {
		t.Fatalf("近一年/100 积分 note/legend 不对: note=%q legend=%q", out.D365.Note, out.D365.Legend)
	}
	if !strings.Contains(out.D365.Html, ">12-31<") || !strings.Contains(out.D365.Html, ">12-30<") {
		t.Fatalf("近一年 x 轴首尾应为 MM-DD（12-31 / 12-30）")
	}
	if !strings.Contains(out.D365.Tip0, "2025-12-31") || !strings.Contains(out.D365.Tip0, "100 积分 ≈") ||
		!strings.Contains(out.D365.Tip0, "¥40.00") || !strings.Contains(out.D365.Tip0, "¥10.04") {
		t.Fatalf("近一年 tooltip[0] 缺字段: %s", out.D365.Tip0)
	}
	if !strings.Contains(out.D365.Tip2, "2026-01-02") || strings.Count(out.D365.Tip2, "—") != 2 ||
		!strings.Contains(out.D365.Tip2, "0（0 条计费样本）") || strings.Contains(out.D365.Tip2, "¥0.00") {
		t.Fatalf("近一年空样本日 tooltip[2] 应双占位 —: %s", out.D365.Tip2)
	}
	// 切模型：范围 365 与额度 4000 均保持，取 Pro 的 year series 且主行 ×40（145.2→5808）。
	if out.St365Pro.Days != 365 || out.St365Pro.Credits != 4000 || out.St365Pro.Idx != 1 || out.D365Pro.Xs != 365 {
		t.Fatalf("切模型应保持范围 365/额度 4000: state=%+v xs=%d", out.St365Pro, out.D365Pro.Xs)
	}
	if !strings.Contains(out.D365Pro.Note, "近一年 · 按天 · 已剔除免费/限免 · 4000 积分 ≈ 官网价 · V4 Pro 官价") ||
		!strings.Contains(out.D365Pro.Tip0, "4000 积分 ≈") || !strings.Contains(out.D365Pro.Tip0, "¥5808.00") ||
		!strings.Contains(out.D365Pro.Tip0, "¥36.30") {
		t.Fatalf("切模型后 note/tooltip 不对: note=%q tip0=%s", out.D365Pro.Note, out.D365Pro.Tip0)
	}
	// 点回近30天：仍保持 4000 积分与 Pro（Pro daily：2 个有效点连 1 段）。
	if out.StBack.Days != 30 || out.StBack.Credits != 4000 || out.Back30.Xs != 30 ||
		out.Back30.Paths != 1 || out.Back30.Dots != 2 {
		t.Fatalf("点回 30 天不对: state=%+v xs=%d paths=%d dots=%d",
			out.StBack, out.Back30.Xs, out.Back30.Paths, out.Back30.Dots)
	}
	if !strings.Contains(out.Back30.Note, "近 30 天 · 按天 · 已剔除免费/限免 · 4000 积分 ≈ 官网价 · V4 Pro 官价") {
		t.Fatalf("点回 30 天/4000 积分 note 不对: %q", out.Back30.Note)
	}
	if out.OnBack[0] != true || out.OnBack[1] != false {
		t.Fatalf("点回 30 天后范围按钮 on 态不对: %v", out.OnBack)
	}
	// 点回 100 积分：恢复 ×1 展示（Pro daily 145.2），legend/按钮复位，范围和模型保留。
	if out.StBack100.Days != 30 || out.StBack100.Credits != 100 || out.StBack100.Idx != 1 || out.Back100.Xs != 30 {
		t.Fatalf("点回 100 积分状态不对: state=%+v xs=%d", out.StBack100, out.Back100.Xs)
	}
	if out.Back100.Legend != "100 积分 ≈ 官网价" || out.Back100.UnitOn[0] != true || out.Back100.UnitOn[1] != false {
		t.Fatalf("点回 100 积分 legend/按钮不对: legend=%q unitOn=%v", out.Back100.Legend, out.Back100.UnitOn)
	}
	if !strings.Contains(out.Back100.Note, "近 30 天 · 按天 · 已剔除免费/限免 · 100 积分 ≈ 官网价 · V4 Pro 官价") ||
		!strings.Contains(out.Back100.Tip0, "100 积分 ≈") || !strings.Contains(out.Back100.Tip0, "¥145.20") ||
		strings.Contains(out.Back100.Tip0, "¥5808.00") {
		t.Fatalf("点回 100 积分 note/tooltip 不对: note=%q tip0=%s", out.Back100.Note, out.Back100.Tip0)
	}
	// 旧字段兜底：daily/year 缺失时 30 / 365 都退回 deepseek_ref_series。
	if len(out.Fb30) != 1 || out.Fb30[0].ID != "deepseek-v4-flash" ||
		len(out.Fb365) != 1 || out.Fb365[0].ID != "deepseek-v4-flash" {
		t.Fatalf("旧字段兜底失败: fb30=%+v fb365=%+v", out.Fb30, out.Fb365)
	}
}

// 静态检查：卡片含 #usDsRefRange / #usDsRefUnit 按钮与 #usDsRefLegendLb，位于 TTFT 后、日历前；
// renderUsage 用 usDsRefRangeSeries 选 daily/year，额度切换绑定 usDsRefApplyCredits 且缓存重绘。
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
	if !strings.Contains(html, `id="usDsRefNote"`) || !strings.Contains(html, `id="usDsRefRange"`) ||
		!strings.Contains(html, `id="usDsRefUnit"`) || !strings.Contains(html, `id="usDsRefLegendLb"`) {
		t.Fatal("缺少 #usDsRefNote / #usDsRefRange / #usDsRefUnit / #usDsRefLegendLb")
	}
	if !strings.Contains(html, `<button type="button" data-days="30" class="on">近30天</button>`) ||
		!strings.Contains(html, `<button type="button" data-days="365">近一年</button>`) {
		t.Fatal("#usDsRefRange 应含 近30天(data-days=30) / 近一年(data-days=365) 两个按钮")
	}
	if !strings.Contains(html, `<button type="button" data-credits="100" class="on">100 积分</button>`) ||
		!strings.Contains(html, `<button type="button" data-credits="4000">4000 积分</button>`) {
		t.Fatal("#usDsRefUnit 应含 100 积分(data-credits=100) / 4000 积分(data-credits=4000) 两个按钮")
	}
	if !strings.Contains(html, `<span id="usDsRefLegendLb">100 积分 ≈ 官网价</span>`) {
		t.Fatal("legend 应有可动态更新的 #usDsRefLegendLb")
	}
	if !strings.Contains(html, ".uschart-hd .vtabs { flex-shrink: 0; white-space: nowrap; }") ||
		!strings.Contains(html, ".uschart-hd .vtabs button { white-space: nowrap; }") {
		t.Fatal("卡片头 vtabs 应 flex-shrink:0 + nowrap（避免「100 积分」被 long note 挤成两行）")
	}
	jsRaw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsRaw)
	if !strings.Contains(js, "let usDsRefCredits = 100;") {
		t.Fatal("缺少额度状态 let usDsRefCredits = 100;")
	}
	if !strings.Contains(js, "renderUsageDeepSeekRefChart(usDsRefRangeSeries(usageData, usDsRefDays), drefCur, usDsRefDays)") {
		t.Fatal("renderUsage 应按 usDsRefDays 选数据源并传 drefCur/usDsRefDays")
	}
	if !strings.Contains(js, "data.deepseek_ref_year || data.deepseek_ref_daily || data.deepseek_ref_series") ||
		!strings.Contains(js, "data.deepseek_ref_daily || data.deepseek_ref_series") {
		t.Fatal("usDsRefRangeSeries 应优先 year/daily 并以 deepseek_ref_series 兜底")
	}
	if !strings.Contains(js, "usDsRefApplyRange(Number(b.dataset.days))") ||
		!strings.Contains(js, "usDsRefApplyCredits(Number(b.dataset.credits))") {
		t.Fatal("#usDsRefRange / #usDsRefUnit 点击应分别调用 usDsRefApplyRange / usDsRefApplyCredits")
	}
	if strings.Count(js, "if (changed && usageData) renderUsage(usageData);") < 2 {
		t.Fatal("范围/额度切换都应使用缓存 usageData 重画（不发请求）")
	}
}
