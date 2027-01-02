package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestAppJSEventsView 事件日志页的三条硬约束：
//
//  1. 读取失败必须说出来。原来 loadEvents 用 .catch(() => ({entries: []})) 把 501
//     （归档未开启）和网络错误都变成「共 0 条事件」——和「真的没流量」长得一模一样，
//     外层 try/catch 因此成了死代码。
//  2. 表头 13 列与行内 13 个 <td> 必须一致，否则整张表错位。
//  3. 「推理强度」列要区分「客户端要的」与「网关补的/改写的」：只显示生效值时，
//     客户端请求会被网关默认档淹没（issue #43 同源歧义，见 eventEffortPill）。
//
// 三处都是纯前端、都看不见失败，所以用 node 跑真实函数而不是读源码断言。
func TestAppJSEventsView(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; events view test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('async function loadEvents() {');
const e = src.indexOf('\n}\n', src.indexOf('function deriveEventExecutor(ua) {'));
if (s < 0 || e < 0) throw new Error('events view block not found');
const body = src.slice(s, e + 3);

function makeCtx(apiImpl) {
  const els = {};
  const el = (k) => (els[k] = els[k] || { textContent: '', value: '', innerHTML: '' });
  const ctx = {
    rawEventsData: [],
    esc: (x) => String(x == null ? '' : x),
    remarkLabel: x => x,
    $: el,
    setHTML: (node, html) => { node.innerHTML = html; },
    api: apiImpl,
    reqModelText: (e) => (e && e.model_eff && e.model_eff !== e.model ? e.model + '->' + e.model_eff : (e && e.model) || '-'),
    renderEventTable: undefined,
  };
  vm.createContext(ctx);
  vm.runInContext('let rawEventsData = []; let eventRows = [];\n' + body +
    '\nthis.populate = populateEventFilterOptions; this.render = renderEventTable;' +
    ' this.load = loadEvents; this.get = () => rawEventsData;', ctx);
  return { ctx, els, el };
}

async function run() {
  const out = {};
  // 归档未开启：501 要说人话
  const a = makeCtx(async () => { const e = new Error('request logger not available'); e.status = 501; throw e; });
  a.el('eventFilterLimit').value = '100';
  await a.ctx.load();
  out.e501 = a.el('eventTableBody').innerHTML;
  out.badge501 = a.el('eventBadge').textContent;

  // 其它错误：把原始 message 带出来
  const b = makeCtx(async () => { const e = new Error('boom'); e.status = 500; throw e; });
  await b.ctx.load();
  out.e500 = b.el('eventTableBody').innerHTML;

  // 成功：三行事件，分别覆盖「老归档（无 requested 键）」「客户端没发档位、网关补默认档」
  // 「客户端请求与生效不一致（改写/降级）」三种推理强度展示；列数按 <td> 计。
  const c = makeCtx(async () => ({ entries: [
    {
      time: '2026-10-26T10:00:00Z', path: '/v1/chat/completions', model: 'wb-lite',
      realm: 'global',
      account: 'a@b.c (nick)', status: 200, ok: true, duration_ms: 1200, ttfb_ms: 300,
      prompt_tokens: 10, completion_tokens: 20, total_tokens: 30,
      reasoning_tokens: 5, reasoning_effort: 'high', mode: 'stream',
      cache_hit_tokens: 4, cache_miss_tokens: 6, executor_type: 'CodexExecutor',
      client_ip: '10.0.0.1', user_agent: 'codex/1.0'
    },
    {
      time: '2026-10-26T10:01:00Z', path: '/v1/chat/completions', model: 'wb-lite',
      status: 200, ok: true, duration_ms: 1000, ttfb_ms: 200, mode: 'stream',
      reasoning_effort: 'max', reasoning_effort_requested: ''
    },
    {
      time: '2026-10-26T10:02:00Z', path: '/v1/chat/completions', model: 'wb-lite',
      status: 200, ok: true, duration_ms: 1000, ttfb_ms: 200, mode: 'stream',
      reasoning_effort: 'high', reasoning_effort_requested: 'max'
    }
  ] }));
  await c.ctx.load();
  const html = c.el('eventTableBody').innerHTML;
  out.rows = (html.match(/<tr[\s>]/g) || []).length; // 行带 data-ev 属性（上下文展开），不能再钉 <tr>
  out.cells = (html.match(/<td/g) || []).length / (out.rows || 1);
  out.hasFakeKey = /Gra\*+cle@1!/.test(html);
  out.hasUpstreamLie = html.indexOf('上游响应') >= 0;
  out.cacheMiss = html.indexOf('未命中 6') >= 0;
  out.oldEffort = html.indexOf('pill-effort">high<') >= 0; // 老归档：只显示生效值
  out.gwEffort = html.indexOf('-→max') >= 0;                // 客户端没发，网关补的默认档
  out.rwEffort = html.indexOf('max→high') >= 0;             // 客户端 max，实际发 high
  out.realmTag = html.indexOf('realm-tag">国际版') >= 0;    // 落域可见（issue #320）

  // 客户端显式 off（issue #393）：必须说清是客户端关的、辅助请求缓存低是常态；并可只筛/排除 off。
  const d = makeCtx(async () => ({ entries: [
    { time: '2026-10-26T10:00:00Z', path: '/v1/chat/completions', model: 'wb-lite',
      status: 200, ok: true, duration_ms: 100, mode: 'stream',
      reasoning_effort: '', reasoning_effort_requested: 'off' },
    { time: '2026-10-26T10:01:00Z', path: '/v1/chat/completions', model: 'wb-lite',
      status: 200, ok: true, duration_ms: 100, mode: 'stream',
      reasoning_effort: 'high', reasoning_effort_requested: 'high' }
  ] }));
  await d.ctx.load();
  out.offHint = d.el('eventTableBody').innerHTML.indexOf('客户端显式关闭思考') >= 0;
  d.el('eventFilterEffort').value = 'on';
  d.ctx.render();
  out.onRows = (d.el('eventTableBody').innerHTML.match(/<tr[\s>]/g) || []).length;
  d.el('eventFilterEffort').value = 'off';
  d.ctx.render();
  const offHtml = d.el('eventTableBody').innerHTML;
  out.offRows = (offHtml.match(/<tr[\s>]/g) || []).length;
  out.offOnlyOff = offHtml.indexOf('pill-effort') >= 0 && offHtml.indexOf('>high<') < 0;

  // SSE 已提交 200 后失败（issue #440）：结果以 outcome/ok 为准，不能因 status 200 当成功。
  const f = makeCtx(async () => ({ entries: [
    { time: '2026-12-26T10:00:00Z', path: '/v1/responses', model: 'wb-lite',
      status: 200, ok: false, outcome: 'stream_error', duration_ms: 100, mode: 'stream' },
    { time: '2026-12-26T10:01:00Z', path: '/v1/chat/completions', model: 'wb-lite',
      status: 200, ok: true, outcome: 'success', duration_ms: 100, mode: 'stream' }
  ] }));
  await f.ctx.load();
  out.sseErrBadge = f.el('eventTableBody').innerHTML.indexOf('流错误') >= 0;
  f.el('eventFilterStatus').value = 'success';
  f.ctx.render();
  out.sseErrNotSuccess = f.el('eventTableBody').innerHTML.indexOf('流错误') < 0;
  f.el('eventFilterStatus').value = 'error';
  f.ctx.render();
  const errHtml = f.el('eventTableBody').innerHTML;
  out.sseErrInError = errHtml.indexOf('流错误') >= 0;
  out.errorFilterNoSuccess = errHtml.indexOf('tag-success') < 0;

  // 降级流量识别：model_eff 要出现在模型下拉、可按降级目标筛选、行内打「⤳ 降级」标。
  const g = makeCtx(async () => ({ entries: [
    { time: '2026-12-26T10:00:00Z', path: '/v1/chat/completions', model: 'cn:deepseek-v4.1-flash',
      model_eff: 'cn:deepseek-v4.1-flash-paid', realm: 'cn',
      status: 200, ok: true, outcome: 'success', duration_ms: 100, mode: 'stream' },
    { time: '2026-12-26T10:01:00Z', path: '/v1/chat/completions', model: 'cn:deepseek-v4.1-flash',
      realm: 'cn', status: 200, ok: true, outcome: 'success', duration_ms: 100, mode: 'stream' }
  ] }));
  await g.ctx.load();
  out.fbOptions = g.el('eventFilterModel').innerHTML;
  out.fbTag = g.el('eventTableBody').innerHTML.indexOf('⤳ 降级') >= 0;
  g.el('eventFilterModel').value = 'cn:deepseek-v4.1-flash-paid';
  g.ctx.render();
  out.fbRows = (g.el('eventTableBody').innerHTML.match(/<tr[\s>]/g) || []).length;
  out.fbArrow = g.el('eventTableBody').innerHTML.indexOf('cn:deepseek-v4.1-flash->cn:deepseek-v4.1-flash-paid') >= 0;
  process.stdout.write(JSON.stringify(out));
}
run().catch(e => { console.error(e); process.exit(1); });`

	f, err := os.CreateTemp(t.TempDir(), "events-*.cjs")
	if err != nil {
		t.Fatalf("temp file: %v", err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatalf("write script: %v", err)
	}
	f.Close()

	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("node failed: %v\n%s", err, out)
	}
	var got struct {
		E501           string  `json:"e501"`
		Badge501       string  `json:"badge501"`
		E500           string  `json:"e500"`
		Rows           int     `json:"rows"`
		Cells          float64 `json:"cells"`
		HasFakeKey     bool    `json:"hasFakeKey"`
		HasUpstreamLie bool    `json:"hasUpstreamLie"`
		CacheMiss      bool    `json:"cacheMiss"`
		OldEffort      bool    `json:"oldEffort"`
		GwEffort       bool    `json:"gwEffort"`
		RwEffort       bool    `json:"rwEffort"`
		RealmTag       bool    `json:"realmTag"`
		OffHint        bool    `json:"offHint"`
		OnRows         int     `json:"onRows"`
		OffRows        int     `json:"offRows"`
		OffOnlyOff     bool    `json:"offOnlyOff"`
		SseErrBadge    bool    `json:"sseErrBadge"`
		SseErrNotOk    bool    `json:"sseErrNotSuccess"`
		SseErrInError  bool    `json:"sseErrInError"`
		ErrFilterClean bool    `json:"errorFilterNoSuccess"`
		FbOptions      string  `json:"fbOptions"`
		FbTag          bool    `json:"fbTag"`
		FbRows         int     `json:"fbRows"`
		FbArrow        bool    `json:"fbArrow"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	if !strings.Contains(got.E501, "请求归档未开启") {
		t.Errorf("501 应当提示归档未开启，实际: %s", got.E501)
	}
	if got.Badge501 != "读取失败" {
		t.Errorf("失败时徽标不能留在旧数字，实际: %q", got.Badge501)
	}
	if !strings.Contains(got.E500, "读取失败: boom") {
		t.Errorf("其它错误要带出原始 message，实际: %s", got.E500)
	}
	for name, html := range map[string]string{"501": got.E501, "500": got.E500} {
		if strings.Contains(html, "共 0 条事件") || strings.Contains(html, "没有符合筛选条件") {
			t.Errorf("%s 被渲染成「没有事件」了: %s", name, html)
		}
	}
	if got.Rows != 3 {
		t.Fatalf("应当渲染 3 行，实际 %d", got.Rows)
	}
	if got.Cells != 13 {
		t.Errorf("行内列数应为 13（与表头一致），实际 %v", got.Cells)
	}
	if got.HasFakeKey || got.HasUpstreamLie {
		t.Errorf("伪造列回来了：假 key=%v 假上游模型=%v", got.HasFakeKey, got.HasUpstreamLie)
	}
	if !got.CacheMiss {
		t.Error("缓存未命中数没有渲染出来")
	}
	if !got.OldEffort {
		t.Error("升级前的老归档行（无 reasoning_effort_requested 键）应按旧口径只显示生效档位")
	}
	if !got.GwEffort {
		t.Error("客户端未携带档位时应显示「-→生效档」，不能只给裸 max（会让读者以为客户端要了 max）")
	}
	if !got.RwEffort {
		t.Error("客户端请求与生效档不一致时应显示「请求→生效」")
	}
	if !got.RealmTag {
		t.Error("事件行要标出请求落在哪个域（issue #320：让用户看 realm 列，表里却没有）")
	}
	if !got.OffHint {
		t.Error("客户端显式 off 的行要说清是客户端关的、辅助请求缓存低属常态（issue #393）")
	}
	if got.OnRows != 1 || got.OffRows != 1 || !got.OffOnlyOff {
		t.Errorf("推理筛选：开启 1 行 / 关闭 1 行且只剩 off，实际 on=%d off=%d onlyOff=%v", got.OnRows, got.OffRows, got.OffOnlyOff)
	}
	if !got.SseErrBadge {
		t.Error("SSE 已提交 200 后失败的行必须显示「流错误」徽章，不能按 status=200 显示成功")
	}
	if !got.SseErrNotOk {
		t.Error("成功筛选不能纳入 ok=false / outcome=stream_error 的事件（issue #440）")
	}
	if !got.SseErrInError || !got.ErrFilterClean {
		t.Errorf("错误筛选应只剩失败事件：含流错误=%v 无成功徽章=%v", got.SseErrInError, got.ErrFilterClean)
	}
	if !strings.Contains(got.FbOptions, "cn:deepseek-v4.1-flash-paid") {
		t.Errorf("模型下拉应包含降级目标 model_eff，实际: %s", got.FbOptions)
	}
	if !got.FbTag || !got.FbArrow {
		t.Errorf("降级行应有「⤳ 降级」标与 requested->effective 文本：tag=%v arrow=%v", got.FbTag, got.FbArrow)
	}
	if got.FbRows != 1 {
		t.Errorf("按降级目标筛选应只剩 1 行，实际 %d", got.FbRows)
	}
}

// TestEventsTableHeaderColumns 表头列数与行内列数必须同步改。
func TestEventsTableHeaderColumns(t *testing.T) {
	raw, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	// 事件表现在带 id（列宽登记表靠 id 认表），仍应是 .event-table。
	i := strings.Index(string(raw), `id="wb2apiTableEvents"`)
	if i < 0 {
		t.Fatal("事件表不存在")
	}
	if j := strings.LastIndex(string(raw)[:i], "<table"); j < 0 {
		t.Fatal("wb2apiTableEvents 不在 <table> 标签里")
	} else if k := strings.Index(string(raw)[i:], ">"); k < 0 || !strings.Contains(string(raw)[j:i+k], "event-table") {
		t.Fatal("wb2apiTableEvents 不是 .event-table")
	}
	seg := string(raw)[i:]
	if j := strings.Index(seg, "</thead>"); j > 0 {
		seg = seg[:j]
	}
	n := len(regexp.MustCompile(`<th[ >]`).FindAllString(seg, -1))
	if n != 13 {
		t.Errorf("事件表表头应为 13 列，实际 %d", n)
	}
}

// TestAppJSClearEventFiltersDropsPref 清除筛选必须同时清掉「记住的状态偏好」。
//
// 复现（用户反馈）：状态选「错误」→ onchange 把它写进 localStorage（issue #160 的
// 下拉记忆）；点「清除筛选」只把下拉的 value 置空，偏好还在 → 刷新页面又被恢复成
// 「错误」，看起来像「清除筛选没生效、状态被钉死了」。
//
// 判据是行为：真跑 app.js 里那两段代码（偏好读写 + 加载期恢复 + 清除按钮），
// 在 localStorage 桩里塞一个 eventStatus=error，点一次清除按钮，看偏好有没有被删掉。
func TestAppJSClearEventFiltersDropsPref(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; events filter reset test skipped")
	}
	harness := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
// 只取三段：偏好读写（LS_PREF/prefGet/prefSet）、加载期恢复 + 各控件接线（含清除按钮）。
const pStart = src.indexOf('const LS_PREF');
const pEnd = src.indexOf('let remarksCache');
const hStart = src.indexOf('// 筛选下拉记住上次选择');
const hEnd = src.indexOf("if ($('btnEventRefresh'))");
if (pStart < 0 || pEnd < 0 || hStart < 0 || hEnd < 0 || pEnd < pStart || hEnd < hStart)
  throw new Error('events filter region not found');

const store = { 'wb2api.pref.v1': JSON.stringify({ eventStatus: 'error', eventLimit: '300' }) };
const els = {};
function el(id) {
  if (!els[id]) els[id] = { value: '', textContent: '' };
  return els[id];
}
let rendered = 0;
const ctx = {
  JSON, Object, String, console,
  localStorage: {
    getItem: k => (k in store ? store[k] : null),
    setItem: (k, v) => { store[k] = String(v); },
  },
  $: id => el(id),
  renderEventTable: () => { rendered++; },
  loadEvents: () => {},
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(pStart, pEnd) + '\n' + src.slice(hStart, hEnd), ctx);
vm.runInContext('this.prefGet = prefGet;', ctx);

// 加载期：状态应从偏好恢复成「错误」（这是记住选择的本意，先确认它确实生效）。
const restored = els.eventFilterStatus.value;
if (typeof els.btnEventClearFilters.onclick !== 'function') {
  console.log(JSON.stringify({ fail: '清除筛选按钮没有绑定 onclick' }));
  process.exit(1);
}
els.btnEventClearFilters.onclick();
process.stdout.write(JSON.stringify({
  restored: restored,
  afterClear: els.eventFilterStatus.value,
  prefAfter: ctx.prefGet('eventStatus'),
  limitKept: ctx.prefGet('eventLimit'),   // 展示条数不是筛选条件，清除筛选不该动它
  rendered: rendered,
}));
`
	f, err := os.CreateTemp(t.TempDir(), "evfilter-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(harness); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("events filter reset node test failed: %v\n%s", err, out)
	}
	const want = `{"restored":"error","afterClear":"","prefAfter":"","limitKept":"300","rendered":1}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("清除筛选后的状态不符:\n got=%s\nwant=%s", strings.TrimSpace(string(out)), want)
	}
}
