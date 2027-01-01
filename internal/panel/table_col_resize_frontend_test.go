package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestAppJSTableColumnResize 直接跑 app.js 里真实的列宽模块。
//
// 为什么不是 Go 侧重写一遍：上一版把「命中区 / 拖动 / 落库」抄成两份，实现改了
// 测试还在验旧逻辑，全绿但浏览器里拖不动。这里在 node + DOM 桩里执行 app.js 的
// 那段源码，断言的是真实行为。表头宽度直接从 index.html 读取，避免 main 增列后
// 测试桩与登记表脱节：
//   - 没调整过的表不写列宽样式，自动布局不变；
//   - 表头右边界 ±6px 命中、表体不误触、行首标记列和末列不可拖；
//   - 拖动中只画参考线，pointerup 才写 IndexedDB；Esc 取消不落库；
//   - 刷新后按同一 key 恢复；双击恢复单列，长按首个可拖表头恢复整表；
//   - 百分比表仍保持整行 100%，维度变体各自存 key，旧版布局能迁移。
func TestAppJSTableColumnResize(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	abs, err := filepath.Abs("app.js")
	if err != nil {
		t.Fatal(err)
	}
	harness := `const fs = require('fs'), vm = require('vm'), path = require('path');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* ── 表头拖拽调列宽');
const end = src.indexOf('function ago(iso)');
if (start < 0 || end < 0 || end < start) throw new Error('resize region not found');
const defCtx = vm.createContext({ console, Date, Number, Math, JSON, Object, Array, String, Boolean, Promise, setTimeout, clearTimeout, usDim: 'account', usCreditDim: 'account' });
vm.runInContext(src.slice(start, end), defCtx);
const colDefsOf = id => JSON.parse(vm.runInContext('JSON.stringify(colDefs(COL_REGISTRY.find(e => e.id === ' + JSON.stringify(id) + ')))', defCtx));
const htmlForWidths = fs.readFileSync(path.join(path.dirname(process.argv[2]), 'index.html'), 'utf8');
const tableWidths = {};
for (const m of htmlForWidths.matchAll(/<table\b([^>]*)>([\s\S]*?)<\/table>/g)) {
  const id = (m[1].match(/id="([^"]+)"/) || [])[1];
  if (!id) continue;
  // 登记表给出的默认宽度就是首拖时的实测宽度来源；测试桩按它造表，和真实浏览器一致。
  const defs = colDefsOf(id);
  if (defs.length) tableWidths[id] = defs.map(d => d.width);
}

let ctx, idb = {}, writes = 0;
const tables = {};

function Elem(tag) {
  this.tagName = String(tag).toUpperCase();
  this.nodeType = 1;
  this.children = [];
  this.parentElement = null;
  this.dataset = {};
  this.id = '';
  this.clientWidth = 0;
  this.cellIndex = -1;
  this._style = {};
  this._cls = new Set();
  this._rect = { left: 0, top: 0, right: 0, bottom: 0, width: 0, height: 0 };
  this.attributes = {};
  const self = this;
  this.style = {
    setProperty(k, v) { self._style[k] = String(v); },
    removeProperty(k) { delete self._style[k]; },
    getPropertyValue(k) { return self._style[k] || ''; },
  };
  Object.defineProperty(this, 'className', {
    get() { return Array.from(self._cls).join(' '); },
    set(v) { self._cls = new Set(String(v).split(/\s+/).filter(Boolean)); },
  });
  this.classList = {
    add(c) { self._cls.add(c); },
    remove(c) { self._cls.delete(c); },
    toggle(c, on) { on ? self._cls.add(c) : self._cls.delete(c); },
    contains(c) { return self._cls.has(c); },
  };
}
Elem.prototype.appendChild = function (c) { c.parentElement = this; this.children.push(c); return c; };
Elem.prototype.insertBefore = function (c, ref) {
  c.parentElement = this;
  const i = ref ? this.children.indexOf(ref) : -1;
  if (i < 0) this.children.push(c); else this.children.splice(i, 0, c);
  return c;
};
Elem.prototype.removeChild = function (c) {
  const i = this.children.indexOf(c);
  if (i >= 0) this.children.splice(i, 1);
  c.parentElement = null;
  return c;
};
Elem.prototype.setAttribute = function (k, v) { this.attributes[k] = String(v); };
Elem.prototype.closest = function (sel) {
  let n = this;
  while (n) {
    if (sel === 'th' && n.tagName === 'TH') return n;
    if (sel === 'table' && n.tagName === 'TABLE') return n;
    n = n.parentElement;
  }
  return null;
};
Elem.prototype.querySelector = function (sel) {
  return sel.indexOf('colgroup') >= 0 ? this.children.find(c => c.tagName === 'COLGROUP') || null : null;
};
Elem.prototype.querySelectorAll = function () { return []; };
Elem.prototype.getBoundingClientRect = function () { return this._rect; };
Object.defineProperty(Elem.prototype, 'firstChild', { get() { return this.children[0] || null; } });
Object.defineProperty(Elem.prototype, 'lastChild', { get() { return this.children[this.children.length - 1] || null; } });

const doc = {
  _l: {},
  body: new Elem('body'),
  createElement: t => new Elem(t),
  addEventListener(type, fn) { (this._l[type] = this._l[type] || []).push(fn); },
  removeEventListener() {},
  getElementById: id => tables[id] || null,
};
const win = {
  _l: {},
  addEventListener(type, fn) { (this._l[type] = this._l[type] || []).push(fn); },
  removeEventListener() {},
};

function tx(mode) {
  const t = { error: null, oncomplete: null, onerror: null, onabort: null };
  t.objectStore = () => ({
    getAll() {
      const req = {};
      setTimeout(() => { req.result = Object.keys(idb).map(k => JSON.parse(idb[k])); req.onsuccess && req.onsuccess(); t.oncomplete && t.oncomplete(); }, 0);
      return req;
    },
    put(rec) {
      const req = {};
      setTimeout(() => { idb[rec.key] = JSON.stringify(rec); writes++; req.onsuccess && req.onsuccess(); t.oncomplete && t.oncomplete(); }, 0);
      return req;
    },
    delete(key) {
      const req = {};
      setTimeout(() => { delete idb[key]; writes++; req.onsuccess && req.onsuccess(); t.oncomplete && t.oncomplete(); }, 0);
      return req;
    },
  });
  return t;
}
const indexedDB = {
  open() {
    const req = {};
    setTimeout(() => {
      req.result = { objectStoreNames: { contains: () => true }, close() {}, transaction: () => tx() };
      req.onsuccess && req.onsuccess();
    }, 0);
    return req;
  },
};

ctx = {
  getComputedStyle: el => ({ display: el.__display || 'table' }),
  document: doc,
  window: win,
  indexedDB, Promise, setTimeout, clearTimeout, console, Date, Number, Math, JSON, Object, Array, String, Boolean,
  usDim: 'account', usCreditDim: 'account',
};
ctx.addEventListener = function () {};
ctx.removeEventListener = function () {};
vm.createContext(ctx);
vm.runInContext("'use strict';" + src.slice(start, end), ctx);
const run = code => vm.runInContext(code, ctx);
const sleep = ms => new Promise(r => setTimeout(r, ms));
async function waitFor(fn, what) {
  for (let i = 0; i < 400; i++) { if (fn()) return; await sleep(5); }
  throw new Error('timeout waiting for ' + what);
}

function makeTable(id, widths) {
  const table = new Elem('table');
  table.id = id;
  const total = widths.reduce((a, b) => a + b, 0) || 100;
  table.clientWidth = total;
  table._rect = { left: 0, top: 100, right: total, bottom: 140, width: total, height: 40 };
  const thead = new Elem('thead'), tr = new Elem('tr');
  thead.appendChild(tr); table.appendChild(thead);
  let left = 0;
  const cells = widths.map((w, i) => {
    const th = new Elem('th');
    th.cellIndex = i;
    th._rect = { left: left, top: 100, right: left + w, bottom: 140, width: w, height: 40 };
    left += w;
    tr.appendChild(th);
    return th;
  });
  table.tHead = { rows: [tr] };
  tr.cells = cells;
  tables[id] = table;
  return { table, cells, total };
}
function resetHead(t, widths) {
  const tr = t.table.tHead.rows[0];
  tr.children.length = 0;
  const total = widths.reduce((a, b) => a + b, 0);
  t.table.clientWidth = total;
  t.table._rect.width = total; t.table._rect.right = total;
  let left = 0;
  const cells = widths.map((w, i) => {
    const th = new Elem('th');
    th.cellIndex = i;
    th._rect = { left: left, top: 100, right: left + w, bottom: 140, width: w, height: 40 };
    left += w;
    tr.appendChild(th);
    return th;
  });
  tr.cells = cells; t.cells = cells; t.total = total;
  return t;
}
function dragScale(table, widths) {
  const cg = table.querySelector(':scope > colgroup');
  if (!cg || !cg.children.length) return 1;
  const sum = widths.reduce((a, b) => a + b, 0);
  return sum / table.clientWidth;
}
function dirty() {
  const layouts = run('colLayouts');
  return Object.keys(layouts).some(k => Object.keys(layouts[k].widths).length > 0 || Object.keys(layouts[k].ratios).length > 0);
}
function handles(th) { return th.children.filter(c => c.classList && c.classList.contains('col-resize-handle')).length; }
function cg(table) { return table.querySelector(':scope > colgroup'); }
function pointerDown(target, x) {
  ctx.colDown({ target, type: 'pointerdown', button: 0, isPrimary: true, clientX: x, clientY: 120, preventDefault() {} });
}
function drag(target, from, to) {
  pointerDown(target, from);
  ctx.colMove({ clientX: to });
  ctx.colEndDrag(true, { clientX: to });
}

const out = {};
function ok(cond, msg) { if (!cond) throw new Error(msg); }

(async () => {
  // ── 1. 未调整过的普通表：不写样式、只挂手柄 ──────────────────────
  const accWidths = [3, 36, 180, 150, 80, 100, 64, 268, 96, 220];
  const acc = makeTable('wb2apiTableAccounts', accWidths);
  ctx.colApply(acc.table);
  ok(acc.table.classList.contains('col-resize'), 'fresh table lost col-resize class');
  ok(!acc.table.classList.contains('col-resize-fixed'), 'fresh table must keep auto layout');
  ok(!cg(acc.table), 'fresh table must not get a colgroup');
  ok(handles(acc.cells[0]) === 0, 'locked mark column must not get a handle');
  ok(handles(acc.cells[accWidths.length - 1]) === 0, 'last column must not get a handle');
  for (let i = 1; i <= 7; i++) ok(handles(acc.cells[i]) === 1, 'missing handle on column ' + i);
  ctx.colApply(acc.table);
  ok(handles(acc.cells[1]) === 1, 'handles duplicated on repeated apply');
  out.freshAutoLayout = true;

  // ── 2. 命中区：表体不拖，边界 ±6px 才拖，锁定列不拖 ─────────────
  const r2 = acc.cells[2]._rect.right;
  pointerDown(acc.cells[2], acc.cells[2]._rect.left + 30);
  ok(!run('!!colDrag'), 'pointerdown inside a header cell must not start a drag');
  pointerDown(acc.cells[0], acc.cells[0]._rect.right - 1);
  ok(!run('!!colDrag'), 'locked mark column must not start a drag');
  pointerDown(acc.cells[2], r2 - 7);
  ok(!run('!!colDrag'), '7px from the edge must not hit');
  pointerDown(acc.cells[2], r2 - 6);
  ok(run('!!colDrag'), '6px from the edge should hit');
  ctx.colMove({ clientX: r2 + 40 });
  ok(!dirty(), 'drag must not write layout before pointerup');
  ok(Object.keys(idb).length === 0 && writes === 0, 'drag must not persist before pointerup');
  ok(!!run('colDrag.guide'), 'drag should show a guide');
  ctx.colEscape({ key: 'Escape' });
  ok(!run('!!colDrag'), 'Escape must end the drag');
  ok(!ctx.document.body.classList.contains('col-resize-active'), 'cancel must clear body state');
  ok(!dirty() && Object.keys(idb).length === 0, 'cancel must not persist');
  out.hitArea = true;

  // ── 3. 提交：按实测宽度定住，只写一次，末列吃余量 ────────────────
  drag(acc.cells[2], r2 - 2, r2 + 38);
  await waitFor(() => !!idb['wb2api_accounts'], 'account layout save');
  const accRow = JSON.parse(idb['wb2api_accounts']);
  ok(accRow, 'commit must persist under wb2api_accounts (got ' + Object.keys(idb).join(',') + ')');
  ok(accRow.version === 2 && accRow.key === 'wb2api_accounts', 'bad persisted row: ' + JSON.stringify(accRow));
  ok(accRow.widths.account === 220, 'committed width wrong: ' + JSON.stringify(accRow.widths));
  ok(accRow.widths.mark === 3, 'mark column should pin to measured 3px, got ' + accRow.widths.mark);
  ok(accRow.widths.sel === 36 && accRow.widths.status === 150, 'untouched column should pin to measured width');
  ok(accRow.widths.actions === undefined, 'last column must stay flexible');
  ok(acc.table.classList.contains('col-resize-fixed'), 'table should switch to fixed layout after commit');
  const accCg = cg(acc.table);
  ok(accCg && accCg.children.length === accWidths.length, 'colgroup should cover every header cell');
  ok(accCg.children[2]._style.width === '220px', 'col width not applied: ' + JSON.stringify(accCg.children[2]._style));
  const expectedLast = 180; // 末列按默认宽度保底
  ok(accCg.children[accWidths.length - 1]._style.width === expectedLast + 'px', 'last column should absorb the remainder, got ' + accCg.children[accWidths.length - 1]._style.width);
  out.commit = accRow.widths;

  // ── 4. 刷新恢复（只允许走真实 colLoad 路径）───────────────────────
  run('Object.keys(colLayouts).forEach(k => delete colLayouts[k])');
  await ctx.colLoad();
  ctx.colApply(acc.table);
  ok(ctx.colSavedWidth(acc.table, 2) === 220, 'reload lost the saved width');
  ok(cg(acc.table).children[2]._style.width === '220px', 'reload did not re-apply the width');
  out.reload = ctx.colSavedWidth(acc.table, 2);

  // ── 5. 双击恢复单列、整表恢复 ───────────────────────────────────
  ctx.colDoubleClick({ target: acc.cells[2], preventDefault() {} });
  await waitFor(() => JSON.parse(idb['wb2api_accounts']).widths.account === 180, 'column reset save');
  ok(ctx.colSavedWidth(acc.table, 2) === 180, 'double click should restore the default width');
  ok(ctx.colSavedWidth(acc.table, 1) === 36 && ctx.colSavedWidth(acc.table, 3) === 150, 'double click must not touch other columns');
  ctx.colResetAll(acc.table);
  await waitFor(() => Object.keys(idb).length === 0, 'reset-all delete');
  ok(Object.keys(idb).length === 0, 'reset all should delete the stored layout, left=' + JSON.stringify(Object.keys(idb)));
  ok(!acc.table.classList.contains('col-resize-fixed'), 'reset all should restore auto layout');
  ok(!cg(acc.table), 'reset all should drop the colgroup');
  out.reset = true;

  // ── 6. 双击未调整过的表不能把它钉成 fixed ───────────────────────
  const fresh = makeTable('wb2apiTableProxies', tableWidths.wb2apiTableProxies);
  ctx.colApply(fresh.table);
  ctx.colDoubleClick({ target: fresh.cells[1], preventDefault() {} });
  ok(!fresh.table.classList.contains('col-resize-fixed'), 'double click on an untouched table pinned it to fixed layout');
  out.freshDoubleClick = true;

  // ── 7. 长按首个可拖表头恢复整表 ─────────────────────────────────
  drag(acc.cells[2], r2 - 2, r2 + 20);
  await waitFor(() => Object.keys(idb).length === 1, 'precondition save');
  pointerDown(acc.cells[1], acc.cells[1]._rect.left + 10);
  await waitFor(() => Object.keys(idb).length === 0, 'long-press reset');
  ok(!acc.table.classList.contains('col-resize-fixed'), 'long press should restore auto layout');
  let prevented = false, stopped = false;
  ctx.colClickCapture({ target: acc.cells[1], preventDefault() { prevented = true; }, stopPropagation() { stopped = true; } });
  ok(prevented && stopped, 'the click right after a long-press reset must be suppressed');
  prevented = false;
  ctx.colClickCapture({ target: acc.cells[1], preventDefault() { prevented = true; }, stopPropagation() {} });
  ok(!prevented, 'only the click paired with the reset should be suppressed');
  out.longPress = true;

  // ── 7b. 指针来源：触摸/笔与鼠标同一条路径 ───────────────────────
  const r3 = acc.cells[3]._rect.right;
  ctx.colDown({ target: acc.cells[3], type: 'pointerdown', button: 0, isPrimary: false, pointerType: 'touch', clientX: r3 - 2, clientY: 120, preventDefault() {} });
  ok(!run('!!colDrag'), 'non-primary pointer must not start a drag');
  ctx.colDown({ target: acc.cells[3], type: 'pointerdown', button: 0, isPrimary: true, pointerType: 'touch', clientX: r3 - 2, clientY: 120, preventDefault() {} });
  ok(run('!!colDrag'), 'touch pointer should start the same drag');
  ctx.colEndDrag(false, null);
  out.pointer = true;

  // ── 8. 百分比表：默认视觉不变、拖动落在 100% 内、可恢复 ─────────
  const mr = makeTable('wb2apiTableModelRules', tableWidths.wb2apiTableModelRules);
  ctx.colApply(mr.table);
  ok(mr.table.classList.contains('col-resize-fixed'), 'ratio table must stay fixed');
  ok(mr.cells[0]._style.width === '24%' && mr.cells[5]._style.width === '16%', 'ratio defaults should match CSS');
  const mrRight = mr.cells[1]._rect.right;
  const mrScale = mr.table.clientWidth / 100;
  const mrDrag100 = 100 / mrScale;
  drag(mr.cells[1], mrRight - 2, mrRight + mrDrag100);
  await waitFor(() => !!idb['wb2api_model_rules'], 'ratio save');
  const mrRow = JSON.parse(idb['wb2api_model_rules']);
  ok(mrRow && Math.abs(mrRow.ratios.state - 0.24) < 0.01, 'ratio width wrong: ' + JSON.stringify(mrRow && mrRow.ratios));
  let pcts = mr.cells.map(c => parseFloat(c._style.width));
  ok(Math.abs(pcts.reduce((a, b) => a + b, 0) - 100) < 0.01, 'ratio row must sum to 100%, got ' + pcts.join('+'));
  ok(mr.cells[1]._style.width === '24%', 'ratio width not applied: ' + mr.cells[1]._style.width);
  ok(mr.cells[5]._style.width === (100 - 24 - 24 - 24 - 12 - 10) + '%', 'ratio last column should absorb the remainder');
  drag(mr.cells[1], mr.cells[1]._rect.right - 2, mr.cells[1]._rect.right + 50 * mrDrag100);
  await waitFor(() => JSON.parse(idb['wb2api_model_rules']).ratios.state >= 0.2399, 'ratio cap save');
  ok(parseFloat(mr.cells[1]._style.width) <= 24.001, 'ratio drag must leave room for other columns, got ' + mr.cells[1]._style.width);
  drag(mr.cells[1], mr.cells[1]._rect.right - 2, -50 * mrDrag100);
  await waitFor(() => JSON.parse(idb['wb2api_model_rules']).ratios.state <= 0.0601 || !JSON.parse(idb['wb2api_model_rules']).ratios.state, 'ratio min save');
  ok(parseFloat(mr.cells[1]._style.width) >= 6, 'ratio drag must respect the minimum, got ' + mr.cells[1]._style.width);
  ctx.colDoubleClick({ target: mr.cells[1], preventDefault() {} });
  await waitFor(() => !JSON.parse(idb['wb2api_model_rules']).ratios.state, 'ratio column reset');
  ok(mr.cells[1]._style.width === '14%', 'ratio double click should restore the default, got ' + mr.cells[1]._style.width);
  ctx.colResetAll(mr.table);
  await waitFor(() => !idb['wb2api_model_rules'], 'ratio reset-all delete');
  ok(!idb['wb2api_model_rules'], 'ratio reset all should delete the stored row');
  out.ratio = true;

  // ── 9. 维度变体互不串列 ─────────────────────────────────────────
  const us = makeTable('wb2apiTableUsageDim', [3, 180, 70, 90, 90, 130, 120, 130, 120, 100, 100]); // JS 动态表头（usDimHead）
  ctx.colApply(us.table);
  drag(us.cells[1], us.cells[1]._rect.right - 2, us.cells[1]._rect.right + 28);
  await waitFor(() => !!idb['wb2api_usage_dim/account'], 'variant account save');
  ok(!!idb['wb2api_usage_dim/account'], 'variant layout must be keyed by dimension');
  ctx.usDim = 'model';
  resetHead(us, [3, 180, 90, 90, 130, 120, 130, 120]);
  ctx.colApply(us.table);
  ok(ctx.colSavedWidth(us.table, 1) === 0, 'account layout leaked into the model dimension');
  drag(us.cells[1], us.cells[1]._rect.right - 2, us.cells[1]._rect.right + 48);
  await waitFor(() => !!idb['wb2api_usage_dim/model'], 'variant model save');
  ok(!!idb['wb2api_usage_dim/model'], 'model variant layout not persisted');
  run('Object.keys(colLayouts).forEach(k => delete colLayouts[k])');
  await ctx.colLoad();
  ctx.usDim = 'account';
  resetHead(us, [3, 180, 70, 90, 90, 130, 120, 130, 120, 100, 100]);
  const accW = ctx.colSavedWidth(us.table, 1);
  ctx.usDim = 'model';
  ctx.colApply(us.table);
  const modelW = ctx.colSavedWidth(us.table, 1);
  ok(accW === 210 && modelW === 230, 'variant layouts wrong: account=' + accW + ' model=' + modelW);
  out.variants = [accW, modelW];

  // ── 10. 旧布局迁移：v1 列名、v0 下标、事件表 ratio ────────────────
  idb = {};
  idb['wb2api_accounts'] = JSON.stringify({ key: 'wb2api_accounts', version: 1, widths: { sel: 200, status: 160 }, ratios: {}, updatedAt: 1 });
  idb['wb2api_models'] = JSON.stringify({ key: 'wb2api_models', version: 1, widths: { '1': 222, rate: 95 }, ratios: {}, updatedAt: 1 });
  idb['wb2api_events'] = JSON.stringify({ key: 'wb2api_events', version: 1, widths: {}, ratios: { time: 0.1 }, updatedAt: 1 });
  run('Object.keys(colLayouts).forEach(k => delete colLayouts[k])');
  await ctx.colLoad();
  ok(ctx.colSavedWidth(acc.table, 1) === 120 && ctx.colSavedWidth(acc.table, 3) === 160, 'v1 layout not migrated');
  const md = makeTable('wb2apiTableModels', tableWidths.wb2apiTableModels);
  ok(ctx.colSavedWidth(md.table, 1) === 222, 'v0 numeric-index layout not migrated: ' + ctx.colSavedWidth(md.table, 1));
  ok(ctx.colSavedWidth(md.table, 2) === 95, 'named column should survive alongside numeric keys');
  const ev = makeTable('wb2apiTableEvents', [90, 180, 180, 75, 75, 90, 100, 85, 125, 115, 140, 110, 180]);
  ok(ctx.colSavedWidth(ev.table, 0) === 155, 'v1 fixed-total ratio layout not migrated: ' + ctx.colSavedWidth(ev.table, 0));
  ctx.colApply(ev.table);
  await waitFor(() => { const r = JSON.parse(idb['wb2api_events'] || '{}'); return r.widths && r.widths.time === 155; }, 'frozen v1 ratio save');
  ev.table.clientWidth = 1700;
  ctx.colApply(ev.table);
  ok(ctx.colSavedWidth(ev.table, 0) === 155, 'frozen v1 ratio drifted with table width: ' + ctx.colSavedWidth(ev.table, 0));
  out.migration = true;

  // ── 11. 事件表（固定总宽）───────────────────────────────────────
  ctx.colApply(ev.table);
  ok(ev.table.classList.contains('col-resize-fixed'), 'event table should be fixed');
  const evCg = cg(ev.table);
  ok(evCg && evCg.children.length === 13, 'event table colgroup should have 13 columns');
  ok(evCg.children[12]._style.width === '180px', 'event table last column needs an explicit width');
  ok(handles(ev.cells[12]) === 0, 'event table last column must not get a handle');
  drag(ev.cells[11], ev.cells[11]._rect.right - 2, ev.cells[11]._rect.right + 20);
  await waitFor(() => { const r = JSON.parse(idb['wb2api_events'] || '{}'); return r.widths && r.widths.ip; }, 'event layout save');
  const evRow = JSON.parse(idb['wb2api_events']);
  ok(evRow && evRow.widths.ip === 132, 'event table width not persisted: ' + JSON.stringify(evRow && evRow.widths));
  out.events = true;

  // ── 12. 手机版 display:block：不挂手柄、不响应拖动 ───────────────
  const mob = makeTable('wb2apiTableProxies', [180, 260, 100, 90, 130, 230, 90, 80, 120]);
  mob.table.__display = 'block';
  ctx.colApply(mob.table);
  ok(handles(mob.cells[1]) === 0, 'block-layout table must not get resize handles');
  pointerDown(mob.cells[1], mob.cells[1]._rect.right - 2);
  ok(!run('!!colDrag'), 'block-layout table must not start a drag');
  mob.table.__display = 'table';
  ctx.colApply(mob.table);
  ok(handles(mob.cells[1]) === 1, 'handles should come back when the table layout returns');
  out.blockMode = true;

  // ── 13. 空占位不能挡住 IDB 读回的布局（渲染早于读取的竞态）──────
  const race = makeTable('wb2apiTableModels', [3, 180, 90, 120, 110, 160, 110, 110, 90]);
  run("delete colLayouts['wb2api_models']");
  ctx.colApply(race.table);   // 模拟页面先渲染，colApply 建了空占位
  idb['wb2api_models'] = JSON.stringify({ key: 'wb2api_models', version: 2, widths: { model: 240 }, ratios: {}, updatedAt: 1 });
  await ctx.colLoad();
  ok(ctx.colSavedWidth(race.table, 1) === 240, 'empty placeholder blocked persisted layout: ' + ctx.colSavedWidth(race.table, 1));
  out.loadRace = true;

  // ── 14. CSS 隐藏表头列（.acc.md 的 mark）不参与 colgroup/命中 ──
  run("delete colLayouts['wb2api_models']");
  delete idb['wb2api_models'];
  const hid = makeTable('wb2apiTableModels', [3, 180, 90, 120, 110, 160, 110, 110, 90]);
  hid.cells[0].__display = 'none';
  ctx.colApply(hid.table);
  ok(handles(hid.cells[0]) === 0, 'hidden mark column must not get a handle');
  ok(handles(hid.cells[1]) === 1, 'first visible column should get a handle');
  const hr = hid.cells[2]._rect.right;
  drag(hid.cells[2], hr - 2, hr + 18);
  await waitFor(() => !!idb['wb2api_models'], 'hidden-column drag save');
  const hidCg = cg(hid.table);
  ok(hidCg && hidCg.children.length === 8, 'hidden column must not produce a col: ' + (hidCg && hidCg.children.length));
  ok(hidCg.children[0]._style.width === '180px', 'first visible column got hidden mark width: ' + hidCg.children[0]._style.width);
  ok(hidCg.children[1]._style.width === '110px', 'dragged visible column wrong: ' + hidCg.children[1]._style.width);
  ok(JSON.parse(idb['wb2api_models']).widths.mark === undefined, 'hidden mark width should not be persisted');
  out.hiddenCols = true;

  // ── 15. 末列内容保底：遍历所有行 + grid 空槽 ───────────────────
  const lc = makeTable('wb2apiTableAccounts', accWidths);
  const mkCell = rects => {
    const cell = new Elem('td');
    const grid = new Elem('div');
    grid.__display = 'grid';
    for (const r of rects) {
      const el = new Elem('span');
      el.getBoundingClientRect = () => ({ left: r[0], right: r[0] + r[1], width: r[1], top: 0, bottom: 20 });
      grid.appendChild(el);
    }
    cell.appendChild(grid);
    return cell;
  };
  const lastIdx = tableWidths.wb2apiTableAccounts.length - 1;
  const rowA = { cells: new Array(lastIdx + 1) }, rowB = { cells: new Array(lastIdx + 1) };
  rowA.cells[lastIdx] = mkCell([[700, 54], [760, 54]]);
  rowB.cells[lastIdx] = mkCell([[700, 54], [760, 54], [820, 54]]);
  lc.table.tBodies = [{ rows: [rowA, rowB] }];
  ok(ctx.colLastContentWidth(lc.table, lastIdx + 1, lastIdx) === 198, 'last content width should take max row + padding: ' + ctx.colLastContentWidth(lc.table, lastIdx + 1, lastIdx));
  out.lastContent = true;

  // ── 16. 长按复位必须被 Esc / blur 取消 ─────────────────────────
  run("delete colLayouts['wb2api_proxies']");
  delete idb['wb2api_proxies'];
  const lp = makeTable('wb2apiTableProxies', tableWidths.wb2apiTableProxies);
  ctx.colApply(lp.table);
  const lr = lp.cells[1]._rect.right;
  drag(lp.cells[1], lr - 2, lr + 20);
  await waitFor(() => !!idb['wb2api_proxies'], 'cancel-reset setup save');
  pointerDown(lp.cells[0], lp.cells[0]._rect.left + 10);
  ok(!!run('colResetTimer'), 'long-press timer should start');
  ctx.colEscape({ key: 'Escape' });
  ok(!run('colResetTimer'), 'Escape should cancel the long-press timer');
  await new Promise(r => setTimeout(r, 650));
  ok(!!idb['wb2api_proxies'], 'Escape must not reset the table');
  pointerDown(lp.cells[0], lp.cells[0]._rect.left + 10);
  ctx.colCancel();
  ok(!run('colResetTimer'), 'blur should cancel the long-press timer');
  await new Promise(r => setTimeout(r, 650));
  ok(!!idb['wb2api_proxies'], 'blur must not reset the table');
  out.cancelReset = true;

  // ── 17. observer 必须能接管「后代」新增的动态表 ────────────────
  const dynT = makeTable('', [3, 220, 90, 90, 90, 110, 110]);
  dynT.table.className = 'pk-detail';
  const wrap = new Elem('div');
  wrap.querySelectorAll = sel => sel === 'table' ? [dynT.table] : [];
  const got = [];
  ctx.colCollectTables(wrap, t => got.push(t));
  ok(got.length === 1 && got[0] === dynT.table, 'observer collector missed a descendant table');
  const got2 = [];
  ctx.colCollectTables(dynT.table, t => got2.push(t));
  ok(got2.length === 1, 'observer collector missed the table node itself');
  out.observer = true;

  // ── 15. 登记完整性：index.html 里每张表都有 id 且已登记 ──────────
  const dir = path.dirname(process.argv[2]);
  const html = fs.readFileSync(path.join(dir, 'index.html'), 'utf8');
  const reg = JSON.parse(vm.runInContext('JSON.stringify(COL_REGISTRY.filter(e => e.id).map(e => ({ id: e.id, n: colDefs(e).length })))', ctx));
  const byId = new Map(reg.map(r => [r.id, r.n]));
  const bad = [];
  const tableRe = /<table\b([^>]*)>([\s\S]*?)<\/table>/g;
  let mm;
  while ((mm = tableRe.exec(html))) {
    const attrs = mm[1], body = mm[2];
    const id = (attrs.match(/id="([^"]+)"/) || [])[1] || '';
    const thead = body.match(/<thead\b[^>]*>([\s\S]*?)<\/thead>/);
    const ths = thead ? (thead[1].match(/<th\b/g) || []).length : 0;
    if (!id) { bad.push('no-id'); continue; }
    if (!byId.has(id)) { bad.push('unregistered:' + id); continue; }
    if (ths > 0 && byId.get(id) !== ths) bad.push('th-mismatch:' + id + ':' + ths + '!=' + byId.get(id));
  }
  ok(!bad.length, 'table registration incomplete: ' + bad.join('; '));
  const dyn = makeTable('', [3, 220, 90, 90, 90, 110, 110]);
  dyn.table.className = 'pk-detail';
  ok(!!ctx.colEntry(dyn.table), 'pk-detail dynamic table is not registered');
  const dyn2 = makeTable('', [180, 90, 100, 70, 80, 130, 100]);
  dyn2.table.className = 'ml-acct';
  ok(!!ctx.colEntry(dyn2.table), 'ml-acct dynamic table is not registered');
  out.registry = true;

  // ── 16. 引擎统一挂操作提示（首行表头 tooltip）──────────────────
  const hintT = makeTable('wb2apiTableAccounts', accWidths);
  hintT.cells[1].title = '原有说明';
  ctx.colApply(hintT.table);
  const h1 = String(hintT.cells[1].title);
  ok(h1.indexOf('原有说明') === 0, 'existing th title was lost: ' + JSON.stringify(h1));
  ok(h1.includes('双击表头重置该列列宽') && h1.includes('长按首个表头重置全表'), 'resizable header hint missing: ' + JSON.stringify(h1));
  ok(!String(hintT.cells[0].title || '').includes('双击') && !String(hintT.cells[0].title || '').includes('长按'), 'locked marker column should have no action hint');
  ok(!String(hintT.cells[2].title || '').includes('双击'), 'only the first operable column should carry the hint');
  const hintLast = hintT.cells.length - 1;
  ok(!String(hintT.cells[hintLast].title || '').includes('双击') && !String(hintT.cells[hintLast].title || '').includes('长按'), 'last column should have no hint');
  ctx.colApply(hintT.table);
  ok((String(hintT.cells[1].title).match(/双击表头重置该列列宽/g) || []).length === 1, 'hint duplicated on re-apply');
  hintT.table.__display = 'block';
  ctx.colApply(hintT.table);
  ok(String(hintT.cells[1].title) === '原有说明', 'block mode should restore original title, got ' + JSON.stringify(hintT.cells[1].title));
  hintT.table.__display = 'table';
  ctx.colApply(hintT.table);
  ok(String(hintT.cells[1].title).includes('双击表头重置该列列宽'), 'hint should come back with table layout');
  out.hints = true;

  // ── 18. pointerup 直接提交（没有 pointermove 也要用抬手坐标）────
  run("delete colLayouts['wb2api_expiry']");
  delete idb['wb2api_expiry'];
  const upT = makeTable('wb2apiTableExpiry', [180, 150, 90, 90, 110]);
  ctx.colApply(upT.table);
  const ur = upT.cells[1]._rect.right;
  pointerDown(upT.cells[1], ur - 2);
  ctx.colUp({ clientX: ur + 18 });
  await waitFor(() => !!idb['wb2api_expiry'], 'pointerup commit');
  ok(JSON.parse(idb['wb2api_expiry']).widths.expiry === 170, 'pointerup commit should use pointerup x: ' + JSON.stringify(JSON.parse(idb['wb2api_expiry']).widths));
  out.pointerUp = true;

  // ── 19. 接线：全局 Esc / blur 能清掉长按计时器 ─────────────────
  ctx.initColResize();
  pointerDown(lp.cells[0], lp.cells[0]._rect.left + 10);
  ok(!!run('colResetTimer'), 'long-press timer should start before wiring test');
  (doc._l.keydown || []).forEach(fn => fn({ key: 'Escape' }));
  ok(!run('colResetTimer'), 'global Escape listener should cancel the long-press timer');
  pointerDown(lp.cells[0], lp.cells[0]._rect.left + 10);
  (win._l.blur || []).forEach(fn => fn({}));
  ok(!run('colResetTimer'), 'global blur listener should cancel the long-press timer');
  out.wiring = true;

  console.log(JSON.stringify({ ok: true, out }));
})().catch(e => {
  console.log(JSON.stringify({ ok: false, error: String(e && e.stack || e) }));
  process.exit(1);
});
`
	f, err := os.CreateTemp(t.TempDir(), "colresize-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(harness); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), abs).CombinedOutput()
	if err != nil {
		t.Fatalf("column resize harness failed: %v\n%s", err, out)
	}
	var res struct {
		OK    bool                       `json:"ok"`
		Error string                     `json:"error"`
		Out   map[string]json.RawMessage `json:"out"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("column resize harness returned non-JSON:\n%s\nerr: %v", out, err)
	}
	if !res.OK {
		t.Fatalf("column resize behaviour failed: %s", res.Error)
	}
	// 防止 harness 提前 return 之类的问题让断言根本没跑到。
	for _, name := range []string{
		"freshAutoLayout", "hitArea", "commit", "reload", "reset",
		"freshDoubleClick", "longPress", "pointer", "blockMode", "loadRace", "lastContent", "registry", "hints", "hiddenCols", "cancelReset", "observer", "pointerUp", "wiring", "ratio", "variants", "migration", "events",
	} {
		if _, ok := res.Out[name]; !ok {
			t.Fatalf("column resize scenario %q did not run; output: %s", name, out)
		}
	}
}
