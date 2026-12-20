// modelrules_expiry_test.go 模型规则页「N 日到期」列、一键执行与自动档（issue #409）。
//
// 跑 app.js 里的 mr-expiry-helpers / mr-sync-core / 渲染片段：纯函数口径（自然日含
// 今天与第 N 天、旧 state 退回最早一批、仅挂载档不发 ids:[]）与串行同步、失败冷却、
// 运行中切档都钉住——这些逻辑只在浏览器里跑，Go 编译不检查。
package panel

import (
	"os"
	"os/exec"
	"testing"
)

func TestModelRulesExpirySyncJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; model rules expiry sync test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const slice = (a, b) => {
  const s = src.indexOf(a), e = src.indexOf(b);
  assert.ok(s >= 0 && e > s, 'slice not found: ' + a);
  return src.slice(s, e);
};
const code = [
  slice('function expCSTDate', 'function renderExpirySnapshot'),
  slice('// >>> mr-expiry-helpers', '// <<< mr-expiry-helpers'),
  slice('function renderMrExpHead(', 'function mrExpCell('),
  slice('function mrExpCell(', '// >>> mr-sync-core'),
  slice('// >>> mr-sync-core', '// <<< mr-sync-core'),
  slice('function mrStatusCell(', '/* 规则编辑弹窗。'),
].join('\n');
const els = {};
const el = id => (els[id] = els[id] || { textContent: '', title: '', disabled: false, innerHTML: '', value: '' });
const ctx = {
  Number, String, Array, Object, Math, JSON, Date, Promise, RegExp, isFinite, encodeURIComponent,
  PK_DAY_MS: 86400000,
  mrExpDays: 7,
  mrRules: [{ id: 'r1', name: '不烧积分', mode: 'deny' }, { id: 'r2', name: '白名单', mode: 'allow' }],
  mrAssign: {},
  overviewData: { accounts: [] },
  view: 'modelrules',
  mrSyncBusy: false,
  mrSyncWaiters: [],
  mrAutoFailAt: {},
  MR_AUTO_COOLDOWN_MS: 30000,
  mrAutoMode: 'off',
  ACC_STATES: [['reauth', '待重登'], ['session_dead', '会话失效']],
  disabledKind: reason => ({ tone: 'bad', label: '上游封禁', action: '去官方反馈申诉' }),
  disabledAge: at => '3 小时前',
  dur: sec => Math.round(sec) + 's',
  pkExpiryText: ms => '2 天',
  rlHtml: '',
  $: el,
  fmtCredit: n => { const v = Number(n || 0); return String(Math.round(v * 100) / 100); },
  esc: s => String(s == null ? '' : s).replace(/"/g, '&quot;'),
  apiCalls: [],
  toasts: [],
  renderCount: 0,
  loadCount: 0,
  apiImpl: null,
  toast: (m, c) => { ctx.toasts.push({ m, c }); },
  renderRuleAccounts: () => { ctx.renderCount++; },
  loadModelRules: () => { ctx.loadCount++; },
  rateLimitRowsHtml: (rows, now, realm) => ctx.rlHtml,
  api: (p, o) => ctx.apiImpl(p, o),
  remarkName: (uid, html) => html,
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + code, ctx);
const realRenderRuleAccounts = ctx.renderRuleAccounts;
assert.equal(typeof realRenderRuleAccounts, 'function', 'renderRuleAccounts block missing');
ctx.renderRuleAccounts = () => { ctx.renderCount++; };

const day = n => {
  const d = new Date(Date.now() + n * 86400000);
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  }).formatToParts(d);
  const p = t => (parts.find(x => x.type === t) || {}).value;
  return p('year') + '-' + p('month') + '-' + p('day');
};
const acc = (uid, buckets, extra) => Object.assign({ uid, nickname: uid, credits: 100, credits_expiry_buckets: buckets }, extra || {});
const ends = (a, n) => (a || []).find(b => b.act === n) || null;

(async () => {
  // 自然日常量边界：含今天与第 N 天，第 N+1 天不算。
  assert.equal(ctx.mrNormDays(-3), 0);
  assert.equal(ctx.mrNormDays(500), 365);
  assert.equal(ctx.mrNormDays('abc'), 7);
  assert.equal(ctx.mrNormDays('3.6'), 4);

  const a = acc('u1', [
    { date: day(0), remain: 10.1 }, { date: day(7), remain: 20.2 },
    { date: day(8), remain: 99 }, { date: day(-1), remain: 5 },
  ]);
  ctx.mrExpDays = 7;
  let info = ctx.mrExpiryInfo(a);
  assert.equal(info.sum, 30.3);
  assert.deepEqual(info.days.map(d => d.date), [day(0), day(7)]);
  ctx.mrExpDays = 0;
  info = ctx.mrExpiryInfo(a);
  assert.equal(info.sum, 10.1);
  assert.equal(info.days.length, 1);
  ctx.mrExpDays = 7;

  const est = ctx.mrExpiryInfo({ credits_expiry_buckets: [{ date: day(1), remain: 5, estimated: true }] });
  assert.equal(est.days[0].estimated, true);

  // 旧 state 没有 buckets：退回 credits_earliest_expiry / credits_earliest_remaining。
  const fb = ctx.mrExpiryInfo({
    credits_earliest_expiry: new Date(day(3) + 'T12:00:00+08:00').toISOString(),
    credits_earliest_remaining: 77,
  });
  assert.equal(fb.sum, 77);
  assert.equal(fb.days.length, 1);

  // 判定：有到期摘掉规则去烧；没有到期挂满全部；仅挂载档绝不摘。
  const expiring = acc('e', [{ date: day(2), remain: 50 }]);
  const noExp = acc('n', [{ date: day(9), remain: 50 }]);
  ctx.mrAssign = { e: ['r1'], n: [] };
  let p = ctx.mrRulePlan(expiring, 'exec');
  assert.equal(p.act, 'clear');
  assert.deepEqual(p.ids, []);
  assert.equal(ctx.mrRulePlan(expiring, 'mount'), null, '仅挂载档不能发 ids:[]');
  assert.equal(ctx.mrRulePlan(noExp, 'exec').act, 'mount');
  assert.deepEqual(ctx.mrRulePlan(noExp, 'exec').ids, ['r1', 'r2']);
  ctx.mrAssign = { e: [], n: ['r1', 'r2'] };
  assert.equal(ctx.mrRulePlan(noExp, 'exec'), null, '已是全挂不该再发');
  ctx.mrAssign = { e: [], n: ['r1'] };
  assert.deepEqual(ctx.mrRulePlan(noExp, 'exec').ids, ['r1', 'r2'], '半挂要补齐');
  ctx.mrAssign = { e: [], n: ['r1', 'r2', 'deleted-old'] };
  assert.equal(ctx.mrRulePlan(noExp, 'exec'), null, '已全挂按集合判，不按长度');
  ctx.mrAssign = {};
  ctx.mrRules = [];
  assert.equal(ctx.mrRulePlan(noExp, 'exec'), null, '没规则时无到期号不挂');

  // 列头合计与悬停：按当前渲染行数、逐日明细；disabled 号不进合计（快照冻结）。
  ctx.mrRules = [{ id: 'r1', name: '不烧积分', mode: 'deny' }];
  const sum = ctx.mrExpSummary([expiring, noExp]);
  assert.equal(sum.accounts, 1);
  assert.equal(sum.sum, 50);
  assert.equal(sum.byDate[day(2)], 50);
  const dAcc = acc('d0', [{ date: day(1), remain: 88 }], { disabled: true, reason: 'upstream 401' });
  const sumD = ctx.mrExpSummary([expiring, dAcc]);
  assert.equal(sumD.accounts, 1, 'disabled 号不进列头账号数');
  assert.equal(sumD.sum, 50, 'disabled 号不进列头合计');
  ctx.mrExpDays = 7;
  ctx.renderMrExpHead([expiring, noExp]);
  assert.equal(el('mrExpLabel').textContent, '7 日到期');
  assert.ok(el('mrExpHead').title.includes('1 个账号 7 日内有到期'));
  assert.ok(el('mrExpHead').title.includes(day(2).slice(5) + ' · 50'));
  ctx.mrExpDays = 0;
  ctx.renderMrExpHead([]);
  assert.equal(el('mrExpMinus').disabled, true);
  assert.equal(el('mrExpPlus').disabled, false);
  ctx.mrExpDays = 365;
  ctx.renderMrExpHead([]);
  assert.equal(el('mrExpPlus').disabled, true);
  ctx.mrExpDays = 7;

  // 单元格：无到期显示 -；有到期显示合计，悬停逐日明细（推算标注）。
  ctx.mrAssign = {};
  assert.ok(ctx.mrExpCell(noExp).includes('<span class="mr-dash">-</span>'));
  const cell = ctx.mrExpCell(acc('x', [{ date: day(1), remain: 12.5, estimated: true }]));
  assert.ok(cell.includes('12.5'));
  assert.ok(cell.includes('（推算）'));
  // disabled 号：数值照显示但灰显，title 注明快照冻结。
  const dCell = ctx.mrExpCell(acc('dx', [{ date: day(1), remain: 8 }], { disabled: true }));
  assert.ok(dCell.includes('8'));
  assert.ok(dCell.includes('禁用号，快照冻结'));
  assert.ok(ctx.mrExpCell(acc('dy', [], { disabled: true })).includes('禁用号，快照冻结'));

  // 串行同步：u1 有到期已挂规则 → 清空；u2 无到期半挂 → 挂满；u3 已全挂跳过；u4 有到期未挂跳过。
  ctx.mrRules = [{ id: 'r1' }, { id: 'r2' }];
  const u1 = acc('u1', [{ date: day(1), remain: 30 }]);
  const u2 = acc('u2', [{ date: day(9), remain: 10 }]);
  const u3 = acc('u3', [{ date: day(9), remain: 10 }]);
  const u4 = acc('u4', [{ date: day(1), remain: 30 }]);
  ctx.overviewData = { accounts: [u1, u2, u3, u4] };
  ctx.mrAssign = { u1: ['r1'], u2: ['r1'], u3: ['r1', 'r2'], u4: [] };
  ctx.apiCalls = []; ctx.toasts = []; ctx.renderCount = 0; ctx.loadCount = 0;
  ctx.apiImpl = async (path, opts) => {
    const ids = JSON.parse(opts.body).ids;
    ctx.apiCalls.push({ path, ids });
    return { ok: true, ids };
  };
  let r = await ctx.mrSyncRun('exec', false);
  assert.equal(r.cleared, 1);
  assert.equal(r.mounted, 1);
  assert.equal(r.fails.length, 0);
  assert.deepEqual(ctx.apiCalls.map(c => c.path), [
    'accounts/u1/model_rules', 'accounts/u2/model_rules',
  ]);
  assert.deepEqual(ctx.apiCalls[0].ids, []);
  assert.deepEqual(ctx.apiCalls[1].ids, ['r1', 'r2']);
  assert.deepEqual(ctx.mrAssign.u1, []);
  assert.deepEqual(ctx.mrAssign.u2, ['r1', 'r2']);
  assert.equal(ctx.toasts[0].m, '已去勾 1 个、打勾 1 个');
  assert.equal(ctx.renderCount, 1);
  assert.equal(ctx.loadCount, 1);

  // 全部一致：只 toast「无需执行」，零请求。
  ctx.apiCalls = []; ctx.toasts = [];
  r = await ctx.mrSyncRun('exec', false);
  assert.equal(ctx.apiCalls.length, 0);
  assert.equal(ctx.toasts[0].m, '无需执行');

  // 单个失败不中断后续，失败明细进 toast。
  ctx.mrAssign = { u1: ['r1'], u2: ['r1'], u3: ['r1', 'r2'], u4: [] };
  ctx.apiCalls = []; ctx.toasts = [];
  ctx.apiImpl = async (path, opts) => {
    ctx.apiCalls.push({ path, ids: JSON.parse(opts.body).ids });
    if (path.includes('/u1/')) throw new Error('boom');
    return { ok: true, ids: JSON.parse(opts.body).ids };
  };
  r = await ctx.mrSyncRun('exec', false);
  assert.equal(r.fails.length, 1);
  assert.equal(r.cleared, 0);
  assert.equal(r.mounted, 1, 'u1 失败不能拦住 u2 挂满');
  assert.ok(ctx.toasts[0].m.includes('失败 1 个'));
  assert.deepEqual(ctx.mrAssign.u1, ['r1'], '失败不该改本地绑定');

  // 自动仅挂载档：只挂满无到期号，绝不对有到期号发 ids:[]。
  ctx.mrRules = [{ id: 'r1' }, { id: 'r2' }];
  ctx.overviewData = { accounts: [acc('e1', [{ date: day(1), remain: 30 }]), acc('n1', [{ date: day(20), remain: 30 }])] };
  ctx.mrAssign = { e1: ['r1'], n1: [] };
  ctx.mrAutoMode = 'mount';
  ctx.apiCalls = []; ctx.toasts = [];
  ctx.apiImpl = async (path, opts) => {
    const ids = JSON.parse(opts.body).ids;
    ctx.apiCalls.push({ path, ids });
    return { ok: true, ids };
  };
  r = await ctx.mrSyncRun('exec', true);
  assert.equal(ctx.apiCalls.length, 1);
  assert.equal(ctx.apiCalls[0].path, 'accounts/n1/model_rules');
  assert.deepEqual(ctx.apiCalls[0].ids, ['r1', 'r2']);
  assert.deepEqual(ctx.mrAssign.e1, ['r1'], '仅挂载档不能摘掉有到期号的规则');

  // disabled 号不参与同步：手动/自动都不发 POST（恢复后下一轮快照自然对齐）。
  ctx.mrRules = [{ id: 'r1' }, { id: 'r2' }];
  const d1 = acc('d1', [{ date: day(1), remain: 30 }], { disabled: true });
  const d2 = acc('d2', [{ date: day(9), remain: 30 }], { disabled: true });
  ctx.overviewData = { accounts: [d1, d2] };
  ctx.mrAssign = { d1: ['r1'], d2: [] };
  ctx.mrAutoMode = 'off';
  ctx.apiCalls = [];
  ctx.apiImpl = async (path, opts) => {
    ctx.apiCalls.push({ path, ids: JSON.parse(opts.body).ids });
    return { ok: true, ids: JSON.parse(opts.body).ids };
  };
  await ctx.mrSyncRun('exec', false);
  assert.equal(ctx.apiCalls.length, 0, 'disabled 号手动执行也不发 POST');
  ctx.mrAutoMode = 'exec';
  await ctx.mrSyncRun('exec', true);
  assert.equal(ctx.apiCalls.length, 0, 'disabled 号自动档也不发 POST');
  ctx.mrAutoMode = 'off';

  // 自动执行中切「关」：后续号不再发请求。
  ctx.overviewData = { accounts: [
    acc('e1', [{ date: day(1), remain: 30 }]), acc('e2', [{ date: day(1), remain: 30 }]),
  ] };
  ctx.mrAssign = { e1: ['r1'], e2: ['r1'] };
  ctx.mrAutoMode = 'exec';
  ctx.apiCalls = [];
  ctx.apiImpl = async (path, opts) => {
    const ids = JSON.parse(opts.body).ids;
    ctx.apiCalls.push({ path, ids });
    ctx.mrAutoMode = 'off'; // 模拟运行中点「关」
    return { ok: true, ids };
  };
  await ctx.mrSyncRun('exec', true);
  assert.equal(ctx.apiCalls.length, 1, '切关后不应再发第二个请求');
  assert.equal(ctx.mrAutoMode, 'off');
  ctx.mrAutoMode = 'exec';

  // 自动执行中从「执行」切「仅挂载」：剩下的取勾任务跳过。
  ctx.mrAssign = { e1: ['r1'], e2: ['r1'] };
  ctx.apiCalls = [];
  ctx.apiImpl = async (path, opts) => {
    const ids = JSON.parse(opts.body).ids;
    ctx.apiCalls.push({ path, ids });
    ctx.mrAutoMode = 'mount';
    return { ok: true, ids };
  };
  await ctx.mrSyncRun('exec', true);
  assert.equal(ctx.apiCalls.length, 1, '切仅挂载后不该再去勾');
  ctx.mrAutoMode = 'exec';

  // 失败 30s 冷却：冷却期内自动档跳过坏号，过期后重试。
  ctx.overviewData = { accounts: [acc('f1', [{ date: day(1), remain: 30 }])] };
  ctx.mrAssign = { f1: ['r1'] };
  ctx.mrAutoFailAt = {};
  ctx.apiCalls = [];
  ctx.apiImpl = async (path, opts) => {
    ctx.apiCalls.push({ path, ids: JSON.parse(opts.body).ids });
    throw new Error('fail');
  };
  await ctx.mrSyncRun('exec', true);
  assert.ok(ctx.mrAutoFailAt.f1 > 0, '自动失败要记冷却');
  await ctx.mrSyncRun('exec', true);
  assert.equal(ctx.apiCalls.length, 1, '冷却期内不应重发');
  ctx.mrAutoFailAt.f1 = Date.now() - 31000;
  await ctx.mrSyncRun('exec', true);
  assert.equal(ctx.apiCalls.length, 2, '冷却过期后应重试');
  ctx.mrAutoFailAt = {};

  // 互斥：自动遇锁跳过本轮；手动等前一把放锁。
  ctx.mrSyncBusy = false; ctx.mrSyncWaiters = [];
  const first = await ctx.mrAcquireSync(false);
  assert.equal(first, true);
  assert.equal(await ctx.mrAcquireSync(false), false);
  let got = false;
  const waiting = ctx.mrAcquireSync(true).then(v => { got = v; return v; });
  ctx.mrReleaseSync();
  assert.equal(await waiting, true);
  assert.equal(got, true);
  ctx.mrReleaseSync();

  // 账号表渲染：6 列（账号/账号状态/N日到期/积分/已挂规则/操作）、状态列口径、空态 colspan=6。
  ctx.mrExpDays = 7;
  ctx.rlHtml = '';
  ctx.overviewData = { accounts: [
    acc('a1', [{ date: day(1), remain: 30 }], { nickname: 'A' }),
    acc('b2', [{ date: day(20), remain: 5 }], { nickname: 'B' }),
    acc('c3', [], { nickname: 'C' }),
    acc('d4', [{ date: day(2), remain: 7 }], { disabled: true, reason: 'gateway 401', auth_state: 'reauth' }),
    acc('e5', [], { paused: true }),
    acc('f6', [], { cool_remaining_sec: 120, cool_kind: 'soft_rate' }),
    acc('g7', [], { rate_limited_models: [{ model: 'kimi' }] }),
  ] };
  ctx.mrRules = [{ id: 'r1', name: '规则1', mode: 'deny' }, { id: 'r2', name: '规则2', mode: 'allow' }];
  ctx.mrAssign = { a1: ['r1'], b2: ['r2'], c3: [], d4: ['r1'] };
  realRenderRuleAccounts();
  const html = el('mrAccBody').innerHTML;
  assert.equal((html.match(/<tr>/g) || []).length, 7);
  assert.equal((html.match(/<td/g) || []).length, 42, '每行应为 6 列（账号/账号状态/到期/积分/已挂规则/操作）');
  assert.ok(html.includes('>30</td>') && html.includes('>7</td>'), '到期数值照显示（含 disabled 号）');
  assert.ok(html.includes('规则1') && html.includes('规则2'));
  assert.ok(html.includes('tag ok">可用'), '可用号状态列打绿标');
  assert.ok(html.includes('待重登'), 'disabled(reauth) 状态列取 ACC_STATES 标签');
  assert.ok(html.includes('已暂停选号'));
  assert.ok(html.includes('限流冷却 · 120s'));
  assert.ok(html.includes('上游封禁'), '禁用原因类别小字照账号池页口径');
  assert.ok(html.includes('data-uid="d4"'), '操作列配置按钮带 uid');
  // 状态列头：可用且无气泡 = a1/b2/c3（g7 有限流小标不算）；其中已挂规则 a1/b2 → K=1。
  assert.equal(el('mrStatusHead').textContent, '账号状态 - 1');
  assert.ok(el('mrStatusHead').title.includes('可用且无气泡状态 3 个，其中已挂规则 2 个，可用未挂规则 1 个'));
  // 到期列头合计剔除 disabled 号（d4 的 day(2) 不进）。
  assert.ok(el('mrExpHead').title.includes('1 个账号 7 日内有到期'));
  assert.ok(el('mrExpHead').title.includes(day(1).slice(5) + ' · 30'));
  assert.ok(!el('mrExpHead').title.includes(day(2).slice(5)), 'disabled 号不进列头逐日合计');
  // 限流小标：走 rateLimitRowsHtml 桩，进状态列且不影响判定。
  ctx.rlHtml = '<div class="rate-limits"><b>kimi</b></div>';
  realRenderRuleAccounts();
  assert.ok(el('mrAccBody').innerHTML.includes('<b>kimi</b>'), '限流小标进状态列');
  ctx.rlHtml = '';
  ctx.overviewData = { accounts: [] };
  realRenderRuleAccounts();
  assert.ok(el('mrAccBody').innerHTML.includes('colspan="6"'));
  assert.equal(el('mrAccNote').textContent, '');

  console.log('OK');
})().catch(e => { console.error(e && e.stack || e); process.exit(1); });`
	f, err := os.CreateTemp(t.TempDir(), "modelrules-expiry-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput(); err != nil {
		t.Fatalf("model rules expiry sync test failed: %v\n%s", err, out)
	}
}
