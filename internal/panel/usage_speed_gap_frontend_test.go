package panel

// 吐字速率折线「空档虚线」的前端切片测试：该小时无非流式速率样本（后端 AvgTPS=0）时，
// 不得画成 0 tok/s 的实测点，也不得让折线整段断掉——两侧端点用 .speedgap 虚线相连，
// 图注写明空档段数。只新增测试，不改业务代码。

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const usSpeedGapScript = `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function parsePointTime');
const end = src.indexOf('function fmtTokTip');
if (start < 0 || end < 0) throw new Error('speed chart slice not found');
// 切片里的 renderUsageChart 只被定义、不被调用（不触发它对其它全局的依赖）。
const els = {};
const $ = id => (els[id] || (els[id] = { innerHTML: '', textContent: '', title: '' }));
const ctx = { Date, Number, String, Math, RegExp, isNaN, Infinity, $ };
vm.createContext(ctx);
vm.runInContext(
  'function esc(s){ return String(s); }' +
  'function fmtRate(r){ return r ? Number(r).toFixed(1) + " tok/s" : "—"; }' +
  'function smoothPath(seg){ return "M" + seg[0].x + " " + seg[0].y + " L" + seg[seg.length - 1].x + " " + seg[seg.length - 1].y; }' +
  src.slice(start, end) + '\nthis.renderUsageSpeedChart=renderUsageSpeedChart;', ctx);
const mk = (h, v) => ({ t: '2026-12-22T' + String(h).padStart(2, '0'), scope: 'hour', requests: 3, avg_tokens_per_second: v });
const run = series => {
  els.usSpeedChart = { innerHTML: '', textContent: '', title: '' };
  els.usSpeedNote = { innerHTML: '', textContent: '', title: '' };
  ctx.renderUsageSpeedChart(series);
  const svg = els.usSpeedChart.innerHTML;
  const count = re => (svg.match(re) || []).length;
  return {
    svg: svg,
    gap: count(/class="speedgap"/g),
    dot: count(/class="speeddot"/g),
    line: count(/class="speedline"/g),
    note: els.usSpeedNote.textContent,
  };
};
const out = {
  gap: run([mk(1, 10), mk(2, 20), mk(3, 0), mk(4, 30), mk(5, 40)]),
  smooth: run([mk(1, 10), mk(2, 20), mk(3, 30)]),
  edges: run([mk(1, 0), mk(2, 10), mk(3, 20), mk(4, 0)]),
  empty: (function () { ctx.renderUsageSpeedChart([mk(1, 0), mk(2, 0)]); return els.usSpeedChart.innerHTML; })(),
};
delete out.gap.svg; delete out.smooth.svg; delete out.edges.svg;
console.log(JSON.stringify(out));
`

func TestUsageSpeedChartGapBridge(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; usage speed gap test skipped")
	}
	f, err := os.CreateTemp(t.TempDir(), "us-speed-gap-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(usSpeedGapScript); err != nil {
		t.Fatal(err)
	}
	f.Close()
	raw, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("speed gap node test failed: %v\n%s", err, raw)
	}
	var out struct {
		Gap struct {
			Gap  int    `json:"gap"`
			Dot  int    `json:"dot"`
			Line int    `json:"line"`
			Note string `json:"note"`
		} `json:"gap"`
		Smooth struct {
			Gap  int    `json:"gap"`
			Note string `json:"note"`
		} `json:"smooth"`
		Edges struct {
			Gap  int    `json:"gap"`
			Note string `json:"note"`
		} `json:"edges"`
		Empty string `json:"empty"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析 node 输出失败: %v\n%s", err, raw)
	}
	// 中间空一小时：两条实线被一条虚线接上，虚点不画成 0 tok/s 的实测点。
	if out.Gap.Gap != 1 || out.Gap.Line != 2 || out.Gap.Dot != 4 {
		t.Fatalf("空档应 1 条虚线、两侧各一段实线、4 个实测点，实得 gap=%d line=%d dot=%d",
			out.Gap.Gap, out.Gap.Line, out.Gap.Dot)
	}
	if !strings.Contains(out.Gap.Note, "空档 1 段") || !strings.Contains(out.Gap.Note, "虚线") {
		t.Fatalf("空档图注未写明虚线含义: %q", out.Gap.Note)
	}
	// 连续数据不得出现虚线/空档提示。
	if out.Smooth.Gap != 0 || strings.Contains(out.Smooth.Note, "空档") {
		t.Fatalf("无空档时不应画虚线或写空档: gap=%d note=%q", out.Smooth.Gap, out.Smooth.Note)
	}
	// 首尾空档没有「两侧端点」，不画悬空虚线、也不计段数。
	if out.Edges.Gap != 0 || strings.Contains(out.Edges.Note, "空档") {
		t.Fatalf("首尾空档不应画虚线: gap=%d note=%q", out.Edges.Gap, out.Edges.Note)
	}
	if !strings.Contains(out.Empty, "us-empty") {
		t.Fatalf("全无速率样本应显示空态: %s", out.Empty)
	}
}
