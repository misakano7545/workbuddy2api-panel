package panel

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestAppJSSyntax app.js 必须能通过 JS 解析器语法校验。
//
// 为什么需要：app.js 是 go:embed 进二进制的静态资源，Go 编译器不检查其内容——
// 一次对象字面量键名未加引号（Model_chat_GLM5.2 被解析成属性访问 + 数字字面量）
// 就让整个面板白屏，而所有 Go 测试依然全绿。此测试把语法校验前移到 CI。
// 无 node 环境时跳过（不阻塞无 Node 的构建机）。
func TestAppJSSyntax(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping JS syntax check")
	}
	path, err := filepath.Abs("app.js")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, "--check", path).CombinedOutput()
	if err != nil {
		t.Fatalf("app.js syntax error:\n%s", out)
	}
}

// TestIndexHTMLNoInlineScript index.html 不得含内联 <script> 块：
// 严格 CSP（script-src 'self'）会拦截内联脚本，页面将完全不可用。
// 外链形式 <script src="..."> 允许。
func TestIndexHTMLNoInlineScript(t *testing.T) {
	p := newTestPanel()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/", nil))
	body := rec.Body.String()

	rest := body
	for {
		idx := strings.Index(rest, "<script")
		if idx < 0 {
			break
		}
		rest = rest[idx:]
		end := strings.Index(rest, ">")
		if end < 0 {
			break
		}
		tag := rest[:end+1]
		if !strings.Contains(tag, "src=") {
			t.Fatalf("index.html contains inline <script> (blocked by CSP): %s", tag)
		}
		rest = rest[end:]
	}
}

// TestAppJSTopLevelSmoke app.js 顶层求值冒烟（v1.11.3/1.11.4 两连炸后补的运行时闸门）：
// node + DOM 桩执行 app.js（含按 hash 落到各视图的 go() 顶层调用），抓 TDZ/
// ReferenceError 类运行时错误——Go 侧 frontend_test 不执行 JS，语法层检查对此全盲。
// 无 node 的环境跳过（CI/精简机不受影响）；harness 与 app.js 同判（app.js 顶层
// start() 的 setInterval 会让 node 事件循环不退出，故成功路径显式 exit(0)）。
func TestAppJSTopLevelSmoke(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; JS smoke skipped")
	}
	harness := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const inert = new Proxy(function () {}, {
  get(t, k) { if (k === Symbol.toPrimitive) return () => ''; return inert; },
  set() { return true; },
  apply() { return inert; },
  construct() { return inert; },
  has() { return true; },
});
// 注意：不要给 sandbox 套 'has() { return true; }' 的 Proxy——那会让 V8 把所有未声明的
// 自由变量当成全局 undefined 吞掉，导致顶层 ReferenceError（例如漏声明 tokenUnitStyle）
// 在单测里漏网、直到真浏览器打开才整页白屏。
const sandbox = {
  location: { hash: process.env.SMOKE_HASH || '#taskscenter' },
  history: { replaceState() {} },
  localStorage: { getItem: () => null, setItem() {}, removeItem() {} },
  navigator: { clipboard: { writeText: () => Promise.resolve() } },
  document: { querySelectorAll: () => [], querySelector: () => inert, getElementById: () => inert, addEventListener() {}, documentElement: inert, head: inert, body: inert, createElement: () => inert, cookie: '' },
  fetch: () => new Promise(() => {}),
  addEventListener() {}, removeEventListener() {},
  matchMedia: () => ({ matches: false, addEventListener() {} }),
  requestAnimationFrame: () => 0, cancelAnimationFrame() {},
  ResizeObserver: function () { return inert; },
  MutationObserver: function () { return inert; },
  IntersectionObserver: function () { return inert; },
  AbortController: function () { return inert; },
  FormData: function () { return inert; },
  Blob: function () { return inert; },
  FileReader: function () { return inert; },
  HTMLElement: function () {},
  Event: function () {},
  CustomEvent: function () {},
  alert() {}, confirm: () => false, prompt: () => null, open() {},
  getComputedStyle: () => inert,
  performance: { now: () => 0 },
  crypto: { randomUUID: () => '0' },
  setInterval, clearInterval, setTimeout, clearTimeout,
  console, JSON, Math, Date, Number, String, Boolean, Object, Array, Promise, Map, Set, WeakMap, RegExp, Error, TypeError, isNaN, parseInt, parseFloat, encodeURIComponent, decodeURIComponent, URL, Symbol, Proxy, Reflect,
};
sandbox.window = sandbox; sandbox.globalThis = sandbox;
vm.createContext(sandbox);
try {
  vm.runInContext("'use strict';\n" + src, sandbox, { filename: 'app.js' });
  console.log('SMOKE OK');
  process.exit(0);
} catch (e) {
  console.log('SMOKE FAIL:', (e && e.stack ? e.stack : e).toString().split('\n').slice(0, 5).join('\n'));
  process.exit(1);
}
`
	hf, err := os.CreateTemp(t.TempDir(), "smoke-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hf.WriteString(harness); err != nil {
		t.Fatal(err)
	}
	hf.Close()
	for _, hash := range []string{"#taskscenter", "#accounts", "#usage", "#models", "#agents", "#config", "#logs", "#packages", "#modelrules"} {
		cmd := exec.Command(node, hf.Name(), "app.js")
		cmd.Dir = "." // 测试工作目录 = internal/panel
		cmd.Env = append(os.Environ(), "SMOKE_HASH="+hash)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("app.js 顶层求值 %s 崩溃: %v\n%s", hash, err, out)
		}
		if !bytes.Contains(out, []byte("SMOKE OK")) {
			t.Fatalf("app.js smoke %s 未通过:\n%s", hash, out)
		}
	}
}

// 积分扣除维度的格式必须稳定，且缺样本/缺匹配 Token 时不能伪造比例。
func TestAppJSCreditDimensionFormatting(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; credit formatting test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
	const start = src.indexOf('function trimFixed');
const end = src.indexOf('function usStat');
if (start < 0 || end < 0) throw new Error('credit helpers not found');
const ctx = { Number, String, RegExp };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + 
  src.slice(start, end) +
  '\nthis.fmtCredit=fmtCredit; this.fmtCreditRatio=fmtCreditRatio; this.fmtModelRate=fmtModelRate;',
  ctx
);
process.stdout.write(JSON.stringify({
  credit: ctx.fmtCredit(1.25),
  zero: ctx.fmtCredit(0),
  hundred: ctx.fmtCredit(100),
  ratio: ctx.fmtCreditRatio(12.5, 2, 400),
  noSamples: ctx.fmtCreditRatio(12.5, 0, 400),
  noTokens: ctx.fmtCreditRatio(12.5, 2, 0),
  rate: ctx.fmtModelRate('0.5'),
  noRate: ctx.fmtModelRate(''),
}));`
	f, err := os.CreateTemp(t.TempDir(), "credit-format-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("credit formatting node test failed: %v\n%s", err, out)
	}
	const want = `{"credit":"1.25","zero":"0","hundred":"100","ratio":"12.5 / 1M","noSamples":"—","noTokens":"—","rate":"x0.5","noRate":"—"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("credit formatting=%s want %s", out, want)
	}
}

// 日志行分级不得把「空赋值字段」当失败：`claim_error=""`（值为空 = 该项没有错误）
// 里带 error 字样，裸匹配会让成功的任务行（status=done claimed=true）整行标红。
func TestAppJSLogLevelNoFalsePositive(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; log level test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function logLevel');
const end = src.indexOf('async function loadLogs');
if (start < 0 || end < 0) throw new Error('logLevel not found');
const ctx = { String, RegExp };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.logLevel=logLevel;', ctx);
process.stdout.write(JSON.stringify({
  okTask: ctx.logLevel('panel: task auto uid=df6b07f7 code=Sequential_Tasks_6 status=done progress=10/10->10/10 claimed=true claim_error=""'),
  twoEmpty: ctx.logLevel('panel: task auto uid=x status=done claim_error="" balance_error=""'),
  realFail: ctx.logLevel('panel: task auto uid=x status=awaiting_progress claimed=false claim_error="task not completed"'),
  realBalanceErr: ctx.logLevel('panel: task auto uid=x status=done claim_error="" balance_error="timeout"'),
  chineseFail: ctx.logLevel('panel: disable uid=x（人工禁用）失败'),
  warn: ctx.logLevel('pool: uid=x 冷却中'),
  plain: ctx.logLevel('panel: task auto uid=x status=done'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "log-level-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("log level node test failed: %v\n%s", err, out)
	}
	const want = `{"okTask":"","twoEmpty":"","realFail":" e","realBalanceErr":" e","chineseFail":" e","warn":" w","plain":""}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("log level=%s want %s", out, want)
	}
}

// 任务中心合并后的两条易回归点：①后台任务 → 与队列同形的分组（空结果不占位）；
// ②归属标志：队列/扫描结果占着列表时，后台任务的刷新不得把它冲掉。
func TestAppJSTaskCenterMerge(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; task center merge test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function taskOutcomeStatus');
const end = src.indexOf("$('btnTaskJobsReload')");
if (start < 0 || end < 0) throw new Error('task center helpers not found');
const calls = [];
const store = { jobs: [
  { uid: 'u1', nickname: 'A', trigger: 'daily', status: 'finished', completed: 2, total: 2, results: [
    { task_code: 'T1', title: 't1', status: 'done', progress_after: '1/1' },
    { task_code: 'T2', title: 't2', claim_error: 'task not completed' },
  ]},
  { uid: 'u2', nickname: 'B', trigger: 'new_account', status: 'running', results: [] },
] };
const ctx = {
  String, Number, RegExp, Object, Array, Map, JSON, Promise, console,
  api: async () => ({ jobs: store.jobs, auto_enabled: true }),
  renderQueue: (groups, progress, title, desc) => calls.push({ groups, title, desc }),
  $: () => ({ textContent: '', hidden: false, style: {}, querySelector: () => ({ textContent: '' }), addEventListener() {} }),
  esc: s => String(s == null ? '' : s),
  inFlightCell: s => '<td>' + (s.in_flight || 0) + '</td>',
  ago: () => '刚刚',
  qrowHTML: () => '',
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + 'let taskJobsLoading = false;\n' + src.slice(start, end) +
  '\nthis.loadTaskJobs = loadTaskJobs; this.groupsFromJobs = groupsFromJobs; this.setOwner = v => { taskCenterOwner = v; };', ctx);
ctx.setJobs = v => { store.jobs = v; };
(async () => {
  // ① 分组 join：空结果的账号不占位，行形态与队列一致（code/status/prog）
  const groups = ctx.groupsFromJobs([
    { uid: 'u1', nickname: 'A', trigger: 'daily', status: 'finished', completed: 2, total: 2, results: [
      { task_code: 'T1', title: 't1', status: 'done', progress_after: '1/1' },
      { task_code: 'T2', title: 't2', claim_error: 'task not completed' },
    ]},
    { uid: 'u2', nickname: 'B', trigger: 'new_account', status: 'running', results: [] },
  ]);
  // ② 归属：队列占着列表时后台刷新只更新提示、不渲染
  ctx.setOwner('queue');
  await ctx.loadTaskJobs();
  const queueSkip = calls.length === 0;
  ctx.setOwner('jobs');
  await ctx.loadTaskJobs();
  const withJobs = calls[0].groups.length;
  // ③ 没有后台任务时给空态（不是留一张空列表）
  ctx.setJobs([]);
  await ctx.loadTaskJobs();
  process.stdout.write(JSON.stringify({
    groups: groups.length,
    rows: groups[0] ? groups[0].rows.map(r => [r.code, r.status, r.prog]) : null,
    cnt: groups[0] ? groups[0].cnt : '',
    queueSkip,
    withJobs,
    emptyGroups: calls[1].groups.length,
    emptyTitle: calls[1].title,
  }));
})();`
	f, err := os.CreateTemp(t.TempDir(), "task-center-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("task center node test failed: %v\n%s", err, out)
	}
	const want = `{"groups":1,"rows":[["T1","done","1/1"],["T2","claim_pending",""]],` +
		`"cnt":"每日定时 · 已结束 · 处理 2 / 2 项","queueSkip":true,"withJobs":1,` +
		`"emptyGroups":0,"emptyTitle":"还没有后台任务记录"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("task center merge=%s\nwant %s", out, want)
	}
}

// 成长任务行第二列必须是中文名，不能退回左边那列代号。
//
// 为什么需要：后台任务结果行只存 task_code + desc（线上实测 24 个任务码全无 title），
// 而 title 兜底链原本是 title → GROWTH_TITLES → code，扫描没跑过就退成代号，
// 出现「Model_chat_GLM5.2  Model_chat_GLM5.2」两列同名。
func TestAppJSTaskRowNameFallback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; task row name test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const jobsStart = src.indexOf('function taskOutcomeStatus'), jobsEnd = src.indexOf("$('btnTaskJobsReload')");
const nameStart = src.indexOf('function groupItems(d)'), nameEnd = src.indexOf('function renderQueue');
const titlesStart = src.indexOf('const GROWTH_TITLES'), titlesLine = src.slice(titlesStart, src.indexOf('\n', titlesStart));
assert.ok(jobsStart >= 0 && jobsEnd > jobsStart && nameStart >= 0 && nameEnd > nameStart && titlesStart >= 0);
const ctx = { String, Number, RegExp, Object, Array, Map, JSON, console, esc: s => String(s == null ? '' : s) };
const dom = new Proxy(function () {}, { get: (t, k) => (k === Symbol.toPrimitive ? () => '' : dom), set: () => true, apply: () => dom });
Object.assign(ctx, { $: () => dom, document: dom, window: dom, localStorage: dom, location: dom });
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + titlesLine + '\n' + src.slice(nameStart, nameEnd) + '\n' + src.slice(jobsStart, jobsEnd) +
  '\nthis.GROWTH_TITLES = GROWTH_TITLES;', ctx);
// ① 只有 desc（后台任务行的真实形状）：第二列出中文说明，代号只出现一次
const desc = '接受任务 → glm-5.2 真实对话一次 → 对齐模型上报';
const html = ctx.qrowHTML({ kind: 'job', code: 'Model_chat_GLM5.2', desc, status: 'done', prog: '1/1' });
assert.ok(html.includes(desc), 'name column should show desc: ' + html);
assert.equal(html.split('Model_chat_GLM5.2').length - 1, 1, 'code must appear once only: ' + html);
// ② 扫描缓存里的上游短名优先于 desc
ctx.GROWTH_TITLES['RichMeow_Chat'] = '桌面端对话1次';
assert.ok(ctx.qrowHTML({ code: 'RichMeow_Chat', desc: 'x', status: 'done' }).includes('桌面端对话1次'));
// ③ 两者都没有才退回代号（上游未知码的兜底不变）
assert.ok(ctx.qrowHTML({ code: 'unknown_code', status: 'done' }).includes('>unknown_code<'));
// ④ groupsFromJobs 必须把 desc 透传给行
const groups = ctx.groupsFromJobs([{ uid: 'u1', nickname: 'A', trigger: 'daily', status: 'finished',
  completed: 1, total: 1, results: [{ task_code: 'Model_chat_GLM5.2', desc, status: 'done' }] }]);
assert.equal(groups[0].rows[0].desc, desc);
assert.ok(ctx.qrowHTML(groups[0].rows[0]).includes(desc));
console.log('task row name fallback passed');`
	path := filepath.Join(t.TempDir(), "task-row-name.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// 模型限流映射时间必须同时支持上游 reset_at、网关 until 和无重置时间三种形态。
func TestAppJSRateLimitMeta(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; rate limit formatting test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function dur(');
const end = src.indexOf('function rateLimitRowsHtml');
if (start < 0 || end < 0) throw new Error('rate limit helpers not found');
const ctx = { Date, Number, String, Math };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.rateLimitMeta=rateLimitMeta;', ctx);
const now = new Date(2026, 8, 28, 14, 0, 0).getTime();
const reset = new Date(2026, 8, 28, 16, 0, 0).getTime();
const until = new Date(2026, 8, 28, 15, 0, 0).getTime();
// capped：上游文案（16:00）晚于网关封顶解锁（15:00）——两个时刻都要写，剩余跟 until。
const capped = ctx.rateLimitMeta({ model: 'glm-5.3', kind: 'rate_limit', reset_at: new Date(reset).toISOString(), until: new Date(until).toISOString() }, now);
// onlyUntil：上游没给重置文案，只有网关解锁时刻。
const onlyUntil = ctx.rateLimitMeta({ model: 'glm-5.3', kind: 'rate_limit', until: new Date(until).toISOString() }, now);
// equal：上游文案与网关解锁同一时刻（服务端会省略 reset_at，这里也须只显示一个时间）。
const equal = ctx.rateLimitMeta({ model: 'glm-5.3', kind: 'rate_limit', reset_at: new Date(until).toISOString(), until: new Date(until).toISOString() }, now);
const unavailable = ctx.rateLimitMeta({ model: 'missing', kind: 'model_unavailable', until: new Date(until).toISOString() }, now);
const unknown = ctx.rateLimitMeta({ model: 'glm-5.3', kind: 'rate_limit' }, now);
process.stdout.write(JSON.stringify({
  capped: capped.detail,
  onlyUntil: onlyUntil.detail,
  equal: equal.detail,
  unavailable: unavailable.detail,
  unknown: unknown.detail,
}));`
	f, err := os.CreateTemp(t.TempDir(), "rate-limit-format-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("rate-limit formatting node test failed: %v\n%s", err, out)
	}
	const want = `{"capped":"上游称 2026-09-28 16:00 恢复 · 网关 2026-09-28 15:00 起重试（剩余 1时00分）","onlyUntil":"预计 2026-09-28 15:00 恢复（剩余 1时00分）","equal":"预计 2026-09-28 15:00 解封（剩余 1时00分）","unavailable":"预计 1时00分 后重试","unknown":"预计解封时间未知"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("rate-limit formatting=%s want %s", out, want)
	}
}

// 错误汇总渲染（分组行 + 展开明细 + 确认按钮 + 分布条）：
//   - 正文用截断的 sample，title 必须用未截断的 sample_full（issue #61）；
//   - 已确认的行灰显（is-acked），确认按钮携带 key；
//   - 展开后出账号×模型明细行；
//   - 趋势文案：新增 / ↑ / ↓ / 持平。
func TestAppJSErrorSummaryGroupAndDetail(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; error summary test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const escStart = src.indexOf('function esc(');
const escEnd = src.indexOf('function ago(');
const start = src.indexOf('let errData = null;');
const end = src.indexOf('function renderErrTable');
if ([escStart, escEnd, start, end].some(v => v < 0)) throw new Error('error summary region not found');
const ctx = { String, Math, Set, Array, Object,
  localStorage: { getItem: () => null },
  api: () => Promise.resolve(null),
  $: () => null,
  remarkLabel: s => s };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(escStart, escEnd) + src.slice(start, end) +
  '\nthis.errGroupHTML=errGroupHTML; this.errInfoHTML=errInfoHTML; this.errTrend=errTrend;' +
  'this.errSpark=errSpark; this.errOpen=errOpen; this.esc=esc;', ctx);
const full = 'WARN: [upstream] chat_stream acct=a(1): upstream 400 model_blocked body={"code":11102,"msg":"model [x] not found","requestId":"req-1"}';
const rows = [
  { key: 'a(1)\u001fk1\u001fm1', kind: 'k1', account: 'a(1)', model: 'm1', code: '429', count: 2,
    prev_count: 1, first: '12-22 10:00:00', last: '12-23 15:00:00', active: true, acked: false,
    sample: full.slice(0, 30), sample_full: full },
  { key: 'b(2)\u001fk1\u001fm1', kind: 'k1', account: 'b(2)', model: 'm1', count: 1,
    prev_count: 0, first: '12-23 11:00:00', last: '12-23 11:00:00', active: false, acked: true,
    sample: 'short', sample_full: 'short' },
];
const g = { kind: 'k1', sev: 'bad', scope: '账号', count: 3, prev_count: 1, accounts: 2, models: 1,
  first: '12-22 10:00:00', last: '12-23 15:00:00', active: true, unacked: 1,
  buckets: [1, 0, 2], sample: full.slice(0, 30), sample_full: full };
const closed = ctx.errGroupHTML(g, rows);
ctx.errOpen.add('k1');
const open = ctx.errGroupHTML(g, rows);
const info = ctx.errInfoHTML({ kind: '续写救援（预告句）', sev: 'info', scope: '网关', count: 4,
  prev_count: 0, accounts: 0, models: 0, unacked: 0, buckets: [1, 1], sample: 's', sample_full: 'full' }, rows);
process.stdout.write(JSON.stringify({
  fullInTitle: closed.includes('title="' + ctx.esc(full) + '"'),
  cellTruncated: closed.includes('">' + ctx.esc(full.slice(0, 30)) + '</td>'),
  hasExpand: closed.includes('data-err-open="k1"') && closed.includes('>展开<'),
  hasAckKey: closed.includes('data-err-ack="' + ctx.esc(rows[0].key) + '"'),
  trendUp: closed.includes('↑ +2'),
  spark: closed.includes('class="err-spark"') && closed.includes('height:50%'),
  detailOnOpen: open.includes('err-detail') && open.includes('a(1)') && open.includes('b(2)'),
  ackedDimmed: open.includes('is-acked'),
  ackedTag: open.includes('已确认') && open.includes('data-err-unack="' + ctx.esc(rows[1].key) + '"'),
  infoRow: info.includes('续写救援（预告句）') && info.includes('err-tag ok'),
  trendNew: ctx.errTrend(3, 0) === '新增' && ctx.errTrend(3, 3) === '持平' && ctx.errTrend(2, 5) === '↓ −3',
}));`
	f, err := os.CreateTemp(t.TempDir(), "errsum-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("error summary title node test failed: %v\n%s", err, out)
	}
	const want = `{"fullInTitle":true,"cellTruncated":true,"hasExpand":true,"hasAckKey":true,"trendUp":true,"spark":true,"detailOnOpen":true,"ackedDimmed":true,"ackedTag":true,"infoRow":true,"trendNew":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("error summary render=%s want %s", out, want)
	}
}

// 请求记录行必须紧凑、可读，并带上调用来源（IP / UA）；来源缺失时以 — 兜底。
func TestAppJSRequestLogFormatting(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; request log formatting test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const escStart = src.indexOf('function esc(');
const escEnd = src.indexOf('function ago(');
const fmtStart = src.indexOf('function fmtTok(');
const fmtEnd = src.indexOf('function usStat(');
const reqStart = src.indexOf('function requestLogText');
const reqEnd = src.indexOf('function fmtBytes');
if ([escStart, escEnd, fmtStart, fmtEnd, reqStart, reqEnd].some(v => v < 0)) throw new Error('request log helpers not found');
const ctx = { Date, Number, String, Math, RegExp, isNaN, remarkLabel: s => (s || '—') };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" +
  src.slice(escStart, escEnd) + src.slice(fmtStart, fmtEnd) + src.slice(reqStart, reqEnd) +
  '\nthis.requestLogText=requestLogText;',
  ctx
);
const time = new Date(2026, 8, 28, 14, 5, 6).toISOString();
const good = { time, status: 200, outcome: 'success', model: 'glm-5.3', account: '账号(uid8)', duration_ms: 1250, total_tokens: 2300, credit_known: true, credit: 0.12, request_id: 'req-1', client_ip: '203.0.113.7', user_agent: 'python-requests/2.31.0' };
const noSource = { ...good, request_id: 'req-3', client_ip: '', user_agent: '' };
const cached = { ...good, request_id: 'req-2', cache_hit_tokens: 2257, cache_miss_tokens: 43 };
process.stdout.write(JSON.stringify({
  good: ctx.requestLogText(good),
  noSource: ctx.requestLogText(noSource),
  cached: ctx.requestLogText(cached),
}));`
	f, err := os.CreateTemp(t.TempDir(), "request-log-format-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("request log formatting node test failed: %v\n%s", err, out)
	}
	text := "14:05:06 | 200 成功 | glm-5.3 | 账号(uid8) | 203.0.113.7 | python-requests/2.31.0 | 1.25s | 2.3k tok | 0.12 credit | req-1"
	noSource := "14:05:06 | 200 成功 | glm-5.3 | 账号(uid8) | — | — | 1.25s | 2.3k tok | 0.12 credit | req-3"
	cached := "14:05:06 | 200 成功 | glm-5.3 | 账号(uid8) | 203.0.113.7 | python-requests/2.31.0 | 1.25s | 2.3k tok | 0.12 credit | 命中 98.1% | req-2"
	want := `{"good":` + strconv.Quote(text) + `,"noSource":` + strconv.Quote(noSource) + `,"cached":` + strconv.Quote(cached) + `}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("request log formatting=%s want %s", out, want)
	}
}

// 请求记录 CSV 导出：RFC 4180 转义、公式注入防护、BOM + CRLF，列序与表格一致。
func TestAppJSRequestCsvExport(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; request csv export test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const REQ_CSV_HEADER');
const end = src.indexOf('/* renderRequestTable');
if (start < 0 || end < 0) throw new Error('request csv helpers not found');
const ctx = { Date, Number, String, Math, RegExp, isNaN };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.reqCsvText=reqCsvText;', ctx);
const time = new Date(2026, 8, 28, 14, 5, 6).toISOString();
const rows = [
  { time, status: 200, outcome: 'success', model: 'glm-5.3', account: '账号(uid8)',
    client_ip: '203.0.113.7', user_agent: 'claude-cli/2.1.231 (external, cli)',
    duration_ms: 1250, total_tokens: 2300, credit_known: true, credit: 0.12, request_id: 'req-1' },
  { time: '', status: 0, outcome: '', model: '', account: '=SUM(A1)', client_ip: '',
    user_agent: 'a,"b"\nline', duration_ms: 0, prompt_tokens: 10, completion_tokens: 5,
    credit_known: false, request_id: '' },
  { time, status: 499, outcome: 'interrupted', model: 'global:glm-5.3', model_eff: 'glm-5.3-sg',
    account: '+8613800000000', client_ip: '\t=cmd', user_agent: '@evil', duration_ms: 15000,
    total_tokens: 0, credit_known: true, credit: 0, request_id: '-1' },
];
// BOM 在 JSON 里传输不便，换成标记串后再比对
process.stdout.write(JSON.stringify({ csv: ctx.reqCsvText(rows).replace(/\uFEFF/g, '<BOM>') }));`
	f, err := os.CreateTemp(t.TempDir(), "request-csv-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("request csv export node test failed: %v\n%s", err, out)
	}
	want := "<BOM>time_local,result,model,account,client_ip,user_agent,duration_ms,total_tokens,credit,request_id\r\n" +
		"2026-09-28 14:05:06,200 成功,glm-5.3,账号(uid8),203.0.113.7,\"claude-cli/2.1.231 (external, cli)\",1250,2300,0.12,req-1\r\n" +
		",,,\"'=SUM(A1)\",,\"a,\"\"b\"\"\nline\",0,15,,\r\n" +
		"2026-09-28 14:05:06,499 中断,global:glm-5.3->glm-5.3-sg,\"'+8613800000000\",\"'\t=cmd\",\"'@evil\",15000,0,0,\"'-1\"\r\n"
	if got := `{"csv":` + strconv.Quote(want) + `}`; strings.TrimSpace(string(out)) != got {
		t.Fatalf("request csv=%s want %s", out, got)
	}
}

// 积分历史区块：变动列 +N / −N（U+2212）、余额千分位、空列表提示。
func TestAppJSCreditHistoryFormatting(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; credit history formatting test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function creditNum');
const end = src.indexOf('function renderCreditHistory');
if (start < 0 || end < 0) throw new Error('credit history helpers not found');
const ctx = { Date, Number, String, Math, RegExp, isNaN };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + 
  src.slice(start, end) +
  '\nthis.creditEntryText=creditEntryText;this.creditHistoryNote=creditHistoryNote;',
  ctx
);
const time = new Date(2026, 8, 28, 14, 5, 6).toISOString();
process.stdout.write(JSON.stringify({
  gain: ctx.creditEntryText({ time, uid: '89374120', account: '小明', delta: 100, before: 1300, after: 1400 }),
  loss: ctx.creditEntryText({ time, uid: '89374120', account: '', delta: -30, before: 1400, after: 1370 }),
  note: ctx.creditHistoryNote([{ delta: 1300 }, { delta: -60 }]),
  empty: ctx.creditHistoryNote([]),
}));`
	f, err := os.CreateTemp(t.TempDir(), "credit-history-format-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("credit history formatting node test failed: %v\n%s", err, out)
	}
	gain := "14:05:06 | 小明 | +100 | 1,400 | 余额 1,300 → 1,400"
	loss := "14:05:06 | 89374120 | −30 | 1,370 | 余额 1,400 → 1,370"
	want := `{"gain":` + strconv.Quote(gain) + `,"loss":` + strconv.Quote(loss) +
		`,"note":"2 条 · 净 +1,240","empty":"暂无积分变动记录"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("credit history formatting=%s want %s", out, want)
	}
}

// 请求记录筛选：IP / UA / 模型 / 账号 / 请求 ID 的包含匹配（空格分词 AND）+ 结果精确匹配。
func TestAppJSRequestMatch(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; request filter test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function reqMatch');
const end = src.indexOf('function reqOutcomeTag');
if (start < 0 || end < 0) throw new Error('reqMatch not found');
const ctx = {};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.reqMatch=reqMatch;', ctx);
const base = { outcome: 'success', client_ip: '203.0.113.7', user_agent: 'python-requests/2.31.0', model: 'cn:glm-5.3', account: '示例(uid8)', request_id: 'req-1' };
const other = { outcome: 'http_error', client_ip: '198.51.100.4', user_agent: 'Mozilla/5.0 Chrome/120', model: 'global:hy3', account: '甲(uid9)', request_id: 'req-2' };
const rows = [base, other];
const pick = f => rows.filter(e => ctx.reqMatch(e, f)).map(e => e.request_id);
process.stdout.write(JSON.stringify({
  all: pick({ q: '', outcome: '' }),
  byIP: pick({ q: '203.0.113', outcome: '' }),
  byUA: pick({ q: 'chrome/120', outcome: '' }),
  byModel: pick({ q: 'glm', outcome: '' }),
  multiKw: pick({ q: 'glm success', outcome: '' }),
  multiMiss: pick({ q: 'glm chrome', outcome: '' }),
  byOutcome: pick({ q: '', outcome: 'http_error' }),
  combined: pick({ q: '198.51', outcome: 'http_error' }),
}));`
	f, err := os.CreateTemp(t.TempDir(), "request-filter-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("request filter node test failed: %v\n%s", err, out)
	}
	// q 对 outcome 不参与匹配（outcome 有独立下拉），multiKw 里的 success 命中不了任何字段。
	const want = `{"all":["req-1","req-2"],"byIP":["req-1"],"byUA":["req-2"],"byModel":["req-1"],"multiKw":[],"multiMiss":[],"byOutcome":["req-2"],"combined":["req-2"]}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("request filter=%s want %s", out, want)
	}
}

// 模型按条件查询：域 / 能力 / 档位 / 价格 / 关键词，以及倍率、上下文、输出排序。
func TestAppJSModelFilter(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; model filter test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function mdRateValue');
const end = src.indexOf('function renderModels');
if (start < 0 || end < 0) throw new Error('model filter helpers not found');
// rateCell/outCell 定义在切片之外（各管一个单元格），本测试只关心行内徽标/档位列，桩掉。
const ctx = { Number, String, Array, Object, isFinite, parseFloat, esc: v => String(v == null ? '' : v), rateCell: () => '', outCell: () => '' };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.mdMatch=mdMatch; this.mdSortList=mdSortList; this.mdRateValue=mdRateValue; this.mdRowHtml=mdRowHtml;', ctx);
const models = [
  { id: 'cn:glm-5.2', name: 'GLM-5.2', vendor: 'Zhipu', tags: ['视觉'], supports_tool_call: true, supports_images: true, supports_reasoning: true, can_disable_thinking: true, supported_efforts: ['high', 'xhigh'], default_effort: 'high', is_default: false, credits: '0.79', promo_factor: 0.5, promo_credits: '0.40', promo_label: '夜间折扣', context_length: 1000000, max_output_tokens: 131000 },
  { id: 'cn:hy3', name: 'Hy3', supports_tool_call: true, supports_images: true, supports_reasoning: true, can_disable_thinking: false, supported_efforts: ['low', 'high'], default_effort: 'high', is_default: false, credits: '0', promo_factor: 0, promo_credits: '0', promo_label: '限时免费', context_length: 192000, max_output_tokens: 64000 },
  { id: 'global:hy3', name: 'Hy3 Global', supports_tool_call: false, supports_images: false, supports_reasoning: false, supported_efforts: [], is_default: false, credits: '0.11', context_length: 1000000, max_output_tokens: 393000 },
  { id: 'cn:auto', name: 'Auto', supports_tool_call: true, supports_images: true, supports_reasoning: true, is_default: true, credits: null, context_length: 256000, max_output_tokens: 32000 },
  // 出图模型：目录里没有思考档位与上下文，行内要标「出图」而不是「不支持思考」。
  { id: 'cn:hunyuan-image-alpha', name: 'Hunyuan Image Alpha', tags: ['text-to-image'], image_generation: true, credits: '5.00' },
];
const ids = list => list.map(m => m.id);
const filter = f => ids(ctx.mdSortList(models.filter(m => ctx.mdMatch(m, f)), f));
process.stdout.write(JSON.stringify({
  all: ids(models),
  realm: filter({ realm: 'cn' }),
  tool: filter({ cap: 'tool' }),
  vision: filter({ cap: 'vision' }),
  reasoning: filter({ cap: 'reasoning' }),
  isDefault: filter({ cap: 'default' }),
  effortOff: filter({ effort: 'off' }),
  effortLow: filter({ effort: 'low' }),
  free: filter({ promo: 'free' }),
  promo: filter({ promo: 'promo' }),
  discount: filter({ promo: 'discount' }),
  q: filter({ q: 'glm zhipu' }),
  qMiss: filter({ q: 'glm nosuch' }),
  sortRate: filter({ sort: 'rate' }),
  sortContext: filter({ sort: 'context' }),
  sortOutput: filter({ sort: 'output' }),
  sortName: filter({ sort: 'name' }),
  imgBadge: /出图/.test(ctx.mdRowHtml(models[4], null)),
  imgById: filter({ q: 'hunyuan-image-alpha' }),
  rateFree: ctx.mdRateValue(models[1]),
  rateMissing: ctx.mdRateValue(models[3]),
}));`
	f, err := os.CreateTemp(t.TempDir(), "model-filter-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("model filter node test failed: %v\n%s", err, out)
	}
	const want = `{"all":["cn:glm-5.2","cn:hy3","global:hy3","cn:auto","cn:hunyuan-image-alpha"],` +
		`"realm":["cn:glm-5.2","cn:hy3","cn:auto","cn:hunyuan-image-alpha"],` +
		`"tool":["cn:glm-5.2","cn:hy3","cn:auto"],"vision":["cn:glm-5.2","cn:hy3","cn:auto"],` +
		`"reasoning":["cn:glm-5.2","cn:hy3","cn:auto"],"isDefault":["cn:auto"],` +
		`"effortOff":["cn:glm-5.2"],"effortLow":["cn:hy3"],"free":["cn:hy3"],` +
		`"promo":["cn:glm-5.2","cn:hy3"],"discount":["cn:glm-5.2"],"q":["cn:glm-5.2"],"qMiss":[],` +
		`"sortRate":["cn:hy3","global:hy3","cn:glm-5.2","cn:hunyuan-image-alpha","cn:auto"],` +
		`"sortContext":["cn:glm-5.2","global:hy3","cn:auto","cn:hy3","cn:hunyuan-image-alpha"],` +
		`"sortOutput":["global:hy3","cn:glm-5.2","cn:hy3","cn:auto","cn:hunyuan-image-alpha"],` +
		`"sortName":["cn:auto","cn:glm-5.2","cn:hunyuan-image-alpha","cn:hy3","global:hy3"],` +
		`"imgBadge":true,"imgById":["cn:hunyuan-image-alpha"],"rateFree":0,"rateMissing":null}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("model filter=%s\nwant %s", out, want)
	}
}

// Global 模型可用性标签：模型锁优先于最近请求；无本地证据时保持“待验证”，
// 不能把上游目录里出现模型误判为当前账号有权限。
func TestAppJSModelAvailability(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; model availability test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function mdAvailabilityOf');
const end = src.indexOf('function mdRowHtml');
if (start < 0 || end < 0) throw new Error('model availability helpers not found');
const ctx = { esc: s => String(s) };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.mdAvailabilityOf=mdAvailabilityOf; this.mdAvailabilityTag=mdAvailabilityTag;', ctx);
const model = id => ({ id });
const state = (m, locks, recent) => ctx.mdAvailabilityOf(m, locks, recent).key;
const success = [{ model: 'global:ok', status: 200, outcome: 'success', time: '2026-10-18T12:00:00Z' }];
ctx.mdLocks = [{ realm: 'global', model: 'gpt-5.6-sol', state: 'locked', reason: '11158 model not allowed for account type' }];
ctx.mdRecent = [];
const deniedTag = ctx.mdAvailabilityTag(model('global:gpt-5.6-sol'));
process.stdout.write(JSON.stringify({
  cn: ctx.mdAvailabilityOf(model('cn:glm-5.3'), [], []),
  unknown: state(model('global:unknown'), [], []),
  denied: state(model('global:gpt-5.6-sol'), [{ realm: 'global', model: 'gpt-5.6-sol', state: 'locked', reason: '11158 model not allowed for account type' }], []),
  missing: state(model('global:auto-chat'), [{ realm: 'global', model: 'auto-chat', state: 'locked', reason: '11102 service info not found' }], []),
  partial: state(model('global:glm-5.3'), [{ realm: 'global', model: 'glm-5.3', state: 'partial', reason: '6004 model rate limit' }], []),
  starved: state(model('global:glm-5.3'), [{ realm: 'global', model: 'glm-5.3', state: 'starved' }], []),
  rate: state(model('global:glm-5.3'), [], [{ model: 'global:glm-5.3', status: 429 }]),
  upstream: state(model('global:glm-5.3'), [], [{ model: 'global:glm-5.3', status: 503 }]),
  ok: state(model('global:ok'), [], success),
  effBare: state(model('global:deepseek-v4-flash'), [],
    [{ model: 'global:deepseek-v4.1-flash', model_eff: 'deepseek-v4-flash', realm: 'global', status: 200, outcome: 'success' }]),
  effPrefixed: state(model('global:deepseek-v4-flash'), [],
    [{ model: 'deepseek-v4.1-flash', model_eff: 'global:deepseek-v4-flash', status: 200, outcome: 'success' }]),
  cnBare: state(model('global:glm-5.2'), [], [{ model: 'glm-5.2', realm: 'cn', status: 200, outcome: 'success' }]),
  noRealmBare: state(model('global:glm-5.2'), [], [{ model: 'glm-5.2', status: 200, outcome: 'success' }]),
  globalBare: state(model('global:glm-5.2'), [], [{ model: 'glm-5.2', realm: 'global', status: 200, outcome: 'success' }]),
  fallbackFrom: state(model('global:deepseek-v4.1-flash'), [],
    [{ model: 'deepseek-v4.1-flash', model_eff: 'deepseek-v4-flash', realm: 'global', status: 200, outcome: 'success' }]),
  fallbackTo: state(model('global:deepseek-v4-flash'), [],
    [{ model: 'deepseek-v4.1-flash', model_eff: 'deepseek-v4-flash', realm: 'global', status: 200, outcome: 'success' }]),
  deniedTag: deniedTag.includes('无权限') && deniedTag.includes('tag bad'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "model-availability-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("model availability node test failed: %v\n%s", err, out)
	}
	const want = `{"cn":null,"unknown":"unknown","denied":"denied","missing":"missing","partial":"partial","starved":"starved","rate":"rate","upstream":"upstream","ok":"ok","effBare":"ok","effPrefixed":"ok","cnBare":"unknown","noRealmBare":"unknown","globalBare":"ok","fallbackFrom":"unknown","fallbackTo":"ok","deniedTag":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("model availability=%s want %s", out, want)
	}
}

// 用量时序图的柱体类名不得叫 bar：账号池的积分条是 .bar{height:3px}，而 SVG2 里
// height 是 rect 的 CSS 几何属性——同名类会把每根柱子压成 3px 高，图看起来"没数据"。
// 这个坑只能在浏览器里看出来，所以在这里钉住类名。
func TestAppJSUsageChartBarClass(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; usage chart test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function parsePointTime');
const end = src.indexOf('function fmtTokTip');
const escStart = src.indexOf('function esc(');
const escEnd = src.indexOf('function ago(');
const fmtStart = src.indexOf('function fmtTok(');
const fmtEnd = src.indexOf('function usStat(');
if ([start, end, escStart, escEnd, fmtStart, fmtEnd].some(v => v < 0)) throw new Error('usage chart helpers not found');
const host = { innerHTML: '', textContent: '' };
const ctx = {
  Date, Number, String, Math, RegExp, isNaN, Set, Array, Object, Infinity,
  document: { getElementById: () => host },
  $: () => host,
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(escStart, escEnd) + src.slice(fmtStart, fmtEnd) + src.slice(start, end) +
  '\nthis.renderUsageChart=renderUsageChart;', ctx);
const series = [
  { t: '2026-09-30T09', scope: 'hour', prompt_tokens: 35, completion_tokens: 16, total_tokens: 51, requests: 1 },
  { t: '2026-09-30T11', scope: 'hour', prompt_tokens: 978324, completion_tokens: 20621, total_tokens: 998945, requests: 39 },
  { t: '2026-09-30T13', scope: 'hour', prompt_tokens: 27400952, completion_tokens: 104913, total_tokens: 27505865, requests: 200 },
];
ctx.renderUsageChart(series);
const svg = host.innerHTML;
process.stdout.write(JSON.stringify({
  hasUsbar: svg.includes('class="usbar"'),
  hasBareBar: /class="bar"/.test(svg),
  hasGradient: svg.includes('usGradP') && svg.includes('usGradC'),
  barCount: (svg.match(/class="usbar"/g) || []).length,
  hasPeak: svg.includes('峰值'),
  hasAvg: svg.includes('均值'),
  // 每根柱子一条自己的 <title>，且每条都是该点的数据（悬停不再全部显示最后一条）。
  barTitles: (svg.match(/<g><title>/g) || []).length,
  bareTitles: (svg.match(/<title>/g) || []).length - (svg.match(/<g><title>/g) || []).length,
  titleHasOwnReq: (function () {
    const ts = [...svg.matchAll(/<g><title>([^<]*)<\/title>/g)].map(m => m[1]);
    return ts.length === 3 && ts.some(x => x.includes('1 次')) && ts.some(x => x.includes('39 次')) && ts.some(x => x.includes('200 次'));
  })(),
  emptyState: (function () { ctx.renderUsageChart([]); return host.innerHTML.includes('us-empty'); })(),
}));`
	f, err := os.CreateTemp(t.TempDir(), "usage-chart-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("usage chart node test failed: %v\n%s", err, out)
	}
	const want = `{"hasUsbar":true,"hasBareBar":false,"hasGradient":true,"barCount":6,"hasPeak":true,"hasAvg":true,` +
		`"barTitles":3,"bareTitles":0,"titleHasOwnReq":true,"emptyState":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("usage chart=%s\nwant %s", out, want)
	}
}

// 「每日变化」日 K 线（蜡烛图）：每根=一天全体账号合计积分水位；悬停/点击看分账号明细。
// 纯函数 bhDailyAgg / bhDailyTipHtml / bhDailyFocusSummary + VM 渲染/几何/悬停/钉住/空态。
func TestAppJSDailyHeatmap(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; daily K-line test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function bhDailyAgg(');
const end = src.indexOf('function dayChangeOf(');
if (start < 0 || end < 0 || end <= start) throw new Error('daily K-line helpers not found');
function mkClassList() {
  const on = {};
  return {
    add: k => { on[k] = true; },
    remove: k => { delete on[k]; },
    contains: k => !!on[k],
    toggle: (k, v) => { if (v === undefined) { if (on[k]) delete on[k]; else on[k] = true; } else if (v) on[k] = true; else delete on[k]; },
  };
}
const focusHost = { textContent: '', classList: mkClassList() };
const tip = { innerHTML: '', style: {}, classList: mkClassList() };
const cross = { attrs: {}, setAttribute(k, v) { this.attrs[k] = String(v); }, getAttribute(k) { return this.attrs[k] == null ? null : this.attrs[k]; } };
const svg = { getBoundingClientRect: () => ({ left: 0, top: 0, width: 760, height: 200 }) };
const fakeGroups = {};
function groupFor(day) {
  if (!fakeGroups[day]) {
    fakeGroups[day] = {
      day,
      classList: mkClassList(),
      getAttribute: k => k === 'data-bh-k-day' ? day : null,
      parentNode: null,
    };
  }
  return fakeGroups[day];
}
const host = {
  innerHTML: '', clientWidth: 760,
  getBoundingClientRect: () => ({ left: 0, top: 0, width: 760, height: 200 }),
  querySelector: sel => {
    if (sel === 'svg') return svg;
    if (sel === '.bh-daytip') return tip;
    if (sel === '.bh-k-cross') return cross;
    const m = /data-bh-k-day="([^"]+)"/.exec(sel);
    if (m) return groupFor(m[1]);
    return null;
  },
};
const legendHost = { innerHTML: '' };
const nodes = { bhDaily: host, bhDailyLegend: legendHost, bhDailyFocus: focusHost };
const ctx = {
  Date, Number, String, Math, RegExp, isNaN, Set, Map, Array, Object, Infinity, JSON,
  document: { getElementById: id => nodes[id] || null },
  $: id => nodes[id] || null,
  esc: s => String(s == null ? '' : s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#39;'),
  fmtNum: v => { const n = Number(v) || 0; const neg = n < 0; const s = String(Math.abs(Math.round(n))).replace(/\B(?=(\d{3})+(?!\d))/g, ','); return (neg ? '-' : '') + s; },
  remarkText: (uid, name) => name,
  bhIsDead: s => !!(s && s.dead),
  bhColorOf: (uid, idx, dead) => dead ? 'var(--ink-3)' : 'var(--bh-' + (idx % 8) + ')',
  measureWidth: () => 760,
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.renderDailyBars=renderDailyBars; this.bhDailyAgg=bhDailyAgg; this.bhDailyTipHtml=bhDailyTipHtml; this.bhDailyFocusSummary=bhDailyFocusSummary;', ctx);

const series = [
  { uid: 'a', name: 'A账号', current: 1000, daily: [
    { day: '2024-01-22', first: 1000, last: 1100, change: 100, min: 990, max: 1120, n: 5, full: true, consumed: 10, gained: 20 },
    { day: '2024-01-23', first: 1100, last: 1050, change: -50, min: 1040, max: 1110, n: 4, full: true, consumed: 5, gained: 0 },
    { day: '2024-01-25', first: 1050, last: 1050, change: 0, min: 1050, max: 1050, n: 2, full: false, consumed: 0, gained: 1 },
  ] },
  { uid: 'b', name: 'B账号', dead: true, current: 500, daily: [
    { day: '2024-01-22', first: 500, last: 520, change: 20, min: 490, max: 530, n: 3, full: true, consumed: 2, gained: 3 },
    { day: '2024-01-23', first: 520, last: 510, change: -10, min: 500, max: 525, n: 2, full: true, consumed: 1, gained: 0 },
  ] },
];
const agg = ctx.bhDailyAgg(series);
const aggByDay = {};
agg.forEach(e => { aggByDay[e.day] = e; });
const e22 = aggByDay['2024-01-22'];
const e23 = aggByDay['2024-01-23'];
const e25 = aggByDay['2024-01-25'];
const aggOk = agg.length === 3 && !aggByDay['2024-01-24'] &&
  e22.open === 1500 && e22.high === 1650 && e22.low === 1480 && e22.close === 1620 &&
  e22.change === 120 && e22.consumed === 12 && e22.gained === 23 && e22.full === true &&
  e22.parts.length === 2 && e22.parts[0].value === 100 && e22.parts[1].value === 20 &&
  e22.parts[1].dead === true && e22.parts[1].current === 500 &&
  e23.open === 1620 && e23.close === 1560 && e23.change === -60 &&
  e25.open === 1050 && e25.close === 1050 && e25.change === 0 &&
  e25.full === false && e25.parts[0].full === false && e25.parts[1].value === null && e25.gained === 1;

const tip22 = ctx.bhDailyTipHtml(e22);
const tip25 = ctx.bhDailyTipHtml(e25);
const tipOk = tip22.includes('01-22 周一') && tip22.includes('合计净变化 +120') &&
  tip22.includes('开 1,500') && tip22.includes('高 1,650') &&
  tip22.includes('低 1,480') && tip22.includes('收 1,620') &&
  tip22.includes('消耗 12') && tip22.includes('到账 23') &&
  tip22.includes('A账号') && tip22.includes('+100') &&
  tip22.includes('B账号') && tip22.includes('+20') && tip22.includes('·已失效') &&
  tip22.includes('当前 1,000') && tip22.includes('当前 500');
const tip25Ok = tip25.includes('01-25 周四') && tip25.includes('合计净变化 0') &&
  tip25.includes('采样不完整') && tip25.includes('A账号') && tip25.includes('—') &&
  tip25.includes('当前 500');
const focusSummaryOk = ctx.bhDailyFocusSummary(e25).includes('收 1,050') &&
  ctx.bhDailyFocusSummary(e25).includes('净变化 0') && ctx.bhDailyFocusSummary(e25).includes('采样不完整');

ctx.renderDailyBars(series);
const html = host.innerHTML;
const legendHtml = legendHost.innerHTML;
const candles = [...html.matchAll(/<g class="([^"]*)" data-bh-k-day="([^"]+)"[^>]*aria-label="([^"]*)">([\s\S]*?)<\/g>/g)]
  .map(m => ({ cls: m[1], day: m[2], aria: m[3], inner: m[4] }));
const byDay = {};
candles.forEach(c => { byDay[c.day] = c; });
const c22 = byDay['2024-01-22'], c23 = byDay['2024-01-23'], c25 = byDay['2024-01-25'];
function wickOf(c) {
  const m = /class="bh-k-wick" x1="([^"]+)" y1="([^"]+)" x2="([^"]+)" y2="([^"]+)"/.exec(c.inner);
  if (!m) return null;
  return { x: Number(m[1]), y1: Number(m[2]), y2: Number(m[4]) };
}
function bodyOf(c) {
  const m = /class="bh-k-body" x="([^"]+)" y="([^"]+)" width="([^"]+)" height="([^"]+)" fill="([^"]+)"/.exec(c.inner);
  if (!m) return null;
  return { x: Number(m[1]), y: Number(m[2]), w: Number(m[3]), h: Number(m[4]), fill: m[5] };
}
const w22 = wickOf(c22 || { inner: '' }), b22 = bodyOf(c22 || { inner: '' });
const w23 = wickOf(c23 || { inner: '' }), b23 = bodyOf(c23 || { inner: '' });
const w25 = wickOf(c25 || { inner: '' });
const gapGeom = !!(w22 && w23 && w25) &&
  Math.abs((w25.x - w23.x) - 2 * (w23.x - w22.x)) < 0.2;
const geomOk = !!(b22 && w22 && b22.h >= 1 && b22.h > 10 &&
  w22.y1 < b22.y && w22.y2 > b22.y + b22.h &&
  b22.fill === 'var(--ok)' && b23 && b23.fill === 'var(--bad)' &&
  w22.y2 > w22.y1 && w23.y2 > w23.y1);
const beforeEmpty = {
  candleCount: candles.length,
  gapGeom,
  geomOk,
  doji: !!(c25 && /class="bh-k-body bh-k-doji"/.test(c25.inner) && !bodyOf(c25) &&
    c25.inner.includes('stroke="var(--ink-3)"')),
  partial: !!(c25 && c25.cls.includes('is-partial') && c25.inner.includes('bh-k-stripe') &&
    c25.inner.includes('url(#bhKPartial)')),
  ariaAll: candles.length > 0 && candles.every(c => c.aria.length > 0),
  ariaDetail: !!(c25 && c25.aria.includes('01-25 周四') && c25.aria.includes('开 1,050') &&
    c25.aria.includes('收 1,050') && c25.aria.includes('净变化 0') &&
    c25.aria.includes('采样不完整') && c25.aria.includes('A账号') && c25.aria.includes('B账号') &&
    c25.aria.includes('—')),
  noNativeTitle: !/\btitle=/.test(html),
  legend: legendHtml.includes('绿=收>开') && legendHtml.includes('红=收<开') &&
    legendHtml.includes('影线=日内高低') && legendHtml.includes('斜纹=采样不完整'),
  focusHint: focusHost.textContent === '鼠标移到蜡烛上查看当天各账号明细 · 点蜡烛钉住' &&
    !focusHost.classList.contains('is-pinned'),
};

host.onmousemove({ clientX: 142.25 });
const hoverGroup22 = groupFor('2024-01-22');
const hoverOk = tip.classList.contains('show') &&
  tip.innerHTML.includes('01-22 周一') && tip.innerHTML.includes('合计净变化 +120') &&
  tip.innerHTML.includes('开 1,500') && tip.innerHTML.includes('收 1,620') &&
  tip.innerHTML.includes('A账号') && tip.innerHTML.includes('+100') &&
  tip.innerHTML.includes('B账号') && tip.innerHTML.includes('当前 500') &&
  hoverGroup22.classList.contains('is-hover') &&
  cross.attrs.visibility === 'visible' && Math.abs(Number(cross.attrs.x1) - 142.25) < 0.06 &&
  !!(tip.style.left && tip.style.top);
host.onmouseleave();
const leaveHiddenOk = !tip.classList.contains('show') && !hoverGroup22.classList.contains('is-hover') &&
  cross.attrs.visibility === 'hidden';

const g23 = groupFor('2024-01-23');
host.onclick({ target: g23 });
const pinOk = g23.classList.contains('is-pinned') && tip.classList.contains('show') &&
  tip.innerHTML.includes('01-23 周二') && tip.innerHTML.includes('收 1,560') &&
  focusHost.textContent.includes('01-23 周二') && focusHost.textContent.includes('收 1,560') &&
  focusHost.textContent.includes('净变化 -60') && focusHost.classList.contains('is-pinned');
host.onmouseleave();
const pinnedLeaveOk = tip.classList.contains('show') && tip.innerHTML.includes('01-23 周二') &&
  tip.innerHTML.includes('A账号') && tip.innerHTML.includes('B账号') &&
  g23.classList.contains('is-pinned') && cross.attrs.visibility === 'hidden' &&
  focusHost.textContent.includes('01-23 周二');
host.onclick({ target: g23 });
const unpinOk = !g23.classList.contains('is-pinned') && !tip.classList.contains('show') &&
  focusHost.textContent === '鼠标移到蜡烛上查看当天各账号明细 · 点蜡烛钉住' &&
  !focusHost.classList.contains('is-pinned');
const g22 = groupFor('2024-01-22');
host.onclick({ target: g22 });
host.onclick({ target: { getAttribute: () => null } });
const blankUnpinOk = !g22.classList.contains('is-pinned') && !focusHost.classList.contains('is-pinned') &&
  !tip.classList.contains('show');

ctx.renderDailyBars([]);
const emptyState = host.innerHTML.includes('us-empty');
const emptyLegend = legendHost.innerHTML === '';
const emptyFocus = focusHost.textContent === '鼠标移到蜡烛上查看当天各账号明细 · 点蜡烛钉住';
process.stdout.write(JSON.stringify({
  aggOk, tipOk, tip25Ok, focusSummaryOk,
  candleCount: beforeEmpty.candleCount,
  gapGeom: beforeEmpty.gapGeom,
  geomOk: beforeEmpty.geomOk,
  doji: beforeEmpty.doji,
  partial: beforeEmpty.partial,
  ariaAll: beforeEmpty.ariaAll,
  ariaDetail: beforeEmpty.ariaDetail,
  noNativeTitle: beforeEmpty.noNativeTitle,
  legend: beforeEmpty.legend,
  focusHint: beforeEmpty.focusHint,
  hoverOk, leaveHiddenOk, pinOk, pinnedLeaveOk, unpinOk, blankUnpinOk,
  emptyState, emptyLegend, emptyFocus,
}));`
	f, err := os.CreateTemp(t.TempDir(), "daily-kline-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("daily K-line node test failed: %v\n%s", err, out)
	}
	const want = `{"aggOk":true,"tipOk":true,"tip25Ok":true,"focusSummaryOk":true,` +
		`"candleCount":3,"gapGeom":true,"geomOk":true,"doji":true,"partial":true,` +
		`"ariaAll":true,"ariaDetail":true,"noNativeTitle":true,"legend":true,"focusHint":true,` +
		`"hoverOk":true,"leaveHiddenOk":true,"pinOk":true,"pinnedLeaveOk":true,` +
		`"unpinOk":true,"blankUnpinOk":true,"emptyState":true,"emptyLegend":true,"emptyFocus":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("daily K-line=%s\nwant %s", out, want)
	}
}

// 折线/时序图公共悬停：按真实 x 最近点（非等距索引）、tooltip .show 切换、
// 竖向准线可见性、以及 TTFT 真实图表 tipHtml 的内容。
func TestAppJSChartHoverTooltip(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; chart hover test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const escStart = src.indexOf('function esc(');
const escEnd = src.indexOf('function ago(');
const fmtStart = src.indexOf('function fmtTok(');
const fmtEnd = src.indexOf('function usStat(');
const start = src.indexOf('function parsePointTime(');
const end = src.indexOf('function fmtTokTip(');
if ([escStart, escEnd, fmtStart, fmtEnd, start, end].some(v => v < 0)) {
  throw new Error('chart hover helpers not found');
}
function mkClassList() {
  const on = {};
  return {
    add: k => { on[k] = true; },
    remove: k => { delete on[k]; },
    contains: k => !!on[k],
    toggle: (k, v) => { if (v === undefined) { if (on[k]) delete on[k]; else on[k] = true; } else if (v) on[k] = true; else delete on[k]; },
  };
}
const guide = {
  attrs: {},
  setAttribute(k, v) { this.attrs[k] = String(v); },
  getAttribute(k) { return this.attrs[k] == null ? null : this.attrs[k]; },
};
const tooltip = { classList: mkClassList(), style: {}, innerHTML: '', className: '' };
const rect = { left: 0, top: 0, width: 1200, height: 240 };
const svg = { getBoundingClientRect: () => rect };
const parent = {
  querySelector: sel => sel === '.chart-tooltip' ? tooltip : null,
  getBoundingClientRect: () => ({ left: 0, top: 0, width: 1200, height: 300 }),
};
const host = {
  innerHTML: '', textContent: '',
  parentElement: parent,
  querySelector: sel => sel === 'svg' ? svg : (sel === '.hoverline' ? guide : null),
  getBoundingClientRect: () => rect,
};
const note = { textContent: '' };
const ctx = {
  Date, Number, String, Math, RegExp, isNaN, Set, Map, Array, Object, Infinity, JSON, parseFloat,
  document: {
    getElementById: id => id === 'usTtftChart' ? host : note,
    createElement: () => ({ className: '', classList: mkClassList(), style: {}, innerHTML: '' }),
  },
  $: id => id === 'usTtftChart' ? host : note,
  smoothPath: pts => 'M' + pts.map(p => p.x + ',' + p.y).join(' '),
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(escStart, escEnd) + src.slice(fmtStart, fmtEnd) +
  src.slice(start, end) +
  '\nthis.chartNearestX=chartNearestX; this.chartHoverBind=chartHoverBind; this.renderUsageTtftChart=renderUsageTtftChart;', ctx);
const nearest = ctx.chartNearestX([10, 500, 520, 1190], 480);
const meta = {
  W: 1200, H: 240, xs: [10, 500, 1190], guideY: [20, 200],
  pointY: i => 100 - i * 10,
  tipHtml: i => '<div class="tt-time">T' + i + '</div><div class="tt-row">V' + i + '</div>',
};
ctx.chartHoverBind(host, meta);
host.onmousemove({ clientX: 500 });
const afterMove = {
  show: tooltip.classList.contains('show'),
  tip: tooltip.innerHTML.includes('T1') && tooltip.innerHTML.includes('V1'),
  guideVis: guide.attrs.visibility === 'visible',
  guideX: guide.attrs.x1,
  guideY1: guide.attrs.y1,
  left: tooltip.style.left,
  top: tooltip.style.top,
};
host.onmouseleave();
const afterLeave = {
  showRemoved: !tooltip.classList.contains('show'),
  guideHidden: guide.attrs.visibility === 'hidden',
};
ctx.renderUsageTtftChart([
  { t: '2026-09-30T09', scope: 'hour', avg_ttfb_ms: 1200, requests: 7 },
  { t: '2026-09-30T10', scope: 'hour', avg_ttfb_ms: 350, requests: 3 },
]);
const realMeta = host._chartHover;
const tip0 = realMeta.tipHtml(0);
const tip1 = realMeta.tipHtml(1);
host.onmousemove({ clientX: 58 });
const realHover = tooltip.innerHTML;
process.stdout.write(JSON.stringify({
  nearest,
  show: afterMove.show,
  tip: afterMove.tip,
  guideVis: afterMove.guideVis,
  guideX: afterMove.guideX,
  guideY1: afterMove.guideY1,
  left: afterMove.left,
  top: afterMove.top,
  showRemoved: afterLeave.showRemoved,
  guideHidden: afterLeave.guideHidden,
  hoverlineRendered: host.innerHTML.includes('class="hoverline"'),
  hasMeta: !!realMeta && realMeta.W === 1200 && realMeta.xs.length === 2,
  ttftTip0: tip0.includes('2026-09-30T09') && tip0.includes('1.20s') && tip0.includes('7 次'),
  ttftTip1: tip1.includes('2026-09-30T10') && tip1.includes('350ms') && tip1.includes('3 次'),
  realHover: realHover.includes('1.20s') && realHover.includes('7 次') && tooltip.classList.contains('show'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "chart-hover-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("chart hover node test failed: %v\n%s", err, out)
	}
	const want = `{"nearest":1,"show":true,"tip":true,"guideVis":true,"guideX":"500.0","guideY1":"20",` +
		`"left":"500px","top":"90px","showRemoved":true,"guideHidden":true,"hoverlineRendered":true,` +
		`"hasMeta":true,"ttftTip0":true,"ttftTip1":true,"realHover":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("chart hover=%s\nwant %s", out, want)
	}
}

// TestAppJSChartHoverTooltipClamp 公共 tooltip 定位 clamp（所有折线图共用 chartHoverMove）：
// 用实测 offsetWidth/offsetHeight 代替写死的 40px 半宽，左右/顶部不越过父容器（pad=8）；
// offsetWidth=0（VM/无布局）时回退旧 40px 行为。
func TestAppJSChartHoverTooltipClamp(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; chart hover clamp test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const escStart = src.indexOf('function esc(');
const escEnd = src.indexOf('function ago(');
const start = src.indexOf('function parsePointTime(');
const end = src.indexOf('function fmtTokTip(');
if ([escStart, escEnd, start, end].some(v => v < 0)) throw new Error('chart hover helpers not found');
function mkClassList() {
  const on = {};
  return {
    add: k => { on[k] = true; },
    remove: k => { delete on[k]; },
    contains: k => !!on[k],
    toggle: (k, v) => { if (v === undefined) { if (on[k]) delete on[k]; else on[k] = true; } else if (v) on[k] = true; else delete on[k]; },
  };
}
const guide = { attrs: {}, setAttribute(k, v) { this.attrs[k] = String(v); }, getAttribute(k) { return this.attrs[k] == null ? null : this.attrs[k]; } };
const tooltip = { classList: mkClassList(), style: {}, innerHTML: '', className: '', offsetWidth: 0, offsetHeight: 0 };
let parentWidth = 400;
const rect = { left: 0, top: 0, width: 400, height: 240 };
const svg = { getBoundingClientRect: () => rect };
const parent = {
  querySelector: sel => sel === '.chart-tooltip' ? tooltip : null,
  getBoundingClientRect: () => ({ left: 0, top: 0, width: parentWidth, height: 300 }),
};
const host = {
  innerHTML: '', textContent: '', parentElement: parent,
  querySelector: sel => sel === 'svg' ? svg : (sel === '.hoverline' ? guide : null),
};
const ctx = { Date, Number, String, Math, RegExp, isNaN, Set, Map, Array, Object, Infinity, JSON, parseFloat, $: () => host };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(escStart, escEnd) + src.slice(start, end) +
  '\nthis.chartHoverBind=chartHoverBind;', ctx);
const meta = {
  W: 1200, H: 240, xs: [100, 600, 1100], guideY: [20, 200],
  pointY: i => [30, 120, 200][i],
  tipHtml: i => '<div class="tt-time">T' + i + '</div>',
};
ctx.chartHoverBind(host, meta);
const probe = clientX => {
  host.onmousemove({ clientX: clientX });
  return { left: parseFloat(tooltip.style.left), top: parseFloat(tooltip.style.top) };
};
const out = {};
// offsetWidth=0：回退旧 40px clamp（左缘 40 / 右缘 min(360, left0)）。
tooltip.offsetWidth = 0; tooltip.offsetHeight = 0; parentWidth = 400;
out.legacyRight = probe(1100);
out.legacyLeft = probe(100);
// 实测 260×90，父容器 400：右缘 clamp 到 400-130-8=262；左缘 clamp 到 130+8=138。
tooltip.offsetWidth = 260; tooltip.offsetHeight = 90; parentWidth = 400;
out.rightClamp = probe(1100);
out.leftClamp = probe(100);
// 比容器还宽（parent 200 < 260+16）：居中。
parentWidth = 200;
out.tooWide = probe(1100);
console.log(JSON.stringify(out));`
	f, err := os.CreateTemp(t.TempDir(), "chart-hover-clamp-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("chart hover clamp node test failed: %v\n%s", err, out)
	}
	type pt struct {
		Left float64 `json:"left"`
		Top  float64 `json:"top"`
	}
	var got struct {
		LegacyRight pt `json:"legacyRight"`
		LegacyLeft  pt `json:"legacyLeft"`
		RightClamp  pt `json:"rightClamp"`
		LeftClamp   pt `json:"leftClamp"`
		TooWide     pt `json:"tooWide"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("解析 node 输出失败: %v\n%s", err, out)
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-6 }
	// offsetWidth=0：旧行为不变（右缘 360、左缘 40，顶部不过 40 限制）。
	if !near(got.LegacyRight.Left, 360) || !near(got.LegacyLeft.Left, 40) || !near(got.LegacyRight.Top, 200) {
		t.Fatalf("offsetWidth=0 应回退旧 40px 行为: %+v", got)
	}
	// 右缘：left = pr.width - ttW/2 - pad = 262，右边缘 ≤ 父宽 - pad。
	if !near(got.RightClamp.Left, 262) || got.RightClamp.Left+130 > 400-8+1e-6 {
		t.Fatalf("右缘 clamp 不对: %+v（期望 left=262，右边缘≤392）", got.RightClamp)
	}
	// 左缘：left = ttW/2 + pad = 138；低数据点顶部被下压到 ttH+10+pad = 108。
	if !near(got.LeftClamp.Left, 138) || got.LeftClamp.Left-130 < 8-1e-6 {
		t.Fatalf("左缘 clamp 不对: %+v（期望 left=138，左边缘≥8）", got.LeftClamp)
	}
	if got.LeftClamp.Top < 90+10+8-1e-6 || !near(got.LeftClamp.Top, 108) {
		t.Fatalf("顶部应下压到 ≥ ttH+10+pad=108: %+v", got.LeftClamp)
	}
	// tooltip 比容器（200）还宽：居中 left=100。
	if !near(got.TooWide.Left, 100) {
		t.Fatalf("tooltip 比容器宽时应居中 left=100: %+v", got.TooWide)
	}
}

// 时间范围控件：预设 → 查询参数的映射。要点：
//   - 「今天」必须发浏览器本地时区的 00:00（服务端时区未必一致），且不带 to；
//   - 滚动预设 rolling=true 发 hours（服务端整点对齐），rolling=false 折算成 from；
//   - 「全部历史」两者都不发；「自定义」发用户挑的 from/to。
func TestAppJSTimeRangeQuery(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; time range test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const TRANGE_PRESETS');
const end = src.indexOf('function rateLimitMeta');
if (start < 0 || end < 0 || end < start) throw new Error('trange helpers not found');
const host = { innerHTML: '' };
const ctx = {
  Date, Number, String, Math, Map, Array, Object, isNaN, URLSearchParams,
  document: { getElementById: () => host },
  $: () => host,
  esc: s => String(s == null ? '' : s),
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.trangeState=trangeState; this.trangeQuery=trangeQuery; this.trangeLabel=trangeLabel; this.trangeMidnight=trangeMidnight;', ctx);
const q = (preset, rolling) => {
  ctx.trangeState('t').preset = preset;
  return ctx.trangeQuery('t', rolling).toString();
};
const secOf = d => String(Math.floor(d.getTime() / 1000));
const approx = (qs, wantSec) => {
  const m = /(?:^|&)from=(\d+)/.exec(qs);
  return m && Math.abs(Number(m[1]) - wantSec) < 120;
};
const now = Date.now();
const todayQ = q('today', true);
process.stdout.write(JSON.stringify({
  todayIsMidnight: todayQ === 'from=' + secOf(ctx.trangeMidnight()),
  todayNoTo: !/to=/.test(todayQ),
  rolling24: q('24', true),
  rolling72: q('72', true),
  rolling0: q('0', true),
  log24From: approx(q('24', false), Math.floor((now - 24 * 3600e3) / 1000)),
  log24HasHours: /hours=/.test(q('24', false)),
  log7dFrom: approx(q('168', false), Math.floor((now - 168 * 3600e3) / 1000)),
  custom: (function () {
    const st = ctx.trangeState('t');
    st.preset = 'custom';
    st.from = new Date(2026, 8, 30, 9, 0, 0);
    st.to = new Date(2026, 8, 30, 18, 30, 0);
    return ctx.trangeQuery('t', true).toString();
  })(),
  labelCustom: ctx.trangeLabel('t'),
  labelToday: (function () { ctx.trangeState('t').preset = 'today'; return ctx.trangeLabel('t'); })(),
}));`
	f, err := os.CreateTemp(t.TempDir(), "trange-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("time range node test failed: %v\n%s", err, out)
	}
	local := func(h, m int) string {
		return strconv.FormatInt(time.Date(2026, 9, 30, h, m, 0, 0, time.Local).Unix(), 10)
	}
	// rolling0 曾期望空串——那正是 issue #121：服务端「不给参数」默认 72 小时，空查询让
	// 「全部历史」退化成「近 3 天」。用量侧必须显式发 hours=0（归档侧仍空查询，见下条）。
	want := `{"todayIsMidnight":true,"todayNoTo":true,` +
		`"rolling24":"hours=24","rolling72":"hours=72","rolling0":"hours=0",` +
		`"log24From":true,"log24HasHours":false,"log7dFrom":true,` +
		`"custom":"from=` + local(9, 0) + `&to=` + local(18, 30) + `",` +
		`"labelCustom":"9-30 09:00 → 9-30 18:30","labelToday":"今天"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("time range=%s\nwant %s", out, want)
	}
}

// 同到期时间按面额降序；其余未用完包与零/负余额包分别聚合。
func TestAppJSDetailGroups(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; detail groups test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const PK_DEFAULT_DETAIL_LIMIT');
const end = src.indexOf('function renderPackages');
if (start < 0 || end < 0) throw new Error('detail group functions not found');
const ctx = { Date, Math, Number, String, Map, Array, Object, isFinite };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.pkDetailGroups = pkDetailGroups; this.pkDetailLimit = pkDetailLimit;', ctx);
const input = [
  { id: 'small-late', size: 100, remain: 1, expires_at: 400 },
  { id: 'zero-early-b', size: 200, remain: 0, expires_at: 200 },
  { id: 'small-early', size: 100, remain: 2, expires_at: 200 },
  { id: 'large-unknown', size: 300, remain: 3, end_time: '' },
  { id: 'zero-early-a', size: 200, remain: -1, expires_at: 200 },
  { id: 'small-unknown', size: 100, remain: 1, end_time: '' },
  { id: 'large-early', size: 300, remain: 4, expires_at: 200 },
  { id: 'zero-late', size: 300, remain: 0, expires_at: 300 },
];
const before = input.map(p => p.id).join(',');
const out = ctx.pkDetailGroups(input, 2);
process.stdout.write(JSON.stringify({
  visible: out.visible.map(p => p.id),
  rest: out.rest.map(p => p.id),
  used: out.used.map(p => p.id),
  restSize: out.restSize,
  restRemain: out.restRemain,
  usedSize: out.usedSize,
  defaultLimit: ctx.pkDetailLimit({}),
  configuredLimit: ctx.pkDetailLimit({ panel: { package_detail_limit: 7 } }),
  unchanged: input.map(p => p.id).join(',') === before,
}));`
	f, err := os.CreateTemp(t.TempDir(), "detail-groups-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("detail groups node test failed: %v\n%s", err, out)
	}
	const want = `{"visible":["large-early","small-early"],"rest":["small-late","large-unknown","small-unknown"],"used":["zero-early-b","zero-early-a","zero-late"],"restSize":500,"restRemain":5,"usedSize":700,"defaultLimit":5,"configuredLimit":7,"unchanged":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("detail groups=%s want %s", out, want)
	}
}

// 到期矩阵分桶：精确剩余天数聚合、账号内按总余额钳制、无到期批次不进入图表，
// 已到期记 0 天；隐藏账号会同时从行合计与账号里剔除。
func TestAppJSPkExpiryBuckets(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry buckets test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const PK_ACCOUNT_COLORS');
const end = src.indexOf('function pkBucketLabel');
if (start < 0 || end < 0) throw new Error('expiry bucket functions not found');
const ctx = { Date, Math, Number, String, Map, Array, Object, Set, isFinite, prefGet: () => '' };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.pkExpiryBuckets = pkExpiryBuckets; this.pkAccountColorMap = pkAccountColorMap;', ctx);
const day = 86400000, now = 1000000000000;
const list = [
  { uid: 'a', remain: 100, packages: [
    { name: 'soon-a', remain: 30, expires_at: now + day },
    { name: 'later', remain: 70, expires_at: now + 7 * day },
  ] },
  { uid: 'b', remain: 55, packages: [
    { name: 'expired-b', remain: 10, expires_at: now - day },
    { name: 'soon-b', remain: 20, expires_at: now + day },
    { name: 'unknown', remain: 5, end_time: '' },
  ] },
  { uid: 'err', error: 'offline' },
];
const out = ctx.pkExpiryBuckets(list, now, null);
const hid = ctx.pkExpiryBuckets(list, now, new Set(['b']));
process.stdout.write(JSON.stringify({
  rows: out.rows.map(r => ({ days: r.days, credits: r.credits })),
  total: out.total,
  unavailable: out.unavailable,
  accounts: out.accounts.map(a => ({ uid: a.uid, total: a.total, cum: a.cumByRow })),
  hidden: {
    rows: hid.rows.map(r => ({ days: r.days, credits: r.credits })),
    total: hid.total,
    n: hid.accounts.length,
  },
  colorA: ctx.pkAccountColorMap([{ uid: 'b' }, { uid: 'a' }]).get('a'),
  colorB: ctx.pkAccountColorMap([{ uid: 'a' }, { uid: 'b' }]).get('b'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "expiry-buckets-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry buckets node test failed: %v\n%s", err, out)
	}
	const want = `{"rows":[{"days":0,"credits":10},{"days":1,"credits":50},{"days":7,"credits":70}],"total":130,"unavailable":1,"accounts":[{"uid":"a","total":100,"cum":[0,30,100]},{"uid":"b","total":30,"cum":[10,30,30]}],"hidden":{"rows":[{"days":1,"credits":30},{"days":7,"credits":70}],"total":100,"n":1},"colorA":"#4f8cff","colorB":"#25b08b"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("expiry buckets=%s want %s", strings.TrimSpace(string(out)), want)
	}
}

// 到期矩阵渲染：账号 × 剩余天数矩阵、0 列标「已到期」、合计/累计行、批次提示、
// 图例筛除可恢复、域筛选只统计命中账号。旧色条 <details> 实现已整体替换。
func TestAppJSRenderExpiryMatrix(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry matrix test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const PK_ACCOUNT_COLORS');
const end = src.indexOf('/* 到期提醒快照');
if (start < 0 || end < 0) throw new Error('expiry matrix functions not found');
const hosts = { pkExpiry: { innerHTML: '', querySelectorAll: () => [] }, pkExpiryRealm: { innerHTML: '' } };
const store = {};
const ctx = {
  Date, Math, Number, String, Map, Array, Object, Set, JSON, isFinite,
  $: id => hosts[id] || null,
  esc: s => String(s),
  fmtTok: n => String(n),
  remarkName: (uid, html) => html,
  remarkText: (uid, name) => name,
  realmOf: s => ((s && s.realm) === 'cn' || (s && s.realm) === 'global') ? s.realm : 'other',
  prefGet: k => store[k] || '',
  prefSet: (k, v) => { if (v) store[k] = v; else delete store[k]; },
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.renderExpiryMatrix = renderExpiryMatrix; this.pkHiddenUids = pkHiddenUids;', ctx);
const day = 86400000, now = 1000000000000;
const accts = [
  { uid: 'a', nickname: 'acct-a', realm: 'cn', remain: 100, packages: [
    { name: 'soon-a', remain: 30, expires_at: now + day },
    { name: 'later', remain: 70, expires_at: now + 7 * day },
  ] },
  { uid: 'b', nickname: 'acct-b', realm: 'global', remain: 55, packages: [
    { name: 'expired-b', remain: 10, expires_at: now - day },
    { name: 'soon-b', remain: 20, expires_at: now + day },
  ] },
];
ctx.renderExpiryMatrix(accts, now);
const all = hosts.pkExpiry.innerHTML;
ctx.pkHiddenUids.add('b');
ctx.renderExpiryMatrix(accts, now);
const filtered = hosts.pkExpiry.innerHTML;
ctx.pkHiddenUids.clear();
store.pkExpiryRealm = 'cn';
ctx.renderExpiryMatrix(accts, now);
const cn = hosts.pkExpiry.innerHTML;
process.stdout.write(JSON.stringify({
  table: (all.match(/<table class="pk-mx">/g) || []).length,
  headers: ['<th>已到期</th>', '<th>1</th>', '<th>7</th>'].filter(s => all.includes(s)).length,
  rows: (all.match(/<tr data-uid="/g) || []).length,
  footRows: (all.match(/class="mx-cum"/g) || []).length,
  totals: ['>130<', '>100<', '>30<', '>60<'].filter(s => all.includes(s)).length,
  tip: all.includes('data-tip-list=') && all.includes('expired-b') && all.includes('soon-b'),
  legend: (all.match(/data-lg-uid="/g) || []).length,
  pills: ['7 天内到期', '30 天内到期', '合计积分'].filter(s => all.includes(s)).length,
  realmBtns: hosts.pkExpiryRealm.innerHTML.includes('data-realm="all"') &&
    hosts.pkExpiryRealm.innerHTML.includes('国内 1') &&
    hosts.pkExpiryRealm.innerHTML.includes('国外 1'),
  hiddenTotal: filtered.includes('>100<') && !filtered.includes('<tr data-uid="b">') &&
    filtered.includes('显示全部（已筛 1）') && filtered.includes('data-lg-uid="b"'),
  cnOnly: cn.includes('<tr data-uid="a">') && !cn.includes('<tr data-uid="b">') && cn.includes('>100<'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "expiry-matrix-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry matrix node test failed: %v\n%s", err, out)
	}
	const want = `{"table":1,"headers":3,"rows":2,"footRows":1,"totals":4,"tip":true,"legend":2,"pills":3,"realmBtns":true,"hiddenTotal":true,"cnOnly":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("expiry matrix=%s want %s", strings.TrimSpace(string(out)), want)
	}
}

func TestLogoutWired(t *testing.T) {
	p := newTestPanel()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/", nil))
	if !strings.Contains(rec.Body.String(), `id="btnLogout"`) {
		t.Error(`index.html 缺少登出按钮 id="btnLogout"`)
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	if !strings.Contains(src, "$('btnLogout')") {
		t.Error("app.js 未绑定 $('btnLogout')：按钮点了不会有反应")
	}
	if !strings.Contains(src, "localStorage.removeItem(LS_KEY)") {
		t.Error("登出必须清掉本地密钥（LS_KEY），否则刷新后仍免密进入面板")
	}
}

// 积分扣除维度的格式必须稳定，且缺样本/缺匹配 Token 时不能伪造比例。

func TestQrowShowsCodeAndTitle(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	harness := `const fs = require('fs');
const src = fs.readFileSync(process.argv[2], 'utf8');
function extractFn(name) {
  const sig = 'function ' + name + '(';
  const start = src.indexOf(sig);
  if (start < 0) throw new Error('missing ' + name);
  let i = src.indexOf('{', start);
  let depth = 0, inStr = '';
  for (; i < src.length; i++) {
    const c = src[i];
    if (inStr) {
      if (c === '\\') { i++; continue; }
      if (c === inStr) inStr = '';
      continue;
    }
    if (c === '"' || c === "'" || c === String.fromCharCode(96)) { inStr = c; continue; }
    if (c === '{') depth++;
    else if (c === '}') { depth--; if (depth === 0) return src.slice(start, i + 1); }
  }
  throw new Error('unclosed ' + name);
}
const GROWTH_TITLES = {};
const ST_WORDS = { done: '完成', scan: '待执行' };
function esc(s) { return String(s == null ? '' : s); }
eval(extractFn('taskProgressLabel'));
eval(extractFn('qrowHTML'));
eval(extractFn('groupsFromQueue'));
const groups = groupsFromQueue([{ uid: 'u', nickname: 'n', kind: 'growth', code: 'Sequential_Tasks_4', title: '创建 1 个定时任务', status: 'done', message: 'm' }]);
const html = qrowHTML(groups[0].rows[0]);
const name = html.split('class="t">')[1].split('<')[0];
if (!html.includes('>Sequential_Tasks_4<') || name !== '创建 1 个定时任务') {
  console.log('FAIL', name, html);
  process.exit(1);
}
const bare = qrowHTML({ code: 'black_cat', status: 'done' });
const bareName = bare.split('class="t">')[1].split('<')[0];
if (bareName !== 'black_cat') {
  console.log('FAIL fallback', bareName);
  process.exit(1);
}
console.log('OK');
`
	hf, err := os.CreateTemp(t.TempDir(), "qrow-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hf.WriteString(harness); err != nil {
		t.Fatal(err)
	}
	hf.Close()
	cmd := exec.Command(node, hf.Name(), "app.js")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("qrow title check: %v\n%s", err, out)
	}
}

// TestIndexHTMLConfigInputsUnique 表单里每个 name 只能出现一次。
//
// 为什么需要：配置表单是「按 name 取值」的（collectConfig 遍历 CFG_MAP → elements[name]），
// 同名输入框会静默互相覆盖（DOM 里靠后的赢），页面上看着像两个独立选项、实际只生效一个——
// 本仓库已经犯过两次（成长任务队列整行被重复插入）。这里把它挡在 CI。

func TestIndexHTMLConfigInputsUnique(t *testing.T) {
	p := newTestPanel()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/", nil))
	body := rec.Body.String()

	re := regexp.MustCompile(`<input[^>]*>`)
	nameRe := regexp.MustCompile(`\sname="([^"]+)"`)
	typeRe := regexp.MustCompile(`\stype="([^"]+)"`)
	seen := map[string]int{}
	for _, tag := range re.FindAllString(body, -1) {
		nm, ty := nameRe.FindStringSubmatch(tag), typeRe.FindStringSubmatch(tag)
		// radio 组靠同名互斥，重复是正确写法；其余同名会互相覆盖。
		if nm == nil || (ty != nil && ty[1] == "radio") {
			continue
		}
		seen[nm[1]]++
	}
	if len(seen) == 0 {
		t.Fatal("no named inputs found in index.html")
	}
	for name, n := range seen {
		if n > 1 {
			t.Errorf("input name=%q 出现 %d 次（同名会互相覆盖，只保留一个）", name, n)
		}
	}
}

// TestAppJSRealmCreditsSummary 首页按国内版 / 国际版分别汇总当前可用积分与 7 日内到期总量，无到期时显示「7日内到期 0」。
// 已禁用账号不可消耗、余额刷新跳过，其冻结到期桶不计入顶部汇总（与到期提醒表同口径）；暂停号仍计入。
func TestAppJSRealmCreditsSummary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; realm credits summary test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function summarizeRealmCredits(');
const e = src.indexOf("$('accBody').addEventListener('click'");
assert.ok(s >= 0 && e > s, 'summarizeRealmCredits block not found');
const els = {};
const $ = id => (els[id] = els[id] || { textContent: '', className: '', style: {} });
const ctx = { Date, Number, Math, String, Array, Object, isFinite, $ };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(s, e) + '\nthis.sum=summarizeRealmCredits;this.fmt=formatRealmCreditVal;this.exp=formatRealmExpiry;this.tile=renderRealmCreditTile;', ctx);

const nowMs = Date.parse('2026-12-05T12:00:00+08:00');
const mixed = ctx.sum([
  { realm: 'cn', credits: 1200, credits_total: 3000, credits_expiry_buckets: [{ date: '2026-12-06', remain: 30 }, { date: '2026-12-10', remain: 40 }, { date: '2026-12-25', remain: 500 }] },
  { realm: 'cn', credits: 300, credits_total: 1000, credits_expiry_buckets: [{ date: '2026-12-06', remain: 20 }] },
  { realm: 'global', credits: 500, credits_total: 1000, credits_earliest_expiry: '2026-12-18T10:00:00+08:00', credits_earliest_remaining: 150 },
  { realm: 'cn', credits: 0, credits_total: -1 },
], nowMs);
assert.equal(mixed.cn.count, 3);
assert.equal(mixed.cn.rem, 1500);
assert.equal(mixed.cn.unlimited, 1);
assert.equal(mixed.cn.exp7, 90);
assert.equal(mixed.cn.earliestDate, '2026-12-06');
assert.equal(mixed.cn.earliestDays, 1);
assert.equal(mixed.cn.earliestAmt, 50);

assert.equal(mixed.global.count, 1);
assert.equal(mixed.global.rem, 500);
assert.equal(mixed.global.exp7, 0);

assert.equal(mixed.total.rem, 2000);
assert.equal(mixed.total.exp7, 90);

ctx.tile('cnV', 'cnM', 'cnE', mixed.cn);
assert.equal(els.cnV.textContent, '1,500 · 含不限量');
assert.ok(!els.cnV.textContent.includes('/'), 'should not show historical credits_total');
assert.ok(els.cnM.textContent.includes('3 账号') && els.cnM.textContent.includes('含 1 不限量'));
assert.equal(els.cnE.textContent, '7日内到期 90（明日 50）');
assert.equal(els.cnE.className, 'rexp warn');

// 单日到期（7 日后 12-12）应明确写「到期」而不是裸写「7日后」
const singleDay = ctx.sum([{ realm: 'cn', credits: 100, credits_expiry_buckets: [{ date: '2026-12-12', remain: 31 }] }], nowMs);
ctx.tile('sdV', 'sdM', 'sdE', singleDay.cn);
assert.equal(els.sdE.textContent, '7日内到期 31（12-12 到期）');
assert.equal(els.sdE.className, 'rexp warn');

// 7 日内无到期时固定显示「7日内到期 0」
ctx.tile('glV', 'glM', 'glE', mixed.global);
assert.equal(els.glV.textContent, '500');
assert.equal(els.glE.textContent, '7日内到期 0');
assert.equal(els.glE.className, 'rexp');

// 已禁用账号（含冻结到期桶/余额/不限量标记）不进入顶部汇总；已暂停账号照常计入。
const filtered = ctx.sum([
  { realm: 'cn', credits: 100, credits_expiry_buckets: [{ date: '2026-12-06', remain: 10 }] },
  { realm: 'cn', paused: true, credits: 50, credits_expiry_buckets: [{ date: '2026-12-06', remain: 5 }] },
  { realm: 'cn', disabled: true, credits: 999, credits_total: -1, credits_expiry_buckets: [{ date: '2026-12-05', remain: 322 }] },
], nowMs);
assert.equal(filtered.cn.count, 2);
assert.equal(filtered.cn.rem, 150);
assert.equal(filtered.cn.unlimited, 0);
assert.equal(filtered.cn.exp7, 15);
assert.equal(filtered.cn.earliestDate, '2026-12-06');
assert.equal(filtered.cn.earliestAmt, 15);
assert.equal(filtered.total.exp7, 15);

const empty = ctx.sum([], nowMs);
assert.equal(ctx.fmt(empty.total, true), '0');
assert.equal(ctx.fmt(empty.global, false), '—');
ctx.tile('emV', 'emM', 'emE', empty.global);
assert.equal(els.emE.textContent, '暂无账号');
console.log('OK');`
	f, err := os.CreateTemp(t.TempDir(), "realmcred-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput(); err != nil {
		t.Fatalf("realm credits summary test failed: %v\n%s", err, out)
	}
}

// TestAppJSAccountCreditsNoProgressBar 账号池积分列只展示当前积分数字，不渲染进度条。
func TestAppJSAccountCreditsNoProgressBar(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; account credits bar test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function renderAccounts(list) {');
const e = src.indexOf('// renderModelLocks');
assert.ok(s >= 0 && e > s, 'renderAccounts block not found');
const els = {};
const el = k => (els[k] = els[k] || { textContent: '', value: '', innerHTML: '', querySelectorAll: () => [] });
const stubs = {
  document: { activeElement: null },
  lastAccountsList: [], accRealmFilter: 'all',
  accGroupFilter: '', lastVisibleAccounts: [], syncGroupFilter: () => {}, syncStateFilter: () => {}, ACC_STATES: [], accStateFilter: '',
  accStateOf: s => (s.auth_state || ''),
  accSel: new Set(), syncAccSelBar: () => {},
  esc: x => String(x == null ? '' : x),
  remarkName: (uid, name) => name,
  rateLimitRowsHtml: () => '',
  disabledKind: () => null, disabledAge: () => '',
  ago: () => '刚刚', dur: () => '12m',
  formatTokenCount: () => '0', formatLatency: () => '-', formatRate: () => '-',
  accountProxyHTML: () => '',
  $: el,
  wCell: () => '<td></td>',
  inFlightCell: s => '<td>' + (s.in_flight || 0) + '</td>',
  setHTML: (node, html) => { node.innerHTML = html; },
};
vm.createContext(stubs);
vm.runInContext('let lastAccountsList = []; let accRealmFilter = "all";\n' + src.slice(s, e) + '\nthis.render = renderAccounts;', stubs);
stubs.render([{ uid: 'u1', nickname: 'N1', realm: 'cn', credits: 1234, credits_total: 5000, success_count: 1, err_total: 0, in_flight: 0 }]);
const html = el('accBody').innerHTML;
assert.ok(html.includes('<td class="cred"') && html.includes('<div class="n">1,234</div>'), 'expected formatted credits without total');
assert.ok(!html.includes('class="bar"'), 'credits cell must not render progress bar');
console.log('OK');`
	f, err := os.CreateTemp(t.TempDir(), "acccred-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput(); err != nil {
		t.Fatalf("account credits bar test failed: %v\n%s", err, out)
	}
}

// TestIndexHTMLIdsUnique 防止重复拼接弹窗/视图导致 DOM 出现同名 id（如曾重复两份 #remarkVeil / #vcVeil）。
func TestIndexHTMLIdsUnique(t *testing.T) {
	raw, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`\sid="([A-Za-z0-9_-]+)"`)
	seen := map[string]int{}
	for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
		seen[m[1]]++
	}
	if len(seen) == 0 {
		t.Fatal("未从 index.html 扫到任何 id")
	}
	for id, n := range seen {
		if n > 1 {
			t.Errorf("index.html 中 id=%q 出现 %d 次（必须唯一）", id, n)
		}
	}
}

// TestAppJSAccountProxyHiddenWhenEmpty 代理池为空且账号为默认随机时，不渲染多余的代理下拉框。
func TestAppJSAccountProxyHiddenWhenEmpty(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; account proxy test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('const PROXY_STATES');
const e = src.indexOf('function populateProxySelect(');
assert.ok(s >= 0 && e > s, 'accountProxyHTML block not found');
const ctx = { Array, esc: x => String(x == null ? '' : x), proxyData: null };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(s, e) + '\nthis.accountProxyHTML=accountProxyHTML;', ctx);
ctx.proxyData = { proxies: [], bindings: {} };
assert.equal(ctx.accountProxyHTML('u1'), '', 'empty proxies should hide random dropdown');
ctx.proxyData = { proxies: [], bindings: { u1: { mode: 'direct' } } };
assert.ok(ctx.accountProxyHTML('u1').includes('<select'), 'explicit direct binding stays visible');
ctx.proxyData = { proxies: [{ id: 'p1', name: 'P1', status: 'healthy' }], bindings: {} };
assert.ok(ctx.accountProxyHTML('u1').includes('<select'), 'non-empty proxies renders dropdown');
console.log('OK');`
	f, err := os.CreateTemp(t.TempDir(), "accproxy-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput(); err != nil {
		t.Fatalf("accountProxyHTML test failed: %v\n%s", err, out)
	}
}

// TestAppJSAccGroupFilterEmptyPoolGuard 分组筛选和鉴权状态筛选是同款回退逻辑：
// 选中值不在新列表里就退回「全部分组」，但 5s 轮询的空快照（d.accounts || []）
// 不能算「组消失」——否则用户选的分组会被一次空 payload 静默清掉（分组没有持久化）。
func TestAppJSAccGroupFilterEmptyPoolGuard(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; acc group filter guard test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* syncGroupFilter 按当前账号列表');
const end = src.indexOf('function renderAccounts(list)');
if (start < 0 || end < 0) throw new Error('syncGroupFilter block not found');
function make(list, filter) {
  const sel = { value: '', innerHTML: '' };
  const ctx = {
    Array, String, Set,
    esc: s => String(s),
    setHTML: (el, html) => { el.innerHTML = html; },
    lastAccountsList: list,
    accGroupFilter: filter,
    $: id => (id === 'accGroupFilter' ? sel : null),
  };
  vm.createContext(ctx);
  vm.runInContext("'use strict';\n" + src.slice(start, end) +
    '\nthis.syncGroupFilter=syncGroupFilter;', ctx);
  return { ctx, sel };
}
// 1) 正常：分组还在 → 选中值保持，下拉带组内计数。
const r = make([{ group: 'A' }, { group: 'A' }, { group: 'B' }], 'A');
r.ctx.syncGroupFilter();
// 2) 真消失：非空池里已经没有 A → 退回「全部分组」。
const s = make([{ group: 'B' }], 'A');
s.ctx.syncGroupFilter();
// 3) 空快照：轮询偶发空 payload → 不能把选中值当陈旧值清掉。
const e = make([], 'A');
e.ctx.syncGroupFilter();
process.stdout.write(JSON.stringify({
  keepFilter: r.ctx.accGroupFilter === 'A',
  keepOpts: r.sel.innerHTML.includes('A (2)') && r.sel.innerHTML.includes('B (1)'),
  keepValue: r.sel.value === 'A',
  staleReset: s.ctx.accGroupFilter === '',
  staleValue: s.sel.value === '',
  staleOpts: s.sel.innerHTML.includes('B (1)') && !s.sel.innerHTML.includes('A (2)'),
  emptyKept: e.ctx.accGroupFilter === 'A',
  emptyOptsOnly: e.sel.innerHTML === '<option value="">全部分组</option>',
  wired: src.includes('lastAccountsList.length && accGroupFilter'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "acc-group-guard-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("acc group guard node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"keepFilter":true`, `"keepOpts":true`, `"keepValue":true`,
		`"staleReset":true`, `"staleValue":true`, `"staleOpts":true`,
		`"emptyKept":true`, `"emptyOptsOnly":true`, `"wired":true`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("acc group guard 输出缺少 %q: %s", want, got)
		}
	}
}

// TestAppJSLogsMergedTabsAndCsvWiring 钉住运行日志三页签合并、旧 #events 重定向、CSV 导出绑定与折叠区块。
func TestAppJSLogsMergedTabsAndCsvWiring(t *testing.T) {
	htmlBytes, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)
	for _, forbidden := range []string{`id="view-events"`, `href="#events"`, `<details class="box exp-box" open`, `id="creditHistDetails" open`} {
		if strings.Contains(html, forbidden) {
			t.Errorf("index.html 不应包含 %q", forbidden)
		}
	}
	for _, required := range []string{
		`class="hero-grid"`,
		`<details class="box exp-box">`,
		`id="logTabs"`,
		`data-ltab="events"`,
		`data-ltab="errors"`,
		`data-ltab="sys"`,
		`id="errTabBadge"`,
		`id="btnReqCsv"`,
		`<details class="box credit-hist-box" id="creditHistDetails">`,
	} {
		if !strings.Contains(html, required) {
			t.Errorf("index.html 缺少 %q", required)
		}
	}

	appBytes, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	app := string(appBytes)
	if strings.Contains(app, "checkAuthGate") {
		t.Error("app.js 不应保留冗余的 checkAuthGate")
	}
	if !strings.Contains(app, "if (v === 'events') {\n    v = 'logs';") {
		t.Error("go() 应将旧路由 #events 重定向到 logs")
	}
	if !strings.Contains(app, "reqCsvText(eventRows)") {
		t.Error("#btnReqCsv 应通过 reqCsvText(eventRows) 导出过滤后的请求事件")
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; renderEventTable empty-filter check skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function renderEventTable() {');
const e = src.indexOf('function eventEffortPill(');
assert.ok(s >= 0 && e > s, 'renderEventTable block not found');
const els = {
  eventTableBody: { innerHTML: '' },
  eventBadge: { textContent: '' },
  eventFilterModel: { value: 'missing-model' },
  eventFilterAccount: { value: '' },
  eventFilterStatus: { value: '' },
};
const ctx = {
  $: id => els[id] || null,
  setHTML: (node, html) => { node.innerHTML = html; },
  remarkLabel: s => s,
  rawEventsData: [{ id: 'ev1', model: 'gpt-4o', account: 'a1', status: 200, ok: true, time: '2026-12-05T12:00:00Z' }],
  eventRows: [{ id: 'stale-row' }],
  reqFilter: { q: '' },
  reqMatch: () => true,
};
vm.createContext(ctx);
vm.runInContext(src.slice(s, e) + '\nthis.renderEventTable = renderEventTable;', ctx);
ctx.renderEventTable();
assert.equal(ctx.eventRows.length, 0, 'renderEventTable must clear eventRows when filtered list is empty');
assert.equal(els.eventBadge.textContent, '共 0 条事件');
console.log('OK');`
	f, err := os.CreateTemp(t.TempDir(), "evcsv-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput(); err != nil {
		t.Fatalf("renderEventTable empty-filter test failed: %v\n%s", err, out)
	}
}

// TestAppJSIdsExistInHTML 钉住「app.js 里 $('id') 引用的字面 id 必须在 index.html 里存在」。
// 为什么需要：元素缺失时 $('x').innerHTML = ... 抛 TypeError，而 loadLogs 这类函数把它吞在
// try/catch 里 —— 症状是整块视图静默空白（运行日志在合并 PR #87 时就丢过一次），
// 而所有 Go 测试与 JS 语法检查全绿。
func TestAppJSIdsExistInHTML(t *testing.T) {
	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range regexp.MustCompile(`\$\('([A-Za-z0-9_-]+)'\)`).FindAllStringSubmatch(string(app), -1) {
		n++
		if !strings.Contains(string(html), `id="`+m[1]+`"`) {
			t.Errorf("app.js 引用的 id 在 index.html 里不存在: %s", m[1])
		}
	}
	if n == 0 {
		t.Fatal("没有从 app.js 里扫到任何 id 引用，正则可能失效")
	}
}

// TestUsageChartSingleLegend 钉住「Token 时序」卡头只有一条图例、四个项目各出现一次。
//
// 为什么需要：合并上游 PR #87 时，排版重构版的图例（prompt/completion·均值）与 fork
// 的图例（prompt/completion/缓存命中率）两条被同时留下 —— 同一张图上并排两套重复条目，
// 用户读到「prompt completion 缓存命中率」和「prompt completion 均值」两种口径，无从
// 判断该信哪个。图例是纯静态 HTML：Go 测试与 JS 语法检查全绿，浏览器也不报错，回归
// 只能靠这条断言拦。
func TestUsageChartSingleLegend(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	body := string(html)
	// 定位「Token 时序」那张图的卡头：页面上有多个 .uschart-hd（余额趋势也用同一套样式），
	// 只按 class 找会命中第一个（余额水位），导致图例断言永远看到 0 项 ——
	// 20261021 把「余额趋势」视图插到它前面时即踩到。改用「Token 时序」这个标签文本锚定。
	start := strings.Index(body, `class="uschart-hd">`)
	if start < 0 {
		t.Fatal("index.html 里没有 uschart-hd 卡头")
	}
	// 从每个 uschart-hd 开始找，选取其片段里含「Token 时序」的那个
	for {
		end := strings.Index(body[start:], "</div>")
		if end < 0 {
			t.Fatal("uschart-hd 卡头没有闭合的 </div>")
		}
		if strings.Contains(body[start:start+end], "Token 时序") {
			hd := body[start : start+end]
			if n := strings.Count(hd, `class="legend"`); n != 1 {
				t.Errorf("Token 时序卡头应只有 1 条图例，实际 %d 条（重复图例=同一张图两种口径）", n)
			}
			for _, item := range []string{"prompt", "completion", "缓存命中率", "均值"} {
				if n := strings.Count(hd, item); n != 1 {
					t.Errorf("图例项 %q 在卡头出现 %d 次，应为 1 次", item, n)
				}
			}
			return
		}
		next := strings.Index(body[start+1:], `class="uschart-hd">`)
		if next < 0 {
			t.Fatal("未找到「Token 时序」卡头")
		}
		start = start + 1 + next
	}
}

// TestAppJSCollectConfigClearable 钉住 collectConfig 的空串语义（吸收上游 10e17ef）。
//
// 覆盖型字段（user_agent / prompt_file）空串必须照发：漏发会让面板显示"已保存"
// 而 config.json 里的值没变（issue #102 附带发现 2）。
//
// 同时钉住反面：其余文本字段空串仍然不下发。这条同样重要——若哪天为了修上面那个
// 问题改成"所有空串都发"，表单里任何一个没填的框都会变成"请清空"，静默抹掉配置。
//
// update_proxy / update_mirror 在覆盖型名单里（issue #399：清空更新代理/镜像前缀
// 保存后旧值仍在，因为空串被丢弃没下发；后端把空串当"直连/不设代理"）。
func TestAppJSCollectConfigClearable(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; collectConfig test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const CFG_MAP');
const end = src.indexOf('/* Go 时长字段即时校验');
if (start < 0 || end < 0 || end < start) throw new Error('collectConfig region not found');
const mk = v => ({ type: 'text', value: v });
const mkSel = v => ({ type: 'select-one', value: v });
const cfgForm = { elements: {
  listen: mk(''),
  api_key: mk('secret'),
  user_agent: mk(''),
  prompt_file: mk(''),
  checkin_hours: mk(''),
  update_proxy: mk(''),
  update_mirror: mk(''),
  expiring_first_days: mkSel('2'),
}};
const ctx = {
  Date, Number, String, Math, Map, Array, Object, isNaN, URLSearchParams, Set,
  document: { getElementById: id => (id === 'cfgForm' ? cfgForm : null) },
  $: id => (id === 'cfgForm' ? cfgForm : null),
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.collectConfig = collectConfig;', ctx);
const out = ctx.collectConfig();
const has = (o, k) => Object.prototype.hasOwnProperty.call(o || {}, k);
process.stdout.write(JSON.stringify([
  has(out.upstream, 'user_agent'), (out.upstream || {}).user_agent,
  has(out.prompt, 'file'), (out.prompt || {}).file,
  has(out, 'listen'),
  has(out.schedule, 'checkin_hours'),
  has(out.update, 'proxy'), (out.update || {}).proxy,
  has(out.update, 'mirror'), (out.update || {}).mirror,
  typeof (out.pool || {}).expiring_first_days, (out.pool || {}).expiring_first_days,
  out.api_key
]));`
	f, err := os.CreateTemp(t.TempDir(), "cfgc-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("collectConfig node test failed: %v\n%s", err, out)
	}
	// [user_agent 已发, 其值, prompt.file 已发, 其值, listen 未发, checkin_hours 未发, update.proxy 已发, "", update.mirror 已发, "", expiring_first_days 数值类型+值, api_key]
	const want = `[true,"",true,"",false,false,true,"",true,"","number",2,"secret"]`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("collectConfig=%s want %s", strings.TrimSpace(string(out)), want)
	}
}

// 图片模型的倍率格：上游不报倍率时用「实测 X/张」兜底（来源是本网关的实扣记录），
// 有牌价时仍旧显示牌价——牌价与实测必须分列，不能互相顶替。
func TestAppJSRateCellMeasuredFallback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; rateCell test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function rateCell(');
assert.ok(start >= 0, 'rateCell not found');
const ctx = { String, Object, esc: v => String(v == null ? '' : v) };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, src.indexOf('async function loadModels(')) + '\nthis.rateCell = rateCell;', ctx);
// ① 无牌价 + 有实测 → 实测 0.55/张
const a = ctx.rateCell({ credits: '', measured_credit: '0.55' });
assert.ok(a.includes('实测 0.55/张'), 'want 实测 0.55/张, got: ' + a);
// ② 有牌价 → 显示牌价，实测不顶替
const b = ctx.rateCell({ credits: 'x5.00', measured_credit: '5.71' });
assert.ok(b.includes('x5.00') && !b.includes('实测'), '牌价优先, got: ' + b);
// ③ 两者都无 → 仍是破折号（不编数字）
const c = ctx.rateCell({ credits: '' });
assert.equal(c, '—');
console.log('rateCell measured fallback passed');`
	path := filepath.Join(t.TempDir(), "ratecell.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// TestAppJSTrangeAllHistory 「全部历史」必须给用量接口发 hours=0。
//
// 为什么：服务端 /panel/api/usage 的契约是「不给参数 = 默认 72 小时、显式 0 = 全部历史」。
// 空查询因此让「全部历史」静默退化成「近 3 天」——线上实测同一时刻 全部历史 8903 次请求
// 与 近 3 天 完全一致，而真全部历史是 24817 次（issue #121 的形态）。
func TestAppJSTrangeAllHistory(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; trangeQuery test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function trangeQuery(');
assert.ok(start >= 0, 'trangeQuery not found');
const st = { preset: '0', from: null, to: null };
const ctx = { URLSearchParams, Date, Number, String, Object,
  trangeState: () => st, trangeMidnight: () => new Date('2026-10-06T00:00:00') };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, src.indexOf('function trangeLabel(')) + '\nthis.trangeQuery = trangeQuery;', ctx);
// ① 用量（rolling）：「全部历史」→ hours=0
st.preset = '0';
assert.equal(ctx.trangeQuery('usRange', true).toString(), 'hours=0', '全部历史应发 hours=0');
// ② 归档（非 rolling）：不认 hours，保持空查询
assert.equal(ctx.trangeQuery('reqRange', false).toString(), '');
// ③ 滚动预设照旧发 hours（回归：别把其它档也改了）
st.preset = '72';
assert.equal(ctx.trangeQuery('usRange', true).toString(), 'hours=72');
// ④ 今天 / 自定义走 from/to，不受影响
st.preset = 'today';
assert.ok(ctx.trangeQuery('usRange', true).get('from'));
st.preset = 'custom';
st.from = new Date('2026-10-01T00:00:00');
assert.ok(ctx.trangeQuery('usRange', true).get('from'));
console.log('trange all-history passed');`
	path := filepath.Join(t.TempDir(), "trange.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// TestConfigFormMatchesCFGMap 配置表单字段与 CFG_MAP 必须一一对应（吸收上游 7339a3c / PR #122）。
//
// 为什么需要：这套映射断掉时没有任何编译期或运行期报错——表单多一个字段，保存时被静默
// 丢弃；CFG_MAP 多一个键，回填/保存空转。两者都只能靠人点开配置页才发现。上游当时的
// 现场是 `logging.request_client_info` 在表单里被连带删掉，而 Go 侧配置键、热生效通路、
// README 描述都还在。
func TestConfigFormMatchesCFGMap(t *testing.T) {
	src, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(src)
	htmlBytes, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)

	// CFG_MAP 块（下面两条检查共用）。
	mb := js[strings.Index(js, "const CFG_MAP = {"):]
	mb = mb[:strings.Index(mb, "\n};")]
	// 不能按行首匹配：CFG_MAP 里多个键写在同一行（`a: [...], b: [...]`），只有行首
	// 那个带换行缩进。按「前面是行首或分隔符」判定才不漏。
	inMap := func(name string) bool {
		return regexp.MustCompile(`(?:^|[\s,{])` + regexp.QuoteMeta(name) + `:\s*\[`).MatchString(mb)
	}

	// 1) 表单里的每个 name 都要有 CFG_MAP 条目（否则收集/回填都拿不到它）。
	// 例外：复合控件不是 1:1 配置键，由 collectConfig 显式拆成多个既有键提交——
	// thinking_mode（三选一单选组）→ thinking.client_priority + thinking.override_scope，
	// 配置格式保持不变（手改配置文件仍是这两个字段）。
	composite := map[string]bool{"thinking_mode": true}
	f := html[strings.Index(html, `<form id="cfgForm">`):]
	f = f[:strings.Index(f, "</form>")]
	names := map[string]bool{}
	for _, m := range regexp.MustCompile(`name="([a-z_0-9]+)"`).FindAllStringSubmatch(f, -1) {
		names[m[1]] = true
	}
	if len(names) == 0 {
		t.Fatal("未从配置表单解析出任何 name 字段")
	}
	for n := range names {
		if composite[n] {
			continue
		}
		if !inMap(n) {
			t.Errorf("表单字段 %q 在 CFG_MAP 里没有条目（保存时会被静默丢弃）", n)
		}
	}

	// 2) CFG_MAP 里的每个键都要在表单里有控件（否则回填/保存是空转）。
	for _, m := range regexp.MustCompile(`(?:^|[\s,{])([a-z_0-9]+):\s*\[`).FindAllStringSubmatch(mb, -1) {
		if !names[m[1]] {
			t.Errorf("CFG_MAP 键 %q 在配置表单里没有对应控件", m[1])
		}
	}
}

// TestAppJSTaskCenterScanNotOverwritten 任务中心：切到「扫描/队列」结果后，5 秒定时
// 刷新不能把列表抢回后台任务视图。
//
// 为什么需要：refreshVisible()（每 5s）在 taskscenter 视图下调 reattachQueueView()，
// 而它无条件 taskCenterOwner='jobs' + loadTaskJobs() —— 用户刚点「扫描待办」查出来的
// 结果会在下一个 tick 被 renderQueue(空) 冲成空白，表现为「查完就自己消失，按好几次
// 才又有」。闸门只挡抢视图那一步，尾部「本页队列仍在跑就恢复轮询」不受影响。
func TestAppJSTaskCenterScanNotOverwritten(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; task center reattach test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function reattachQueueView');
const e = src.indexOf('/* ── 用量');
assert.ok(s >= 0 && e > s, 'reattachQueueView not found');
const calls = [];
const ctx = {
  String, Number, Object, Array, Promise, JSON, console, setTimeout,
  api: async () => ({ started: false }),
  $: () => ({ hidden: false, textContent: '', style: {} }),
  loadTaskJobs: () => calls.push('jobs'),
  startQueuePolling: () => calls.push('polling'),
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + 'let queueTimer = null, lastQueueSeq = 0; let taskCenterOwner = "jobs";\n' +
  src.slice(s, e) +
  '\nthis.setOwner = v => { taskCenterOwner = v; }; this.owner = () => taskCenterOwner;' +
  '\nthis.reattach = reattachQueueView;', ctx);
(async () => {
  // ① 扫描结果占着列表：定时刷新不得抢视图、不得渲染后台任务
  ctx.setOwner('queue');
  ctx.reattach();
  await new Promise(r => setTimeout(r, 30));
  const held = { owner: ctx.owner(), calls: calls.slice() };
  // ② 明确回到后台任务视图（点「刷新进度」那条路）时照旧渲染
  ctx.setOwner('jobs');
  ctx.reattach();
  await new Promise(r => setTimeout(r, 30));
  process.stdout.write(JSON.stringify({ held: held, afterJobs: calls.slice() }));
})();`
	f, err := os.CreateTemp(t.TempDir(), "task-center-reattach-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("task center reattach node test failed: %v\n%s", err, out)
	}
	want := `{"held":{"owner":"queue","calls":[]},"afterJobs":["jobs"]}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("scan results not protected from periodic refresh: got=%s want=%s", out, want)
	}
}

// 积分构成「按需拉取」（移植上游 8391a05）：packages 是逐账号实时查上游，切进视图就打一次
// 会在账号多时既慢又压上游。断言四件事：冷缓存才打上游、热缓存直接渲染并标注数据年龄、
// 「刷新」按钮始终实时查（且不依赖事件对象真值）、失败不污染缓存（下次仍会重试）。
func TestAppJSPackagesCacheFirst(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; packages cache test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('let lastPackages');
if (start < 0) throw new Error('packages cache not found in app.js');
let fakeNow = 1700000000000;
class FakeDate extends Date { static now() { return fakeNow; } }
const els = {}, calls = [], rendered = [];
const el = (id) => (els[id] = els[id] || { textContent: '', innerHTML: '' });
let failNext = false;
const ctx = {
  Date: FakeDate, Math, JSON, Promise, Number, String,
  $: el,
  api: async (p) => {
    calls.push(p);
    if (p === 'packages' && failNext) { failNext = false; throw new Error('boom'); }
    return p === 'packages' ? { accounts: [{ uid: 'u1' }], stamp: calls.length } : { config: {} };
  },
  renderPackages: (d, limit) => rendered.push([d.stamp, limit]),
  pkDetailLimit: () => 7,
  esc: (s) => String(s),
  // 下拉框记忆（issue #160）的 localStorage 包装在抽取范围之外，本测试不关心。
  prefGet: () => '', prefSet: () => {},
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, src.indexOf('const PROXY_STATES', start)) + '\nthis.loadPackages = loadPackages;', ctx);
(async () => {
  await ctx.loadPackages();                       // 冷：首次进入 → 打上游
  const cold = { calls: calls.length, rendered: rendered.slice() };
  fakeNow += 3 * 60000;                           // 过 3 分钟
  el('pkNote').textContent = 'sentinel';
  await ctx.loadPackages();                       // 热：切回视图 → 不打上游，渲染缓存
  const warm = { calls: calls.length, rendered: rendered.slice(), note: el('pkNote').textContent };
  await ctx.loadPackages(true);                   // 显式强刷
  const forced = { calls: calls.length, rendered: rendered.slice() };
  el('pkNote').textContent = 'sentinel';
  await el('btnPk').onclick();                      // 按钮：无事件参数也必须强刷
  const viaBtn = { calls: calls.length, rendered: rendered.slice(), note: el('pkNote').textContent };
  failNext = true;                                // 上游失败：不得写进缓存
  await ctx.loadPackages(true);
  const failed = { calls: calls.length, rendered: rendered.length };
  await ctx.loadPackages();                       // 失败后仍吃旧缓存（即失败响应没被存进去）
  const retry = { calls: calls.length, last: rendered[rendered.length - 1] };
  process.stdout.write(JSON.stringify({
    cold: cold, warm: warm, forced: forced, viaBtn: viaBtn, failed: failed, retry: retry,
  }));
})();`
	f, err := os.CreateTemp(t.TempDir(), "packages-cache-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("packages cache node test failed: %v\n%s", err, out)
	}
	// calls 每轮 +2（packages + config）；渲染里的 stamp = 取自第几次调用，用来判「渲染的是哪一份数据」。
	// 末段：强刷失败后**再进入视图仍吃上一次成功的缓存**（stamp 仍是 5，不是失败那轮的 7）——
	// 失败响应若被写进缓存，这里就会渲染 7。
	want := `{"cold":{"calls":2,"rendered":[[1,7]]},` +
		`"warm":{"calls":2,"rendered":[[1,7],[1,7]],"note":` + strconv.Quote("1 个账号 · 3 分钟前的数据，点「刷新」更新") + `},` +
		`"forced":{"calls":4,"rendered":[[1,7],[1,7],[3,7]]},` +
		`"viaBtn":{"calls":6,"rendered":[[1,7],[1,7],[3,7],[5,7]],"note":"sentinel"},` +
		`"failed":{"calls":8,"rendered":4},` +
		`"retry":{"calls":8,"last":[5,7]}}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("packages 按需拉取行为不符:\n got=%s\nwant=%s", out, want)
	}
}

// 账号池页的到期提醒快照：只吃 /overview 已有的最早到期字段，不发任何上游请求。
// 钉三件事：按到期升序（最近的排最前）、无未来批次的账号不进表、剩余天数口径与
// pkExpiryText 一致（ceil 到天）——否则同一条批次在「积分构成」页与账号池页会各说一个数。
func TestAppJSExpirySnapshot(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry snapshot test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function expCSTDate');
const end = src.indexOf('let lastPackages');
if (start < 0 || end < 0 || end < start) throw new Error('expiry snapshot region not found');
const els = {};
const ctx = {
  Date, Math, Number, String, isFinite,
  PK_DAY_MS: 86400000,
  $: id => (els[id] = els[id] || {
    innerHTML: '', textContent: '', addEventListener: () => {},
    querySelector: () => null,   // 无按钮桩 → applyRestToggle 取不到按钮直接返回
  }),
  esc: s => String(s == null ? '' : s),
  remarkName: (uid, html) => html,
  remarkText: (uid, name) => name,
  fmtTok: v => String(v == null ? 0 : v),
  pkExpiryDateTime: ms => new Date(ms).toISOString(),   // 只取前 10 位，时区口径由真函数负责
};
vm.createContext(ctx);
// 展开态恢复由 TestAppJSExpiryRestToggleSurvivesRerender 专测；本用例的 tbody 桩没有按钮，
// applyRestToggle 用 querySelector 取不到按钮会直接返回，不影响渲染断言。
vm.runInContext("'use strict';\n" + 'const restOpen = Object.create(null);\n' +
  src.slice(start, end) + '\nthis.renderExpirySnapshot = renderExpirySnapshot;', ctx);
const day = n => new Date(Date.now() + n * 86400000).toISOString();
ctx.renderExpirySnapshot({ accounts: [
  { uid: 'aaaaaaaa-1', nickname: '秋',     credits_earliest_expiry: day(20), credits_earliest_remaining: 499 },
  { uid: 'bbbbbbbb-2', nickname: '秋千易', credits_earliest_expiry: day(2),  credits_earliest_remaining: 41 },
  { uid: 'cccccccc-3', nickname: '长期包', credits_earliest_expiry: null,   credits_earliest_remaining: 0 },
  { uid: 'dddddddd-4', nickname: '零批次', credits_earliest_expiry: day(5), credits_earliest_remaining: 0 },
]});
const html = els['expBody'].innerHTML;
// 单元格可能含嵌套标签（「最近到期」格里是两行排版），取文本时去标签；
// 日期换成 <D> 占位（用例不绑定具体哪天，日期是否落在对应行由 datesOK 校验）。
const strip = h => h.replace(/<[^>]*>/g, '').replace(/\s+/g, ' ').trim();
const mask = s => s.replace(/20\d\d-\d\d-\d\d/g, '<D>');
const cells = h => h.split('<tr>').slice(1).map(r =>
  [...r.matchAll(/<td[^>]*>([\s\S]*?)<\/td>/g)].map(m => strip(m[1])));
const rows = cells(html);
const note = els['expNote'].textContent;   // 两次渲染前先取，下同

// 5 个将到期账号 → 只展开最近 3 个，其余 2 个收纳成一行且默认收起。
ctx.renderExpirySnapshot({ accounts: [1,2,3,4,5].map(n => ({ uid: 'u' + n, nickname: 'A' + n,
  credits_earliest_expiry: day(n), credits_earliest_remaining: 10 * n })) });
const html2 = els['expBody'].innerHTML;
process.stdout.write(JSON.stringify({
  rows: rows.map(c => [c[0], c[2], c[3], c[4]]),
  when: mask(rows[0][1]),
  datesOK: mask(rows[0][1]).indexOf('<D>') >= 0 && mask(rows[1][1]).indexOf('<D>') >= 0,
  note: note,
  head: cells(html2.split('<tr class="pk-group-summary"')[0]).map(c => [c[0], c[2]]),
  restHidden: (html2.match(/<tr data-exp-row="rest" hidden>/g) || []).length,
  label: (html2.match(/data-exp-rest[^>]*>([^<]+)</) || ['', ''])[1],
}));`
	f, err := os.CreateTemp(t.TempDir(), "expsnap-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry snapshot node test failed: %v\n%s", err, out)
	}
	// 41 分 2 天后到期 → 日均需耗 21（ceil 20.5）；499 分 20 天 → 25（ceil 24.95）。
	// 若把 ceil 改成 floor，这里必须变成 20 / 24。
	// 「最近到期」格拆成两行：日期 +（N 天后到期）在第一行，随后批次在第二行；
	// 单批次时没有随后行，也没有「7 天内合计」。
	want := `{"rows":[["秋千易","2 天","41","21"],["秋","20 天","499","25"]],` +
		`"when":"<D>（2 天后到期）",` +
		`"datesOK":true,` +
		`"note":` + strconv.Quote("2 个可用账号有未到期批次 · 未开启后台刷新 · 明细见「积分构成」") + `,` +
		// 收纳：只展开最近到期的 3 个（A1/A2/A3 按到期升序），其余 2 个 hidden。
		`"head":[["A1","明天"],["A2","2 天"],["A3","3 天"]],"restHidden":2,"label":"其余 2 个账号，展开"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("到期快照渲染不符:\n got=%s\nwant=%s", out, want)
	}
}

// 账号备注：值来自服务端 overviewData.accounts[].remark（完整 uid）；有备注时备注当
// 主标识、原昵称作浅色虚体跟随；备注是用户输入，必须转义后才能拼进 innerHTML。
func TestAppJSRemarkName(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; remark name test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const escStart = src.indexOf('function esc(');
const escEnd = src.indexOf('function ago(');
const start = src.indexOf('// 账号记录（服务端 overview 快照');
const end = src.indexOf('/* 旧版本机备注迁移');
if (escStart < 0 || escEnd < 0) throw new Error('esc helpers not found');
if (start < 0 || end < 0) throw new Error('remark helpers not found');
const ctx = { String, RegExp, Number };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" +
  src.slice(escStart, escEnd) + src.slice(start, end) +
  '\nconst overviewData = { accounts: [ ' +
  '{ uid: "abcdef1234567890", nickname: "张三", remark: "JTOL" }, ' +
  '{ uid: "deadbeef00001111", remark: "<b>x</b>" }, ' +
  '{ uid: "beef000000000002", nickname: "<i>昵称</i>" }, ' +
  '{ uid: "beef000000000003", nickname: "   " }, ' +
  '{ uid: "cafe000000000001", remark: "撞车A" }, ' +
  '{ uid: "cafe000000000002", remark: "撞车B" } ] };' +
  '\nthis.remarkName=remarkName; this.remarkText=remarkText; this.remarkLabel=remarkLabel; this.remarkSysLog=remarkSysLog;',
  ctx
);
process.stdout.write(JSON.stringify({
  remarked: ctx.remarkName('abcdef1234567890', '张三'),
  byFullUID: ctx.remarkName('deadbeef00001111', 'n'),
  plain: ctx.remarkName('zzzzzzzzzzzzzzzz', '张三'),
  empty: ctx.remarkName(null, 'x'),
  escaped: ctx.remarkName('deadbeef00001111', 'n'),
  // 没写备注的账号：显示名回落到服务端昵称，而不是各页面自己拼的 uid8。
  nickOnly: ctx.remarkName('beef000000000002', 'beef0000'),
  nickBlank: ctx.remarkName('beef000000000003', 'beef0000'),
  textRemarked: ctx.remarkText('abcdef1234567890', '张三'),
  textPlain: ctx.remarkText('zzzzzzzzzzzzzzzz', '张三'),
  textNickOnly: ctx.remarkText('beef000000000002', 'beef0000'),
  textNickBlank: ctx.remarkText('beef000000000003', 'beef0000'),
  labelUnique: ctx.remarkLabel('张三(abcdef12)'),
  labelShown: ctx.remarkLabel('张三(abcdef12)', '张三'),
  labelCollision: ctx.remarkLabel('撞车(cafe0000)'),
  labelMissing: ctx.remarkLabel('路人(99999999)'),
  labelNoParen: ctx.remarkLabel('—'),
  sysLogHit: ctx.remarkSysLog('WARN: chat acct=张三(abcdef12) 429'),
  sysLogOther: ctx.remarkSysLog('WARN: chat acct=路人(99999999) 429'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "remark-name-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("remark name node test failed: %v\n%s", err, out)
	}
	const want = `{"remarked":"JTOL<span class=\"rm-ghost\">张三</span>","byFullUID":"&lt;b&gt;x&lt;/b&gt;<span class=\"rm-ghost\">n</span>","plain":"张三","empty":"x","escaped":"&lt;b&gt;x&lt;/b&gt;<span class=\"rm-ghost\">n</span>",` +
		`"nickOnly":"&lt;i&gt;昵称&lt;/i&gt;","nickBlank":"beef0000",` +
		`"textRemarked":"JTOL 张三","textPlain":"张三",` +
		`"textNickOnly":"<i>昵称</i>","textNickBlank":"beef0000",` +
		`"labelUnique":"JTOL 张三(abcdef12)","labelShown":"JTOL 张三",` +
		`"labelCollision":"撞车(cafe0000)","labelMissing":"路人(99999999)","labelNoParen":"—",` +
		`"sysLogHit":"WARN: chat acct=JTOL 张三(abcdef12) 429",` +
		`"sysLogOther":"WARN: chat acct=路人(99999999) 429"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("remark name=%s\nwant %s", strings.TrimSpace(string(out)), want)
	}
}

// 备注与分组的接线齐备性：少一个 id 或一条接口接线，表现为「按钮点了没反应 / 保存不上」，
// 而 Go 编译、JS 语法检查、顶层冒烟都发现不了（脚本能正常跑，只是挂不上）。
func TestPanelRemarkWiring(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`id="btnRemarks"`, `id="remarkVeil"`, `id="remarkBody"`,
		`id="btnRemarkSave"`, `id="btnRemarkClear"`, `id="btnRemarkClose"`,
	} {
		if !bytes.Contains(html, []byte(want)) {
			t.Fatalf("index.html 缺少 %s", want)
		}
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		// 旧版本机备注只用于「上传」迁移，不再作为展示真值。
		"LS_REMARKS = 'wb2api.remarks.v1'",
		"function remarkName(",
		"function remarkMigrateMap(",
		// 没写备注的账号显示服务端昵称：判定收在 remarkName / remarkText 内部，
		// 调用点传的名字只作最后一档兜底。少掉 nicknameOf 就退回各页面各拼 uid8。
		"function nicknameOf(",
		"function accountOf(",
		// 只有一列账号标识的表（限流明细 / 配额扫描 / 用量按账号）要同时看到昵称和
		// uid，否则昵称顶掉 uid 之后定位不到是哪个号。
		"function remarkNameWithUID(", // 行内「备注」按钮 + 分发 + 单账号过滤 + 只提交改动行：
		// 少任一处，行内按钮点了没反应或保存后改不动。
		`data-a="remark"`,
		"if (a === 'remark') { openRemarks(u); return; }",
		"rows = rows.filter(r => r.uid === onlyUID);",
		// 备注与分组都打服务端接口，按完整 uid 存。
		`data-guid="`,
		`'/' + kind, { method: 'POST', body: JSON.stringify(body) }`,
		`changed.push([uid, 'remark', { remark: v }]);`,
		`changed.push([uid, 'group', { group: v }]);`,
		// 服务端清空全部备注前必须先列出对象并确认，不能静默清空。
		"const rows = ((overviewData && overviewData.accounts) || []).filter(s => s.uid && s.remark);",
	} {
		if !bytes.Contains(js, []byte(want)) {
			t.Fatalf("app.js 缺少 %s", want)
		}
	}
}

// TestAppJSExpiryRestToggleSurvivesRerender 钉住「其余 N 个账号」的展开态不会被 5s 轮询自动收起。
//
// 根因：账号池每 5s 调 loadOverview → renderExpirySnapshot 重建 #expBody.innerHTML；展开状态
// 原先只写在 DOM（aria-expanded / hidden）上，重建即丢（用户看到「点展开后什么都不点又收起」）。
// 现在状态存在模块级 restOpen，渲染后由 applyRestToggle 恢复；本测试同时钉住两个渲染函数的
// 调用接线（只存状态不恢复，行为仍会回退）。
func TestAppJSExpiryRestToggleSurvivesRerender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; rest toggle test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* 到期提醒三档的收起行文案');
const end = src.indexOf("bindGroupToggle('expBody');") + "bindGroupToggle('expBody');".length;
if (start < 0 || end < 0) throw new Error('rest toggle block not found');

// 极简 tbody 桩：只实现 applyGroupToggle / bindGroupToggle 用到的 querySelector(All) 与事件。
function makeBody(n) {
  const o = {
    rows: [], btn: null, handlers: {},
    addEventListener(ev, fn) { this.handlers[ev] = fn; },
    querySelector(sel) { return sel === 'button[data-exp-rest]' ? this.btn : null; },
    querySelectorAll(sel) { return sel === 'tr[data-exp-row="rest"]' ? this.rows : []; },
  };
  reset(o, n);
  return o;
}
function reset(o, n) {
  o.rows = Array.from({ length: n }, () => ({ hidden: true }));
  o.btn = {
    dataset: { expN: String(n) },
    textContent: '其余 ' + n + ' 个账号，展开',
    attrs: { 'aria-expanded': 'false' },
    getAttribute(k) { return this.attrs[k]; },
    setAttribute(k, v) { this.attrs[k] = v; },
    hasAttribute: k => k === 'data-exp-rest',
    querySelector: () => null,   // 「其余账号」这档没有 data-exp-lb 子节点，文案直接写按钮
  };
}
const bodies = { expBody: makeBody(7) };
const $ = id => bodies[id] || null;
const ctx = { $ };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + 'const restOpen = Object.create(null);\n' + src.slice(start, end) +
  '\nthis.restOpen = restOpen; this.applyGroupToggle = applyGroupToggle;', ctx);

function click(body) {
  body.handlers.click({ target: { closest: sel => (sel === 'button[data-exp-rest],button[data-exp-paused],button[data-exp-off]' ? body.btn : null) } });
}
const exp = bodies.expBody;
click(exp);
const opened = { hidden: exp.rows.map(r => r.hidden), aria: exp.btn.attrs['aria-expanded'], text: exp.btn.textContent };
// 模拟 5s 轮询重建 tbody：行/按钮回到折叠默认态，渲染函数随后按 restOpen 恢复。
reset(exp, 7);
ctx.applyGroupToggle(exp, 'rest', ctx.restOpen.rest);
const survived = { hidden: exp.rows.map(r => r.hidden), aria: exp.btn.attrs['aria-expanded'], text: exp.btn.textContent };
click(exp);
const collapsed = { hidden: exp.rows.map(r => r.hidden), aria: exp.btn.attrs['aria-expanded'], text: exp.btn.textContent };
process.stdout.write(JSON.stringify({ opened, survived, collapsed }));`
	f, err := os.CreateTemp(t.TempDir(), "rest-toggle-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("rest toggle node test failed: %v\n%s", err, out)
	}
	const all = "[false,false,false,false,false,false,false]"
	const none = "[true,true,true,true,true,true,true]"
	want := `{"opened":{"hidden":` + all + `,"aria":"true","text":"收起其余 7 个账号"},` +
		`"survived":{"hidden":` + all + `,"aria":"true","text":"收起其余 7 个账号"},` +
		`"collapsed":{"hidden":` + none + `,"aria":"false","text":"其余 7 个账号，展开"}}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("收纳行展开/恢复不符:\n got=%s\nwant=%s", strings.TrimSpace(string(out)), want)
	}

	// 接线：渲染函数必须在重建 innerHTML 之后恢复状态（先恢复会被随后的重建覆盖）。
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	jsStr := string(raw)
	for _, fn := range []struct{ name, call string }{
		{"renderExpirySnapshot", "applyGroupToggle($('expBody'), 'rest', restOpen.rest);"},
	} {
		at := strings.Index(jsStr, "function "+fn.name+"(")
		if at < 0 {
			t.Fatalf("app.js 找不到 %s", fn.name)
		}
		body := jsStr[at:]
		if end := strings.Index(body, "\n}\n"); end > 0 {
			body = body[:end]
		}
		rebuild := strings.Index(body, ".innerHTML")
		restore := strings.Index(body, fn.call)
		if rebuild < 0 || restore < 0 || restore < rebuild {
			t.Errorf("%s 未在重建 innerHTML 后恢复收纳展开态（innerHTML@%d restore@%d）",
				fn.name, rebuild, restore)
		}
	}
}

// TestAppJSModelBusyTag 模型行渲染行为：busy/congested 必须出标签（bad 色），
// idle/normal 与缺字段必须安静——「模型与档位」是唯一能看到 congested/unavailable 的地方。
// 行为断言而非字符串断言：后者在 `if (false)` 这种「代码在但永远不跑」下仍会通过。
func TestAppJSModelBusyTag(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; model busy tag test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
// 起点前移到模型行渲染这一整段（含 mdAvailabilityOf/mdAvailabilityTag），
// 否则上游新增的可用性标签会在截取区间外、被当成未定义。
const start = src.indexOf('function mdAvailabilityOf');
const end = src.indexOf('function renderModels()');
if (start < 0 || end < start) throw new Error('busy block not found');
const ctx = {
  esc: (s) => String(s == null ? '' : s),
  rateCell: () => '<td></td>',
  outCell: () => '<td></td>',
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.rowHtml = mdRowHtml;', ctx);
const base = { id: 'cn:glm-5.2', supported_efforts: [], image_generation: false };
const out = {
  congested: ctx.rowHtml({ ...base, busy: 'congested' }, null),
  busy: ctx.rowHtml({ ...base, busy: 'busy' }, null),
  idle: ctx.rowHtml({ ...base, busy: 'idle' }, null),
  normal: ctx.rowHtml({ ...base, busy: 'normal' }, null),
  none: ctx.rowHtml(base, null),
};
process.stdout.write(JSON.stringify({
  congestedBad: out.congested.includes('拥堵') && out.congested.includes('tag bad'),
  busyWarn: out.busy.includes('繁忙') && out.busy.includes('tag warn'),
  idleQuiet: !out.idle.includes('拥堵') && !out.idle.includes('繁忙'),
  normalQuiet: !out.normal.includes('拥堵') && !out.normal.includes('繁忙'),
  noneQuiet: !out.none.includes('拥堵') && !out.none.includes('繁忙'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "busy-tag-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("model busy tag node test failed: %v\n%s", err, out)
	}
	const want = `{"congestedBad":true,"busyWarn":true,"idleQuiet":true,"normalQuiet":true,"noneQuiet":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("繁忙度标签渲染不符:\n got=%s\nwant=%s", strings.TrimSpace(string(out)), want)
	}
}

// TestAppJSExpirySnapshotBuckets 到期提醒快照必须消费 credits_expiry_buckets：
// 同日多包取聚合后的该日合计、后续批次列在日期下方、7 天内合计可读、排序稳定，
// 并在旧 state 无 buckets 时退回最早一批兜底。节奏标注必须来自 overview 的
// balance_refresh_sec/balance_refreshed_at，而不是界面轮询间隔。
func TestAppJSExpirySnapshotBuckets(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry snapshot test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function expCSTDate');
const end = src.indexOf('// 收纳行展开/收起');
if (start < 0 || end < 0) throw new Error('expiry snapshot helpers not found');
const ctx = {
  Number, String, Array, Date, Math, JSON, PK_DAY_MS: 86400000,
  expBody: { innerHTML: '', querySelector: () => null }, expNote: { textContent: '' },
  expTotalBody: { innerHTML: '' }, expTotalNote: { textContent: '' },
  esc: s => String(s), fmtTok: n => String(n),
  remarkName: (uid, html) => html,
  remarkText: (uid, name) => name,
  pkExpiryDateTime: ms => new Date(ms).toISOString(),
};
ctx.$ = id => ctx[id];
vm.createContext(ctx);
// 展开态恢复另有专测；这里只断言快照/排序/兜底渲染（桩无按钮 → applyRestToggle 直接返回）。
vm.runInContext("'use strict';\n" + 'const restOpen = Object.create(null);\n' +
  src.slice(start, end) +
  '\nthis.renderExpirySnapshot=renderExpirySnapshot;this.applyGroupToggle=applyGroupToggle;', ctx);
const day = n => {
  const d = new Date(Date.now() + n * 86400000);
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  }).formatToParts(d);
  const p = t => (parts.find(x => x.type === t) || {}).value;
  return p('year') + '-' + p('month') + '-' + p('day');
};
ctx.renderExpirySnapshot({
  balance_refresh_sec: 300,
  balance_refreshed_at: new Date().toISOString(),
  accounts: [
    { uid: 'b', nickname: 'B', credits_expiry_buckets: [
      { date: day(5), remain: 300 }, { date: day(3), remain: 120 }] },
    { uid: 'a', nickname: 'A', credits_expiry_buckets: [{ date: day(3), remain: 150 }] },
  ],
});
const buckets = { html: ctx.expBody.innerHTML, note: ctx.expNote.textContent,
  tot: ctx.expTotalBody.innerHTML };
ctx.renderExpirySnapshot({
  accounts: [{ uid: 'c', nickname: 'C',
    credits_earliest_expiry: new Date(Date.now() + 3 * 86400000).toISOString(),
    credits_earliest_remaining: 77 }],
});
const fb = ctx.expBody.innerHTML.includes('77');  // 后面还要渲混域快照，先取
// 跨账号合计（issue #102）：两个号在 day(3) 各自到期 120/150 → 一行 270 / 2 个号；
// day(5) 只有 B 的 300 → 1 个号。同域不拆，不出现域标签。
const tot = buckets.tot;
const rowsOf = html => (html.match(/<tr>/g) || []).length;
const cellsOf = html => (html.match(/<td/g) || []).length;
// 主行里的数字加粗了（<b>），断言「7 天内合计 420」时先去掉标签。
const stripTags = h => h.replace(/<[^>]*>/g, '');
// 混域：同一份快照里 cn 与 global 必须分行合计，不能加成一笔。
ctx.renderExpirySnapshot({ accounts: [
  { uid: 'x', realm: 'cn', credits_expiry_buckets: [{ date: day(3), remain: 100 }] },
  { uid: 'y', realm: 'global', credits_expiry_buckets: [{ date: day(3), remain: 40 }] },
] });
const mixed = ctx.expTotalBody.innerHTML;
process.stdout.write(JSON.stringify({
  order: buckets.html.indexOf('>A<') >= 0 && buckets.html.indexOf('>A<') < buckets.html.indexOf('>B<'),
  hasRest: buckets.html.includes('随后'),
  weekSum: stripTags(buckets.html).includes('7 天内合计 420'),
  dayLabel: buckets.html.includes('3 天'),
  note: buckets.note,
  fallback: fb,
  totRows: rowsOf(tot), totCells: cellsOf(tot),
  totDay3: tot.includes('>270<') && tot.includes('>2<'), totDay5: tot.includes('>300<'),
  totNoRealm: !tot.includes('国内版'),
  mixedRows: rowsOf(mixed), mixedSplit: mixed.includes('100') && mixed.includes('40') &&
    !mixed.includes('140'),
  totNote: ctx.expTotalNote.textContent,
}));`
	f, err := os.CreateTemp(t.TempDir(), "expiry-snapshot-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry snapshot node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"order":true`, `"hasRest":true`, `"weekSum":true`, `"dayLabel":true`, `"fallback":true`,
		`"totRows":2`, `"totCells":8`, `"totDay3":true`, `"totDay5":true`, `"totNoRealm":true`,
		`"mixedRows":2`, `"mixedSplit":true`, `"totNote":"2 个到期日"`,
		`每 5 分钟后台刷新`, `2 个可用账号有未到期批次`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expiry snapshot 输出缺少 %q: %s", want, got)
		}
	}
}

// TestAppJSAccStateFilterPref 账号池的鉴权状态筛选必须接 #160 的本机偏好：
// 首访（无偏好）仍是「全部状态」；选过「正常」后刷新能恢复；选中值在新池里不存在时
// 退回全部并清掉偏好；5s 轮询带来的空快照不能把偏好误清（renderAccounts 会传 []）。
func TestAppJSAccStateFilterPref(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; acc state filter pref test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* 鉴权状态筛选（issue #338）');
const end = src.indexOf('/* syncGroupFilter 按当前账号列表');
if (start < 0 || end < 0) throw new Error('acc state filter block not found');
function make(pref, list) {
  const store = pref ? { accState: pref } : {};
  const sel = { value: '', innerHTML: '' };
  const ctx = {
    Array, String, JSON,
    esc: s => String(s),
    setHTML: (el, html) => { el.innerHTML = html; },
    prefGet: k => store[k] || '',
    prefSet: (k, v) => { if (v) store[k] = v; else delete store[k]; },
    lastAccountsList: list,
    $: id => (id === 'accStateFilter' ? sel : null),
  };
  vm.createContext(ctx);
  vm.runInContext("'use strict';\n" + src.slice(start, end) +
    '\nthis.getFilter=()=>accStateFilter;this.setFilter=v=>{accStateFilter=v};' +
    'this.syncStateFilter=syncStateFilter;' +
    'this.prefSet=prefSet;this.prefGet=prefGet;', ctx);
  return { ctx, sel, store };
}
// 1) 恢复：偏好 ok，池里有正常/禁用两种 → 选中 ok，下拉含两项计数。
const r = make('ok', [{ auth_state: 'ok' }, { auth_state: 'disabled' }, { auth_state: 'ok' }]);
r.ctx.syncStateFilter();
// 2) 陈旧偏好：偏好 reauth 但池里没有该状态 → 退回全部并删键。
const s = make('reauth', [{ auth_state: 'ok' }]);
s.ctx.syncStateFilter();
// 3) 空快照：偏好 ok + 账号列表为空 → 不清偏好（轮询偶发空 payload 的守卫）。
const e = make('ok', []);
e.ctx.syncStateFilter();
const emptyPref = e.store.accState;
// 4) 清除动作：选「全部状态」= 空值 → prefSet 删键（#193 同口径）。
e.ctx.prefSet('accState', '');
process.stdout.write(JSON.stringify({
  restore: r.ctx.getFilter(),
  restoreOpts: r.sel.innerHTML.includes('正常 (2)') && r.sel.innerHTML.includes('其它禁用 (1)'),
  restoreValue: r.sel.value,
  staleReset: s.ctx.getFilter() === '',
  stalePrefCleared: !s.store.accState,
  staleValue: s.sel.value === '',
  emptyKept: e.ctx.getFilter() === 'ok',
  emptyPrefKept: emptyPref === "ok",
  clearDeletes: !e.store.accState,
  wired: src.includes("prefGet('accState')") &&
    src.includes("prefSet('accState', accStateFilter)"),
}));`
	f, err := os.CreateTemp(t.TempDir(), "acc-state-pref-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("acc state pref node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"restore":"ok"`, `"restoreOpts":true`, `"restoreValue":"ok"`,
		`"staleReset":true`, `"stalePrefCleared":true`, `"staleValue":true`,
		`"emptyKept":true`, `"emptyPrefKept":true`, `"clearDeletes":true`, `"wired":true`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("acc state pref 输出缺少 %q: %s", want, got)
		}
	}
}

// TestAppJSExpiryThreeTiers 到期提醒分三档：可用（顶部）/ 已暂停（中间）/ 已禁用（底部）。
//   - 已暂停：余额仍在刷新、恢复选号后积分能用，到期日是真实压力 → 计入「该日到期」合计与日均，
//     只加标签，不弱化。
//   - 已禁用：数据停在最后一次成功刷新、积分花不出去 → 不进合计、日均需耗留 —。
//
// 同时断言两档分组各自独立收起（不与「其余账号」共用状态）、顺序为可用→暂停→禁用，
// 以及只有禁用号时可用组给出明确占位而不是整表宣称「暂无」。
func TestAppJSExpiryThreeTiers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry three tiers test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function expCSTDate');
const end = src.indexOf('// 收纳行展开/收起');
if (start < 0 || end < 0) throw new Error('expiry snapshot helpers not found');
const ctx = {
  Number, String, Array, Date, Math, JSON, PK_DAY_MS: 86400000,
  expBody: { innerHTML: '', querySelector: () => null }, expNote: { textContent: '' },
  expTotalBody: { innerHTML: '' }, expTotalNote: { textContent: '' },
  esc: s => String(s), fmtTok: n => String(n),
  remarkName: (uid, html) => html,
  remarkText: (uid, name) => name,
  pkExpiryDateTime: ms => new Date(ms).toISOString(),
};
ctx.$ = id => ctx[id];
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + 'const restOpen = Object.create(null);\n' +
  src.slice(start, end) +
  '\nthis.renderExpirySnapshot=renderExpirySnapshot;this.applyGroupToggle=applyGroupToggle;', ctx);
const day = n => {
  const d = new Date(Date.now() + n * 86400000);
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  }).formatToParts(d);
  const p = t => (parts.find(x => x.type === t) || {}).value;
  return p('year') + '-' + p('month') + '-' + p('day');
};
ctx.renderExpirySnapshot({
  balance_refresh_sec: 300,
  accounts: [
    { uid: 'u1', nickname: 'U1', credits_expiry_buckets: [{ date: day(2), remain: 100 }] },
    { uid: 'd1', nickname: 'D1', disabled: true, credits_expiry_buckets: [{ date: day(1), remain: 500 }] },
    { uid: 'p1', nickname: 'P1', paused: true, credits_expiry_buckets: [{ date: day(1), remain: 300 }] },
  ],
});
const html = ctx.expBody.innerHTML;
const tot = ctx.expTotalBody.innerHTML;
// 下面还要渲「只有禁用号」的快照，两个 note 先取。
const note = ctx.expNote.textContent, totNote = ctx.expTotalNote.textContent;
// 只有禁用号时：可用组要给占位，禁用组仍完整展示，且不冒出暂停组。
ctx.renderExpirySnapshot({ accounts: [
  { uid: 'd2', nickname: 'D2', disabled: true,
    credits_expiry_buckets: [{ date: day(1), remain: 10 }] },
] });
const onlyOff = ctx.expBody.innerHTML;
// 两档分组各自独立收起：直接驱动 applyGroupToggle 检查行、aria 与文案。
const mkRow = () => ({ hidden: false });
function mkToggle(key) {
  const rows = [mkRow(), mkRow()];
  const lb = { textContent: '' };
  const btn = {
    dataset: { expN: '2' }, attrs: {},
    setAttribute(k, v) { this.attrs[k] = v; },
    getAttribute(k) { return this.attrs[k]; },
    querySelector: sel => (sel === '[data-exp-lb]' ? lb : null),
  };
  const body = {
    querySelector: sel => (sel === 'button[data-exp-' + key + ']' ? btn : null),
    querySelectorAll: sel => (sel === 'tr[data-exp-row="' + key + '"]' ? rows : []),
  };
  ctx.applyGroupToggle(body, key, true);
  const open = !rows[0].hidden && !rows[1].hidden && btn.attrs['aria-expanded'] === 'true';
  const openText = lb.textContent;
  ctx.applyGroupToggle(body, key, false);
  const closed = rows[0].hidden && rows[1].hidden && btn.attrs['aria-expanded'] === 'false';
  const closedText = lb.textContent;
  return { open, openText, closed, closedText };
}
const pT = mkToggle('paused'), oT = mkToggle('off');
process.stdout.write(JSON.stringify({
  orderOk: html.indexOf('U1') < html.indexOf('已暂停 1 个') &&
    html.indexOf('已暂停 1 个') < html.indexOf('另有 1 个已禁用账号'),
  pausedGroup: html.includes('data-exp-paused'),
  offGroup: html.includes('data-exp-off'),
  badges: html.includes('已暂停 · 暂不消耗') && html.includes('已禁用·不可消耗'),
  pausedHidden: (html.match(/data-exp-row="paused" hidden/g) || []).length === 1,
  offHidden: (html.match(/data-exp-row="off" hidden/g) || []).length === 1,
  dash: html.includes('>—<'),
  pausedDaily: html.includes('>300<'),
  totals: tot.includes('>100<') && tot.includes('>300<') && !tot.includes('500'),
  totNote, note,
  onlyPlaceholder: onlyOff.includes('可用账号暂无未来到期批次'),
  onlyOffGroup: onlyOff.includes('data-exp-off'),
  onlyNoPaused: !onlyOff.includes('data-exp-paused'),
  pausedOpen: pT.open && pT.openText === '收起已暂停 2 个',
  pausedClosed: pT.closed && pT.closedText === '已暂停 2 个（不参与选号，仍计入合计），展开',
  offOpen: oT.open && oT.openText === '收起 2 个已禁用账号',
  offClosed: oT.closed && oT.closedText === '另有 2 个已禁用账号（不可消耗），展开',
}));`
	f, err := os.CreateTemp(t.TempDir(), "expiry-tiers-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry three tiers node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"orderOk":true`, `"pausedGroup":true`, `"offGroup":true`, `"badges":true`,
		`"pausedHidden":true`, `"offHidden":true`, `"dash":true`, `"pausedDaily":true`,
		`"totals":true`, `"onlyPlaceholder":true`, `"onlyOffGroup":true`, `"onlyNoPaused":true`,
		`"totNote":"2 个到期日（不含已禁用账号）"`,
		`1 个可用账号有未到期批次`, `1 个已暂停（仍计入合计）`, `1 个已禁用（不计入合计）已单列`,
		`"pausedOpen":true`, `"pausedClosed":true`, `"offOpen":true`, `"offClosed":true`} {
		if !strings.Contains(got, want) {
			t.Fatalf("expiry three tiers 输出缺少 %q: %s", want, got)
		}
	}
}

// TestAppJSAccStateOf 状态下拉的归类：服务端非 ok 的 auth_state 原样用（待重登 / 上游封禁 /
// 其它禁用 / 续期失效 / 疑似登录失效，不合并——合并后 #338 要筛的待重登/封禁号就筛不出来了），
// ok 且暂停选号 → 「已暂停」，其余才是「正常」。
func TestAppJSAccStateOf(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; acc state of test skipped")
	}
	script := `const fs = require('fs'); const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('/* accStateOf 状态下拉的归类');
const e = src.indexOf('/* syncStateFilter 重建状态下拉');
if (s < 0 || e < 0) throw new Error('accStateOf block not found');
const ctx = { String };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(s, e) + '\nthis.f=accStateOf;', ctx);
const rows = [
  { uid: 'ok', auth_state: 'ok' },
  { uid: 'paused', auth_state: 'ok', paused: true },
  { uid: 'off', auth_state: 'disabled', disabled: true },
  { uid: 'reauthOff', auth_state: 'reauth', disabled: true },
  { uid: 'restrictedOff', auth_state: 'restricted', disabled: true },
  { uid: 'renew', auth_state: 'renew_dead' },
  { uid: 'renewPaused', auth_state: 'renew_dead', paused: true },
  { uid: 'sdead', auth_state: 'session_dead' },
];
process.stdout.write(JSON.stringify({
  map: rows.map(r => r.uid + '=' + ctx.f(r)).join(' '),
}));`
	f, err := os.CreateTemp(t.TempDir(), "acc-state-of-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("acc state of node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	want := `"map":"ok=ok paused=paused off=disabled reauthOff=reauth restrictedOff=restricted ` +
		`renew=renew_dead renewPaused=renew_dead sdead=session_dead"`
	if !strings.Contains(got, want) {
		t.Fatalf("acc state of 输出不对: %s", got)
	}
}

// TestAppJSAccMultiSelect 账号池多选：勾选集合按 uid 存，跨 5s 轮询重画与切筛选都保留，
// 空快照不清、账号被移除才清掉；行高亮、表头全选态（checked / indeterminate）与选择条计数
// 都由集合推导。
func TestAppJSAccMultiSelect(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; acc multi select test skipped")
	}
	script := `const fs = require('fs'); const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('/* 多选（批量暂停 / 恢复选号）');
const e = src.indexOf('// renderModelLocks');
if (s < 0 || e < 0) throw new Error('accounts block not found');
const els = {};
const el = k => (els[k] = els[k] || { textContent: '', value: '', innerHTML: '', hidden: false,
  checked: false, indeterminate: false, querySelectorAll: () => [] });
const store = {};
const ctx = {
  String, Set, Number, Date, Math, Array, Object,
  document: { activeElement: null },
  prefGet: k => store[k] || '',
  prefSet: (k, v) => { if (v) store[k] = v; else delete store[k]; },
  esc: x => String(x == null ? '' : x),
  remarkName: (uid, name) => name,
  accountProxyHTML: () => '',
  rateLimitRowsHtml: () => '',
  disabledKind: () => null, disabledAge: () => '',
  ago: () => '刚刚', dur: () => '12m',
  formatTokenCount: () => '0', formatLatency: () => '-', formatRate: () => '-',
  $: el,
  setHTML: (node, html) => { node.innerHTML = html; },
};
vm.createContext(ctx);
// lastAccountsList / accRealmFilter / accGroupFilter / lastVisibleAccounts 声明在切片起点之前，
// 这里补一份（与 TestAppJSAccountCreditsNoProgressBar 同款）。
vm.runInContext("'use strict';\n" +
  "let lastAccountsList = []; let accRealmFilter = 'all'; let accGroupFilter = ''; let lastVisibleAccounts = [];\n" +
  src.slice(s, e) +
  '\nthis.render=renderAccounts;this.sel=accSel;this.setState=v=>{accStateFilter=v;};', ctx);
const pool = [
  { uid: 'a', nickname: 'A', auth_state: 'ok' },
  { uid: 'b', nickname: 'B', auth_state: 'ok', paused: true },
  { uid: 'c', nickname: 'C', auth_state: 'disabled', disabled: true },
  { uid: 'd', nickname: 'D', auth_state: 'ok' },
];
const cnt = (html, re) => (html.match(re) || []).length;
// 1) 初始：每行一个勾选框、无勾选、选择条隐藏。
ctx.render(pool);
const html0 = el('accBody').innerHTML;
const boxes = cnt(html0, /data-acc-sel="/g);
const barHidden0 = el('accSelBar').hidden;
// 2) 勾两个（一个可用、一个禁用）：行高亮 + checked + 选择条计数；表头是「部分选中」。
ctx.sel.add('a'); ctx.sel.add('c');
ctx.render(pool);
const html1 = el('accBody').innerHTML;
const checked1 = cnt(html1, /data-acc-sel="[^"]+" checked/g);
const selOn1 = cnt(html1, /sel-on/g);
const barText1 = el('accSelCnt').textContent, barHidden1 = el('accSelBar').hidden;
const headPartial = !el('accSelAll').checked && el('accSelAll').indeterminate;
// 3) 5s 轮询重画：勾选态必须还在（状态只在集合里，不在 DOM 上）。
ctx.render(pool);
const checked2 = cnt(el('accBody').innerHTML, /data-acc-sel="[^"]+" checked/g);
// 4) 切筛选（只看正常）：集合跨筛选保留，选择条报「当前视图」，表头仍是部分选中。
ctx.setState('ok');
ctx.render(pool);
const rows3 = cnt(el('accBody').innerHTML, /data-acc-sel="/g);
const barText3 = el('accSelCnt').textContent;
const headPartial3 = !el('accSelAll').checked && el('accSelAll').indeterminate;
// 5) 空快照：轮询偶发空 payload 不能把勾选当「账号没了」清掉（与 #381 同款守卫）。
ctx.setState('');
ctx.render([]);
const emptyKept = [...ctx.sel].sort().join(',');
const barTextEmpty = el('accSelCnt').textContent;
ctx.render(pool);
const checkedAfterEmpty = cnt(el('accBody').innerHTML, /data-acc-sel="[^"]+" checked/g);
// 6) 账号被移除：集合里只剩还在池里的 uid。
ctx.render(pool.filter(x => x.uid !== 'c'));
const afterPrune = [...ctx.sel].sort().join(',');
process.stdout.write(JSON.stringify({
  boxes, barHidden0, checked1, selOn1, barText1, barHidden1, headPartial,
  checked2, rows3, barText3, headPartial3, emptyKept, barTextEmpty, checkedAfterEmpty, afterPrune,
}));`
	f, err := os.CreateTemp(t.TempDir(), "acc-multisel-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("acc multi select node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"boxes":4`, `"barHidden0":true`, `"checked1":2`, `"selOn1":2`,
		`"barText1":"已选 2 个"`, `"barHidden1":false`, `"headPartial":true`,
		`"checked2":2`, `"rows3":2`, `"barText3":"已选 2 个 · 当前视图 1"`, `"headPartial3":true`,
		`"emptyKept":"a,c"`, `"barTextEmpty":"已选 2 个 · 当前视图 0"`,
		`"checkedAfterEmpty":2`, `"afterPrune":"a"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("acc multi select 输出缺少 %q: %s", want, got)
		}
	}
}

// TestAppJSAccBatchPauseResume 选中批量只做暂停 / 恢复选号：目标按状态过滤（已禁用、
// 已是目标状态的跳过）、顺序打单号接口、「只留已选」按整池算且在剩余可选为 0 时拦下。
func TestAppJSAccBatchPauseResume(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; acc batch pause/resume test skipped")
	}
	script := `const fs = require('fs'); const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('/* 选中批量（只做暂停 / 恢复选号）');
const e = src.indexOf('/* ── 模型');
if (s < 0 || e < 0) throw new Error('sel batch block not found');
const calls = [], toasts = [], questions = [];
let confirmAns = true, rendered = 0;
const handlers = {};
const mk = id => ({ addEventListener: (t, fn) => { handlers[id + ':' + t] = fn; } });
const els = { accSelBar: mk('accSelBar'), accSelAll: mk('accSelAll') };
const ctx = {
  String, Set, encodeURIComponent,
  $: id => els[id] || null,
  api: async p => { calls.push(p); return { ok: true }; },
  toast: (m, k) => toasts.push((k || '') + '|' + m),
  confirm: q => { questions.push(q); return confirmAns; },
  loadOverview: () => {},
  remarkText: (uid, name) => name || uid,
  accSel: new Set(),
  lastAccountsList: [], lastVisibleAccounts: [],
  renderAccounts: () => { rendered++; },
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(s, e), ctx);
const pool = [
  { uid: 'a', nickname: 'A', auth_state: 'ok' },
  { uid: 'b', nickname: 'B', auth_state: 'ok', paused: true },
  { uid: 'c', nickname: 'C', auth_state: 'disabled', disabled: true },
  { uid: 'd', nickname: 'D', auth_state: 'ok' },
];
ctx.lastAccountsList = pool; ctx.lastVisibleAccounts = pool;
const bar = handlers['accSelBar:click'];
const btn = act => ({ target: { closest: sel => (sel === 'button[data-sact]' ? { dataset: { sact: act } } : null) } });
(async () => {
  // 1) 暂停：勾了可用 / 已暂停 / 已禁用三个 → 只对可用那个发请求。
  ctx.accSel.clear(); ['a', 'b', 'c'].forEach(u => ctx.accSel.add(u));
  calls.length = 0; toasts.length = 0; questions.length = 0;
  await bar(btn('pause'));
  const pauseCalls = calls.join(','), pauseToast = toasts[0] || '', pauseQ = questions[0] || '';
  // 2) 恢复：只对已暂停的号发请求。
  ctx.accSel.clear(); ['b', 'c'].forEach(u => ctx.accSel.add(u));
  calls.length = 0; toasts.length = 0;
  await bar(btn('resume'));
  const resumeCalls = calls.join(',');
  // 3) 只留已选：勾 a → 暂停其余「可选」的号（b 已暂停、c 已禁用都不动），确认框报剩余数。
  ctx.accSel.clear(); ctx.accSel.add('a');
  calls.length = 0; toasts.length = 0; questions.length = 0;
  await bar(btn('keep'));
  const keepCalls = calls.join(','), keepQ = questions[0] || '';
  // 4) 只留已选但已选全是暂停/禁用 → 拦下，不发任何请求。
  ctx.accSel.clear(); ctx.accSel.add('b');
  calls.length = 0; toasts.length = 0; questions.length = 0;
  await bar(btn('keep'));
  const guardCalls = calls.length, guardToast = toasts[0] || '', guardQ = questions.length;
  // 5) 确认框取消 → 不发请求。
  ctx.accSel.clear(); ctx.accSel.add('a'); confirmAns = false;
  calls.length = 0;
  await bar(btn('pause'));
  const cancelCalls = calls.length;
  confirmAns = true;
  // 6) 取消选择：清集合并重画。
  ctx.accSel.add('d'); const before = ctx.accSel.size;
  await bar(btn('clear'));
  process.stdout.write(JSON.stringify({
    pauseCalls, pauseToast, pauseQ, resumeCalls, keepCalls, keepQ,
    guardCalls, guardToast, guardQ, cancelCalls,
    cleared: before === 2 && ctx.accSel.size === 0 && rendered > 0,
  }));
})();`
	f, err := os.CreateTemp(t.TempDir(), "acc-batch-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("acc batch node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"pauseCalls":"accounts/a/pause"`,
		`"pauseToast":"ok|批量暂停选号：成功 1 个"`,
		`对已选 3 个账号执行「暂停选号」？`,
		`其中 2 个已是目标状态或已禁用，会跳过。`,
		`"resumeCalls":"accounts/b/resume"`,
		`"keepCalls":"accounts/d/pause"`,
		`将暂停其余 1 个账号，池内只剩 1 个账号参与选号。`,
		`"guardCalls":0`, `"guardQ":0`, `"cancelCalls":0`, `"cleared":true`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("acc batch 输出缺少 %q: %s", want, got)
		}
	}
	if !strings.Contains(got, `"guardToast":"err|`) {
		t.Fatalf("acc batch 缺少数为零时的拦截提示: %s", got)
	}
}

// TestExpiryTotalCollapsed 跨账号合计必须默认收起：它和按账号的表叠在一起太吵
// （用户反馈）。<details> 不带 open 才收，写了 open 就等于没做。
func TestExpiryTotalCollapsed(t *testing.T) {
	raw, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	m := regexp.MustCompile(`<details([^>]*)>`).FindAllStringSubmatch(string(raw), -1)
	found := false
	for _, g := range m {
		if !strings.Contains(string(raw), "expTotalBody") {
			continue
		}
		if strings.Contains(g[1], "exp-total") {
			found = true
			if strings.Contains(g[1], "open") {
				t.Fatal("跨账号合计的 details 带 open，等于没收起")
			}
		}
	}
	if !found {
		t.Fatal("跨账号合计没有包在 <details class=\"exp-total\"> 里")
	}
}

// TestAppJSUsageDimColumnCounts 用量明细三个维度必须「表头格数 = 数据行格数 = 空态 colspan」。
// issue #32：usRow 一直输出缓存命中率单元格，但 usDimHead 的表头漏了「缓存命中率」，
// 导致 Completion 及其后所有列整体左移一格。此测试把三方计数钉死，防再次漂移。
func TestAppJSUsageDimColumnCounts(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; usage dim column test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const hs = src.indexOf('function usRow');
const he = src.indexOf('/* usTabsHtml');
if (hs < 0 || he < 0) throw new Error('usRow/usDimHead not found');
const ctx = { Number, String, RegExp, Math, Array, Object };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + 
  src.slice(hs, he) +
  '\nconst esc = s => String(s);' +
  '\nconst fmtTok = n => String(n);' +
  '\nconst fmtMs = n => String(n);' +
  '\nconst fmtRate = n => String(n);' +
  '\nconst fmtHit = () => "50%";' +
  '\nconst usMixBar = () => "";' +
  '\nthis.usRow = usRow; this.usDimHead = usDimHead; this.US_DIMS = US_DIMS;',
  ctx
);
const count = html => (html.match(/<(td|th)\b/g) || []).length;
const a = { requests: 1, errors: 0, prompt_tokens: 1, completion_tokens: 1, total_tokens: 2, avg_latency_ms: 1, avg_tokens_per_second: 1 };
const out = {};
for (const dim of ['account', 'model', 'realm']) {
  const m = ctx.US_DIMS[dim];
  const row = ctx.usRow('x', '', a, dim === 'account' ? '<td class=\"num\">cn</td><td>体验版</td>' : '', m.withPerf, '', dim === 'model' ? '<td class="num">¥1</td>' : '');
  out[dim] = { head: count(ctx.usDimHead(dim)), row: count(row), span: m.span };
}
process.stdout.write(JSON.stringify(out));`
	f, err := os.CreateTemp(t.TempDir(), "usdim-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("usage dim column test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	const want = `{"account":{"head":12,"row":12,"span":12},"model":{"head":9,"row":9,"span":9},"realm":{"head":8,"row":8,"span":8}}`
	if got != want {
		t.Fatalf("usage dim counts=%s want %s", got, want)
	}
}

// TestAppJSAllCalledFunctionsDefined 钉住「app.js 里被调用的函数都必须在同一文件里有定义」。
//
// 为什么需要（20261021 实证）：迁移到 miskano7545 分支时，balance 模块的 JS 是按
// 「函数名白名单」手工挑出来搬的，结果漏掉了被调用的底层工具 —— measureWidth /
// lineWidthFor / smoothPath / realmLabel / CHK_FALLBACK_W / fmtNum / fmtTokens。
// 现象：切到「余额趋势」页，视图能显示、标题正确、浏览器控制台**没有任何报错**，
// 只是表格 0 行、图表空白（loadBalance 内部的 try/catch 把异常吞了）。
// 现有守卫全都抓不到：TestAppJSSyntax 只查语法（未定义标识符是合法语法），
// TestAppJSTopLevelSmoke 只求值顶层（漏掉的函数只在点击后才调用）。
//
// 判据说明：只查「函数调用形态」—`name(` —— 并要求 name 满足以下之一：
//
//	a) 本文件里有定义：function name / const|let|var name
//	b) 是浏览器内置或关键字（白名单）
//
// 不做数据流分析（那是重新实现一个 JS 解析器），但足以拦住「搬代码漏函数」这类事故。
func TestAppJSAllCalledFunctionsDefined(t *testing.T) {
	src, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(src)

	// 去掉注释与字符串字面量，避免把注释里的 `foo(` 或字符串里的 `'a(b'` 当调用。
	//
	// 必须是**单遍扫描**，不能用「先删注释、再删字符串」的正则序列：那样字符串里的
	// `://`（例如一句「支持 http:// 与 socks5://」的提示文案）会被当成行注释起点，
	// 一路吃到行尾把后面的字符串开头引号也吞掉，此后整份源码的词法全错位——
	// 表现是一堆毫不相关的用例同时报「某函数未定义」。这里按真实词法顺序走一遍。
	js = stripJSCommentsAndStrings(js)

	// JS 关键字 / 运算符形态，不是函数调用。
	keywords := map[string]bool{
		"if": true, "for": true, "while": true, "switch": true, "catch": true,
		"function": true, "return": true, "typeof": true, "new": true, "await": true,
		"async": true, "delete": true, "void": true, "in": true, "of": true,
	}

	// 浏览器内置 / 语言内置：不在本文件定义，但必然可用。
	builtins := map[string]bool{
		"Number": true, "String": true, "Boolean": true, "Array": true, "Object": true,
		"Math": true, "JSON": true, "Date": true, "Promise": true, "Map": true, "Set": true,
		"WeakMap": true, "WeakSet": true,
		"RegExp": true, "Error": true, "TypeError": true, "RangeError": true,
		"isNaN": true, "isFinite": true, "parseInt": true, "parseFloat": true,
		"encodeURIComponent": true, "decodeURIComponent": true, "setTimeout": true,
		"clearTimeout": true, "setInterval": true, "clearInterval": true,
		"fetch": true, "requestAnimationFrame": true, "getComputedStyle": true,
		"alert": true, "confirm": true, "prompt": true, "structuredClone": true,
		// 标准 Web API / 常见回调参数（不是本文件定义的函数）
		"FormData": true, "TextEncoder": true, "TextDecoder": true, "Blob": true,
		"URLSearchParams": true, "URL": true, "matchMedia": true, "open": true,
		"addEventListener": true, "removeEventListener": true,
		// Promise 构造参数 / 回调形参：在定义处以参数形式出现，不在顶层定义
		"resolve": true, "reject": true, "callback": true,
	}

	defined := map[string]bool{}
	// 定义形态：function name，以及 const|let|var 声明里的**每一个**标识符
	// （`let a = 1, b = 2` 可能一行声明多个；`let mdProbeOf = () => undefined` 是箭头函数形态，
	// 旧正则只取声明列表里的第一个名字，把 mdProbeOf 误判成未定义）。
	declRe := regexp.MustCompile(`(?:const|let|var)\s+([^;\n]+)`)
	identRe := regexp.MustCompile(`([A-Za-z_$][\w$]*)\s*=`)
	funcRe := regexp.MustCompile(`function\s+([A-Za-z_$][\w$]*)`)
	for _, m := range funcRe.FindAllStringSubmatch(js, -1) {
		defined[m[1]] = true
	}
	for _, m := range declRe.FindAllStringSubmatch(js, -1) {
		for _, id := range identRe.FindAllStringSubmatch(m[1], -1) {
			defined[id[1]] = true
		}
	}

	// 收集所有调用：name( —— 排除方法调用 .name( 与属性访问
	callRe := regexp.MustCompile(`(?:^|[^.\w$])([A-Za-z_$][\w$]*)\s*\(`)
	missing := map[string]int{}
	n := 0
	for _, m := range callRe.FindAllStringSubmatch(js, -1) {
		name := m[1]
		n++
		if keywords[name] || builtins[name] || defined[name] {
			continue
		}
		missing[name]++
	}
	if n == 0 {
		t.Fatal("没有从 app.js 里扫到任何函数调用，正则可能失效（去注释/字符串的逻辑误伤了）")
	}
	if len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for k := range missing {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			t.Errorf("app.js 调用了 %s() 但本文件里没有定义（调用 %d 次）—— 典型成因：搬代码时漏搬底层工具函数；"+
				"运行时会在调用点抛 ReferenceError，若被 try/catch 吞掉则表现为「页面空白但无报错」", name, missing[name])
		}
	}
}

// TestAppJSBalanceWindowFilterWired 钉住「余额趋势」的窗口选择器与刷新按钮**真的接了事件**。
//
// 为什么需要（issue #186）：这两个控件在 index.html 里一直都在，loadBalance 也会读
// `#bhWindow.value`，但没人给它们绑事件——只有切视图才会重跑一次。用户改窗口、点刷新
// 全都没反应，看起来就是「时间筛选器失效」。
//
// 判据是行为而非字面：在 node + DOM 桩里调用绑上去的处理函数，看它有没有按当前窗口值
// 去取数据，而不是 grep 源码里有没有那两行。
func TestAppJSBalanceWindowFilterWired(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; balance filter wiring test skipped")
	}
	harness := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const inert = new Proxy(function () {}, {
  get(t, k) { if (k === Symbol.toPrimitive) return () => ''; return inert; },
  set() { return true; }, apply() { return inert; }, construct() { return inert; }, has() { return true; },
});
// 只有这两个控件给真对象：要读回 app.js 绑上去的 onchange/onclick 并调用它们。
const els = {};
function el(id) {
  if (!els[id]) els[id] = { id, value: '', innerHTML: '', textContent: '', style: {}, className: '', setAttribute() {}, getAttribute() { return null; }, querySelectorAll() { return []; }, addEventListener() {}, appendChild() {} };
  return els[id];
}
const fetched = [];
// 先把两个控件建出来：撤掉接线时 getElementById 不会被子调用，桩里没有它们就会
// 以「桩没拿到」这种看不清的错失败，而真正想说的是「没绑事件」。
el('bhWindow'); el('btnBalHist');
const sandbox = new Proxy({
  location: { hash: '#accounts' },   // 不要在加载期就落到 balhist，否则请求数是脏的
  history: { replaceState() {} },
  localStorage: { getItem: () => null, setItem() {} },
  navigator: { clipboard: { writeText: () => Promise.resolve() } },
  document: { getElementById: id => (id === 'bhWindow' || id === 'btnBalHist') ? el(id) : inert,
    querySelectorAll: () => [], querySelector: () => inert, addEventListener() {},
    documentElement: inert, head: inert, body: inert, createElement: () => inert, cookie: '' },
  fetch: u => { fetched.push(String(u)); return new Promise(() => {}); },  // 永不 resolve：只验「有请求发出」
  addEventListener() {}, removeEventListener() {},
  matchMedia: () => ({ matches: false, addEventListener() {} }),
  setInterval, clearInterval, setTimeout, clearTimeout,
  console, JSON, Math, Date, Number, String, Boolean, Object, Array, Promise, Map, Set, WeakMap, RegExp, Error, TypeError, isNaN, parseInt, parseFloat, encodeURIComponent, decodeURIComponent, URL, Symbol, Proxy, Reflect,
}, { get(t, k) { return t[k]; }, has() { return true; } });
sandbox.window = sandbox; sandbox.globalThis = sandbox;
vm.createContext(sandbox);
try { vm.runInContext("'use strict';\n" + src, sandbox, { filename: 'app.js' }); }
catch (e) { console.log('LOAD FAIL: ' + (e && e.stack ? e.stack : e)); process.exit(2); }

function fail(m) { console.log('FAIL: ' + m); process.exit(1); }
const w = els.bhWindow, b = els.btnBalHist;
if (!w) fail('桩没拿到 #bhWindow');
if (typeof w.onchange !== 'function') fail('#bhWindow 没有绑定 onchange —— 改了窗口不会重新取数（issue #186）');
w.value = '1'; w.onchange();
if (!fetched.some(u => u.indexOf('api/balance_history?days=1') >= 0))
  fail('改窗口后没有按 days=1 取数，实际请求：' + JSON.stringify(fetched));
if (!b) fail('桩没拿到 #btnBalHist');
if (typeof b.onclick !== 'function') fail('#btnBalHist 没有绑定 onclick —— 刷新按钮是死的');
const before = fetched.length;
w.value = '7'; b.onclick();
if (fetched.length <= before) fail('点刷新没有重新取数');
const last = fetched[fetched.length - 1];
if (last.indexOf('days=7') < 0) fail('刷新用的是过期的窗口值，实际请求：' + last);
console.log('OK');
process.exit(0);
`
	hf, err := os.CreateTemp(t.TempDir(), "balwire-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hf.WriteString(harness); err != nil {
		t.Fatal(err)
	}
	hf.Close()
	out, err := exec.Command(node, hf.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("余额趋势控件接线测试失败: %v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("OK")) {
		t.Fatalf("余额趋势控件接线测试未通过:\n%s", out)
	}
}

// stripJSCommentsAndStrings 单遍去掉 JS 注释与字符串字面量（保留换行，其余字符
// 用空格占位，避免把相邻标识符粘成一个）。
//
// 为什么不能用正则序列：字符串里的 `://` 会被「删行注释」那条规则当成注释起点，
// 吃掉行尾——连后面的引号一起没了，之后整份源码的引号配对全部错位，一堆无关用例
// 同时报「函数未定义」。这里按真实词法顺序扫：见到引号就进字符串态、见到 `/` 才判
// 注释，两者互不吃掉对方。
func stripJSCommentsAndStrings(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	n := len(src)
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == '/' && i+1 < n && src[i+1] == '/':
			for i < n && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && src[i+1] == '*':
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			i += 2
		case c == '\'' || c == '"' || c == '`':
			quote := c
			i++
			for i < n {
				if src[i] == '\\' && quote != '`' {
					i += 2
					continue
				}
				if src[i] == quote {
					i++
					break
				}
				// 普通引号不允许跨行：遇到换行就认为字符串被截断，回退成代码继续扫，
				// 免得一个坏引号把后面整份文件都吞成字符串。
				if quote != '`' && src[i] == '\n' {
					b.WriteByte('\n')
					i++
					break
				}
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			b.WriteByte(' ')
		case c == '\n':
			b.WriteByte('\n')
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// TestAppJSThemeThreeState 主题按钮三态（跟随系统 → 浅色 → 深色 → 跟随系统）：
// 每次点击都翻可见外观；回到「跟随系统」必须删键（不是写 auto）；系统深浅色切换要经
// MediaQueryList 的 change 才生效（window 的 change 收不到，原来那行是残留）。
func TestAppJSThemeThreeState(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; theme test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('/* ── 主题'), e = src.indexOf('/* ── 手机抽屉导航');
if (s < 0 || e < 0) throw new Error('theme block not found');
const slice = src.slice(s, e);
function mk(store, sysLight) {
  const els = {
    icoTheme: { innerHTML: '' },
    btnTheme: { title: '', attrs: {}, setAttribute(k, v) { this.attrs[k] = v; } },
  };
  const ctx = {
    localStorage: {
      getItem: k => (Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null),
      setItem: (k, v) => { store[k] = String(v); },
      removeItem: k => { delete store[k]; },
    },
    document: { documentElement: { dataset: {} } },
    $: id => els[id],
    matchMedia: q => ({ matches: q.indexOf('light') >= 0 ? sysLight : !sysLight, addEventListener: (t, cb) => { if (t === 'change') ctx.mqCb = cb; } }),
    mqCb: null,
  };
  vm.createContext(ctx);
  vm.runInContext("'use strict';const LS_THEME = 'wb2api.theme';let theme = localStorage.getItem(LS_THEME) || 'auto';" + slice +
    "\nthis.themeNow=()=>theme;", ctx);
  return { ctx, els, store };
}
const out = {};
// A) 系统浅色 + 无偏好：首屏浅色；点一下 → 深色（存键）；再点 → 跟随系统（删键）
const a = mk({}, true);
out.a0 = a.ctx.document.documentElement.dataset.theme;
out.a0title = a.els.btnTheme.title;
a.els.btnTheme.onclick();
out.a1 = a.ctx.document.documentElement.dataset.theme;
out.a1theme = a.ctx.themeNow();
out.a1store = a.store['wb2api.theme'] || '';
a.els.btnTheme.onclick();
out.a2 = a.ctx.document.documentElement.dataset.theme;
out.a2theme = a.ctx.themeNow();
out.a2key = !('wb2api.theme' in a.store);
// B) 系统深色：auto(深) → 浅(显式) → 深(显式) → auto(深，删键)
const b = mk({}, false);
out.b0 = b.ctx.document.documentElement.dataset.theme;
b.els.btnTheme.onclick(); out.b1 = b.ctx.themeNow() + '/' + b.ctx.document.documentElement.dataset.theme;
b.els.btnTheme.onclick(); out.b2 = b.ctx.themeNow() + '/' + b.ctx.document.documentElement.dataset.theme;
b.els.btnTheme.onclick(); out.b3 = b.ctx.themeNow() + '/' + b.ctx.document.documentElement.dataset.theme + '/' + !('wb2api.theme' in b.store);
out.b3title = b.els.btnTheme.title;
// C) auto 下经 MediaQueryList 监听跟随；显式锁定后不跟（回调存在但不动主题）
const d = mk({}, false);
d.els.btnTheme.onclick(); // → 显式浅色
if (d.ctx.mqCb) d.ctx.mqCb();
out.dLocked = d.ctx.themeNow() + '/' + d.ctx.document.documentElement.dataset.theme;
process.stdout.write(JSON.stringify(out));`
	f, err := os.CreateTemp(t.TempDir(), "theme-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("theme node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"a0":"light"`, `跟随系统（当前：浅色）`,
		`"a1":"dark"`, `"a1theme":"dark"`, `"a1store":"dark"`,
		`"a2":"light"`, `"a2theme":"auto"`, `"a2key":true`,
		`"b0":"dark"`, `"b1":"light/light"`, `"b2":"dark/dark"`, `"b3":"auto/dark/true"`,
		`当前：跟随系统（当前：深色）`,
		`"dLocked":"light/light"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("theme 输出缺少 %q: %s", want, got)
		}
	}
}

// 回归验证：补回 btnTokenUnit 后，app.js 顶层加载不得因缺少 tokenUnitStyle 抛 ReferenceError，
// 且切换到中文单位制时 zhTokenUnits 必须已声明并正常格式化（账号表 formatTokenCount 与用量页 fmtTok 一致）。
func TestAppJSTokenUnitToggle(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; token unit toggle test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
function run(initUnit) {
  const store = initUnit ? { 'wb2api.tokenUnit': initUnit } : {};
  const listeners = {};
  const btn = {
    textContent: '',
    addEventListener(ev, fn) { listeners[ev] = fn; },
  };
  const inert = new Proxy(function () {}, {
    get(t, k) { if (k === Symbol.toPrimitive) return () => ''; return inert; },
    set() { return true; },
    apply() { return inert; },
    construct() { return inert; },
    has() { return true; },
  });
  const ctx = {
    location: { hash: '#accounts' },
    history: { replaceState() {} },
    localStorage: {
      getItem: k => (k in store ? store[k] : null),
      setItem: (k, v) => { store[k] = String(v); },
      removeItem: k => { delete store[k]; },
    },
    navigator: { clipboard: { writeText: () => Promise.resolve() } },
    document: {
      querySelectorAll: () => [],
      querySelector: () => inert,
      getElementById: id => (id === 'btnTokenUnit' ? btn : inert),
      addEventListener() {},
      documentElement: inert, head: inert, body: inert,
      createElement: () => inert, cookie: '',
    },
    fetch: () => new Promise(() => {}),
    addEventListener() {}, removeEventListener() {},
    matchMedia: () => ({ matches: false, addEventListener() {} }),
    setInterval: () => 0, clearInterval() {}, setTimeout: () => 0, clearTimeout() {},
    console, JSON, Math, Date, Number, String, Boolean, Object, Array, Promise, Map, Set, WeakMap, RegExp, Error, TypeError, isNaN, parseInt, parseFloat, encodeURIComponent, decodeURIComponent, URL, Symbol, Proxy, Reflect,
  };
  ctx.window = ctx; ctx.globalThis = ctx;
  vm.createContext(ctx);
  vm.runInContext(src + "\nthis.__api = { formatTokenCount, fmtTok, toggleTokenUnit, getStyle: () => tokenUnitStyle };", ctx, { filename: 'app.js' });
  return { btn, listeners, store, api: ctx.__api };
}

const a = run(null);
const out = {
  initLabel: a.btn.textContent,
  enFmt: a.api.formatTokenCount(187100000),
  enUsage: a.api.fmtTok(187100000),
};
a.listeners.click();
out.zhLabel = a.btn.textContent;
out.zhStore = a.store['wb2api.tokenUnit'];
out.zhFmt = a.api.formatTokenCount(187100000);
out.zhUsage = a.api.fmtTok(187100000);
out.zhSmall = a.api.formatTokenCount(5000);
const b = run('zh');
out.restoredLabel = b.btn.textContent;
out.restoredFmt = b.api.formatTokenCount(125000);
process.stdout.write(JSON.stringify(out));`
	f, err := os.CreateTemp(t.TempDir(), "token-unit-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("token unit toggle test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"initLabel":"单位：英文"`,
		`"enFmt":"187.1m"`,
		`"enUsage":"187.10M"`,
		`"zhLabel":"单位：中文"`,
		`"zhStore":"zh"`,
		`"zhFmt":"1.9亿"`,
		`"zhUsage":"1.87亿"`,
		`"zhSmall":"5000"`,
		`"restoredLabel":"单位：中文"`,
		`"restoredFmt":"12.5万"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("token unit 输出缺少 %q: %s", want, got)
		}
	}
}

// TestAppJSSpeedPlanGroups 吐字速率按套餐分组：组内均值 = ΣV/ΣVN（按样本数加权，
// 不能对均值再平均）；vn=0 → rate=null（断线，不画成 0 tok/s）；无套餐归 unknown(未分类)。
func TestAppJSSpeedPlanGroups(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; speed plan group test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const g1 = src.indexOf('const SPEED_PLAN_ORDER');
const g2 = src.indexOf('/* drawSpeedLines');
const p1 = src.indexOf('function parsePointTime');
const p2 = src.indexOf('function fmtTokTimeLabel');
if ([g1, g2, p1, p2].some(v => v < 0)) throw new Error('speed group helpers not found');
const ctx = { Date, Number, String, Math, RegExp, isNaN, Array, Object, Set };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(p1, p2) + src.slice(g1, g2) +
  '\nconst PLAN_LABELS = { free: "免费版", trial: "体验版", activity: "活动号", standard: "标准版" };' +
  '\nlet usagePlans = { u1: { plan: "standard" }, u2: { plan: "trial" }, u3: { plan: "trial" } };' +
  '\nlet usageData = { tps_by_account: [' +
  '{ uid: "u1", points: [{ t: "2026-12-15T10", scope: "hour", v: 100, vn: 1 }] },' +
  '{ uid: "u2", points: [{ t: "2026-12-15T10", scope: "hour", v: 200, vn: 1 }, { t: "2026-12-15T11", scope: "hour", v: 0, vn: 0 }] },' +
  '{ uid: "u3", points: [{ t: "2026-12-15T10", scope: "hour", v: 600, vn: 3 }] },' +
  '{ uid: "ux", points: [{ t: "2026-12-15T10", scope: "hour", v: 50, vn: 1 }] }' +
  '] };' +
  '\nthis.speedPlanGroups = speedPlanGroups;', ctx);
const g = ctx.speedPlanGroups();
process.stdout.write(JSON.stringify(g.map(x => ({ plan: x.plan, label: x.label, pts: x.pts.map(p => [p.raw, p.rate, p.vn]) }))));`
	f, err := os.CreateTemp(t.TempDir(), "speedplan-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("speed plan group node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	const want = `[{"plan":"standard","label":"标准版","pts":[["2026-12-15T10",100,1]]},{"plan":"trial","label":"体验版","pts":[["2026-12-15T10",200,4],["2026-12-15T11",null,0]]},{"plan":"unknown","label":"未分类","pts":[["2026-12-15T10",50,1]]}]`
	if got != want {
		t.Fatalf("speed plan groups = %s\n want %s", got, want)
	}
}

// 模型页「借调国际号」按钮：仅 cn: 条目且 realm_join_available=true 时渲染；
// on/off 文案与 class 可区分，点一下 POST realm_join（裸模型名）并刷新列表。
func TestAppJSModelRealmJoinButton(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; realm join button test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function mdRowHtml');
const end = src.indexOf('function renderModels');
if (start < 0 || end < 0) throw new Error('mdRowHtml region not found');
const esc = s => String(s == null ? '' : s)
  .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
  .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
const rowCtx = {
  esc,
  rateCell: () => '<td>RATE</td>',
  outCell: () => '<td>OUT</td>',
  mdAvailabilityTag: () => '',
  BUSY_WORDS: {},
};
vm.createContext(rowCtx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.mdRowHtml=mdRowHtml;', rowCtx);
const base = { id: 'cn:deepseek-v4.1-flash', name: 'DS', supported_efforts: [], image_generation: false };
const on = rowCtx.mdRowHtml(Object.assign({}, base, { realm_join_available: true, realm_join: true }), null);
const off = rowCtx.mdRowHtml(Object.assign({}, base, { realm_join_available: true, realm_join: false }), null);
const unavail = rowCtx.mdRowHtml(Object.assign({}, base, { realm_join_available: false, realm_join: true }), null);
const glob = rowCtx.mdRowHtml({ id: 'global:deepseek-v4.1-flash', name: 'DSG', supported_efforts: [], image_generation: false, realm_join_available: true, realm_join: true }, null);
const missing = rowCtx.mdRowHtml(Object.assign({}, base), null);

const cs = src.indexOf("$('mdBody').addEventListener('click'");
const ce = src.indexOf('function resetModelFilter');
if (cs < 0 || ce < 0) throw new Error('mdBody click listener not found');
let handler = null;
const calls = { toast: [], render: 0, load: 0 };
const clickCtx = {
  esc,
  copyText: async () => {},
  toast: (msg, cls) => calls.toast.push({ msg, cls }),
  $: id => ({ addEventListener: (ev, fn) => { if (ev === 'click') handler = fn; } }),
  mdTestResults: {},
  renderModels: () => { calls.render++; },
  loadModels: async () => { calls.load++; },
  lastAccountsList: [],
  mdFavs: new Set(),
  mdAll: [{ id: 'cn:deepseek-v4.1-flash', realm_join: false }],
  api: async () => { throw new Error('unexpected api call'); },
  document: { querySelector: () => null },
};
vm.createContext(clickCtx);
vm.runInContext("'use strict';\n" + src.slice(cs, ce), clickCtx);
if (!handler) throw new Error('click handler not bound');
async function run() {
  let apiPath = '', apiBody = '';
  clickCtx.api = async (path, opts) => { apiPath = path; apiBody = (opts && opts.body) || ''; return { ok: true }; };
  const jb = { dataset: { joinId: 'cn:deepseek-v4.1-flash' }, disabled: false,
    closest: sel => sel === 'button[data-join-id]' ? jb : null };
  await handler({ target: jb });
  const enableOk = apiPath === 'realm_join' &&
    apiBody === JSON.stringify({ model: 'deepseek-v4.1-flash', enabled: true }) &&
    calls.load === 1 && clickCtx.mdAll[0].realm_join === true && jb.disabled === true &&
    calls.toast[calls.toast.length - 1].msg.includes('已开启 deepseek-v4.1-flash 借调国际号（保存即生效）') &&
    calls.toast[calls.toast.length - 1].cls === 'ok';

  const jb2 = { dataset: { joinId: 'cn:deepseek-v4.1-flash' }, disabled: false,
    closest: sel => sel === 'button[data-join-id]' ? jb2 : null };
  await handler({ target: jb2 });
  const disableOk = apiBody === JSON.stringify({ model: 'deepseek-v4.1-flash', enabled: false }) &&
    calls.load === 2 && clickCtx.mdAll[0].realm_join === false &&
    calls.toast[calls.toast.length - 1].msg.includes('已关闭 deepseek-v4.1-flash 借调国际号（保存即生效）');

  clickCtx.api = async () => { throw new Error('boom'); };
  const jb3 = { dataset: { joinId: 'cn:deepseek-v4.1-flash' }, disabled: false,
    closest: sel => sel === 'button[data-join-id]' ? jb3 : null };
  await handler({ target: jb3 });
  const failOk = jb3.disabled === false && calls.load === 2 &&
    calls.toast[calls.toast.length - 1].cls === 'err' &&
    calls.toast[calls.toast.length - 1].msg.includes('借调国际号失败：boom');

  process.stdout.write(JSON.stringify({
    onBtn: on.includes('data-join-id="cn:deepseek-v4.1-flash"') && on.includes('md-join on') && on.includes('已借调国际号') && on.includes('pool.realm_pool_join'),
    offBtn: off.includes('data-join-id="cn:deepseek-v4.1-flash"') && !off.includes('md-join on') && off.includes('>借调国际号</button>'),
    unavailNone: !unavail.includes('data-join-id'),
    globalNone: !glob.includes('data-join-id'),
    missingNone: !missing.includes('data-join-id'),
    enableOk, disableOk, failOk,
  }));
}
run().catch(e => { console.error(e); process.exit(1); });`
	f, err := os.CreateTemp(t.TempDir(), "realm-join-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("realm join node test failed: %v\n%s", err, out)
	}
	const want = `{"onBtn":true,"offBtn":true,"unavailNone":true,"globalNone":true,"missingNone":true,` +
		`"enableOk":true,"disableOk":true,"failOk":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("realm join=%s\nwant %s", out, want)
	}
}

// 用量页「使用日历」：GitHub contribution 风格渲染 + 悬停/钉住浮层。
func TestAppJSUsageCalendar(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; usage calendar test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function usCalParse(');
const end = src.indexOf('/* renderUsageChart 画堆叠柱状图。');
if (start < 0 || end < 0 || end <= start) throw new Error('usage calendar helpers not found');
function mkClassList() {
  const on = {};
  return {
    add: k => { on[k] = true; },
    remove: k => { delete on[k]; },
    contains: k => !!on[k],
    toggle: (k, v) => { if (v === undefined) { if (on[k]) delete on[k]; else on[k] = true; } else if (v) on[k] = true; else delete on[k]; },
  };
}
const focusHost = { textContent: '' };
const noteHost = { textContent: '' };
const legendHost = { innerHTML: '' };
const tip = { innerHTML: '', style: {}, classList: mkClassList() };
const host = {
  innerHTML: '', clientWidth: 760,
  getBoundingClientRect: () => ({ left: 0, top: 0, width: 760, height: 220 }),
  querySelector: sel => sel === '.us-cal-tip' ? tip : null,
};
const nodes = { usCal: host, usCalNote: noteHost, usCalLegend: legendHost, usChart: focusHost };
const ctx = {
  Date, Number, String, Math, RegExp, isNaN, Set, Map, Array, Object, Infinity, JSON,
  document: { getElementById: id => nodes[id] || null },
  $: id => nodes[id] || null,
  esc: s => String(s == null ? '' : s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#39;'),
  fmtNum: v => {
    const n = Number(v) || 0;
    const parts = String(Math.abs(n)).split('.');
    let s = parts[0].replace(/\B(?=(\d{3})+(?!\d))/g, ',');
    if (parts[1]) s += '.' + parts[1];
    return (n < 0 ? '-' : '') + s;
  },
  fmtTok: n => {
    n = Number(n || 0);
    if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
    if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
    if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
    return String(n);
  },
  measureWidth: () => 760,
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.renderUsageCalendar=renderUsageCalendar; this.usCalTipHtml=usCalTipHtml;', ctx);

const data = {
  from: '2024-01-23', to: '2024-02-03', since: 'h:2023-12-01T10', generated: '2026-12-27T18:00:00+08:00',
  days: [
    { day: '2024-01-25', requests: 1234, errors: 3, prompt_tokens: 800000, completion_tokens: 200000, total_tokens: 1000000, cache_hit_tokens: 900000, cache_miss_tokens: 100000, credits: 123.456 },
    { day: '2024-01-26', requests: 50, errors: 0, prompt_tokens: 400000, completion_tokens: 100000, total_tokens: 500000, cache_hit_tokens: 300000, cache_miss_tokens: 200000, credits: 12.5 },
    { day: '2024-01-27', requests: 7, errors: 0, prompt_tokens: 80000, completion_tokens: 20000, total_tokens: 100000, cache_hit_tokens: 0, cache_miss_tokens: 0, credits: 0 },
    { day: '2024-01-28', requests: 3, errors: 1, prompt_tokens: 8000, completion_tokens: 2000, total_tokens: 10000, cache_hit_tokens: 9000, cache_miss_tokens: 1000, credits: 1.25 },
    { day: '2024-01-29', requests: 2, errors: 0, prompt_tokens: 0, completion_tokens: 0, total_tokens: 0, cache_hit_tokens: 0, cache_miss_tokens: 0, credits: 0 },
    { day: '2024-01-31', requests: 0, errors: 0, prompt_tokens: 0, completion_tokens: 0, total_tokens: 0, cache_hit_tokens: 0, cache_miss_tokens: 0, credits: 0 },
  ],
};
const tip25 = ctx.usCalTipHtml('2024-01-25', data.days[0]);
const tip27 = ctx.usCalTipHtml('2024-01-27', data.days[2]);
const tipNo = ctx.usCalTipHtml('2024-01-23', undefined);
const tipZeroReq = ctx.usCalTipHtml('2024-01-31', data.days[5]);
const tipOk = tip25.includes('01-25 周四') && tip25.includes('请求 1,234（失败 3）') &&
  tip25.includes('总 tokens 1.00M') && tip25.includes('输入 800.0k / 输出 200.0k') &&
  tip25.includes('缓存命中 90%') && tip25.includes('积分 123.46');
const tipOk2 = tip27.includes('缓存命中 —') && tipNo.includes('无用量') && tipZeroReq.includes('无用量');

ctx.renderUsageCalendar(data);
const html = host.innerHTML;
const legendHtml = legendHost.innerHTML;
const cells = [...html.matchAll(/<button type="button" class="([^"]*)" data-uscal-day="([^"]+)" data-level="(\d)" aria-label="([^"]*)"/g)]
  .map(m => ({ cls: m[1], day: m[2], level: Number(m[3]), aria: m[4] }));
const byDay = {};
cells.forEach(c => { byDay[c.day] = c; });
const beforeEmpty = {
  weeks: html.includes('data-weeks="2"') &&
    html.includes('grid-template-columns:22px repeat(2,12px)') &&
    html.includes('grid-template-rows:14px repeat(7,12px)') &&
    html.includes('width:max-content') &&
    !html.includes('minmax(0,1fr)') && !html.includes('width:100%'),
  cells: cells.length,
  pads: (html.match(/class="us-cal-pad"/g) || []).length,
  months: html.includes('>1月<') && html.includes('>2月<'),
  dows: html.includes('>一<') && html.includes('>三<') && html.includes('>五<'),
  levels: byDay['2024-01-25'] && byDay['2024-01-25'].level === 4 &&
    byDay['2024-01-26'] && byDay['2024-01-26'].level === 3 &&
    byDay['2024-01-27'] && byDay['2024-01-27'].level === 2 &&
    byDay['2024-01-28'] && byDay['2024-01-28'].level === 1 &&
    byDay['2024-01-29'] && byDay['2024-01-29'].level === 1 &&
    byDay['2024-01-31'] && byDay['2024-01-31'].level === 0 &&
    byDay['2024-01-31'].cls.includes('is-empty') &&
    byDay['2024-01-23'] && byDay['2024-01-23'].level === 0 &&
    byDay['2024-01-23'].cls.includes('is-empty'),
  ariaAll: cells.length > 0 && cells.every(c => c.aria.length > 0),
  ariaDetail: !!(byDay['2024-01-25'] && byDay['2024-01-25'].aria.includes('请求 1,234') &&
    byDay['2024-01-25'].aria.includes('总 tokens 1.00M') &&
    byDay['2024-01-23'].aria.includes('无用量')),
  noNativeTitle: !/\btitle=/.test(html),
  legend: legendHtml.includes('少') && legendHtml.includes('多') &&
    (legendHtml.match(/class="us-cal-sw"/g) || []).length === 5 &&
    legendHtml.includes('每格=一天') && legendHtml.includes('颜色=当日总 tokens（分档）') &&
    legendHtml.includes('空白=无用量'),
  note: noteHost.textContent.includes('近 ~2 周') && noteHost.textContent.includes('记录自 2023-12-01') &&
    noteHost.textContent.includes('每格一天，色深=当日总 tokens'),
};
function fakeCell(day) {
  return {
    classList: mkClassList(),
    getAttribute: k => k === 'data-uscal-day' ? day : null,
    getBoundingClientRect: () => ({ left: 100, top: 50, width: 12, height: 12 }),
  };
}
const fc25 = fakeCell('2024-01-25');
host.onmousemove({ target: fc25 });
const hoverOk = tip.classList.contains('show') &&
  tip.innerHTML.includes('01-25 周四') && tip.innerHTML.includes('请求 1,234') &&
  tip.innerHTML.includes('总 tokens 1.00M') && tip.innerHTML.includes('缓存命中 90%') &&
  tip.innerHTML.includes('积分 123.46') && fc25.classList.contains('is-hover') &&
  tip.style.left === '106px' && tip.style.top === '50px';
host.onmouseleave();
const leaveHiddenOk = !tip.classList.contains('show') && !fc25.classList.contains('is-hover');
host.onclick({ target: fc25 });
const pinOk = fc25.classList.contains('is-pinned') && tip.classList.contains('show') &&
  tip.innerHTML.includes('01-25 周四');
host.onmouseleave();
const pinnedLeaveOk = tip.classList.contains('show') && tip.innerHTML.includes('总 tokens 1.00M') &&
  fc25.classList.contains('is-pinned');
host.onclick({ target: fc25 });
const unpinOk = !fc25.classList.contains('is-pinned') && !tip.classList.contains('show');
host.onclick({ target: fc25 });
host.onclick({ target: { getAttribute: () => null } });
const blankUnpinOk = !fc25.classList.contains('is-pinned') && !tip.classList.contains('show');

ctx.renderUsageCalendar({ days: [], from: '2024-01-23', to: '2024-02-03' });
const emptyState = host.innerHTML.includes('us-empty');
ctx.renderUsageCalendar({ error: 'boom' });
const errorState = host.innerHTML.includes('us-empty') && host.innerHTML.includes('读取失败：boom') &&
  noteHost.textContent === '—' && legendHost.innerHTML === '';
process.stdout.write(JSON.stringify({
  tipOk, tipOk2,
  weeks: beforeEmpty.weeks,
  cells: beforeEmpty.cells,
  pads: beforeEmpty.pads,
  months: beforeEmpty.months,
  dows: beforeEmpty.dows,
  levels: beforeEmpty.levels,
  ariaAll: beforeEmpty.ariaAll,
  ariaDetail: beforeEmpty.ariaDetail,
  noNativeTitle: beforeEmpty.noNativeTitle,
  legend: beforeEmpty.legend,
  note: beforeEmpty.note,
  hoverOk, leaveHiddenOk, pinOk, pinnedLeaveOk, unpinOk, blankUnpinOk,
  emptyState, errorState,
}));`
	f, err := os.CreateTemp(t.TempDir(), "usage-calendar-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("usage calendar node test failed: %v\n%s", err, out)
	}
	const want = `{"tipOk":true,"tipOk2":true,"weeks":true,"cells":12,"pads":2,"months":true,"dows":true,` +
		`"levels":true,"ariaAll":true,"ariaDetail":true,"noNativeTitle":true,"legend":true,` +
		`"note":true,"hoverOk":true,"leaveHiddenOk":true,"pinOk":true,"pinnedLeaveOk":true,` +
		`"unpinOk":true,"blankUnpinOk":true,"emptyState":true,"errorState":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("usage calendar=%s\nwant %s", out, want)
	}
}
