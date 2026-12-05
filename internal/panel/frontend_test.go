package panel

import (
	"bytes"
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
const sandbox = new Proxy({
  location: { hash: process.env.SMOKE_HASH || '#taskscenter' },
  history: { replaceState() {} },
  localStorage: { getItem: () => null, setItem() {} },
  navigator: { clipboard: { writeText: () => Promise.resolve() } },
  document: { querySelectorAll: () => [], querySelector: () => inert, getElementById: () => inert, addEventListener() {}, documentElement: inert, head: inert, body: inert, createElement: () => inert, cookie: '' },
  fetch: () => new Promise(() => {}),
  addEventListener() {}, removeEventListener() {},
  matchMedia: () => ({ matches: false, addEventListener() {} }),
  setInterval, clearInterval, setTimeout, clearTimeout,
  console, JSON, Math, Date, Number, String, Boolean, Object, Array, Promise, Map, Set, WeakMap, RegExp, Error, TypeError, isNaN, parseInt, parseFloat, encodeURIComponent, decodeURIComponent, URL, Symbol, Proxy, Reflect,
}, { get(t, k) { return t[k]; }, has() { return true; } });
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
	for _, hash := range []string{"#taskscenter", "#accounts", "#usage", "#models", "#config", "#logs", "#events", "#packages", "#modelrules"} {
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

// 错误汇总样本列：正文用截断的 sample，title 必须用未截断的 sample_full。
// 两者曾是同一个字段，悬停看到的就是同一段残句（issue #61）。
func TestAppJSErrorSummaryTitleUsesFullSample(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; error summary title test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const escStart = src.indexOf('function esc(');
const escEnd = src.indexOf('function ago(');
const start = src.indexOf('function renderErrorSummary');
const end = src.indexOf('function renderRequestMetrics');
if ([escStart, escEnd, start, end].some(v => v < 0)) throw new Error('error summary region not found');
const els = {};
const store = { 'wb2api.errReadAt': '1700000000' };
const ctx = { String, Math, localStorage: { getItem: k => (k in store ? store[k] : null) },
  $: id => (els[id] = els[id] || { innerHTML: '', textContent: '' }) };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(escStart, escEnd) + src.slice(start, end) +
  '\nthis.renderErrorSummary=renderErrorSummary; this.esc=esc;', ctx);
const full = 'WARN: [upstream] chat_stream acct=a(1): upstream 400 model_blocked body={"code":11102,"msg":"model [x] not found","requestId":"req-1"}';
const short = 'WARN: keepalive a(1): boom';
ctx.renderErrorSummary({ scanned: 2, updated_at: '12:00:00', rows: [
  { sev: 'warn', kind: 'k1', count: 1, sample: full.slice(0, 30), sample_full: full, last_unix: 1699999999 },
  { sev: 'warn', kind: 'k2', count: 1, sample: short, last_unix: 1700000001 },
]});
const body = els.errBody.innerHTML;
process.stdout.write(JSON.stringify({
  fullInTitle: body.includes('title="' + ctx.esc(full) + '"'),
  cellTruncated: body.includes('">' + ctx.esc(full.slice(0, 30)) + '</td>'),
  fallbackTitle: body.includes('title="' + ctx.esc(short) + '"'),
  // 已读标记之前的行灰掉，之后的行保持原样；note 里报已读条数（issue #288）
  readDimmed: body.includes('class="is-read lv-w"') && body.split('is-read').length === 2,
  notedReadCount: els.errNote.textContent.includes('已读 1'),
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
	const want = `{"fullInTitle":true,"cellTruncated":true,"fallbackTitle":true,"readDimmed":true,"notedReadCount":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("error summary title=%s want %s", out, want)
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
const ctx = { Date, Number, String, Math, RegExp, isNaN };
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
const end = src.indexOf('function reqModelText');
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

// 精确剩余天数聚合、账号内按总余额钳制、无到期批次不进入图表。
func TestAppJSExpirySummary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry summary test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const PK_ACCOUNT_COLORS');
const end = src.indexOf('function renderExpiryDistribution');
if (start < 0 || end < 0) throw new Error('expiry summary functions not found');
const ctx = { Date, Math, Number, String, Map, Array, Object, isFinite };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.summarizeCreditDays = summarizeCreditDays; this.pkAccountColorMap = pkAccountColorMap;', ctx);
const day = 86400000, now = 100000;
const out = ctx.summarizeCreditDays([
  { uid: 'a', remain: 100, packages: [
    { name: 'soon-a', remain: 30, expires_at: now + day },
    { name: 'later', remain: 70, expires_at: now + 7 * day },
  ] },
  { uid: 'b', remain: 55, packages: [
    { name: 'soon-b', remain: 20, expires_at: now + day },
    { name: 'unknown', remain: 5, end_time: '' },
  ] },
  { uid: 'err', error: 'offline' },
], now);
process.stdout.write(JSON.stringify({
  rows: out.rows.map(row => ({ days: row.days, credits: row.credits })),
  accountCount: out.accountCount,
  unavailable: out.unavailable,
  colorA: ctx.pkAccountColorMap([{ uid: 'b' }, { uid: 'a' }]).get('a'),
  colorB: ctx.pkAccountColorMap([{ uid: 'a' }, { uid: 'b' }]).get('b'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "expiry-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry summary node test failed: %v\n%s", err, out)
	}
	const want = `{"rows":[{"days":1,"credits":50},{"days":7,"credits":70}],"accountCount":3,"unavailable":1,"colorA":"#4f8cff","colorB":"#25b08b"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("expiry summary=%s want %s", out, want)
	}
}

// 到期分布每行是 <details>：summary 里仍是色条 + 该日合计，展开后逐段给出
// 账号 / 来源 / 金额 / 到期时间（issue #294：段宽接近时肉眼分不出 27 和 30）。
func TestAppJSExpiryRowsExpandToAmounts(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry rows test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const PK_ACCOUNT_COLORS');
const end = src.indexOf('function pkDetailCompare');
if (start < 0 || end < 0) throw new Error('expiry render functions not found');
const host = { innerHTML: '' };
const ctx = {
  Date, Math, Number, String, Map, Array, Object, isFinite,
  $: () => host,
  esc: s => String(s),
  fmtTok: n => String(n),
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.renderExpiryDistribution = renderExpiryDistribution;', ctx);
const day = 86400000, now = 100000;
ctx.renderExpiryDistribution([
  { uid: 'a', nickname: 'acct-a', remain: 100, packages: [
    { name: 'soon-a', remain: 30, expires_at: now + day },
    { name: 'later', remain: 70, expires_at: now + 7 * day },
  ] },
  { uid: 'b', nickname: 'acct-b', remain: 55, packages: [
    { name: 'soon-b', remain: 20, expires_at: now + day },
  ] },
], now);
const html = host.innerHTML;
process.stdout.write(JSON.stringify({
  rows: (html.match(/<details class="pk-expiry-row">/g) || []).length,
  summaries: (html.match(/<\/summary>/g) || []).length,
  details: (html.match(/class="pk-expiry-detail"/g) || []).length,
  lines: (html.match(/<div><i style="background:[^"]+"><\/i><b>/g) || []).length,
  amounts: ['<b>30</b>', '<b>20</b>', '<b>70</b>'].filter(s => html.includes(s)).length,
  names: ['acct-a', 'acct-b'].filter(s => html.includes(s)).length,
  totalStillThere: html.includes('<b>50</b>') && html.includes('<b>70</b>'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "expiry-rows-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry rows node test failed: %v\n%s", err, out)
	}
	const want = `{"rows":2,"summaries":2,"details":2,"lines":3,"amounts":3,"names":2,"totalStillThere":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("expiry rows=%s want %s", out, want)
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
  accGroupFilter: '', lastVisibleAccounts: [], syncGroupFilter: () => {},
  esc: x => String(x == null ? '' : x),
  remarkName: (uid, name) => name,
  rateLimitRowsHtml: () => '',
  disabledKind: () => null, disabledAge: () => '',
  ago: () => '刚刚', dur: () => '12m',
  formatTokenCount: () => '0', formatLatency: () => '-', formatRate: () => '-',
  accountProxyHTML: () => '',
  $: el,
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

// TestAppJSCollectConfigClearable 钉住 collectConfig 的空串语义（吸收上游 10e17ef）。
//
// 覆盖型字段（user_agent / prompt_file）空串必须照发：漏发会让面板显示"已保存"
// 而 config.json 里的值没变（issue #102 附带发现 2）。
//
// 同时钉住反面：其余文本字段空串仍然不下发。这条同样重要——若哪天为了修上面那个
// 问题改成"所有空串都发"，表单里任何一个没填的框都会变成"请清空"，静默抹掉配置。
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
const cfgForm = { elements: {
  listen: mk(''),
  api_key: mk('secret'),
  user_agent: mk(''),
  prompt_file: mk(''),
  checkin_hours: mk(''),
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
	// [user_agent 已发, 其值, prompt.file 已发, 其值, listen 未发, checkin_hours 未发, api_key]
	const want = `[true,"",true,"",false,false,"secret"]`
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

// 账号备注：键取 uid 前 8 位（与 renderUsageDim 账号维度、积分扣除表的 uid 前缀同源，
// 三个表格因此能直接 join）；有备注时备注当主标识、原昵称作浅色虚体跟随；备注来自本机
// 输入，必须转义后才能拼进 innerHTML。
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
const start = src.indexOf('function remarkKey(');
const end = src.indexOf('function storeRemarks(');
if (escStart < 0 || escEnd < 0) throw new Error('esc helpers not found');
if (start < 0 || end < 0) throw new Error('remark helpers not found');
const ctx = { String, RegExp, Number };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + 
  src.slice(escStart, escEnd) + src.slice(start, end) +
  '\nconst REM = {abcdef12: "JTOL", deadbeef: "<b>x</b>"};' +
  '\nfunction remarksAll() { return REM; }' +
  '\nthis.remarkKey=remarkKey; this.remarkName=remarkName;',
  ctx
);
process.stdout.write(JSON.stringify({
  key: ctx.remarkKey('ABCDEF1234567890'),
  short: ctx.remarkKey('abc'),
  empty: ctx.remarkKey(null),
  remarked: ctx.remarkName('abcdef12', '张三'),
  plain: ctx.remarkName('zzzzzzzz', '张三'),
  escaped: ctx.remarkName('deadbeef', 'n'),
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
	const want = `{"key":"ABCDEF12","short":"abc","empty":"","remarked":"JTOL<span class=\"rm-ghost\">张三</span>","plain":"张三","escaped":"&lt;b&gt;x&lt;/b&gt;<span class=\"rm-ghost\">n</span>"}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("remark name=%s\nwant %s", strings.TrimSpace(string(out)), want)
	}
}

// 备注与折叠的接线齐备性：少一个 id 或漏一个 localStorage 键，表现为「按钮点了没反应」，
// 而 Go 编译、JS 语法检查、顶层冒烟都发现不了（脚本能正常跑，只是挂不上）。
// 本仓只取了 PR #178 的备注部分（积分到期折叠未移植：到期提醒已重做为图表式），
// 故这里只查备注相关 id / 键 / 函数。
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
		"LS_REMARKS = 'wb2api.remarks.v1'",
		"function remarkKey(",
		"function remarkName(",
		"function storeRemarks(",
		// 行内「备注」按钮 + 分发 + 单账号过滤 + 合并保存：少任一处，行内按钮点了没反应
		// 或保存后别的号备注被清空，而 Go 编译与 JS 语法检查都发现不了。
		`data-a="remark"`,
		"if (a === 'remark') { openRemarks(u); return; }",
		"rows = rows.filter(r => r.key === k);",
		"const map = Object.assign({}, remarksAll());",
		// 分组（issue #159）：编辑器里的分组输入 + 只提交改动行的 POST 接线。
		// 少任一处，分组填了保存不上而界面显示成功（备注是本机的，不会跟着报错）。
		`data-guid="`,
		`'/group', { method: 'POST', body: JSON.stringify({ group }) }`,
	} {
		if !bytes.Contains(js, []byte(want)) {
			t.Fatalf("app.js 缺少 %s", want)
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

// TestAppJSUsageDimColumnCounts 用量明细两个核心维度必须「表头格数 = 数据行格数 = 空态 colspan」。
func TestAppJSUsageDimColumnCounts(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; usage dim column test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const hs = src.indexOf('const US_DIMS');
const he = src.indexOf('function setUsTab(');
if (hs < 0 || he < 0) throw new Error('US_DIMS/renderUsageDim not found');
const els = {};
const $ = id => (els[id] = els[id] || { innerHTML: '', textContent: '' });
const ctx = { Number, String, RegExp, Math, Array, Object, Map, Set, $, usageData: null, usTab: 'model', usSort: 'total' };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" +
  src.slice(hs, he) +
  '\nconst esc = s => String(s);' +
  '\nconst fmtTok = n => String(n);' +
  '\nconst fmtMs = n => String(n);' +
  '\nconst fmtRate = n => String(n);' +
  '\nconst fmtCredit = n => String(n);' +
  '\nconst fmtCreditRatio = () => "1 / 1M";' +
  '\nconst fmtHit = () => "50%";' +
  '\nconst remarkName = (u, h) => h;' +
  '\nconst usMixBar = () => "";' +
  '\nthis.renderUsageDim = renderUsageDim; this.usDimHead = usDimHead; this.US_DIMS = US_DIMS;',
  ctx
);
const count = html => (html.match(/<(td|th)\b/g) || []).length;
const out = {};
for (const dim of ['model', 'account']) {
  ctx.usTab = dim;
  ctx.usageData = {
    by_model: [{ key: 'm1', requests: 1, errors: 0, prompt_tokens: 1, completion_tokens: 1, total_tokens: 2, credit_samples: 1, credits: 1 }],
    by_account: [{ key: 'uid1', realm: 'cn', extra: 'A', requests: 1, errors: 0, prompt_tokens: 1, completion_tokens: 1, total_tokens: 2, credit_samples: 1, credits: 1 }],
    credit_by_model: [{ key: 'cn:m1', realm: 'cn', rate: '0.5' }],
  };
  ctx.renderUsageDim();
  out[dim] = { head: count(els.usDimHead.innerHTML), row: count(els.usDimBody.innerHTML), span: ctx.US_DIMS[dim].span };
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
	const want = `{"model":{"head":8,"row":8,"span":8},"account":{"head":8,"row":8,"span":8}}`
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
