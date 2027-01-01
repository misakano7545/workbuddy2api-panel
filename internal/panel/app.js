'use strict';
/* ── 状态 ─────────────────────────────────────────────────────────── */
const LS_KEY = 'wb2api.key', LS_THEME = 'wb2api.theme';
const LS_NAV_COLLAPSED = 'wb2api.navCollapsed';   // 桌面侧栏收起（theme.js 首屏也读它）
/* 账号备注的本机键（模块级声明放顶部，避开 TDZ）。 */
const LS_REMARKS = 'wb2api.remarks.v1';
/* 下拉框记忆（issue #160）的单一键：日志范围、模型排序这类纯 UI 偏好存一份 JSON。
   写不进去（隐私模式 / 配额满）就当没设过——偏好丢了不影响功能，不能因此抛异常。 */
const LS_PREF = 'wb2api.pref.v1';
function prefGet(k) {
  try { return (JSON.parse(localStorage.getItem(LS_PREF)) || {})[k] || ''; } catch (e) { return ''; }
}
function prefSet(k, v) {
  try {
    const m = JSON.parse(localStorage.getItem(LS_PREF)) || {};
    if (v) m[k] = v; else delete m[k];
    localStorage.setItem(LS_PREF, JSON.stringify(m));
  } catch (e) { /* 偏好丢失可接受 */ }
}
let remarksCache = null;
let proxyData = null, proxyPage = 1, proxyLoading = false, proxyEditID = null, proxySettingsDirty = false, proxyRegion = '';
let theme = localStorage.getItem(LS_THEME) || 'auto';   // auto | light | dark
let view = 'accounts';
let overviewData = null, cfgLoaded = null, updateData = null, updateBusy = false;
let logPin = true, loginState = null, loginTimer = null, loginStartAt = 0;
let refTimer = null;
/* 视图级筛选状态（模块级声明放在文件顶部，避免顶层 go() 早于声明执行时踩 TDZ）。 */
let mdFilter = { q: '', realm: '', cap: '', effort: '', promo: '', vis: 'visible', sort: prefGet('mdSort') || 'default' };
/* 收纳行（「其余 N 个账号，展开」）的展开状态。必须存在 DOM 之外：账号池/任务中心视图
   每 5s 轮询重建 tbody，只把状态放在 aria-expanded / hidden 里会被下一轮渲染收回
   （表现为点「展开」后什么都不点又自动收起）。键 = tbody id。 */
const restOpen = Object.create(null);
let mdAll = [], mdProbes = {}, mdProbeOf = () => undefined;
let mdLocks = [], mdRecent = [];
// mdUsageCost 近 24h 按模型的官网价折算（deepseek_ref_by_model），模型页「24h 官网成本」列用。
let mdUsageCost = {};
let reqFilter = { q: '', outcome: '' };
let logTab = 'events';
let usDim = 'account', usCreditDim = 'account', usSort = 'total';
let usageData = null;
// usDsRefIdx「100 积分 ≈ 官网价」卡片当前选中的 DeepSeek 参考模型下标
// （列表由 /panel/api/usage 的 deepseek_ref.models 给；默认第 0 个 = V4 Flash）。
let usDsRefIdx = 0;
// usDsRefDays「官网价折算 时序」当前范围（天）：30 = 近 30 天 / 365 = 近一年。
// usDsRefCredits「官网价折算 时序」展示额度（积分）：100 / 4000（同一份 per_100_cny ×40）。
// 两者与窗口选择（usRange）、参考模型选择（usDsRefIdx）互相独立。
let usDsRefDays = 30;
let usDsRefCredits = 100;
// usGran 用量页时序图/时段表聚合粒度：'hour'（默认）| 'day'；偏好存 localStorage。
let usGran = prefGet('usGran') === 'day' ? 'day' : 'hour';
let reqRangeState = null; // 请求记录的时间范围（用量页的见 trangeState）

const $ = id => document.getElementById(id);

/* ── 主题 ─────────────────────────────────────────────────────────── */
/* 三态：跟随系统 → 浅色 → 深色 → 跟随系统（页面按钮的 title 同步显示当前态）。
   每次点击都切换可见外观；「跟随系统」是唯一会被存成 auto（删键）的态。 */
function effTheme() {
  return theme === 'auto' ? (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark') : theme;
}
function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  $('icoTheme').innerHTML = eff === 'light'
    ? '<circle cx="8" cy="8" r="3"/><path d="M8 1v2M8 13v2M1 8h2M13 8h2M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
    : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  const label = theme === 'auto' ? '跟随系统（当前：' + (eff === 'light' ? '浅色' : '深色') + '）'
    : (theme === 'light' ? '浅色' : '深色');
  $('btnTheme').title = '当前：' + label + '，点击切换';
  $('btnTheme').setAttribute('aria-label', '切换主题（当前：' + label + '）');
}
/* 系统深浅色变化只在 MediaQueryList 上派发，window 的 change 事件收不到（原来那行是残留）。 */
const mqTheme = matchMedia('(prefers-color-scheme: dark)');
if (mqTheme.addEventListener) mqTheme.addEventListener('change', () => { if (theme === 'auto') applyTheme(); });
$('btnTheme').onclick = () => {
  theme = theme === 'auto' ? (effTheme() === 'light' ? 'dark' : 'light')
    : (theme === 'light' ? 'dark' : 'auto');
  try {
    if (theme === 'auto') localStorage.removeItem(LS_THEME);
    else localStorage.setItem(LS_THEME, theme);
  } catch (e) { /* 隐私模式：退回跟随系统 */ }
  applyTheme();
};
applyTheme();

/* ── 手机抽屉导航（≤760px；桌面按钮隐藏、类名无副作用） ─────────────── */
const navEl = document.querySelector('.nav'), navScrim = $('navScrim'), btnNav = $('btnNav');
function navSet(open) {
  if (!navEl || !navScrim) return;
  navEl.classList.toggle('open', open);
  navScrim.classList.toggle('on', open);
  document.body.classList.toggle('nav-open', open);
  if (btnNav) btnNav.setAttribute('aria-expanded', String(open));
}
if (btnNav && navScrim) {
  btnNav.onclick = () => navSet(!navEl.classList.contains('open'));
  navScrim.onclick = () => navSet(false);
}
addEventListener('keydown', e => { if (e.key === 'Escape') navSet(false); });

/* ── 桌面侧栏收起（≥761px 图标栏） ────────────────────────────────────
   按钮 #btnNavCollapse 只在桌面显示；≤760px 由 CSS 隐藏、收起类名也被媒体查询隔离，
   抽屉逻辑（#btnNav / #navScrim）保持原样。收起类挂在 <html> 上，theme.js 在首屏
   样式解析前就会按 localStorage 恢复，避免刷新时先展开再收起闪一下。 */
const navCollapseBtn = $('btnNavCollapse');
const navSigEl = navEl ? navEl.querySelector('.sig') : null;
function navCollapsed() {
  return document.documentElement.classList.contains('nav-collapsed');
}
function navCollapseLabel(on) {
  const text = on ? '展开侧栏' : '收起侧栏';
  if (!navCollapseBtn) return;
  navCollapseBtn.title = text;
  navCollapseBtn.setAttribute('aria-label', text);
  navCollapseBtn.setAttribute('aria-expanded', String(!on));
}
function navSigTitle() {
  if (!navSigEl) return;
  const state = $('navState') ? $('navState').textContent : '';
  const ver = $('navVer') ? $('navVer').textContent : '';
  const redis = $('navRedis') ? $('navRedis').textContent : '';
  navSigEl.title = [state, ver, redis].filter(Boolean).join(' · ');
}
function setNavCollapsed(on, persist = true) {
  document.documentElement.classList.toggle('nav-collapsed', !!on);
  navCollapseLabel(!!on);
  navSigTitle();
  if (!persist) return;
  try {
    if (on) localStorage.setItem(LS_NAV_COLLAPSED, '1');
    else localStorage.removeItem(LS_NAV_COLLAPSED);
  } catch (e) { /* 隐私模式：收起状态只留本次会话 */ }
}
let navAnimTimer = null;
function navMarkAnimating() {
  if (typeof matchMedia !== 'function' || matchMedia('(prefers-reduced-motion: reduce)').matches) return;
  document.documentElement.classList.add('nav-animating');
  if (navAnimTimer) clearTimeout(navAnimTimer);
  /* 比 CSS 的 .15s 略长一点，保证过渡结束前模糊/渐变保持关闭；连点会重新计时。 */
  navAnimTimer = setTimeout(() => {
    document.documentElement.classList.remove('nav-animating');
    navAnimTimer = null;
  }, 200);
}
if (navCollapseBtn) {
  navCollapseBtn.onclick = () => {
    navMarkAnimating();
    setNavCollapsed(!navCollapsed());
  };
}
/* 首屏类名由 theme.js 先加；这里同步按钮文案与存储兜底（theme.js 缓存/存储异常也一致）。 */
(function initNavCollapsed() {
  let stored = false;
  try { stored = localStorage.getItem(LS_NAV_COLLAPSED) === '1'; } catch (e) { /* 隐私模式 */ }
  setNavCollapsed(stored || navCollapsed(), false);
})();

/* ── 请求 ─────────────────────────────────────────────────────────── */
async function api(path, opts = {}) {
  const h = Object.assign({}, opts.headers || {});
  const k = localStorage.getItem(LS_KEY);
  if (k) h['Authorization'] = 'Bearer ' + k;
  if (opts.body) h['Content-Type'] = 'application/json';
  const r = await fetch('api/' + path, Object.assign({}, opts, { headers: h }));
  // status 挂到错误上：调用方靠它区分「可重试的抖动」与「重试无意义的终态」
  // （登录轮询据此决定继续等 OAuth 还是提示重新发起）。
  if (r.status === 401) { openKey(); const e = new Error('密钥无效或未填写'); e.status = 401; throw e; }
  const d = await r.json().catch(() => ({}));
  if (!r.ok) { const e = new Error(d.error || ('HTTP ' + r.status)); e.status = r.status; throw e; }
  return d;
}
function toast(msg, cls) {
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  $('toasts').appendChild(el);
  setTimeout(() => el.remove(), 3600);
}

// toastHtml 富内容浮层：用于「权重计算过程」这类需要表格排版、且要停留久一点的说明。
//
// 与 toast 的分工：toast 是一行纯文本的瞬时提示（3.6s 自动消失）；这里要放表格与多行
// 说明，纯文本塞不下，且用户需要时间对照公式 —— 所以给 12s 并允许点击关闭。
function toastHtml(html) {
  // 同一时间只留一个富浮层：这类内容是大块说明，叠三层会铺满半个屏幕，
  // 且用户得点三次才关得掉。新的一次打开应当替换旧的。
  document.querySelectorAll('#toasts .tst.rich').forEach(n => n.remove());
  const el = document.createElement('div');
  el.className = 'tst rich';
  el.innerHTML = html;
  el.style.cursor = 'pointer';
  el.title = '点击关闭';
  el.addEventListener('click', () => el.remove());
  $('toasts').appendChild(el);
  setTimeout(() => el.remove(), 12000);
}
// esc 文本/属性双安全转义。不能只用 div.innerHTML（它转义 <>& 但不转义引号），
// 否则字符串拼进 HTML 属性（如 title="uid: ..."）时引号可闭合属性并注入事件处理器。
// 显式替换 5 个字符：& < > " '（& 必须最先，避免二次转义）。
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

/* setHTML：内容与上次相同时不碰 DOM（perf）。
 *
 * 面板每 5 秒重建一次整张表（innerHTML = ...）。即使内容没变，也会：
 *  - 重新解析整段 HTML（构造大量临时节点），
 *  - 丢弃旧子树（整批 GC 压力），
 *  - 触发一次全表重排（LayoutCount / RecalcStyleCount 随之上涨）。
 *
 * 实测（账号池视图，10 个账号）：每 5 秒 DOM 节点数在 3278↔7088 之间震荡——
 * 一次轮询就把整表换掉。数据没变时这纯属白烧 CPU 与内存。
 *
 * 做法：记住上次写入的 HTML 字符串，相同则跳过赋值（DOM 原样保留，滚动位置、
 * 选中态、事件绑定的 DOM 节点都不会丢）。注意：不能改成 diff/patch——那会引入
 * 「局部更新丢状态」的复杂度，而这里只要「完全相同就不动」即可覆盖绝大部分轮次。
 */
let lastHTML = new WeakMap();
function setHTML(el, html) {
  if (!el) return;
  if (lastHTML.get(el) === html) return;
  lastHTML.set(el, html);
  el.innerHTML = html;
}
function ago(iso) {
  if (!iso || iso.startsWith('0001-')) return '—';
  const s = (Date.now() - new Date(iso)) / 1000;
  if (s < 0) return '刚刚';
  if (s < 60) return Math.floor(s) + ' 秒前';
  if (s < 3600) return Math.floor(s / 60) + ' 分钟前';
  if (s < 86400) return Math.floor(s / 3600) + ' 小时前';
  return Math.floor(s / 86400) + ' 天前';
}
function dur(sec) {
  sec = Math.max(0, Math.round(sec));
  const h = Math.floor(sec / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  return h ? h + '时' + String(m).padStart(2, '0') + '分' : m ? m + '分' + String(s).padStart(2, '0') + '秒' : s + '秒';
}
function parseAPITime(value) {
  const text = String(value || '');
  if (!text || text.startsWith('0001-')) return 0;
  const ms = Date.parse(text);
  return Number.isFinite(ms) ? ms : 0;
}
function fmtLocalDateTime(ms) {
  const d = new Date(ms);
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}

/* ── 时间范围控件（用量 / 请求记录共用）────────────────────────────────
   预设项：今天 / 近 24 小时 / 近 3 天 / 近 7 天 / 近 30 天 / 全部历史 / 自定义。

   为什么区间一律由前端算好再发：
     - 「今天」必须是**浏览器本地时区**的 00:00 起。服务端时区未必与浏览器一致
       （容器常挂 TZ=Asia/Shanghai，而浏览器可能在任何时区），让服务端算"今天"
       会在跨时区时切错日子。
     - 「自定义」本来就是用户挑的具体时刻，没有任何服务端推导空间。

   滚动预设（近 N 小时/天）则保留 hours 参数：服务端按整点对齐的滚动窗口与旧
   行为逐位一致，前端自己减 N 小时会多算/少算一个边界桶。 */
const TRANGE_PRESETS = [
  ['today', '今天'],
  ['24', '近 24 小时'],
  ['72', '近 3 天'],
  ['168', '近 7 天'],
  ['720', '近 30 天'],
  ['0', '全部历史'],
  ['custom', '自定义…'],
];
const TRANGE_DEFAULT = '72';
const trangeStates = new Map(); // hostId → { preset, from: Date|null, to: Date|null }

// dtLocalValue / dtLocalParse 与 <input type=datetime-local> 的取值格式互转
// （YYYY-MM-DDTHH:mm，本地时区；ES 里"带时间的日期串"按本地解析，正是我们要的）。
function dtLocalValue(d) {
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}
function dtLocalParse(s) {
  if (!s) return null;
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d;
}

// trangeMidnight 今天 00:00（本地时区）。
function trangeMidnight() {
  const d = new Date();
  d.setHours(0, 0, 0, 0);
  return d;
}

function trangeState(id) {
  if (!trangeStates.has(id)) {
    // 「自定义」的初始值给一段有意义的默认：今天 00:00 → 现在。
    trangeStates.set(id, { preset: TRANGE_DEFAULT, from: trangeMidnight(), to: new Date() });
  }
  return trangeStates.get(id);
}

// trangeRender 画出控件骨架（幂等：重复调用会保留当前状态）。
function trangeRender(id) {
  const host = $(id);
  if (!host) return;
  const st = trangeState(id);
  const custom = st.preset === 'custom';
  host.innerHTML =
    '<select class="tr-preset" aria-label="时间范围">' +
    TRANGE_PRESETS.map(([v, label]) =>
      '<option value="' + v + '"' + (v === st.preset ? ' selected' : '') + '>' + esc(label) + '</option>').join('') +
    '</select>' +
    '<span class="tr-custom"' + (custom ? '' : ' hidden') + '>' +
    '<input type="datetime-local" class="tr-from" value="' + esc(st.from ? dtLocalValue(st.from) : '') + '" aria-label="起始时间">' +
    '<span class="tr-sep">→</span>' +
    '<input type="datetime-local" class="tr-to" value="' + esc(st.to ? dtLocalValue(st.to) : '') + '" aria-label="结束时间">' +
    '</span>';
  const preset = host.querySelector('.tr-preset');
  if (preset) preset.onchange = () => {
    st.preset = preset.value;
    // 从别的预设切到自定义时，把区间重置为"今天 00:00 → 现在"，
    // 免得用户上次留下的半年区间被无声沿用。
    if (st.preset === 'custom' && (!st.from || !st.to)) { st.from = trangeMidnight(); st.to = new Date(); }
    trangeRender(id);
    trangeEmit(id);
  };
  const fromEl = host.querySelector('.tr-from');
  const toEl = host.querySelector('.tr-to');
  const readCustom = () => {
    st.from = dtLocalParse(fromEl.value);
    st.to = dtLocalParse(toEl.value);
    // 起止颠倒就地标红（不静默纠正：用户可能正输到一半）。
    const bad = st.from && st.to && st.from > st.to;
    fromEl.classList.toggle('tr-bad', !!bad);
    toEl.classList.toggle('tr-bad', !!bad);
    if (bad) return;
    trangeEmit(id);
  };
  if (fromEl) fromEl.onchange = readCustom;
  if (toEl) toEl.onchange = readCustom;
}

const trangeHandlers = new Map();
// trangeBind 渲染控件并登记变化回调。**不**在绑定时触发回调：各视图的首次加载
// 由 go() 统一驱动，这里再触发一次会让打开页面时打两遍接口。
function trangeBind(id, onChange, preset) {
  trangeHandlers.set(id, onChange);
  if (preset) trangeState(id).preset = preset;
  trangeRender(id);
}
function trangeEmit(id) {
  const fn = trangeHandlers.get(id);
  if (fn) fn();
}

// trangeQuery 把当前选择翻译成查询参数。
//   rolling=true  → 滚动预设发 hours（服务端整点对齐），今天/自定义发 from/to
//   rolling=false → 一律发 from/to（归档是线性日志，前端算区间更直观）。
// 「全部历史」：**用量**必须显式发 hours=0 —— 服务端「不给参数」的默认是 72 小时，
// 空查询会让「全部历史」静默变成「近 3 天」（issue #121 的形态：全部历史 8903 次请求
// 与近 3 天一模一样，而真全部历史是 24817 次）。归档接口不认 hours，保持空查询
// （它的默认是「最近 N 条」，本身就是全量日志的最新一段）。
function trangeQuery(id, rolling) {
  const st = trangeState(id);
  const q = new URLSearchParams();
  const sec = d => Math.floor(d.getTime() / 1000);
  if (st.preset === 'custom') {
    if (st.from) q.set('from', sec(st.from));
    if (st.to) q.set('to', sec(st.to));
    return q;
  }
  if (st.preset === 'today') {
    q.set('from', sec(trangeMidnight()));
    return q;
  }
  if (st.preset === '0') {
    if (rolling) q.set('hours', '0');
    return q;
  }
  if (rolling) { q.set('hours', st.preset); return q; }
  q.set('from', sec(new Date(Date.now() - Number(st.preset) * 3600 * 1000)));
  return q;
}

// trangeLabel 人读口径，用于「用量总览」右上角这类需要回显区间的位置。
function trangeLabel(id) {
  const st = trangeState(id);
  const found = TRANGE_PRESETS.find(p => p[0] === st.preset);
  if (st.preset !== 'custom') return found ? found[1] : '';
  if (!st.from && !st.to) return '自定义';
  const f = d => d ? (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0') + ' ' +
    String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0') : '…';
  return f(st.from) + ' → ' + f(st.to);
}
function rateLimitMeta(row, now) {
  const model = String(row && row.model || '未知模型');
  const kind = String(row && row.kind || 'rate_limit');
  const resetAt = parseAPITime(row && row.reset_at); // 上游文案时间（仅被 soft_rate_max 截断时才与 until 不同）
  const until = parseAPITime(row && row.until);      // 网关实际解锁时刻（黄框消失即它）
  // 倒计时与「剩余」一律跟 until：跟上游文案走会出现「显示还剩 50 分钟却已经掉框」，
  // 再发一次请求黄框又弹回来的错觉（issue #171-2）。模型与档位页的锁池表也是 until 口径。
  const deadline = until || resetAt;
  const remaining = deadline > now ? Math.round((deadline - now) / 1000) : 0;
  if (kind === 'model_unavailable') {
    return {
      model,
      kind,
      detail: remaining ? '预计 ' + dur(remaining) + ' 后重试' : '等待重新探测',
      title: model + '\n模型当前不可用' + (deadline ? '\n最早重试：' + fmtLocalDateTime(deadline) : ''),
    };
  }
  let detail;
  if (resetAt && until && resetAt > until) {
    // 双口径：上游文案晚于网关封顶解锁时刻——两个都写出来，剩余跟网关口径。
    detail = '上游称 ' + fmtLocalDateTime(resetAt) + ' 恢复 · 网关 ' + fmtLocalDateTime(until) +
      ' 起重试' + (remaining ? '（剩余 ' + dur(remaining) + '）' : '');
  } else if (resetAt) {
    detail = '预计 ' + fmtLocalDateTime(resetAt) + ' 解封' + (remaining ? '（剩余 ' + dur(remaining) + '）' : '');
  } else if (until) {
    detail = '预计 ' + fmtLocalDateTime(until) + ' 恢复' + (remaining ? '（剩余 ' + dur(remaining) + '）' : '');
  } else {
    detail = '预计解封时间未知';
  }
  const title = [model, resetAt ? '上游重置：' + fmtLocalDateTime(resetAt) : '上游重置：时间未知'];
  if (until && (!resetAt || until !== resetAt)) {
    title.push('网关最早重试：' + fmtLocalDateTime(until));
  }
  return { model, kind, detail, title: title.join('\n') };
}
// disabledKind 把禁用 reason 归成「类别 + 语气 + 建议动作」。
//
// 为什么要分类而不是直接显示 reason：四种禁用成因的**处置方式完全不同** ——
// 上游封禁要申诉、登录失效要重登、手动禁用要人来判断、12153 也是重登。
// 只甩一行原始文本，运维得先读懂才敢动手；分成标签后「该做什么」一眼可见。
// 判据按**优先级**匹配：11140/封禁类先判（最严重且处置唯一），再判登录失效。
function disabledKind(reason) {
  const r = String(reason || '').toLowerCase();
  if (/11140|banned|restricted|request illegal/.test(r)) {
    return { label: '上游封禁', tone: 'bad', action: '需在官方申诉，revive 无效' };
  }
  if (/refresh.*失败|refresh 验证失败/.test(r)) {
    return { label: '登录失效', tone: 'bad', action: '需重新登录' };
  }
  if (/12153/.test(r)) {
    return { label: '登录失效', tone: 'bad', action: '需重新登录' };
  }
  if (/401/.test(r)) {
    return { label: '鉴权失败', tone: 'warn', action: '确认后重登或恢复' };
  }
  if (/manual|手动/.test(r)) {
    return { label: '手动禁用', tone: 'warn', action: '随时可恢复' };
  }
  return { label: '已禁用', tone: 'warn', action: '' };
}

// acctStateOf 按 uid 从 overview 快照里取账号状态（禁用/暂停）。
//
// 为什么余额趋势要标：这张表每一行是一条**历史余额曲线**，它不会因为账号被封
// 而消失——但读者不知道「这条线为什么从某天起不再更新」，会把「号被封了」误读成
// 「这段时间没怎么用」。标出来才对得上。
// bhColorOf 余额趋势统一取色：失效账号一律用灰线，且**不占色板序号**。
//
// 两个要点：
//  1. 失效号用灰 —— 与表格里 bh-dead 行的去色一致，图上也不能让死号的颜色
//     和活号一样鲜；它已经不再更新，艳丽的线会误导人以为「还在跑」。
//  2. 灰线**不参与色板轮转** —— 否则某个健康号会因前面多了一个死号而换色，
//     同一账号在不同时间/不同域下颜色飘移，读者对不上。

// bhIsDead 该账号当前是否已失效（禁用）。暂停**不算** —— 暂停号照常保号、
// 余额仍在更新，只是暂不接流量，图上应按活号正常着色。
function bhIsDead(s) {
  const a = acctStateOf(s && s.uid);
  return !!(a && a.disabled);
}

function bhColorOf(uid, colorIndex, isDead) {
  if (isDead) return 'var(--ink-3)';
  return BH_COLORS[colorIndex % BH_COLORS.length];
}
function acctStateOf(uid) {
  const list = (overviewData && overviewData.accounts) || [];
  return list.find(a => a && a.uid === uid) || null;
}

// disabledAge 禁用时长（「刚禁”和「禁了一周」处置优先级差很远）。
function disabledAge(at) {
  if (!at) return '';
  const t = Date.parse(at);
  if (!Number.isFinite(t)) return '';
  const sec = Math.max(0, (Date.now() - t) / 1000);
  if (sec < 60) return '刚刚';
  if (sec < 3600) return Math.floor(sec / 60) + ' 分钟前';
  if (sec < 86400) return Math.floor(sec / 3600) + ' 小时前';
  return Math.floor(sec / 86400) + ' 天前';
}

function rateLimitRowsHtml(rows, now, realm) {
  const list = Array.isArray(rows) ? rows.filter(row => row && row.model) : [];
  if (!list.length) return '';
  // 降级路由表（overview 的 model_fallback）：限流的模型若配了等价模型，标注
  // 「⤳ 已路由至 X」—— 否则用户看到「v4.1 限流」会以为服务断了，实际请求已被
  // 自动改道到等价模型继续服务。这条是用户实测反馈要求可见的。
  return '<div class="rate-limits">' + list.map(row => {
    const m = rateLimitMeta(row, now);
    const alt = fallbackTargetFor(m.model, realm);
    const route = alt ? '<span class="fb">⤳ 已路由至 ' + esc(alt) + '</span>' : '';
    const title = alt ? m.title + '；已自动改道到 ' + alt : m.title;
    return '<div class="rate-limit ' + (m.kind === 'model_unavailable' ? 'model-unavailable' : '') +
      '" title="' + esc(title) + '"><b>' + esc(m.model) + '</b><span>' + esc(m.detail) + '</span>' +
      route + '</div>';
  }).join('') + '</div>';
}

// 用量单位制：english（k/m/b，默认，与原行为一致）或 zh（万/亿/万亿/亿亿）。
// 从 localStorage 恢复单位设置（刷新后保持用户选择；隐私模式读不到时回退 english）。
let tokenUnitStyle = (() => {
  try {
    return (typeof localStorage !== 'undefined' && localStorage.getItem('wb2api.tokenUnit') === 'zh') ? 'zh' : 'english';
  } catch (_) {
    return 'english';
  }
})();

// zhTokenUnits 中文数量级：万 → 亿 → 万亿 → 亿亿（万进）。
// 刻意不含「百万 / 百亿」：中文里它们是组合词而非独立量级，万进制更自然。
const zhTokenUnits = [
  { suffix: '亿亿', base: 1e16 },
  { suffix: '万亿', base: 1e12 },
  { suffix: '亿', base: 1e8 },
  { suffix: '万', base: 1e4 },
];

function formatTokenCount(tokens) {
  if (tokens == null || tokens === '') return '—';
  const n = Number(tokens);
  if (!Number.isFinite(n) || n < 0) return '—';
  if (n < 1000) return String(Math.round(n));

  // 用 typeof 判存在而不是直接引用：前端测试的 vm 上下文是**切片加载**的，
  // 常量声明可能在切片外（拿不到就 ReferenceError）。未定义时按英文处理，
  // 与默认值一致，测试与生产行为都不变。
  if (typeof tokenUnitStyle !== 'undefined' && tokenUnitStyle === 'zh') {
    // 中文从「万」起步（1e4），所以 1000~9999 仍显示原始数字。
    let picked = null;
    for (const u of zhTokenUnits) {
      if (n >= u.base) { picked = u; break; }
    }
    if (!picked) return String(Math.round(n));
    let v = Number((n / picked.base).toFixed(1));
    // 进位升级：999.95 万 → 1000 万 应当变成 0.0001 亿？不 —— 中文档位跨度是
    // 1e4 的倍数（万→亿 是 1e4 倍），只有四舍五入凑满 10000 才需要升档。
    const idx = zhTokenUnits.indexOf(picked);
    if (idx > 0 && v >= 10000) {
      picked = zhTokenUnits[idx - 1];
      v = Number((n / picked.base).toFixed(1));
    }
    return v + picked.suffix;
  }

  const units = [['k', 1e3], ['m', 1e6], ['b', 1e9]];
  let unit = units[0];
  for (const candidate of units) {
    if (n >= candidate[1]) unit = candidate;
  }
  let value = n / unit[1];
  let rounded = Number(value.toFixed(1));
  // 999999 → 1m，而不是 1000k；四舍五入后自动升级单位。
  const next = units[units.indexOf(unit) + 1];
  if (next && rounded >= 1000) {
    unit = next;
    value = n / unit[1];
    rounded = Number(value.toFixed(1));
  }
  return rounded + unit[0];
}

function formatLatency(ms) {
  if (ms == null || ms === '') return '—';
  const n = Number(ms);
  if (!Number.isFinite(n) || n <= 0) return '—';
  return n < 1000 ? Math.round(n) + 'ms' : (n / 1000).toFixed(1).replace(/\.0$/, '') + 's';
}
function formatRate(rate) {
  if (rate == null || rate === '') return '—';
  const n = Number(rate);
  if (!Number.isFinite(n) || n < 0) return '—';
  return n.toFixed(1) + 'tok/s';
}

/* ── 密钥门 ───────────────────────────────────────────────────────── */
function openKey() { $('keyVeil').classList.add('on'); setTimeout(() => $('keyInput').focus(), 60); }
$('btnKey').onclick = async () => {
  const v = $('keyInput').value.trim();
  if (!v) return;
  localStorage.setItem(LS_KEY, v);
  try {
    await api('overview');
    $('keyErr').hidden = true;
    $('keyVeil').classList.remove('on');
    start();
  } catch (e) { $('keyErr').hidden = false; }
};
$('keyInput').addEventListener('keydown', e => { if (e.key === 'Enter') $('btnKey').click(); });
// 输入框包在 <form> 里：不拦 submit 的话回车会触发浏览器原生提交（整页刷新），
// 把刚输入的密钥和正在加载的面板状态一起丢掉。内联 onsubmit 在 CSP 下会被拦，
// 所以在这里统一拦截。
const keyForm = $('keyInput').form;
if (keyForm) keyForm.addEventListener('submit', e => e.preventDefault());

// 登出：api_key 是唯一凭据（服务端只做 VerifyBearer 比对，无会话无 cookie 可失效），
// 所以"登出"= 清掉本机保存的密钥并重载——重载把内存里的定时器与已渲染数据一并清空，
// 无密钥时 start() 的首次请求 401 会自动弹回密钥门（data-lock="1"，不可绕过）。
$('btnLogout').onclick = () => {
  if (!confirm('登出将清空本机保存的 API 密钥，需要重新输入才能进入面板。确认登出？')) return;
  localStorage.removeItem(LS_KEY);
  location.reload();
};

/* ── 路由 ─────────────────────────────────────────────────────────── */
const TITLES = { accounts: '账号池', proxies: '代理池', usage: '用量', packages: '积分构成', balhist: '余额趋势', quotascan: '额度扫描', taskscenter: '任务中心', models: '模型与档位', agents: '客户端接入', config: '配置', events: '运行日志', logs: '运行日志', modelrules: '模型规则', modellimits: '模型限流映射' };
function go(v) {
  if (v === 'events') {
    v = 'logs';
    if (typeof setLogTab === 'function') setLogTab('events', false);
  }
  navSet(false);
  view = v;
  document.querySelectorAll('.view').forEach(s => s.hidden = s.id !== 'view-' + v);
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  // 备注来自 overview 快照：深链直接进非账号池页时先补一次，否则账号名要等 5 秒轮询
  // 才带上备注。已加载过就不重复请求。
  if (!overviewData && v !== 'accounts') loadOverview(true);
  if (v === 'models' && !$('mdBody').children.length) loadModels();
  if (v === 'modelrules') loadModelRules();
  if (v === 'modellimits') loadModelLimits();
  if (v === 'config') loadConfig();
  if (v === 'proxies') loadProxies();
  // 切到日志视图：本地窗口为空（首次）时全量拉一次；已有窗口则继续增量。
  // 注意**不要**在每次切视图时 resetLogWindow()——那会把增量游标清掉，下一轮
  // 又变成全量拉，白白丢掉增量带来的收益。
  if (v === 'logs') { if (logTab === 'sys' && !logRows.length) resetLogWindow(); loadLogs(); }
  if (v === 'usage') loadUsage();
  if (v === 'packages') loadPackages();
  if (v === 'balhist') loadBalance();
  if (v === 'quotascan') loadQuotaScan();
  if (v === 'agents') loadAgentConfig();
  if (v === 'taskscenter') {
    reattachQueueView();
    // 实时任务卡只在「进入本页」时启动一次；reattachQueueView 还会被 5s 全局轮询反复调用，
    // 挂在那里会让用户选的刷新间隔与「关」全部失效（见 startLiveTasks）。
    startLiveTasks();
  }
}
document.querySelectorAll('.nav a').forEach(a => a.onclick = e => { e.preventDefault(); go(a.dataset.view); history.replaceState(null, '', '#' + a.dataset.view); });
/* 首次进入延到本轮脚本求值之后再 go()。
   原因：go() 会同步触发视图的数据加载（loadUsage/loadLogs/loadPackages…），而这些
   函数读到的模块级 let/const（usageRateWarmAt、PK_* 等）在文件后半段才初始化——
   直接深链 #usage / #packages 打开页面时会踩 TDZ（"Cannot access 'x' before
   initialization"），表现为该页永远显示"读取失败"，而点导航进去一切正常。
   延迟 0ms 让整份脚本先求值完，是修这一类问题最省事也最不容易再犯的办法。 */
setTimeout(() => {
  const hash = (location.hash || '#accounts').slice(1);
  go(hash in TITLES ? hash : 'accounts');
}, 0);

/* ── 账号池 ───────────────────────────────────────────────────────── */
let accRealmFilter = 'all';
let lastAccountsList = [];
/* 分组筛选（issue #159）：'' = 全部分组。lastVisibleAccounts 是当前表格真正渲染的行，
   「组内批量」只对它生效——作用域与用户眼前看到的行一致，不会误伤被筛掉的账号。 */
let accGroupFilter = '';
let lastVisibleAccounts = [];

/* 多选（批量暂停 / 恢复选号）：选中集合按 uid 存，跨筛选与 5s 轮询都保留——
   renderAccounts 每轮重建 tbody，勾选态只能由集合重画，不能存在 DOM 上。
   只服务暂停 / 恢复选号：禁用、签到等仍走行内单号按钮与「组内批量」（#159）。 */
const accSel = new Set();

// syncAccSelBar 按当前集合刷新选择条与表头全选框（数量、当前视图内数量、checked / indeterminate）。
// 集合跨筛选保留，所以要同时报「已选 N · 当前视图 M」，免得对看不见的行误操作。
function syncAccSelBar() {
  const bar = $('accSelBar');
  if (bar) bar.hidden = !accSel.size;
  const vis = lastVisibleAccounts.length;
  const picked = lastVisibleAccounts.filter(s => accSel.has(String(s.uid))).length;
  const cnt = $('accSelCnt');
  if (cnt) {
    cnt.textContent = '已选 ' + accSel.size + ' 个' + (picked !== accSel.size ? ' · 当前视图 ' + picked : '');
  }
  const all = $('accSelAll');
  if (all) {
    all.checked = vis > 0 && picked === vis;
    all.indeterminate = picked > 0 && picked < vis;
  }
}

/* 鉴权状态筛选（issue #338）：下拉按 accStateOf 的归类取值，服务端 auth_state 原样保留
   （行内标签与「导出状态清单」仍读它，处置原因不丢）。
   顺序即下拉顺序：先把要动手的排前面，正常号最后。
   选中值按 #160 的下拉记忆落本机（wb2api.pref.v1 的 accState）：**首访仍是「全部状态」**
   （#338 的可见性不动，新浏览器照样先看到待重登/封禁号），但用户主动选过一次之后，
   刷新/重开保持该选择——运营常用「正常」视图，不必每次重选。空值 = 删键 = 全部。 */
const ACC_STATES = [
  ['reauth', '待重登'], ['restricted', '上游封禁'], ['renew_dead', '续期失效'],
  ['session_dead', '疑似登录失效'], ['disabled', '其它禁用'], ['paused', '已暂停选号'],
  ['ok', '正常'],
];
let accStateFilter = prefGet('accState');

/* accStateOf 状态下拉的归类（只在前端多一层，不改服务端 auth_state）：
   - 服务端 auth_state 非 ok 就原样用（待重登 / 上游封禁 / 其它禁用 / 续期失效 / 疑似登录失效）
     —— #338 就是按这些原因筛的，合并成「其它禁用」会让待重登/封禁号筛不出来；
   - ok 且暂停选号 → 「已暂停」伪状态（暂停只是临时让位，与禁用不是一回事）；
   - 其余 → 服务端 auth_state（正常）。
   这样「正常」= 真正在选号池里的号，暂停号不再混在里面数。 */
function accStateOf(s) {
  const st = s.auth_state || '';
  if (st && st !== 'ok') return st;
  if (s.paused) return 'paused';
  return st;
}

/* syncStateFilter 重建状态下拉（数量按全池算，与 realm 页签同口径：筛了国内版也能看到
   全池有 6 个待重登）。选中值在新池里没有就退回「全部状态」，否则会筛出永远空表。
   注意空池守卫：renderAccounts 会被 5s 轮询用 d.accounts || [] 调用，一次空快照不能把
   刚恢复的偏好清掉（lastAccountsList.length 为 0 时不做回退判定）。 */
function syncStateFilter() {
  const sel = $('accStateFilter');
  if (!sel) return;
  const cnt = {};
  lastAccountsList.forEach(s => { const k = accStateOf(s); cnt[k] = (cnt[k] || 0) + 1; });
  const opts = ACC_STATES.filter(([k]) => cnt[k]);
  if (lastAccountsList.length && accStateFilter && !opts.some(([k]) => k === accStateFilter)) {
    accStateFilter = '';
    prefSet('accState', '');
  }
  setHTML(sel, '<option value="">全部状态</option>' + opts.map(([k, label]) =>
    '<option value="' + k + '">' + esc(label) + ' (' + cnt[k] + ')</option>').join(''));
  sel.value = accStateFilter;
}

/* syncGroupFilter 按当前账号列表重建分组下拉（组是自由标签，没有独立的组表可查）。
   选中值不在新列表里就退回「全部分组」——否则筛到一个已清空的组会看到永远空表。
   与 syncStateFilter 同款空池守卫：renderAccounts 会被 5s 轮询用 d.accounts || []
   调用，一次空快照不能把选中值清掉（分组没有持久化，清了就得重选）。 */
function syncGroupFilter() {
  const sel = $('accGroupFilter');
  if (!sel) return;
  const groups = [...new Set(lastAccountsList.map(s => s.group).filter(Boolean))]
    .sort((a, b) => a.localeCompare(b, 'zh'));
  if (lastAccountsList.length && accGroupFilter && !groups.includes(accGroupFilter)) accGroupFilter = '';
  setHTML(sel, '<option value="">全部分组</option>' + groups.map(g =>
    '<option value="' + esc(g) + '">' + esc(g) + ' (' +
    lastAccountsList.filter(s => s.group === g).length + ')</option>').join(''));
  sel.value = accGroupFilter;
}


function inFlightCell(s) {
  const used = Number(s.in_flight || 0);
  const max = Number(s.in_flight_max || 0);
  const usedColor = used > 0 ? 'var(--ok)' : 'var(--ink)';
  const usedHtml = '<span style="color:' + usedColor + '">' + used + '</span>';

  if (max <= 0) {
    return '<td class="num" title="在途 ' + used + '（未设上限）">' + usedHtml + '</td>';
  }

  const full = used >= max;
  const maxColor = full ? 'var(--bad)' : 'var(--ink-3)';
  const tip = full
    ? '在途 ' + used + ' / 上限 ' + max + ' —— 已触顶，该账号此刻不参与选号（等有请求完成后自动恢复）'
    : '在途 ' + used + ' / 上限 ' + max;
  return '<td class="num" title="' + esc(tip) + '">' + usedHtml +
    '<span style="color:var(--ink-3)"> / </span>' +
    '<span style="color:' + maxColor + '">' + max + '</span></td>';
}


// 选号权重的可观测展示（/status?weights=1 的客户端）。
//
// 定位：**只读参考值**，不参与任何决策。数据由后端 WeightSnapshot 算出，这里只负责
// 格式化与拆解 tooltip。
//
// 为什么必须标「理论值」：真实抽签还有成本分层（同层才比权重）、优先级层、账号占比、
// top5 短名单截断。这里的数是「不考虑这些时的相对权重」——不标会让人当精确概率。
let weightMap = {};      // uid → {total, base, credit_part, idle_part, latency_factor}

// wCell 渲染权重格。无数据时留空占位（保持列对齐）。
function wCell(uid) {
  if (!uid) return '<td class="num"></td>';
  const w = weightMap[uid];
  if (!w) return '<td class="num"><span style="color:var(--ink-3)">—</span></td>';
  // 延迟被压（<0.9）时标黄，让人一眼看出「这个号因慢被降权」。
  const slow = w.latency_factor < 0.9;
  const style = 'cursor:pointer;text-decoration:underline dotted' + (slow ? ';color:var(--warn)' : '');
  // 占比才是运维真正关心的数（「这个号多久被选中一次」）。权重是相对值，
  // 单看 5.7 / 9.3 不知道差多少；占比一眼就懂。top5 之外的号 share=0，标「—」
  // 比标 0% 更诚实 —— 它根本没进短名单，不是「概率很低」。
  const share = Number(w.share) || 0;
  const shareTxt = share > 0 ? (share * 100).toFixed(0) + '%' : '—';
  const cand = w.candidates || 5;
  const tip = '权重 ' + w.total.toFixed(2) + '（基础 ' + w.base.toFixed(2) + ' × 延迟 ' + w.latency_factor.toFixed(2) + '）' +
    '\n选中概率 ' + (share > 0 ? (share * 100).toFixed(1) + '%' : '0（不在 top' + cand + ' 短名单内）') +
    '\n参与抽签的候选：' + cand + ' 个 —— 点击看计算过程';
  return '<td class="num" style="' + style + '" title="' + esc(tip) + '"' +
    ' data-wdetail="' + esc(uid) + '">' + w.total.toFixed(1) +
    ' <span class="wshare">' + shareTxt + '</span></td>';
}

// showWeightDetail 弹出某个账号的完整权重计算过程。
//
// 为什么需要它：tooltip 只给结果，而运维真正要回答的是「这个 8.27 怎么算出来的」。
// 把每个因子的公式与代入值摆出来，才能判断「权重异常」是配置问题还是数据问题。

// showWeightHelp 弹出「权重怎么算」的总说明。
//
// 为什么要有它：表格里的 ⓘ 如果只靠 title 原生 tooltip，在本页的表头场景下点不到、
// 悬停也不稳（表头在滚动容器内，浏览器原生 tooltip 常被裁切或一闪而过）。
// 做成可点击的确定性入口，配合 internal/pool/weightview.go 形成「表头 → 公式」的闭环。
function showWeightHelp() {
  const rows = [
    ['① 余额项', 'credits / maxCredits × 10',
      '余额最高的号拿满分 10；分母用「本批次大」而非最大，避免大号永久固化。'],
    ['② 闲置补偿', 'min(闲置小时 × 每小时权重, 上限)',
      '久未使用的号逐渐加权，避免冷号永远轮不到。从未用过直接给上限。'],
    ['③ 基础', '1 + 余额项 + 闲置补偿',
      '权重里唯一的加性部分，其余都是乘数。'],
    ['④ 延迟乘数', '1 / (1 + ewma / 本批中位EWMA)，钳在 [0.15, 1.0]',
      '基准取本批中位数：全员慢时比值不变（不误伤），只有个别慢才降权。'],
  ];
  let html = '<div class="wd-hd">理论权重 = <b>基础 × 延迟乘数</b></div>';
  html += '<table class="wd-tbl"><thead><tr><th>因子</th><th>公式</th><th>说明</th></tr></thead><tbody>';
  rows.forEach(r => {
    html += '<tr><td>' + esc(r[0]) + '</td><td class="fx">' + esc(r[1]) + '</td>' +
      '<td class="fx">' + esc(r[2]) + '</td></tr>';
  });
  html += '</tbody></table>';
  html += '<div class="wd-note">点具体账号的权重数字，可看该号的实时代入值。</div>';
  html += '<div class="wd-warn">⚠️ 这是理论值。实际抽签还要过：成本分层（同层才比权重）、优先级层、账号占比、top5 短名单截断。</div>';
  html += '<div class="wd-note">完整说明：internal/pool/weightview.go</div>';
  toastHtml(html);
}function showWeightDetail(uid) {
  const w = weightMap[uid];
  if (!w) { toast('该账号暂无权重数据（可能已禁用或不在候选中）', 'warn'); return; }
  const acc = lastAccountsList.find(a => a.uid === uid) || {};
  const name = acc.nickname || uid.slice(0, 8);
  const f = (n, d) => (Number(n) || 0).toFixed(d === undefined ? 2 : d);
  const hasEwma = Number(w.latency_ewma) > 0;
  const rows = [
    ['① 余额项', f(w.credit_part), 'credits / maxCredits × 10',
      f(w.credits, 0) + ' / ' + f(w.max_credits, 0) + ' × 10 = ' + f(w.credit_part)],
    ['② 闲置补偿', f(w.idle_part), 'min(闲置小时 × 每小时权重, 上限)',
      f(w.idle_hours, 1) + 'h → ' + f(w.idle_part)],
    ['③ 基础', f(w.base), '1 + 余额项 + 闲置补偿',
      '1 + ' + f(w.credit_part) + ' + ' + f(w.idle_part) + ' = ' + f(w.base)],
    ['④ 延迟乘数', '×' + f(w.latency_factor), '1 / (1 + ewma / 基准)，钳 [0.15, 1.0]',
      hasEwma
        ? 'ewma ' + f(w.latency_ewma, 0) + 'ms / 基准 ' + f(w.latency_ref_ms, 0) + 'ms → ×' + f(w.latency_factor)
        : '无延迟样本 → 不奖不罚 ×1.00'],
  ];
  let html = '<div class="wd-hd">' + esc(name) + ' 的理论权重 <b>' + f(w.total) + '</b></div>';
  html += '<table class="wd-tbl"><thead><tr><th>因子</th><th class="num">值</th><th>公式</th><th>代入</th></tr></thead><tbody>';
  rows.forEach(r => {
    html += '<tr><td>' + esc(r[0]) + '</td><td class="num"><b>' + esc(r[1]) + '</b></td>' +
      '<td class="fx">' + esc(r[2]) + '</td><td class="fx">' + esc(r[3]) + '</td></tr>';
  });
  html += '</tbody></table>';
  html += '<div class="wd-note">最终 = 基础 ' + f(w.base) + ' × 延迟 ' + f(w.latency_factor) + ' = <b>' + f(w.total) + '</b></div>';
  html += '<div class="wd-warn">⚠️ 这是理论值。实际抽签还要过：成本分层（同层才比权重）、优先级层、账号占比、top5 短名单截断。</div>';
  toastHtml(html);
}
function renderAccounts(list) {
  lastAccountsList = Array.isArray(list) ? list : [];
  // 账号被移除后清掉它的勾选：集合里只留当前池里还在的 uid（放在 proxy 下拉的 early return 之前）。
  // 空池守卫：renderAccounts 会被 5s 轮询用 d.accounts || [] 调用，一次空快照不等于「账号都没了」，
  // 不能把刚勾的一批清掉（与 syncStateFilter / #381 同款）。
  if (accSel.size && lastAccountsList.length) {
    const alive = new Set(lastAccountsList.map(s => String(s.uid)));
    for (const u of [...accSel]) if (!alive.has(u)) accSel.delete(u);
  }
  if (document.activeElement?.matches?.('[data-proxy-uid]')) return;
  const tb = $('accBody');
  const total = lastAccountsList.length;
  const globalCnt = lastAccountsList.filter(s => s.realm === 'global').length;
  const cnCnt = total - globalCnt;

  const elTabs = $('accRealmTabs');
  if (elTabs) {
    const cAll = $('accCntAll'), cCn = $('accCntCn'), cGl = $('accCntGlobal');
    if (cAll) cAll.textContent = total;
    if (cCn) cCn.textContent = cnCnt;
    if (cGl) cGl.textContent = globalCnt;
    elTabs.querySelectorAll('button[data-realm]').forEach(b => {
      b.classList.toggle('on', b.dataset.realm === accRealmFilter);
    });
  }

  let filtered = lastAccountsList;
  if (accRealmFilter === 'cn') {
    filtered = lastAccountsList.filter(s => s.realm !== 'global');
  } else if (accRealmFilter === 'global') {
    filtered = lastAccountsList.filter(s => s.realm === 'global');
  }
  syncGroupFilter();
  if (accGroupFilter) {
    filtered = filtered.filter(s => (s.group || '') === accGroupFilter);
  }
  syncStateFilter();
  // 鉴权状态筛选与 realm/分组是「与」关系：筛了待重登再筛国内版，看的是国内的待重登。
  if (accStateFilter) {
    filtered = filtered.filter(s => accStateOf(s) === accStateFilter);
  }
  // 为什么不按 uid / 余额排：运维最先想确认的是「哪些号最近在干活」，只有时间轴答得了。
  // 久未成功（可能已死）的自然沉到底部，要排查时滚到底即可。
  // ⚠️ last_success 是 RFC3339 字符串（如 2026-12-06T14:17:59+08:00），不是 unix 数字。
  // 用 Number() 会得 NaN，比较恒 false ⇒ 排序完全失效。必须 Date.parse 转毫秒。
  // 空/非法值按 0 处理：从未成功过的号排最后（它们最"不新鲜"）。
  const lsMs = v => {
    if (!v) return 0;
    const t = Date.parse(v);
    return Number.isFinite(t) ? t : 0;
  };
  filtered = filtered.slice().sort((a, b) => {
    const ta = lsMs(a.last_success);
    const tb = lsMs(b.last_success);
    if (ta !== tb) return tb - ta;   // 降序：最近调用的排前面
    return String(a.uid).localeCompare(String(b.uid));
  });
  lastVisibleAccounts = filtered;
  // 组内批量只在「筛到某一组」时才露出来：全部分组下这几个按钮等于第二个「全部签到」，
  // 白占位还容易点错作用域。
  if ($('accGroupActions')) $('accGroupActions').hidden = !accGroupFilter;
  // 选择条与表头全选框由集合推导，空表 / 切筛选后也要刷新（勾选跨筛选保留）。
  syncAccSelBar();

  if (!filtered.length) {
    if (!total) {
      setHTML(tb, '<tr><td colspan="10"><div class="empty"><div class="big">账号池是空的</div>点击右上角「添加账号」，用浏览器登录一个 WorkBuddy 账号</div></td></tr>');
    } else if (accGroupFilter) {
      setHTML(tb, '<tr><td colspan="10"><div class="empty"><div class="big">分组「' + esc(accGroupFilter) + '」下没有账号</div>在「备注」里给账号填上分组后就会出现在这里</div></td></tr>');
    } else if (accStateFilter) {
      setHTML(tb, '<tr><td colspan="10"><div class="empty"><div class="big">当前筛选下没有该鉴权状态的账号</div>换个状态或点「全部状态」看看</div></td></tr>');
    } else if (accRealmFilter === 'cn') {
      setHTML(tb, '<tr><td colspan="10"><div class="empty"><div class="big">暂无国内版账号</div>当前账号池内均为国际版账号（共 ' + globalCnt + ' 个）</div></td></tr>');
    } else if (accRealmFilter === 'global') {
      setHTML(tb, '<tr><td colspan="10"><div class="empty"><div class="big">暂无国际版账号</div>当前账号池内均为国内版账号（共 ' + cnCnt + ' 个）</div></td></tr>');
    }
    return;
  }

  // 「探活」是冻结态专属动作，占独立槽位；整表没有冻结账号时连那一列都不占，
  // 否则中间会空出一条无意义的缝。判定式与行内 cool 同源（只看是否 > 0）。
  const nowF = Date.now();
  const anyFrozen = filtered.some(s => s.disabled || Math.max(s.cool_remaining_sec || 0,
    (new Date(s.breaker_until || 0) - nowF) / 1000, (new Date(s.degrade_until || 0) - nowF) / 1000) > 0);
  setHTML(tb, filtered.map(s => {
    const bl = (new Date(s.breaker_until || 0) - Date.now()) / 1000;
    const dg = (new Date(s.degrade_until || 0) - Date.now()) / 1000;
    const cool = Math.max(s.cool_remaining_sec || 0, bl > 0 ? bl : 0, dg > 0 ? dg : 0);
    let cls = '', tag;
    // 标签直接取服务端 auth_state（issue #338）：/healthz 的 reauth_required 与面板 tag
    // 必须同源。此前前端自己判 session_dead_fails>0 打「待重登」，而真正被禁的 reauth 号
    // 只显示「已禁用」——于是 healthz 说 6 个、面板上数不出 6 个。
    if (s.disabled) {
      cls = 'off';
      tag = '<span class="tag bad">' + (ACC_STATES.find(([k]) => k === s.auth_state)?.[1] || '已禁用') + '</span>';
    }
    // 暂停选号：与禁用同属「不可选」，但照常保号（吸收上游 fd835df）
    else if (s.paused) { cls = 'off'; tag = '<span class="tag warn">已暂停选号</span>'; }
    else if (cool > 0) {
      cls = 'cool';
      // 标签按服务端给的 cool_kind 判，不比较秒数：cool_remaining_sec 是服务端
      // 向上取整的整秒，bl 是前端后算的浮点秒，只差几十毫秒 ⇒ bl > cool_remaining_sec
      // 恒为 false，于是「只有熔断」永远显示成「限流冷却」（issue #290）。
      // state.go 已经算出谁截止更晚并写进 cool_kind，前端直接照抄即可。
      const kind = s.cool_kind === 'breaker' ? '熔断'
        : (dg > (s.cool_remaining_sec || 0) ? '连败降权' : (s.cool_kind === 'hard_credit' ? '积分冷却' : '限流冷却'));
      tag = '<span class="tag warn">' + kind + ' · ' + dur(cool) + '</span>';
    }
    else if (s.reserve_blocked) { cls = 'cool'; tag = '<span class="tag warn">保留积分</span>'; }
    // 会话疑似失效（12153 连续计数已 >0、还没到禁用阈值）：上游已判死、号还留在池里。
    // 此前这种中间态完全不可见，面板照样打「可用」（issue #215 复盘）。
    // 判据走 auth_state（同一枚举），不再自己读 session_dead_fails>0（issue #338）。
    else if (s.auth_state === 'session_dead') { cls = 'cool'; tag = '<span class="tag warn">疑似登录失效 · 待重登</span>'; }
    else tag = '<span class="tag ok">可用</span>' + (s.in_flight ? '' : '');
    // 禁用原因分两行：类别+时长（谁来处置、多久了）/ 原始 reason（细节）。
    // 不分行的话「上游封禁 · 3 天前」和一段长 reason 挤在同一行，扫视时读不出重点。
    const dk = s.disabled ? disabledKind(s.reason) : null;
    const dAge = s.disabled ? disabledAge(s.disabled_at) : '';
    const note = s.reason
      ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' +
        (dk ? '<span class="tag ' + dk.tone + '" style="margin-right:6px">' + esc(dk.label) + '</span>' : '') +
        (dAge ? '<span style="margin-right:6px">' + esc(dAge) + '</span>' : '') +
        (dk && dk.action ? '<span>' + esc(dk.action) + '</span>' : '') +
        '<div style="margin-top:2px;opacity:.85">' + esc(s.reason) + '</div></div>'
      : '';
    const rateLimits = rateLimitRowsHtml(s.rate_limited_models, Date.now(), s.realm);
    // 不可续期（issue #296）：上游已判死 refresh token，access token 一到期就再没有
    // 自动续期路径。与冷却/限流不同，它等不回来——必须在那天之前手工重登，所以要把
    // 到期倒计时直接写在行里，而不是让人自己去翻 auths 里的 JWT。
    // 死法（renew_dead_kind，issue #370）也带上：revoked 等窗口过了重登即可，
    // gateway401/12153 往往连重登都救不回来，运维处置不同。
    const renewNote = s.renew_dead
      ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' +
        '<span class="tag bad" style="margin-right:6px">不可续期' +
        (s.renew_dead_kind ? ' · ' + esc(s.renew_dead_kind) : '') + '</span>' +
        (s.access_expires
          ? esc(pkExpiryText(new Date(s.access_expires).getTime())) + '后断服务，需重新登录'
          : 'access token 到期即断服务，需重新登录') +
        '</div>'
      : '';
    const short = s.uid.length > 16 ? s.uid.slice(0, 16) + '…' : s.uid;
    // 企业版不限量：上游 limitNum == -1，网关以 credits_total=-1 透出（见 upstream
    // enterpriseUnlimitedTotal）。此时剩余额度不参与展示，直接标「不限」。
    const unlimited = s.credits_total === -1;
    // 每日预算（pool.daily_credit_limit）：启用时行内看到「今日已用/上限」，满额号用
    // 警示色标出来——网关已经不给它派单了，状态列还写「可用」会让人以为池子没毛病。
    const dayLimit = Number(s.daily_credit_limit) || 0;
    const daySpent = Number(s.daily_credit_spent) || 0;
    const dayCapped = s.daily_credit_capped === true;
    if (dayCapped) {
      tag += '<span class="tag bad" style="margin-left:6px" title="今日已满额，网关已停止给它派单，次日 0 点（北京时间）恢复">今日额度已满</span>';
    }
    const cred = unlimited ? '不限'
      : (s.credits == null ? '—' : Number(s.credits).toLocaleString('zh-CN'));
    // 成本台账 tooltip（model_costs）：每模型实测单价（≤0 = 实测免费），运维据此
    // 看「为什么总选它」——免费号垄断 / 单价排序一眼可见。
    let credTip;
    if (unlimited) credTip = '企业版不限量（上游 limitNum=-1）';
    else {
      credTip = (s.enterprise ? '企业版可用额度 ' : '当前可用积分 ')
        + (s.credits == null ? '—' : Number(s.credits).toLocaleString('zh-CN'));
    }
    // 禁用号的 credits 是「当前可用量」= 0（见 pool.activeCredits），真实冻结快照在
    // credits_raw。行内仍显示 0（可用），但把快照放进 tooltip：否则运维看不到死号里
    // 还压着多少积分，误以为余额被清空了。
    if (s.disabled && s.credits_raw > 0) credTip += '\n已禁用：可用 0，冻结快照 ' + s.credits_raw;
    if (dayLimit > 0) {
      credTip += '\n今日已用 ' + daySpent + ' / ' + dayLimit +
        (dayCapped ? '（已满额，次日 0 点恢复）' : '');
    }
    const costs = (s.model_costs || []).filter(c => c.model);
    if (costs.length) {
      credTip += '\n实测单价（credits/1K）：\n' + costs.map(c =>
        '  ' + c.model + '：' + (c.cost_per_1k <= 0 ? '免费' : c.cost_per_1k)
        + (c.win_tokens ? '（本窗口 ' + c.win_tokens + ' tok）' : '')).join('\n');
    }
    const frozen = s.disabled || cool > 0;
    // 无个人成长体系的账号（企业版 / 静态 API Key）：签到与成长任务端点在上游对自己
    // 恒失败，按钮点了只会报错，故不渲染；「额度」按钮走企业口径端点照常可用。
    const personal = !(s.enterprise || s.api_key);
    const tu = s.token_usage || {};
    const req = tu.request_count || 0;
    const totalTok = formatTokenCount(tu.total_tokens);
    const totalTokUnit = totalTok === '—' ? '' : '<em>tok</em>';
    const latency = formatLatency(tu.last_latency_ms);
    const rate = formatRate(tu.last_tokens_per_second);
    const usageTitle = '最近一次：' + req + ' 次 / ' + totalTok + ' / 延迟 ' + latency + ' / ' + rate;
    const rawWho = s.nickname || s.uid || '';
    const nameHtml = remarkName(s.uid, s.nickname ? esc(s.nickname) : '<span style="color:var(--ink-3)">未命名</span>');
    const tags = (s.realm === 'global' ? ' <span class="realm-tag">国际版</span>' : '') +
      (s.enterprise ? ' <span class="realm-tag">企业版</span>' : '') +
      (s.api_key ? ' <span class="realm-tag">API Key</span>' : '');
    const picked = accSel.has(String(s.uid));
    return '<tr class="' + cls + (picked ? ' sel-on' : '') + '" title="uid: ' + esc(s.uid) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td class="sel"><input type="checkbox" data-acc-sel="' + esc(s.uid) + '"' +
        (picked ? ' checked' : '') + ' aria-label="选择 ' +
        esc(s.nickname || String(s.uid || '').slice(0, 8)) + '"></td>' +
      '<td class="who"><div class="nm"><span class="nm-name" title="' + esc(rawWho) + '">' + nameHtml + '</span>' + tags + '</div><div class="id" title="uid: ' + esc(s.uid) + '">' + esc(short) + '</div>' + accountProxyHTML(s.uid) + '</td>' +
      '<td>' + tag + note + rateLimits + renewNote + '</td>' +
      '<td class="cred" title="' + esc(credTip) + '"><div class="n">' + cred + '</div></td>' +
      wCell(s.uid) +
      '<td class="num">' + (s.success_count || 0) + ' <span style="color:var(--ink-3)">/</span> <span style="color:var(--bad)">' + (s.err_total || 0) + '</span></td>' +
      inFlightCell(s) +
      '<td class="num usage-cell" title="' + esc(usageTitle) + '"><span class="usage-line" aria-label="' + esc(usageTitle) + '">' +
        '<span class="usage-item usage-count"><b>' + req + '</b><em>次</em></span>' +
        '<span class="usage-item usage-total"><b>' + totalTok + '</b>' + totalTokUnit + '</span>' +
        '<span class="usage-item usage-latency"><b>' + latency + '</b></span>' +
        '<span class="usage-item usage-rate"><b>' + rate + '</b></span>' +
      '</span></td>' +
      '<td class="num" style="color:var(--ink-3)">' + ago(s.last_success) + '</td>' +
      '<td class="acts"><div class="acts-inner' + (anyFrozen ? ' with-probe' : '') + '">' + [
        // 无个人成长体系的账号（企业版 / 静态 API Key）不渲染「签到」「任务」：前者
        // 上游 400「企业账号不支持该操作」，后者 403 growth-only；只留「额度」，点它走
        // /balance，额度由 upstream 的企业口径端点（get-enterprise-user-usage）填充。
        // 八个动作按固定槽位输出，缺位留空 span —— CSS 用 grid 固定列宽，逐行对齐。
        // 「探活」单独占一槽（仅封禁态渲染）：它与「解冻」是两个独立动作，若挤在同一
        // 槽里输出两个按钮，冻结行的列数就与其它行不同，整列又会错位。
        (personal ?
          '<button class="xs ghost" data-a="checkin" data-u="' + esc(s.uid) + '"' + (s.checkin_done ? ' title="今日已签到：重复签发不了积分，点击只是重查状态并刷新余额"' : '') + '>' + (s.checkin_done ? '已签' : '签到') + '</button>' : ''),
        '<button class="xs ghost" data-a="balance" data-u="' + esc(s.uid) + '"' + (s.enterprise ? ' title="刷新企业版已分配额度（上游 get-enterprise-user-usage）"' : '') + '>' + (s.enterprise ? '额度' : '余额') + '</button>',
        (personal ?
          '<button class="xs ghost" data-a="tasks" data-u="' + esc(s.uid) + '">任务</button>' : ''),
        (frozen ? '<button class="xs ghost" data-a="probe_ban" data-u="' + esc(s.uid) + '" title="只读探测上游是否已解封：不 revive、不参与选号、不改任何状态">探活</button>'
                : (anyFrozen ? '' : null)),
        (frozen ? '<button class="xs primary" data-a="revive" data-u="' + esc(s.uid) + '">解冻</button>'
                : (s.paused ? '<button class="xs primary" data-a="resume" data-u="' + esc(s.uid) + '">恢复选号</button>'
                            : '<button class="xs ghost" data-a="pause" data-u="' + esc(s.uid) + '" title="' + (personal ? '退出选号，但照常签到 / 活跃上报 / 保活 / 刷新余额' : '退出选号，但照常保活 / 刷新额度') + '">暂停选号</button>')),
        (s.disabled ? '' : '<button class="xs ghost" data-a="disable" data-u="' + esc(s.uid) + '">禁用</button>'),
        '<button class="xs ghost" data-a="remark" data-u="' + esc(s.uid) + '" title="给这个账号起个备注（存服务端，跨浏览器保留）">备注</button>',
        '<button class="xs ghost danger" data-a="remove" data-u="' + esc(s.uid) + '">移除</button>',
      ].filter(html => html !== null).map(html => html || '<span class="slot" aria-hidden="true"></span>').join('') +
      '</div></td></tr>';
  }).join(''));
}

// renderModelLocks 模型锁池：哪些模型不能用、锁了几个号、还要锁多久。后端已按
// 「整池不可用 → 此刻没号 → 部分限流」排好序，这里只做展示（移植上游 PR #120）。
const ML_STATE = { locked: ['bad', '全池锁定'], starved: ['warn', '此刻无号'], partial: ['ok', '部分限流'] };
/* fallbackTargetFor 查该 (域, 模型) 配置的降级目标（未配置 → 空串）。
   配置键既可能是裸名，也可能带 cn:/global: 前缀，查找顺序必须与网关侧
   lookupFallback 一致：带域前缀的键优先，再回退裸名——只查裸名会让按域
   配置的键整表失效，限流的模型看不到「已路由至」。限流行（rateLimitRowsHtml）
   与锁池表（renderModelLocks）共用；函数声明提升，两处调用均可用。 */
function fallbackTargetFor(model, realm) {
  if (!model) return '';
  const bare = String(model).replace(/^[a-z]+:/, '');
  const t = (overviewData && overviewData.model_fallback) || {};
  return (realm ? t[realm + ':' + bare] : '') || t[model] || t[bare] || '';
}
function renderModelLocks(rows) {
  const tb = $('mlBody');
  const list = Array.isArray(rows) ? rows : [];
  $('mlNote').textContent = list.length ? list.length + ' 个模型受限' : '';
  if (!list.length) {
    setHTML(tb, '<tr><td colspan="8"><div class="empty">当前没有模型级限流 —— 所有模型均可选</div></td></tr>');
    return;
  }
  setHTML(tb, list.map(r => {
    const [cls, label] = ML_STATE[r.state] || ['', r.state || '—'];
    const unlock = r.unlock_at && !/^0001-/.test(r.unlock_at) ? fmtLocalDateTime(r.unlock_at) : '—';
    const fully = r.fully_unlock_at && !/^0001-/.test(r.fully_unlock_at) ? fmtLocalDateTime(r.fully_unlock_at) : '—';
    // 「锁了但请求照样能过」是这张表最容易误读的地方：配了降级路由表时，该模型
    // 在本域不可用，请求已被网关改道到等价模型继续服务。不标出来，会把
    // 「global flash 锁定」直接读成「flash 服务中断」。
    const alt = fallbackTargetFor(r.model, r.realm);
    const route = alt ? '<div class="fb" title="该模型在本域不可用时，请求已自动改道到 ' +
      esc(alt) + '">⤳ 已路由至 ' + esc(alt) + '</div>' : '';
    return '<tr>' +
      '<td><b>' + esc(r.model) + '</b>' + route + '</td>' +
      '<td>' + (r.realm === 'global' ? '国际版' : '国内版') + '</td>' +
      '<td><span class="tag ' + cls + '">' + label + '</span></td>' +
      '<td class="num">' + (r.servable || 0) + ' / ' + (r.total || 0) + '</td>' +
      '<td class="num">' + (r.locked || 0) + '</td>' +
      '<td class="num">' + esc(unlock) + '</td>' +
      '<td class="num">' + esc(fully) + '</td>' +
      '<td title="' + esc(r.reason || '') + '">' + esc(r.reason || '—') + '</td>' +
      '</tr>';
  }).join(''));
}

function displayVersion(version) {
  const value = String(version || 'dev').replace(/^v/, '');
  return value === 'dev' ? 'dev' : 'v' + value;
}

function unknownVersionNote(update) {
  const label = displayVersion(update.current_version) === 'dev' ? '开发构建 · 无法比较版本' : '当前版本无法比较';
  return label + (update.latest_version ? ' · 最新 Release v' + update.latest_version : '');
}

function renderUpdateStatus(update) {
  if (!update) return;
  updateData = update;
  const unknown = update.current_known === false;
  const local = displayVersion(update.current_version);
  $('navSub').textContent = local;
  $('navVer').textContent = local;
  $('navUpdate').hidden = !update.update_available;
  $('navUpdate').textContent = '有更新';
  $('navUpdate').title = update.update_available ? '发现 v' + update.latest_version + '，点击查看更新操作' : '';
  const note = $('updateNote');
  if (update.installing) {
    note.textContent = '正在准备更新…';
  } else if (update.last_error) {
    note.textContent = '更新失败：' + update.last_error;
  } else if (unknown) {
    note.textContent = unknownVersionNote(update);
  } else if (update.update_available) {
    note.textContent = '发现新版本 v' + update.latest_version + (update.can_install ? '' : ' · 请手动更新');
  } else if (update.latest_version) {
    note.textContent = '已是最新版本 · v' + update.latest_version;
  } else {
    note.textContent = '尚未检查';
  }
  $('btnUpdateInstall').hidden = !update.update_available || !update.can_install;
  $('btnUpdateInstall').disabled = updateBusy || !!update.installing;
  $('btnUpdateRelease').hidden = (!update.update_available && !unknown) || !!update.can_install || !update.release_url;
  $('btnUpdateCheck').disabled = updateBusy || !!update.installing;
  renderUpdateChannel(update);
}

// renderUpdateChannel 展示「更新走哪条通道」与上次失败的归因（issue #198）。
//
// 现场痛点：api.github.com 通、release-assets 被拦时，面板只显示一句原始超时文本，
// 用户既不知道自己有没有走代理，也不知道下一步该配什么。这里把通道名与类目直接
// 摆出来，并把类目翻成一句人话建议。
const UPDATE_CHANNEL_LABEL = {
  'direct': '直连（已关闭环境变量代理）',
  'direct(env)': '直连（跟随环境变量）',
  'proxy': '代理',
  'mirror': '镜像',
  'mirror+proxy': '镜像 + 代理',
};
const UPDATE_ERROR_ADVICE = {
  'dns': '域名解析失败：检查容器 DNS（可用 dns_servers）与出站策略。',
  'connect': 'TCP 连不上：出站被拦或网络不可达；可配「更新代理」或「镜像前缀」绕行。',
  'tls': 'TLS 握手/证书失败：常见于中间设备劫持或系统 CA 过期；先试镜像。',
  'header-timeout': '等响应头超时：出站到 release-assets 很可能被拦（api.github.com 往往仍通）；配代理或镜像即可。',
  'body-stall': '下载中途停滞：链路抖动或镜像限速；换镜像或配代理。',
  'checksum': '摘要/尺寸不符：下载内容被中间层改写；换回直连或换可信镜像（不要放宽校验）。',
  'http': '对方返回非 200：镜像不可用或前缀路径不对；检查镜像前缀。',
  'proxy-config': '代理地址不合法；只支持 http、https、socks5 三种协议。',
  'mirror-config': '镜像前缀不合法；需要 http 或 https 加主机名加斜杠的形式。',
};
function renderUpdateChannel(update) {
  const el = $('updateChannel');
  if (!el) return;
  const bits = ['通道：' + (UPDATE_CHANNEL_LABEL[update.channel] || update.channel || '未知')];
  if (update.proxy_host) bits.push('代理 ' + update.proxy_host);
  if (update.mirror) bits.push('镜像 ' + update.mirror);
  el.textContent = bits.join(' · ');
  const advice = UPDATE_ERROR_ADVICE[update.last_error_kind];
  if (advice) {
    el.textContent += ' ｜ 上次失败[' + update.last_error_kind + ']：' + advice;
    el.style.color = 'var(--warn)';
  } else {
    el.style.color = '';
  }
}

// 测试连通性：分别探「版本元数据」与「资产下载」两条路，把结果逐行摆出来。
// 检查更新只回答「有没有新版本」，通道坏的时候它给不出「坏在哪一段」。
async function probeUpdateChannel() {
  const button = $('btnUpdateProbe');
  const out = $('updateProbeOut');
  button.disabled = true;
  button.textContent = '探测中…';
  out.hidden = false;
  out.textContent = '正在探测…';
  try {
    const r = await api('update/probe', { method: 'POST' });
    const rows = [r.meta, r.asset].filter(Boolean).map(p => {
      const state = p.ok ? '通' : ('失败[' + (p.kind || 'unknown') + ']');
      const extra = p.ok ? ('HTTP ' + p.status) : (p.error || '');
      return p.target + '：' + state + ' · ' + p.elapsed_ms + 'ms · ' + extra;
    });
    out.innerHTML = rows.map(t => '<div>' + esc(t) + '</div>').join('');
    const advice = UPDATE_ERROR_ADVICE[(r.meta && r.meta.kind) || (r.asset && r.asset.kind)];
    if (advice) out.innerHTML += '<div style="color:var(--warn)">' + esc(advice) + '</div>';
    if (r.update) renderUpdateStatus(r.update);
  } catch (e) {
    out.textContent = '探测失败：' + e.message;
  } finally {
    button.disabled = false;
    button.textContent = '测试连通性';
  }
}

async function checkForUpdates() {
  if (updateBusy || updateData?.installing) return;
  updateBusy = true;
  const button = $('btnUpdateCheck');
  button.disabled = true;
  button.textContent = '检查中…';
  try {
    const update = await api('update/check', { method: 'POST' });
    renderUpdateStatus(update);
    let message = '当前已是最新版本';
    if (update.current_known === false) message = unknownVersionNote(update);
    else if (update.update_available) message = '发现新版本 v' + update.latest_version;
    toast(message, update.update_available ? 'ok' : '');
  } catch (e) {
    try { renderUpdateStatus(await api('update')); } catch (_) {}
    toast('检查更新失败：' + e.message, 'err');
  } finally {
    updateBusy = false;
    if (updateData) renderUpdateStatus(updateData);
    button.textContent = '检查更新';
  }
}

async function installUpdate() {
  if (updateBusy || !updateData || updateData.installing || !updateData.can_install || !updateData.update_available) return;
  if (!confirm('将安装 v' + updateData.latest_version + ' 并重启服务，期间服务会短暂中断。请避开正在处理的请求，确认继续？')) return;
  const button = $('btnUpdateInstall');
  updateBusy = true;
  button.disabled = true;
  button.textContent = '准备更新…';
  try {
    const result = await api('update/install', { method: 'POST' });
    renderUpdateStatus(result.status);
    toast('更新已准备，服务即将重启', 'ok');
  } catch (e) {
    toast('更新失败：' + e.message, 'err');
  } finally {
    updateBusy = false;
    if (updateData) renderUpdateStatus(updateData);
    button.textContent = '立即更新';
  }
}

function openLatestRelease() {
  if (updateData && updateData.release_url) open(updateData.release_url, '_blank', 'noopener');
}

if ($('btnUpdateCheck')) $('btnUpdateCheck').onclick = checkForUpdates;
if ($('btnUpdateProbe')) $('btnUpdateProbe').onclick = probeUpdateChannel;
if ($('btnUpdateInstall')) $('btnUpdateInstall').onclick = installUpdate;
if ($('btnUpdateRelease')) $('btnUpdateRelease').onclick = openLatestRelease;
if ($('navUpdate')) $('navUpdate').onclick = () => {
  go('config');
  $('updateNote').scrollIntoView({ block: 'center', behavior: 'smooth' });
};

// overviewSig 上一次渲染用的账号+锁池快照（JSON 文本）。轮询每 5 秒一次，内容没变时
// 跳过表格重渲染：重建 innerHTML 会丢掉行内焦点与悬停，29 个号就是每 5 秒抖一次。
let overviewSig = '';

// 顶栏「省积分模式」chip：关闭=省积分模式 · 关；开启=省积分模式 · 占用/总数。
// 数据来自 overview（saving_mode / saving_occupied / saving_total），缺失时按关闭显示。
function savingChipTitle(on) {
  return on
    ? '省积分模式：已开启（每账号同一时刻仅服务一个会话；会话静置超时自动释放占用，也可在设置页「清空会话占用」立即释放）· 点击关闭（保存即生效）'
    : '省积分模式：已关闭（账号可被多个会话共享）· 点击开启（每账号同一时刻仅服务一个会话，保缓存命中，保存即生效）';
}
function renderSavingChip(d) {
  const el = $('btnSavingMode');
  if (!el) return;
  const on = !!(d && d.saving_mode);
  const occ = Number(d && d.saving_occupied) || 0;
  const tot = Number(d && d.saving_total) || 0;
  const full = on && tot > 0 && occ >= tot;
  if (on) {
    el.textContent = '省积分模式 · ' + occ + '/' + tot + (full ? '（满）' : '');
  } else {
    el.textContent = '省积分模式 · 关';
  }
  if (el.classList && typeof el.classList.toggle === 'function') {
    el.classList.toggle('on', on);
    el.classList.toggle('full', full);
  }
  el.title = savingChipTitle(on);
}
async function toggleSavingMode() {
  const btn = $('btnSavingMode');
  if (!btn || btn.disabled) return;
  const on = !!(overviewData && overviewData.saving_mode);
  const want = !on;
  btn.disabled = true;
  try {
    const r = await api('session_saving', { method: 'POST', body: JSON.stringify({ enabled: want }) });
    const next = !!(r && typeof r.saving_mode === 'boolean' ? r.saving_mode : want);
    if (overviewData) overviewData.saving_mode = next;
    else overviewData = { saving_mode: next };
    if (!next && overviewData) overviewData.saving_occupied = 0;
    renderSavingChip(overviewData);
    toast(next ? '省积分模式已开启（保存即生效）' : '省积分模式已关闭（保存即生效）', 'ok');
    await loadOverview(true);
  } catch (e) {
    toast('切换省积分模式失败：' + (e && e.message ? e.message : String(e)), 'err');
    renderSavingChip(overviewData || null);
  } finally {
    btn.disabled = false;
  }
}
if ($('btnSavingMode')) $('btnSavingMode').onclick = toggleSavingMode;

// 手动清空省积分模式占用的全部会话绑定（POST /panel/api/session_saving_reset）。
async function resetSavingOccupancy() {
  const btn = $('btnSavingReset');
  if (!btn || btn.disabled) return;
  if (typeof confirm === 'function' &&
      !confirm('确定清空全部会话占用？\n会解绑所有会话，下次请求将重新分配账号，可能丢失上游前缀缓存。')) return;
  btn.disabled = true;
  try {
    const r = await api('session_saving_reset', { method: 'POST', body: '{}' });
    const cleared = Number(r && r.cleared) || 0;
    toast('已清空会话占用（' + cleared + ' 条）', 'ok');
    await loadOverview(true);
  } catch (e) {
    toast('清空会话占用失败：' + (e && e.message ? e.message : String(e)), 'err');
  } finally {
    btn.disabled = false;
  }
}
if ($('btnSavingReset')) $('btnSavingReset').onclick = resetSavingOccupancy;

async function loadOverview(quiet) {
  try {
    const d = await api('overview');
    // 权重随 overview 内联返回（后端 WeightSnapshot），不需要单独请求。
    // 在 renderAccounts 之前赋值：渲染时 wCell 直接读 weightMap。
    weightMap = d.weights || {};
    overviewData = d;
    renderSavingChip(d);
    if (d.proxy_pool) proxyData = d.proxy_pool;
    // 应用服务端透出的自动刷新间隔（首轮 overview 之后即生效；后续不变则不重建表）。
    if (d.poll_interval_sec !== undefined && d.poll_interval_sec !== null) {
      const sec = Number(d.poll_interval_sec);
      if (Number.isFinite(sec)) {
        const wantAuto = sec >= 0;
        const wantMs = wantAuto ? (sec > 0 ? sec * 1000 : 5000) : pollIntervalMs;
        if (wantAuto !== pollAutoRefresh || wantMs !== pollIntervalMs) {
          pollAutoRefresh = wantAuto;
          pollIntervalMs = wantMs;
          startPolling();
        }
      }
    }
    const previousUpdate = typeof updateData !== 'undefined' ? updateData : null;
    $('sTotal').textContent = d.total;
    $('sHealthy').textContent = d.healthy;
    $('sCooling').textContent = d.cooling;
    $('sDisabled').textContent = d.disabled;
    // 暂停选号单列（issue #125）：它只关选号、照常签到保活，与禁用是两种状态。
    if ($('sPaused')) $('sPaused').textContent = d.paused == null ? '-' : d.paused;
    const creditSum = summarizeRealmCredits(d.accounts || []);
    $('sCredits').textContent = formatRealmCreditVal(creditSum.total, true);
    if ($('sCreditsExpBadge')) {
      const badge = $('sCreditsExpBadge');
      if (creditSum.total.exp7 > 0) {
        badge.textContent = '7日内到期 ' + creditSum.total.exp7.toLocaleString('zh-CN');
        badge.className = 'hero-pct ' + (creditSum.total.earliestDays === 0 ? 'bad' : 'warn');
      } else {
        badge.textContent = '7日内到期 0';
        badge.className = 'hero-pct ok';
      }
    }
    renderRealmCreditTile('sCreditsCn', 'sCreditsCnMeta', 'sCreditsCnExp', creditSum.cn);
    renderRealmCreditTile('sCreditsGlobal', 'sCreditsGlobalMeta', 'sCreditsGlobalExp', creditSum.global);
    $('sSticky').textContent = d.sticky_sessions;
    // 今日救援次数（issue #273）：按类型拼在悬停提示里，卡片上只放合计。
    if ($('sRescue')) {
      const rs = d.rescue_today || {};
      const total = Object.values(rs).reduce((a, n) => a + n, 0);
      $('sRescue').textContent = total;
      const parts = Object.keys(rs).sort().map(k => k + ' ' + rs[k]);
      $('sRescue').title = parts.length ? parts.join(' / ') : 'narration / toolonly / starved';
    }
    if (typeof renderUpdateStatus === 'function') renderUpdateStatus(d.update || { current_version: d.version });
    if (d.update && d.update.update_available &&
      (!previousUpdate || !previousUpdate.update_available || previousUpdate.latest_version !== d.update.latest_version)) {
      toast('发现新版本 v' + d.update.latest_version, 'ok');
    }
    $('navRedis').textContent = d.redis_mode === 'upstash' ? 'Redis 镜像' : '本地内存';
    $('navState').textContent = d.healthy > 0 ? '服务正常' : (d.total ? '无可用账号' : '待添加账号');
    const p = $('navPulse');
    p.className = 'pulse' + (d.healthy > 0 ? '' : (d.total ? ' warn' : ' bad'));
    if (typeof navSigTitle === 'function') navSigTitle();
    $('accNote').textContent = d.in_flight_full ? d.in_flight_full + ' 个账号在途占满' : '';
    const up = Math.floor(d.uptime_sec);
    $('subMeta').textContent = '运行 ' + (up >= 86400 ? Math.floor(up / 86400) + ' 天 ' : '') + Math.floor(up % 86400 / 3600) + ' 时 ' + Math.floor(up % 3600 / 60) + ' 分';
    // 只在载荷真变了才重建两张表（见 overviewSig 注释）。
    const sig = JSON.stringify([d.accounts || [], d.model_locks || []]);
    if (sig !== overviewSig) {
      overviewSig = sig;
      renderAccounts(d.accounts || []);
      renderModelLocks(d.model_locks);
    }
    // 到期提醒随首页统计一起刷新：只用响应里已有的最早到期快照，零上游请求。
    renderExpirySnapshot(d);
    // 模型规则页的账号表吃同一份 overview 快照：到期列随刷新重算；自动档在本轮刷新
    // 渲染完成后才跑（点控件本身不立即执行，避免与下一轮轮询连跑两次）。
    if (view === 'modelrules' && $('mrAccBody')) {
      renderRuleAccounts();
      mrAutoTick();
    }
  } catch (e) {
    // 轮询（quiet）时也留痕：渲染异常被静默吞掉的表现就是「统计正常、表格空白」
    console.error('[panel] 首页刷新失败', e);
    if (!quiet) toast(e.message, 'err');
  }
}

/* summarizeRealmCredits 按国内版（cn）与国际版（global）汇总当前可用积分与最近到期总量；
   企业不限量账号（credits_total === -1）单独计数，不虚增数字。 */
function summarizeRealmCredits(accounts, nowMs) {
  const CST_OFF = 8 * 3600 * 1000;
  const DAY_MS = 24 * 3600 * 1000;
  const refMs = Number.isFinite(nowMs) ? nowMs : Date.now();
  const baseDate = new Date(refMs + CST_OFF).toISOString().slice(0, 10);
  const baseMs = Date.parse(baseDate + 'T00:00:00+08:00');
  const dayDiff = dateStr => {
    const ms = Date.parse(dateStr + 'T00:00:00+08:00');
    return Number.isFinite(ms) && Number.isFinite(baseMs) ? Math.round((ms - baseMs) / DAY_MS) : null;
  };
  const accBuckets = a => {
    const raw = Array.isArray(a && a.credits_expiry_buckets) ? a.credits_expiry_buckets : [];
    const out = [];
    for (const b of raw) {
      const date = String((b && b.date) || '').slice(0, 10);
      const remain = Number((b && b.remain) || 0);
      if (date && remain > 0) out.push({ date, remain });
    }
    if (out.length) return out;
    const ms = a && a.credits_earliest_expiry ? Date.parse(a.credits_earliest_expiry) : NaN;
    const remain = Number((a && a.credits_earliest_remaining) || 0);
    if (Number.isFinite(ms) && remain > 0) {
      return [{ date: new Date(ms + CST_OFF).toISOString().slice(0, 10), remain }];
    }
    return [];
  };
  const mk = () => ({ rem: 0, count: 0, unlimited: 0, exp7: 0, dayTotals: {}, earliestDate: '', earliestDays: null, earliestAmt: 0 });
  const total = mk(), cn = mk(), global = mk();
  for (const s of (accounts || [])) {
    if (!s) continue;
    // 已禁用账号不参与选号、不可消耗，overview 里 credits 也已按 0 返回；其到期桶
    // 只是禁用前留下的冻结快照（余额刷新默认跳过禁用号），必须和下方到期提醒表
    // renderExpirySnapshot 同口径排除，否则顶部会冒出「今日到期」的假告警。
    if (s.disabled) continue;
    const bucket = s.realm === 'global' ? global : cn;
    const rem = Math.max(0, Number(s.credits) || 0);
    const tot = Number(s.credits_total);
    bucket.count += 1;
    total.count += 1;
    bucket.rem += rem;
    total.rem += rem;
    if (tot === -1) {
      bucket.unlimited += 1;
      total.unlimited += 1;
    }
    for (const b of accBuckets(s)) {
      const days = dayDiff(b.date);
      if (days === null || days < 0) continue;
      bucket.dayTotals[b.date] = (bucket.dayTotals[b.date] || 0) + b.remain;
      total.dayTotals[b.date] = (total.dayTotals[b.date] || 0) + b.remain;
      if (days <= 7) {
        bucket.exp7 += b.remain;
        total.exp7 += b.remain;
      }
    }
  }
  const finalize = info => {
    const dates = Object.keys(info.dayTotals).sort();
    if (dates.length) {
      info.earliestDate = dates[0];
      info.earliestDays = dayDiff(dates[0]);
      info.earliestAmt = info.dayTotals[dates[0]] || 0;
    }
    delete info.dayTotals;
    return info;
  };
  return { total: finalize(total), cn: finalize(cn), global: finalize(global) };
}

function formatRealmCreditVal(info, zeroWhenEmpty) {
  if (!info || !info.count) return zeroWhenEmpty ? '0' : '—';
  const remStr = info.rem.toLocaleString('zh-CN');
  if (info.unlimited > 0) return info.rem > 0 ? remStr + ' · 含不限量' : '不限量';
  return remStr;
}

function formatRealmExpiry(info) {
  if (!info || !info.count) return { text: '暂无账号', cls: '' };
  if (info.exp7 > 0) {
    const d = info.earliestDays;
    const when = d === 0 ? '今日' : (d === 1 ? '明日' : (info.earliestDate ? info.earliestDate.slice(5) : d + '日后'));
    const detail = info.earliestAmt > 0 && info.earliestAmt < info.exp7
      ? '（' + when + ' ' + info.earliestAmt.toLocaleString('zh-CN') + '）'
      : '（' + when + ' 到期）';
    return {
      text: '7日内到期 ' + info.exp7.toLocaleString('zh-CN') + detail,
      cls: d === 0 ? 'bad' : 'warn',
    };
  }
  return { text: '7日内到期 0', cls: '' };
}

function renderRealmCreditTile(valId, metaId, expId, info) {
  if ($(valId)) $(valId).textContent = formatRealmCreditVal(info, false);
  if ($(metaId)) {
    if (!info || !info.count) {
      $(metaId).textContent = '0 账号';
    } else {
      const parts = [info.count + ' 账号'];
      if (info.unlimited > 0) parts.push('含 ' + info.unlimited + ' 不限量');
      $(metaId).textContent = parts.join(' · ');
    }
  }
  if ($(expId)) {
    const exp = formatRealmExpiry(info);
    $(expId).textContent = exp.text;
    $(expId).className = 'rexp' + (exp.cls ? ' ' + exp.cls : '');
  }
}

// 权重表头的 ⓘ：点击/回车弹出计算方法总说明。
//
// 用独立监听而不是塞进 accBody 的委托：它在 thead 里，不在表格体的事件流上。
// 同时绑 keydown，让它对键盘用户等价于一个按钮（role=button + tabindex 已给）。
const whHelp = $('whHelp');
// typeof 守卫：切片测试可能在「定义前」截取本段（showWeightHelp 不在切片内）→ 跳过绑定。
if (whHelp && typeof showWeightHelp === 'function') {
  whHelp.addEventListener('click', showWeightHelp);
  whHelp.addEventListener('keydown', ev => {
    if (ev.key === 'Enter' || ev.key === ' ') { ev.preventDefault(); showWeightHelp(); }
  });
}
$('accBody').addEventListener('click', async ev => {
  // 勾选只翻转集合，不发请求；重画一遍让行高亮、表头全选态与选择条都跟着集合走。
  const box = ev.target.closest('input[data-acc-sel]');
  if (box) {
    if (box.checked) accSel.add(box.dataset.accSel); else accSel.delete(box.dataset.accSel);
    renderAccounts(lastAccountsList);
    return;
  }
  // 权重格点击：展示该账号的完整计算过程（tooltip 只给结果，答不了「怎么算的」）。
  // 放在按钮分支之前：它不是 button，会被下面的 `if (!b) return` 挡掉。
  const wd = ev.target.closest('[data-wdetail]');
  if (wd) { showWeightDetail(wd.dataset.wdetail); return; }
  const b = ev.target.closest('button[data-a]');
  const u = b.dataset.u, a = b.dataset.a;
  // 行内「备注」打开编辑器（备注 / 分组都存服务端，保存时才提交改动行）：提前返回，
  // 跳过下面的 disable 与 confirm。
  if (a === 'remark') { openRemarks(u); return; }
  if (a === 'remove' && !confirm('移除账号将删除池状态与 auths/ 下的凭证文件，且不可恢复。确认移除？')) return;
  if (a === 'disable' && !confirm('禁用后该账号不再参与选号（保号任务默认也跳过），需手动解冻才能恢复。若只是想临时让位、仍要保号，请改用「暂停选号」。确认禁用？')) return;
  b.disabled = true;
  try {
    if (a === 'checkin') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/checkin', { method: 'POST' });
      const note = checkinResultNote(r);
      toast(note.message, note.severity);
    } else if (a === 'balance') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/balance', { method: 'POST' });
      toast('余额已更新：' + r.credits + (r.credits_total > 0 ? ' / ' + r.credits_total : ''), 'ok');
    } else if (a === 'probe_ban') {
      // 只读探测：后端不改任何池状态，所以这里**不刷新** overview（没有变化）。
      // 结论用 toast 说清处置动作，而不是只报一句「仍被封」——运维要知道下一步做什么。
      const r = await api('accounts/' + encodeURIComponent(u) + '/probe_ban', { method: 'POST' });
      const map = {
        lifted: ['已解封，可以点「解冻」恢复使用', 'ok'],
        still_banned: ['仍被封禁，继续等待（勿反复 revive，可能加重风控）', 'warn'],
        blocked: ['会话仍有效，但被上游风控拦截（可能仍是封禁）—— 继续观察', 'warn'],
        session_dead: ['不是封禁问题 —— 登录态失效，需重新登录', 'warn'],
        inconclusive: ['探测无明确结论（网络/限流等），稍后再试', 'warn'],
        unknown: ['无法探测：上游客户端未配置', 'err'],
      };
      const m = map[r.verdict] || [r.verdict + (r.detail ? '：' + r.detail : ''), 'warn'];
      toast(m[0], m[1]);
      return; // 探测不改变状态，跳过下面的 loadOverview
    } else if (a === 'revive') {
      await api('accounts/' + encodeURIComponent(u) + '/revive', { method: 'POST' });
      toast('已解冻', 'ok');
    } else if (a === 'disable') {
      await api('accounts/' + encodeURIComponent(u) + '/disable', { method: 'POST' });
      toast('已禁用', 'ok');
    } else if (a === 'pause') {
      await api('accounts/' + encodeURIComponent(u) + '/pause', { method: 'POST' });
      toast('已暂停选号（签到 / 保活照常）', 'ok');
    } else if (a === 'resume') {
      await api('accounts/' + encodeURIComponent(u) + '/resume', { method: 'POST' });
      toast('已恢复选号', 'ok');
    } else if (a === 'tasks') {
      openTasks(u);
    } else if (a === 'remove') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/remove', { method: 'POST' });
      toast(r.file_error ? '已移除（凭证文件删除失败：' + r.file_error + '）' : '已移除', 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
  finally {
    b.disabled = false;
    if (a !== 'tasks') invalidatePackages();
    loadOverview(true);
  }
});

$('btnCheckinAll').onclick = async () => {
  try { await api('checkin_all', { method: 'POST' }); toast('全部签到已开始，结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};

// toggleTokenUnit 切换用量单位（英文 k/m/b ⇄ 中文 万/亿/万亿/亿亿）。
//
// 两处入口共用：账号池工具栏的按钮、以及用量页「总 token」卡片本身（整卡可点）。
// 切换后重绘所有用到格式化的地方：账号表与用量页 KPI 必须同步，否则同屏两种写法
// 会让人以为是两个不同的数。
function toggleTokenUnit() {
  tokenUnitStyle = tokenUnitStyle === 'zh' ? 'english' : 'zh';
  try { localStorage.setItem('wb2api.tokenUnit', tokenUnitStyle); } catch (_) {}
  const btn = $('btnTokenUnit');
  if (btn) btn.textContent = '单位：' + (tokenUnitStyle === 'zh' ? '中文' : '英文');
  if (typeof lastAccountsList !== 'undefined' && lastAccountsList.length) renderAccounts(lastAccountsList);
  // 用量页可能没渲染过（用户没打开过），renderUsage 内部自行判断数据是否就绪。
  // 传当前缓存重绘（renderUsage 会把入参存回 usageData，传 undefined 会清空数据）。
  if (typeof usageData !== 'undefined' && usageData && usageData.totals) {
    try { renderUsage(usageData); } catch (_) {}
  }
  toast('用量单位已切换为' + (tokenUnitStyle === 'zh' ? '中文数量级（万/亿/万亿）' : '英文缩写（k/m/b）'), 'ok');
}

const btnTokenUnit = $('btnTokenUnit');
if (btnTokenUnit) {
  btnTokenUnit.textContent = '单位：' + (tokenUnitStyle === 'zh' ? '中文' : '英文');
  btnTokenUnit.addEventListener('click', toggleTokenUnit);
}
$('btnKeepaliveAll').onclick = async () => {
  try { await api('keepalive_all', { method: 'POST' }); toast('全部保活已开始，结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};
$('btnTravelAll').onclick = async () => {
  try { await api('travel_all', { method: 'POST' }); toast('旅行巡检已开始（含领养链路），结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};
$('btnActivityAll').onclick = async () => {
  try { await api('activity_all', { method: 'POST' }); toast('活跃上报已开始，结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};

/* 导出账号（issue #287）：走 fetch+blob 而不是 location.href——设了 api_key 时裸跳转
   带不上 Authorization 头，只会拿到 401。 */
$('btnAccExport').onclick = async () => {
  const btn = $('btnAccExport');
  btn.disabled = true;
  try {
    const h = {};
    const k = localStorage.getItem(LS_KEY);
    if (k) h['Authorization'] = 'Bearer ' + k;
    const r = await fetch('api/accounts/export', { headers: h });
    if (!r.ok) { const d = await r.json().catch(() => ({})); throw new Error(d.error || ('HTTP ' + r.status)); }
    const url = URL.createObjectURL(await r.blob());
    const a = document.createElement('a');
    a.href = url;
    a.download = 'wb2api-accounts.json';
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 10000);
    toast('已导出（含 token，注意保管）', 'ok');
  } catch (e) { toast('导出失败：' + e.message, 'err'); }
  finally { btn.disabled = false; }
};
/* 导出状态清单（issue #338）：不含 token，范围=当前筛选视图。CSV 在浏览器本地生成——
   数据本来就在 lastVisibleAccounts 里（auth_state 由 /panel/api/accounts 下发），
   加一个后端导出端点等于把同一份快照再算一遍，还多一处要跟筛选口径对齐。 */
if ($('btnAccStateCsv')) $('btnAccStateCsv').onclick = () => {
  if (!lastVisibleAccounts.length) { toast('当前视图没有可导出的账号', 'err'); return; }
  mrlDownload('wb2api-account-state-' + mrlStamp() + '.csv', accStateCsvText(lastVisibleAccounts), 'text/csv;charset=utf-8');
  toast('已导出 ' + lastVisibleAccounts.length + ' 个账号的状态（不含 token）', 'ok');
};
if ($('accStateFilter')) {
  $('accStateFilter').onchange = () => {
    accStateFilter = $('accStateFilter').value;
    // 选「全部状态」（空值）= 删键：用户的清除动作必须真的清掉记忆（#193 同口径）。
    prefSet('accState', accStateFilter);
    renderAccounts(lastAccountsList);
  };
}
if ($('accRealmTabs')) {
  $('accRealmTabs').addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-realm]');
    if (!btn) return;
    const r = btn.dataset.realm;
    if (r === accRealmFilter) return;
    accRealmFilter = r;
    renderAccounts(lastAccountsList);
  });
}

// KPI 卡片动作（目前只有「总 token」切单位）。
// 用事件委托绑在容器上：usStats 的 innerHTML 每轮刷新都重建，直接绑元素会失效。
const usStatsEl = $('usStats');
if (usStatsEl && typeof usStatsEl.addEventListener === 'function') {
  usStatsEl.addEventListener('click', ev => {
    const card = ev.target.closest('[data-kpi-act]');
    if (card && card.dataset.kpiAct === 'tokenUnit') toggleTokenUnit();
  });
}// 官网价参考卡片（dsRef）：点一下换下一个参考模型（Flash → Pro → …，列表后端给）。
const usCreditStatsEl = $('usCreditStats');
if (usCreditStatsEl && typeof usCreditStatsEl.addEventListener === 'function') {
  usCreditStatsEl.addEventListener('click', ev => {
    const card = ev.target.closest('[data-kpi-act]');
    if (!card || card.dataset.kpiAct !== 'dsRef') return;
    const ms = (usageData && usageData.deepseek_ref && usageData.deepseek_ref.models) || [];
    if (ms.length > 1) { usDsRefIdx = (usDsRefIdx + 1) % ms.length; renderUsage(usageData); }
  });
}if ($('accGroupFilter')) {
  $('accGroupFilter').onchange = () => {
    accGroupFilter = $('accGroupFilter').value;
    renderAccounts(lastAccountsList);
  };
}
/* 组内批量（issue #159）：作用域 = 当前表格里可见的行（lastVisibleAccounts），
   逐号打已有的单号接口——不新增批量端点，也不改调度器。签到跳过企业版/静态 Key
   与已禁用号：它们的签到端点注定 4xx，统计里不该算失败。 */
const GROUP_ACT = {
  checkin: { verb: '签到', ok: s => !s.enterprise && !s.api_key && !s.disabled },
  pause: { verb: '暂停选号', ok: s => !s.paused && !s.disabled },
  resume: { verb: '恢复选号', ok: s => s.paused },
};
if ($('accGroupActions')) {
  $('accGroupActions').addEventListener('click', async ev => {
    const b = ev.target.closest('button[data-gact]');
    if (!b) return;
    const act = GROUP_ACT[b.dataset.gact];
    if (!act) return;
    const targets = lastVisibleAccounts.filter(act.ok);
    if (!targets.length) { toast('当前分组里没有需要「' + act.verb + '」的账号', 'warn'); return; }
    // 恢复选号把号推回流量池、暂停选号把它撤出来，都影响在线请求，先确认再动手。
    if (b.dataset.gact !== 'checkin' &&
        !confirm('对分组「' + accGroupFilter + '」的 ' + targets.length + ' 个账号执行「' + act.verb + '」？')) return;
    b.disabled = true;
    let ok = 0, already = 0, skippedN = 0;
    const bad = [];
    for (const s of targets) {
      const name = remarkText(s.uid, s.nickname || String(s.uid).slice(0, 8));
      try {
        const r = await api('accounts/' + encodeURIComponent(s.uid) + '/' + b.dataset.gact, { method: 'POST' });
        /* 签到端点对失败也回 200（错误在 body 里）：只按 HTTP 成功计数，会把「今天早就
           签过」和上游拒签一起算进「成功 N 个」——hub#875 那类误报的同一个根。
           按 checkin_state 分开统计，already / 不适用（国际区号等）各自单独报，不冒充新签到。 */
        if (b.dataset.gact === 'checkin') {
          const c = checkinBatchResult(r);
          if (c.already) { already++; continue; }
          if (c.skipped) { skippedN++; continue; }
          if (!c.ok) { bad.push(name + '：' + c.text); continue; }
        }
        ok++;
      } catch (e) { bad.push(name + '：' + e.message); }
    }
    b.disabled = false;
    const tail = bad.length ? '，失败 ' + bad.length + ' 个（' + bad[0] + '）' : '';
    toast(b.dataset.gact === 'checkin'
      ? '组内签到：新签到 ' + ok + ' 个' + (already ? '，今日已签 ' + already + ' 个' : '') + (skippedN ? '，不适用 ' + skippedN + ' 个' : '') + tail
      : '组内' + act.verb + '：成功 ' + ok + ' 个' + tail,
      bad.length ? 'warn' : 'ok');
    loadOverview(true);
  });
}

/* 选中批量（只做暂停 / 恢复选号）：逐号打已有的单号接口，不新增批量端点（与 #159 的
   组内批量同思路）。顺序执行、失败逐个记名；两种动作都影响在线请求，先确认再动手。
   作用域 = accSel（跨筛选保留的勾选集合），与「组内批量」按当前视图取目标不同。 */
const SEL_ACT = {
  pause: { verb: '暂停选号', ok: s => !s.paused && !s.disabled },
  resume: { verb: '恢复选号', ok: s => s.paused && !s.disabled },
};

async function runSelBatch(actKey, targets, question) {
  if (!targets.length) { toast('没有需要「' + SEL_ACT[actKey].verb + '」的账号', 'warn'); return; }
  if (!confirm(question)) return;
  let ok = 0;
  const bad = [];
  for (const s of targets) {
    const name = remarkText(s.uid, s.nickname || String(s.uid).slice(0, 8));
    try {
      await api('accounts/' + encodeURIComponent(s.uid) + '/' + actKey, { method: 'POST' });
      ok++;
    } catch (e) { bad.push(name + '：' + e.message); }
  }
  toast('批量' + SEL_ACT[actKey].verb + '：成功 ' + ok + ' 个' +
    (bad.length ? '，失败 ' + bad.length + ' 个（' + bad[0] + '）' : ''), bad.length ? 'warn' : 'ok');
  loadOverview(true);
}

if ($('accSelBar')) {
  $('accSelBar').addEventListener('click', async ev => {
    const b = ev.target.closest('button[data-sact]');
    if (!b) return;
    const act = b.dataset.sact;
    if (act === 'clear') { accSel.clear(); renderAccounts(lastAccountsList); return; }
    if (!accSel.size) { toast('先勾选账号', 'warn'); return; }
    const selected = lastAccountsList.filter(s => accSel.has(String(s.uid)));
    const visSet = new Set(lastVisibleAccounts.map(s => String(s.uid)));
    const outOfView = selected.filter(s => !visSet.has(String(s.uid))).length;
    const tail = outOfView ? '（其中 ' + outOfView + ' 个不在当前视图）' : '';
    if (act === 'pause' || act === 'resume') {
      const targets = selected.filter(SEL_ACT[act].ok);
      const skipped = selected.length - targets.length;
      await runSelBatch(act, targets,
        '对已选 ' + selected.length + ' 个账号执行「' + SEL_ACT[act].verb + '」' + tail + '？' +
        (skipped ? '\n其中 ' + skipped + ' 个已是目标状态或已禁用，会跳过。' : ''));
      return;
    }
    if (act === 'keep') {
      // 只留已选：把整池里其余「可选」的号全部暂停——按整池算，不看当前视图
      //（筛选只影响看得见的行，漏掉看不见的号就等于没「只留」）。
      const targets = lastAccountsList.filter(s => !accSel.has(String(s.uid)) && SEL_ACT.pause.ok(s));
      const keepLive = selected.filter(s => !s.paused && !s.disabled).length;
      if (!keepLive) {
        toast('已选账号全部处于暂停或禁用状态：再暂停其余账号，整池就没有可选账号，所有请求都会 503', 'err');
        return;
      }
      const tOut = targets.filter(s => !visSet.has(String(s.uid))).length;
      await runSelBatch('pause', targets,
        '将暂停其余 ' + targets.length + ' 个账号' + (tOut ? '（其中 ' + tOut + ' 个不在当前视图）' : '') +
        '，池内只剩 ' + keepLive + ' 个账号参与选号。' +
        '\n被暂停的号仍照常签到 / 保活 / 刷新余额，随时可勾选后点「恢复选号」撤销。确认？');
    }
  });
}

// 表头全选只管当前视图里的行：看不见的行不动（勾选集合本身跨筛选保留）。
if ($('accSelAll')) {
  $('accSelAll').addEventListener('change', ev => {
    const on = ev.target.checked;
    lastVisibleAccounts.forEach(s => {
      if (on) accSel.add(String(s.uid)); else accSel.delete(String(s.uid));
    });
    renderAccounts(lastAccountsList);
  });
}

/* ── 模型 ─────────────────────────────────────────────────────────── */
/* 实测上限标注：scripts/probe_max_tokens.py --panel-out 写入探测结果，
   /panel/api/model_probes 只读透传。探测键带域前缀（cn:glm-5.2），模型表
   显示裸名，按「精确命中或 :后缀」关联。无数据时本列退回上游声称值。 */
function fmtK(n) { n = Number(n || 0); return n >= 1000 ? Math.round(n / 1000) + 'K' : String(n); }
function probeDays(ts) {
  if (!ts) return null;
  const t = new Date(String(ts).replace(' ', 'T'));
  const d = (Date.now() - t.getTime()) / 86400000;
  return isNaN(d) ? null : Math.floor(d);
}
function outCell(m, pr) {
  if (!pr) return '<td class="num">' + (m.max_output_tokens ? fmtK(m.max_output_tokens) : '—') + '</td>';
  const tip = '声称 ' + (pr.claimed ? fmtK(pr.claimed) : '?') + ' · 实测 ' + (pr.measured ? fmtK(pr.measured) : '?') +
    (pr.note ? ' · ' + pr.note : '') + (pr.tested_at ? ' · 探测于 ' + pr.tested_at : '');
  const days = probeDays(pr.tested_at);
  const stale = days !== null && days > 30 ? ' · ' + days + ' 天前' : '';
  if (pr.verdict === 'clamped' && pr.measured) {
    if (pr.claimed && pr.measured < pr.claimed) {
      const x = pr.claimed / pr.measured;
      const xs = (x >= 10 ? Math.round(x) : Math.round(x * 10) / 10) + '×';
      return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--warn);font-weight:600">' +
        fmtK(pr.measured) + ' ⚠</span><div class="note">钳制 ' + xs + stale + '</div></td>';
    }
    return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ok)">' + fmtK(pr.measured) +
      (pr.claimed && pr.measured > pr.claimed ? ' ↑' : ' ✓') + '</span></td>';
  }
  if (pr.verdict === 'at_least' && pr.measured)
    return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ink-3)">≥' + fmtK(pr.measured) + '</span></td>';
  return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ink-3)">?</span><div class="note">未测出' + stale + '</div></td>';
}

/* rateCell 倍率列：牌价 vs 生效价。上游 credits 是牌价（转正后基准倍率），
   modelPromotions 给当前生效折扣（限时免费 factor=0 / 夜间五折 0.5 等）——
   WorkBuddy 客户端显示的正是生效价。有折扣：生效价大字 + 标签 + 划线牌价，
   悬停带时段说明；无 factor 只有标签（错峰类）：牌价 + 标签。

   出图模型单独一套口径（2026-10-22 复测，见 /panel/api/models 的 credit_source）：
   目录对出图模型已不报 credits（CN 混元条目只剩 id/name/tags），这一列基本只剩
   「实测」一种来源：
   - CN hunyuan-image-alpha：实扣每张固定 5.71，回执 output_image_coefficient=1，
     与 size/quality/n 全无关（1024/768/512 + n=2 恒等）；
   - global hy-image-3.5：实扣每张固定 0.27，回执恒 15000 output_image_tokens，
     但 low/medium/high 与 512/1024/1536 六档实测同价——token 数不代表单价，
     按 token 反推价格是错的，只能如实显示回执 credit。 */
function rateCell(m) {
  const tip = m.promo_note ? ' title="' + esc(m.promo_note) + '"' : '';
  if (m.promo_factor != null && m.promo_credits) {
    const base = m.credits ? ' <s style="color:var(--ink-3);font-size:11.5px">' + esc(m.credits) + '</s>' : '';
    const label = m.promo_label ? ' <span class="tag ok">' + esc(m.promo_label) + '</span>' : '';
    return '<span' + tip + ' style="cursor:help"><b>' + esc(m.promo_credits) + '</b>' + label + base + '</span>';
  }
  if (m.promo_label) {
    return '<span' + tip + ' style="cursor:help">' + (m.credits ? esc(m.credits) : '—') +
      ' <span class="tag warn">' + esc(m.promo_label) + '</span></span>';
  }
  if (m.image_generation) return imageRateCell(m);
  if (!m.credits && m.measured_credit) {
    return '<span title="上游未报倍率；此值来自本网关的实际扣费记录（credits/张）" style="cursor:help;color:var(--ink-2)">实测 ' +
      esc(m.measured_credit) + '/张</span>';
  }
  return m.credits ? esc(m.credits) : '—';
}

/* imageRateCell 出图模型倍率格：牌价与实扣并列，档位取自 charge_variants。
   数据来源：credits = 上游目录牌价；measured_credit = 账本均值（落盘）；
   charge_last / charge_variants = 上游回执 usage.credit（本次运行，按尺寸×画质分档）。 */
function imageRateCell(m) {
  const last = m.charge_last;
  const per = last && last.credit != null ? last.credit : null;
  const avg = m.measured_credit;
  const tier = last ? [last.size, last.quality].filter(Boolean).join(' ') : '';
  const used = per != null ? per : (avg != null ? Number(avg) : null);
  if (used == null) {
    // 还没出过图：有牌价就显示牌价并说明「实扣未知」，没牌价就明说「未观测」。
    if (m.credits) {
      return '<span title="上游目录牌价；本网关还没有出图记录，实扣未知" style="cursor:help;color:var(--ink-2)">' +
        esc(m.credits) + ' <span class="note">牌价</span></span>';
    }
    return '<span title="上游目录不报倍率；本网关还没有出图记录，实扣未知" style="cursor:help;color:var(--ink-3)">未观测</span>';
  }
  let tip;
  if (m.credits) {
    // 有牌价（CN 混元）：说明牌价与实扣的关系，别让运维以为牌价就是账单。
    tip = '上游目录牌价 ' + m.credits + '；实扣取上游出图回执 usage.credit' +
      (tier ? '（' + tier + '）' : '') + '。两者不一致时以实扣为准。';
  } else {
    // 无牌价（global）：按 token 计费，单张价随画质变——把 token 也报出来便于复核。
    tip = '上游目录不报倍率；此值为上游出图回执 usage.credit' +
      (tier ? '（' + tier + '）' : '') +
      (last && last.output_image_tokens ? '，输出图像 ' + last.output_image_tokens + ' token' : '') +
      (last && last.output_image_coefficient ? '，回执倍率 ' + last.output_image_coefficient + 'x' : '') +
      '。实测该模型按张固定计价，画质/尺寸不影响价格。';
  }
  const shown = Number(used).toFixed(2);
  const base = m.credits ? ' <s style="color:var(--ink-3);font-size:11.5px">' + esc(m.credits) + '</s>' : '';
  const tierNote = tier ? '<div class="note">' + esc(tier) + '</div>' : '';
  return '<span title="' + esc(tip) + '" style="cursor:help;color:var(--ink)">实扣 ' +
    esc(shown) + '/张' + base + tierNote + '</span>';
}

async function loadModels(force) {
  const tb = $('mdBody');
  tb.innerHTML = '<tr><td colspan="10"><div class="empty">正在向上游查询…</div></td></tr>';
  try {
    // 探测、模型锁与最近请求都是本地可选增强：任一失败不影响模型目录本身。
    // 可用性标签不额外发推理请求，只用模型锁和最近真实请求结果合成。
    // force=true（「重新获取」按钮）：带 refresh=1 让后端清掉 global 目录 1h 缓存，
    // 真正重新问一次上游，否则点多少次都是同一份缓存（issue #216 现象 3）。
    const [d, pr, st, rm, us, mt, mf] = await Promise.all([
      api('models' + (force ? '?refresh=1' : '')),
      api('model_probes').catch(() => ({})),
      api('overview').catch(() => ({})),
      api('request_metrics').catch(() => ({})),
      api('usage?hours=24').catch(() => ({})),
      api('model_tests').catch(() => ({})),
      api('model_favorites').catch(() => ({})),
    ]);
    mdAll = d.models || [];
    mdProbes = pr.probes || {};
    mdLocks = Array.isArray(st.model_locks) ? st.model_locks : [];
    mdRecent = Array.isArray(rm.recent) ? rm.recent : [];
    mdUsageCost = {};
    (us.deepseek_ref_by_model || []).forEach(r => { mdUsageCost[r.key] = r; });
    // 单模型测试结果从服务端恢复（data/model-tests.json）：刷新 / 重新获取后还在。
    Object.keys((mt && mt.tests) || {}).forEach(id => { mdTestResults[id] = mdTestHtml(mt.tests[id]); });
    mdFavs = new Set(Array.isArray(mf && mf.favorites) ? mf.favorites : []);
    if (!mdAll.length) {
      tb.innerHTML = '<tr><td colspan="10"><div class="empty">上游未返回模型</div></td></tr>';
      $('mdCount').textContent = '';
      $('mdNote').textContent = '上游未返回模型';
      return;
    }
    // 探测键带域前缀（cn:glm-5.2），模型表显示裸名，按「精确命中或 :后缀」关联。
    const probeKeys = Object.keys(mdProbes);
    mdProbeOf = id => mdProbes[id] || mdProbes[probeKeys.find(k => k.endsWith(':' + id))];
    const hit = mdAll.filter(m => mdProbeOf(m.id)).length;
    // 目录来源：桌面端族是官方 picker 口径；union/enterprise 说明 v3 探测部分或全部失败，
    // 拿到的是回落目录（数量偏少、倍率可能是旧值），必须在界面上说清楚。
    const srcNote = { 'v3-desktop': '', 'v3-union': ' · ⚠ 国际版目录来自回落（IDE+CLI 并集）', 'enterprise': ' · ⚠ 国际版目录已降级到企业端点（窄目录/旧倍率）' }[d.global_source] || '';
    // 分域取数失败告警（fetch_errors，2026-10-25）：此前某域失败被后端静默吞掉——
    // global 探测失败（如 DNS 抖动 → 5min 负缓存）时页面只剩 CN 模型，无从知道原因。
    const errs = Array.isArray(d.fetch_errors) ? d.fetch_errors.filter(Boolean) : [];
    // 上游报错正文（如 401 的整页 HTML）会把表头撑成两行：截短显示，完整原文挂 title。
    const errShort = errs.map(x => String(x).length > 80 ? String(x).slice(0, 80) + '…' : String(x));
    const errNote = errShort.length ? ' · ⚠ ' + errShort.join('；') : '';
    $('mdNote').textContent = mdAll.length + ' 个模型 · 已刷新降级缓存' + (hit ? ' · ' + hit + ' 个有实测上限' : '') + srcNote + errNote;
    $('mdNote').title = errs.length ? errs.join('\n') : '';
    renderModels();
    refreshEffortDowngradeNote(); // 模型目录到位后才知道哪些档位会降级
  } catch (e) {
    mdAll = [];
    tb.innerHTML = '<tr><td colspan="10"><div class="empty">' + esc(e.message) + '</div></td></tr>';
    $('mdCount').textContent = '';
  }
}

/* ── 模型筛选（按条件查询）───────────────────────────────────────────
   模型目录一次拉全（几十条），筛选与排序全部在前端完成：改条件零延迟，且不会
   因为调一次筛选就打一次上游——/panel/api/models 是直连上游的实时查询，很贵。
   条件之间是 AND；每个条件为空即不参与判定。 */
// mdRateValue 当前生效的积分倍率数值：优先促销价（限时免费 = 0），无倍率记为
// Infinity 排到最后（排序时"没有价格"不该冒充最便宜）。
function mdRateValue(m) {
  const raw = (m.promo_credits != null && m.promo_credits !== '') ? m.promo_credits : m.credits;
  const n = parseFloat(String(raw == null ? '' : raw).replace(/[^\d.]/g, ''));
  return Number.isFinite(n) ? n : Infinity;
}

// mdSearchText 参与关键字搜索的字段（ID / 展示名 / 厂商 / 描述 / 标签）。
function mdSearchText(m) {
  return [m.id, m.name, m.vendor, m.description, (m.tags || []).join(' ')]
    .filter(Boolean).join(' ').toLowerCase();
}

// mdMatch 单个模型是否满足全部筛选条件。
function mdMatch(m, f) {
  f = f || mdFilter;
  // 下游可见性筛选：默认「仅可见」（隐藏的行只在高亮「仅隐藏 / 全部」时才出现）。
  if (f.vis === 'visible' && m.hidden) return false;
  if (f.vis === 'hidden' && !m.hidden) return false;
  if (f.q) {
    const text = mdSearchText(m);
    // 空格分词后逐个匹配：多关键词是 AND，便于"cn 视觉"这类组合查询。
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  if (f.realm && !String(m.id || '').startsWith(f.realm + ':')) return false;
  if (f.cap === 'tool' && !m.supports_tool_call) return false;
  if (f.cap === 'vision' && !m.supports_images) return false;
  if (f.cap === 'reasoning' && !m.supports_reasoning) return false;
  if (f.cap === 'default' && !m.is_default) return false;
  if (f.effort === 'off') {
    if (!m.can_disable_thinking) return false;
  } else if (f.effort && !(m.supported_efforts || []).includes(f.effort)) {
    return false;
  }
  const factor = m.promo_factor == null ? null : Number(m.promo_factor);
  if (f.promo === 'promo' && factor == null && !m.promo_label) return false;
  if (f.promo === 'free' && !(factor === 0)) return false;
  if (f.promo === 'discount' && !(factor != null && factor > 0)) return false;
  return true;
}

// mdSortList 按当前排序条件返回新数组（不改动入参，保持上游原始顺序可回溯）。
function mdSortList(list, f) {
  f = f || mdFilter;
  const out = list.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  if (f.sort === 'rate') out.sort((a, b) => mdRateValue(a) - mdRateValue(b));
  else if (f.sort === 'context') out.sort((a, b) => num(b.context_length) - num(a.context_length));
  else if (f.sort === 'output') out.sort((a, b) => num(b.max_output_tokens) - num(a.max_output_tokens));
  else if (f.sort === 'name') out.sort((a, b) => String(a.id || '').localeCompare(String(b.id || '')));
  return out;
}

// mdAvailabilityOf 合成 Global 模型当前可用性：模型锁优先于最近请求结果。
// 只返回有真实本地证据的状态；目录中存在但从未请求过的模型标为“待验证”，
// 避免把“上游列出了模型”误当成“当前账号有权限”。
function mdAvailabilityOf(m, locks, recent) {
  const id = String((m && m.id) || '');
  if (!id.startsWith('global:')) return null;
  locks = Array.isArray(locks) ? locks : mdLocks;
  recent = Array.isArray(recent) ? recent : mdRecent;
  const bare = id.slice('global:'.length);
  const lock = locks.find(r => r && r.realm === 'global' && r.model === bare);
  if (lock) {
    const reason = String(lock.reason || '').trim();
    const lower = reason.toLowerCase();
    if (lock.state === 'partial') {
      return { key: 'partial', label: '部分可用', cls: 'warn',
        tip: '仍有 ' + Number(lock.servable || 0) + ' 个 global 账号可服务；已锁 ' + Number(lock.locked || 0) + ' 个' + (reason ? '；' + reason : '') };
    }
    if (lock.state === 'starved') {
      return { key: 'starved', label: '账号暂不可用', cls: 'mute',
        tip: '没有账号能服务该模型，但并非该模型自身被锁；请检查账号冷却/在途占用' };
    }
    if (lower.startsWith('11158') || lower.includes('not allowed for user type')) {
      return { key: 'denied', label: '无权限', cls: 'bad',
        tip: '当前 global 账号类型不支持该模型' + (reason ? '；' + reason : '') };
    }
    if (lower.startsWith('11102') || lower.includes('service info not found')) {
      return { key: 'missing', label: '上游无此模型', cls: 'bad',
        tip: '上游目录残留，实际请求返回模型不存在' + (reason ? '；' + reason : '') };
    }
    return { key: 'limited', label: '限流/不可用', cls: 'warn',
      tip: '模型级冷却中' + (reason ? '；' + reason : '') };
  }
  // 同时匹配请求模型与降级后实际模型（model_eff）：请求 A 实际用 B 成功时，
  // B 的「可用」标注也要由这条真实流量合成（2026-10-25 链路补齐）。
  // model_eff 记的是出站线协议原值（通常是裸名），而这里的 id 带域前缀，
  // 两种形态都要认——只比 id 会让 global 域的降级流量完全命中不了。
  // 裸名必须限定在 global 域的事件上：cn 与 global 有同名模型，不限域会把 cn 的流量
  // 算成 global 模型的可用证据（事件的 realm 由网关按实际选中的账号写入）。
  // 降级了的事件（model_eff 非空且与 model 不同）实际服务它的是 model_eff：只按 model_eff 认，
  // 否则「请求 A 降级到 B 成功」会把根本没被服务的 A 标成可用（A 正是被限流才降级的）。
  const hits = (e, name) => name === id || (e.realm === 'global' && name === bare);
  const ev = recent.find(e => {
    if (!e) return false;
    if (e.model_eff && e.model_eff !== e.model) return hits(e, e.model_eff);
    return hits(e, e.model);
  });
  if (ev) {
    const status = Number(ev.status || 0);
    const when = ev.time ? new Date(ev.time).toLocaleString('zh-CN', { hour12: false }) : '';
    // 与事件表 eventOK 同口径：outcome 优先，旧归档回退 status（该函数在此切片外，不能直调）
    if (ev.outcome ? ev.outcome === 'success' : (status >= 200 && status < 300)) {
      return { key: 'ok', label: '可用', cls: 'ok',
        tip: '最近一次真实请求成功' + (when ? ' · ' + when : '') };
    }
    if (status === 429) {
      return { key: 'rate', label: '限流', cls: 'warn',
        tip: '最近一次请求被限流' + (when ? ' · ' + when : '') };
    }
    if (status >= 500) {
      return { key: 'upstream', label: '上游错误', cls: 'bad',
        tip: '最近一次请求上游错误 HTTP ' + status + (when ? ' · ' + when : '') };
    }
    return { key: 'failed', label: '最近失败', cls: 'bad',
      tip: '最近一次请求失败 HTTP ' + (status || '—') + (when ? ' · ' + when : '') };
  }
  return { key: 'unknown', label: '待验证', cls: 'mute',
    tip: '尚无模型锁或近期真实请求记录；目录存在不代表当前账号有权限' };
}

function mdAvailabilityTag(m) {
  const av = mdAvailabilityOf(m);
  if (!av) return '';
  return ' <span class="tag ' + av.cls + ' md-avail" title="' + esc(av.tip) + '">' + esc(av.label) + '</span>';
}

// mdRowHtml 单个模型行（纯渲染，便于独立测试）。
// 上游模型繁忙度（/v2/chat/busy）文案：只标需要避让的三档，idle/normal 不打扰。
const BUSY_WORDS = { busy: '繁忙', congested: '拥堵', unavailable: '不可用' };

function mdRowHtml(m, pr) {
  const eff = (m.supported_efforts || []).slice();
  if (m.can_disable_thinking && eff.length && !eff.includes('off')) eff.push('off（可关）');
  // 出图模型没有思考档位（上游目录里它本就不带 reasoning 字段）：显示 —，不写"不支持思考"。
  const effs = m.image_generation ? '<span style="color:var(--ink-3)">—</span>'
    : eff.length ? eff.map(e => '<span class="tag warn">' + esc(e) + '</span>').join(' ')
    : '<span style="color:var(--ink-3);font-size:12.5px">' + (m.supports_reasoning ? (m.default_effort ? '固定档 · 默认 ' + esc(m.default_effort) : '固定档 · 默认档上游未报') : '不支持思考') + '</span>';
  // 能力徽标：默认模型 / 工具调用 / 视觉 / 纯推理（上游目录全字段透出，缺失不显示）
  const caps = [];
  if (m.tier) caps.push('<span class="tag warn" title="上游付费层级（' + esc(m.tier) + '）：切换模型前留意，免费账号可能调不通或排队靠后">' + esc(m.tier) + '</span>');
  if (m.image_generation) caps.push('<span class="tag ok">出图</span>');
  // 付费变体（上游 ModelRateLimitCap.paidId，#310）：官方客户端把它并进免费那一行，
  // 免费额度撞顶后按积分继续跑；/v1/models 不列它，这里必须让人看得见。
  if (m.paid_variant_of) caps.push('<span class="tag warn" title="付费变体：' + esc(m.paid_variant_of) + ' 的免费额度撞顶后用它按积分继续跑（上游 ModelRateLimitCap 下发，官方客户端并进免费那一行）。不在 /v1/models 里，调用时直接点名这个 id">付费变体</span>');
  if (m.is_default) caps.push('<span class="tag ok">默认</span>');
  if (m.supports_tool_call) caps.push('<span class="tag warn">工具</span>');
  if (m.supports_images) caps.push('<span class="tag warn">视觉</span>');
  if (m.supports_reasoning && !m.can_disable_thinking) caps.push('<span class="tag warn">思考常开</span>');
  if (BUSY_WORDS[m.busy]) {
    const bad = m.busy === 'congested' || m.busy === 'unavailable';
    caps.push('<span class="tag ' + (bad ? 'bad' : 'warn') + '" title="上游繁忙度 ' + esc(m.busy) + '（/v2/chat/busy 实时；服务端偶发无数据，同一批重查可能变）">' + BUSY_WORDS[m.busy] + '</span>');
  }
  const capHtml = caps.length ? '<div class="id" style="margin-top:2px">' + caps.join(' ') + '</div>' : '';
  const tip = m.description ? ' title="' + esc(m.description) + '"' : '';
  // 网关档位：选项原样取该模型「支持的思考档位」（可关思考的模型再补 off），
  // 不合成"最高档（x）"之类的文案；默认选中支持的最高档（缺省 default_effort=max
  // 的语义）。上游固定档的模型（没有 supported_efforts）也给一个单选项，表示网关
  // 只会跟随该档；出图模型与完全没有档位声明的模型仍渲染 —。
  const EFFORT_RANK = { off: 0, minimal: 1, low: 2, medium: 3, high: 4, xhigh: 5, max: 6 };
  const gwOpts = [];
  for (const e of (m.supported_efforts || [])) {
    const v = String(e).trim().toLowerCase();
    if (v && !gwOpts.includes(v)) gwOpts.push(v);
  }
  const fixedTier = !gwOpts.length && m.supports_reasoning && m.default_effort
    ? String(m.default_effort).trim().toLowerCase() : '';
  if (fixedTier) gwOpts.push(fixedTier);
  if (m.can_disable_thinking && gwOpts.length && !gwOpts.includes('off')) gwOpts.push('off');
  const gwTop = gwOpts.filter(t => t !== 'off')
    .sort((a, b) => (EFFORT_RANK[b] || 0) - (EFFORT_RANK[a] || 0))[0] || '';
  const gwPicked = gwOpts.includes(m.gateway_effort) ? m.gateway_effort : gwTop;
  let gw;
  if (m.image_generation || !gwOpts.length) {
    gw = '<td class="gw"><span style="color:var(--ink-3)">—</span></td>';
  } else {
    const gwFixed = !!fixedTier && !m.can_disable_thinking;
    const gwDisabled = m.gateway_policy_enabled === false || gwFixed;
    const gwTitle = m.gateway_policy_enabled === false
      ? ' title="思考档位策略已关闭，网关不会注入档位；到「配置 → 思考档位」打开"'
      : (gwFixed ? ' title="上游固定档，网关只需跟随，不可调"' : '');
    gw = '<td class="gw"><select data-effort-id="' + esc(m.id) + '"' +
      (gwDisabled ? ' disabled' : '') + gwTitle + '>' +
      gwOpts.map(t => '<option value="' + esc(t) + '"' + (t === gwPicked ? ' selected' : '') + '>' + esc(t) + '</option>').join('') +
      '</select></td>';
  }
  // 下游可见：关掉 = 进 models.hidden（/v1/models 不列、点名调用直接拒绝），
  // 保存即热生效；行整体降透明并把开关留在原列，方便再打开。
  const vis = '<td class="vis"><label title="' + (m.hidden
      ? '当前不对下游暴露：客户端列表里看不到且点名调用会被拒绝；打开即恢复'
      : '当前对下游暴露：关闭后 /v1/models 不再列出该模型，点名调用直接拒绝') + '">' +
    '<input type="checkbox" data-model-id="' + esc(m.id) + '"' + (m.hidden ? '' : ' checked') + '>可见</label>' +
    // 单模型测试（issue #334）：点一下 = 按选号权重自动挑号发一条最小对话；
    // Alt+点击 = 手动指定账号（老行为）。
    '<div style="margin-top:4px">' + (mdTestResults[m.id] || '') +
    '<button class="xs ghost" type="button" data-test-id="' + esc(m.id) +
    '" title="按选号权重自动挑一个号发最小对话（Alt+点击可手动选账号）：只看这一次能不能通，不动冷却/权重">测</button></div></td>';
  // 收藏置顶：收藏的模型排到列表最前（★=已收藏）。typeof 兜底：切片测试的 VM 里没有 mdFavs。
  const favOn = typeof mdFavs !== 'undefined' && mdFavs.has(m.id);
  const favBtn = '<button class="mid-fav' + (favOn ? ' on' : '') + '" type="button" data-fav-id="' + esc(m.id) +
    '" title="' + (favOn ? '取消收藏（取消后回普通排序）' : '收藏置顶（排到列表最前面）') +
    '" aria-label="' + (favOn ? '取消收藏 ' : '收藏 ') + esc(m.id) + '">' + (favOn ? '★' : '☆') + '</button>';
  const copyBtn = '<button class="mid-copy" type="button" data-copy-id="' + esc(m.id) +
    '" title="复制模型 ID" aria-label="复制模型 ID ' + esc(m.id) + '">' +
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">' +
    '<rect x="9" y="9" width="12" height="12" rx="2"/>' +
    '<path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg></button>';
  // 跨域借调：只给「cn 有且同名 global 目录也有」的模型显示（服务端算 realm_join_available）；
  // 状态实时来自 pool.realm_pool_join（withLiveFlags 每次响应现算，不进 models 缓存）。
  const joinBtn = (String(m.id).startsWith('cn:') && m.realm_join_available)
    ? '<button class="xs ghost md-join' + (m.realm_join ? ' on' : '') + '" type="button" data-join-id="' + esc(m.id) +
      '" title="跨域借调：cn 请求该模型时可并入同名 global 账号（pool.realm_pool_join）。消耗 global 账号积分，份额由 max_share 限制">' +
      (m.realm_join ? '已借调国际号' : '借调国际号') + '</button>'
    : '';
  return '<tr' + (m.hidden ? ' class="md-off"' : '') + '><td class="mark" aria-hidden="true"><i></i></td><td class="who"' + tip + '><div class="nm"><span class="mid">' + esc(m.id) + '</span>' + favBtn + copyBtn + mdAvailabilityTag(m) + joinBtn + '</div><div class="id">' + esc(m.name || '') + '</div>' + capHtml + '</td>' +
    '<td class="num">' + rateCell(m) + '</td>' + gw +
    '<td>' + (m.default_effort && !m.image_generation ? '<span class="tag ok">' + esc(m.default_effort) + '</span>' : '<span style="color:var(--ink-3)">—</span>') + '</td>' +
    '<td class="efs" style="white-space:normal">' + effs + '</td>' +
    '<td class="num">' + (m.context_length ? Math.round(m.context_length / 1000) + 'K' : '—') + '</td>' +
    outCell(m, pr) + mdCostCell(m.id) + vis + '</tr>';
}

/* mdCostCell 模型行的「24h 官网成本」：取 /panel/api/usage?hours=24 的
   deepseek_ref_by_model（同一套 DeepSeek 官网价折算）。测试 VM 里没有该全局 → 空占位。 */
function mdCostCell(id) {
  const m = typeof mdUsageCost === 'undefined' ? null : mdUsageCost;
  const r = m && (m[id] || m[String(id).replace(/^(cn|global):/, '')]);
  if (!r || !r.has_price) return '<td class="num">—</td>';
  const paid = r.paid_cny != null ? Number(r.paid_cny) : Number(r.cny || 0);
  const tip = '近 24h 按 DeepSeek 官网价折算：¥' + Number(r.cny || 0).toFixed(2) +
    (Math.abs(Number(r.cny || 0) - paid) > 0.005 ? '（计费等效 ¥' + paid.toFixed(2) + '，已剔除免费/限免）' : '') +
    (Number(r.per_100_cny) > 0 ? ' · 100 积分 ≈ ¥' + Number(r.per_100_cny).toFixed(2) : '');
  return '<td class="num" title="' + esc(tip) + '">¥' + Number(r.cny || 0).toFixed(2) + '</td>';
}

// mdTestResults 单模型测试的最近结果（模型 id → 一小段 HTML）。放在渲染数据里而不是
// 直接改 DOM：表格每轮刷新都会重建行，直接写 DOM 的结果会被冲掉。
let mdTestResults = {};
// mdFavs 收藏置顶的模型 id 集合（服务端 data/model-favorites.json；收藏的行排最前）。
let mdFavs = new Set();
// mdTestingAll 批量测试进行中标志（防重复触发、按钮禁用态）。
let mdTestingAll = false;

function renderModels() {
  const tb = $('mdBody');
  const sorted = mdSortList(mdAll.filter(m => mdMatch(m)));
  // 排序：收藏置顶（收藏的行在前）→ 已隐藏的行统一垫底；同组内保持当前排序规则的
  // 相对顺序（Array.prototype.sort 稳定）。重新打开可见 / 取消收藏即回原位置。
  const list = sorted.slice().sort((a, b) =>
    (a.hidden ? 1 : 0) - (b.hidden ? 1 : 0) ||
    ((mdFavs.has(a.id) ? 0 : 1) - (mdFavs.has(b.id) ? 0 : 1)));
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="10"><div class="empty">没有符合当前筛选条件的模型</div></td></tr>';
  } else {
    tb.innerHTML = list.map(m => mdRowHtml(m, mdProbeOf(m.id))).join('');
  }
  const filtered = list.length !== mdAll.length;
  $('mdCount').textContent = !mdAll.length ? ''
    : filtered ? '命中 ' + list.length + ' / ' + mdAll.length + ' 个模型'
    : mdAll.length + ' 个模型';
  $('mdCount').className = filtered ? 'note src-off' : 'note';
}

// 行内「下游可见」开关：POST 写 models.hidden（保存即热生效），成功后本地更新
// 并重排——隐藏行落到末尾，重新打开回到排序规则给出的原位置。失败回滚勾选态。
// 行内「网关档位」下拉同表：POST 写 thinking.model_defaults 的精确键。
$('mdBody').addEventListener('change', async ev => {
  const sel = ev.target.closest('select[data-effort-id]');
  if (sel) return saveGatewayEffort(sel);
  const cb = ev.target.closest('input[data-model-id]');
  if (!cb) return;
  const id = cb.dataset.modelId, hidden = !cb.checked;
  cb.disabled = true;
  try {
    await api('model_hidden', { method: 'POST', body: JSON.stringify({ id, hidden }) });
    const m = mdAll.find(x => x.id === id);
    if (m) m.hidden = hidden;
    renderModels();
    toast((hidden ? '已隐藏 ' : '已恢复 ') + id + (hidden ? '（下游不可见）' : '（下游可见）'), 'ok');
  } catch (e) {
    cb.checked = !cb.checked;
    toast('切换失败：' + e.message, 'err');
  } finally { cb.disabled = false; }
});

// saveGatewayEffort 行内「网关档位」：选项即模型支持的档位（含 off），选中即写
// thinking.model_defaults 的「域:模型」精确键并热生效；失败直接重渲染回滚到
// 服务端实际值（比手工还原选中的 option 可靠）。
async function saveGatewayEffort(sel) {
  const id = sel.dataset.effortId, effort = sel.value;
  sel.disabled = true;
  try {
    await api('model_effort', { method: 'POST', body: JSON.stringify({ id, effort }) });
    const m = mdAll.find(x => x.id === id);
    if (m) m.gateway_effort = effort;
    toast('已设置 ' + id + ' 的网关档位 = ' + effort, 'ok');
  } catch (e) {
    toast('设置失败：' + e.message, 'err');
    renderModels();
  } finally { sel.disabled = false; }
}

// 行内「复制模型 ID」：图标按钮委托到表体，走 copyText（远程 http 面板降级 execCommand）；
// 命中即 return，不落入下面的「测」分支。
// 行内「测」（issue #334）：点一下出「账号下拉 + 发」，选中的账号发一条最小对话。
// 服务端是旁路观测——不动选号、冷却、权重，所以这次失败不会影响真实流量。
$('mdBody').addEventListener('click', async ev => {
  // 收藏置顶：点 ☆/★ 切换收藏（POST model_favorite → data/model-favorites.json），
  // 切换后重排——收藏的行排到最前面。
  const fb = ev.target.closest('button[data-fav-id]');
  if (fb) {
    const fid = fb.dataset.favId;
    const on = !mdFavs.has(fid);
    fb.disabled = true;
    try {
      await api('model_favorite', { method: 'POST', body: JSON.stringify({ id: fid, fav: on }) });
      if (on) mdFavs.add(fid); else mdFavs.delete(fid);
      renderModels();
      toast((on ? '已收藏并置顶：' : '已取消收藏：') + fid, 'ok');
    } catch (e) {
      fb.disabled = false;
      toast('收藏失败：' + e.message, 'err');
    }
    return;
  }
  const cp = ev.target.closest('button[data-copy-id]');
  if (cp) {
    const id = cp.dataset.copyId;
    try { await copyText(id); toast('已复制模型 ID：' + id, 'ok'); }
    catch (e) { toast('复制失败，请手动选择模型 ID：' + id, 'err'); }
    return;
  }
  // 借调国际号：POST realm_join（保存即热生效）；请求期间禁用防连点，成功后重载模型列表回显新状态。
  const jb = ev.target.closest('button[data-join-id]');
  if (jb) {
    const id = jb.dataset.joinId;
    const bare = String(id).replace(/^cn:/, '');
    const m = (typeof mdAll !== 'undefined' ? mdAll : []).find(x => x.id === id);
    const on = !!(m && m.realm_join);
    jb.disabled = true;
    try {
      await api('realm_join', { method: 'POST', body: JSON.stringify({ model: bare, enabled: !on }) });
      if (m) m.realm_join = !on;
      toast((on ? '已关闭 ' : '已开启 ') + bare + ' 借调国际号（保存即生效）', 'ok');
      if (typeof loadModels === 'function') await loadModels();
      else renderModels();
    } catch (e) {
      jb.disabled = false;
      toast('借调国际号失败：' + e.message, 'err');
    }
    return;
  }
  const btn = ev.target.closest('button[data-test-id]');
  if (!btn) return;
  const id = btn.dataset.testId;
  // 结论落到行内（mdTestResults）并 toast（写回逻辑在 mdTestApply / mdTestWho）。
  const finishTest = (r, who) => {
    mdTestApply(id, r, who);
    toast(r.ok ? '可用：' + id : '不可用：' + id + (r.detail ? '（' + r.detail + '）' : ''), r.ok ? 'ok' : 'err');
  };
  // 单击「测」= 按真实路由权重自动选号直接测（旧版要用户从下拉里挑，默认还是列表第一个
  // 号，常常是停用号，一点「发」就报错，像坏了一样）。
  // Alt/⌥ + 点击 = 展开选号浮层手动指定账号（保留 issue #334 的定点测试）。
  if (!ev.altKey) {
    const oldTxt = btn.textContent;
    btn.disabled = true; btn.textContent = '…';
    let r;
    try {
      r = await api('models/test', { method: 'POST', body: JSON.stringify({ model: id }) });
    } catch (e) {
      btn.disabled = false; btn.textContent = oldTxt;
      mdTestResults[id] = '<span class="id" style="color:var(--err)">✗ ' + esc(e.message || String(e)) + '</span>';
      renderModels();
      return;
    }
    finishTest(r, (r.auto ? '自动 · ' : '') + mdTestWho(r));
    return;
  }
  // 「测」的选择浮层挂在 body 上（fixed 贴着按钮），不再塞进 td.vis：模型表 10 列在窄
  // 视口会横向滚动，内联展开的选择框被挤出视口 → 用户点了像「没反应」。
  // 同一时间只开一个；再点同一个模型的「测」= 收起。
  const prevBox = document.querySelector('[data-test-pick]');
  if (prevBox) {
    const same = prevBox.getAttribute('data-test-pick') === id;
    prevBox.remove();
    if (same) return;
  }
  let list = lastAccountsList || [];
  if (!list.length) {
    try { const o = await api('overview'); list = Array.isArray(o.accounts) ? o.accounts : []; }
    catch (e) { toast('读取账号列表失败：' + e.message, 'err'); return; }
    if (!list.length) { toast('号池为空，没有可测的账号', 'err'); return; }
  }
  const opts = list.map(s => '<option value="' + esc(s.uid) + '">' +
    esc(remarkText(s.uid, s.nickname || String(s.uid).slice(0, 8))) +
    '（' + (s.realm === 'global' ? '国际版' : '国内版') + (s.disabled ? '·停用' : '') + '）</option>').join('');
  const box = document.createElement('div');
  box.setAttribute('data-test-pick', id);
  box.style.cssText = 'position:fixed;z-index:120;display:flex;flex-wrap:wrap;gap:6px;align-items:center;' +
    'padding:8px;border-radius:8px;border:.5px solid var(--line);background:var(--bg-2,#1e1e1f);' +
    'box-shadow:0 8px 24px rgba(0,0,0,.35);max-width:260px';
  box.innerHTML = '<select style="max-width:150px">' + opts + '</select> ' +
    '<button class="xs primary" type="button" data-go="1">发</button> ' +
    '<button class="xs ghost" type="button" data-cancel="1">取消</button>';
  document.body.appendChild(box);
  // 贴着按钮：默认挂在右下方（右对齐按钮右缘），超视口就翻到上方/贴边。
  {
    const rc = btn.getBoundingClientRect();
    const bw = box.offsetWidth, bh = box.offsetHeight;
    const vw = (typeof window !== 'undefined' && window.innerWidth) || 1024;
    const vh = (typeof window !== 'undefined' && window.innerHeight) || 768;
    const left = Math.min(Math.max(8, rc.right - bw), Math.max(8, vw - bw - 8));
    let top = rc.bottom + 6;
    if (top + bh > vh - 8) top = Math.max(8, rc.top - bh - 6);
    box.style.left = left + 'px';
    box.style.top = top + 'px';
  }
  // 点浮层以外的地方收起（捕获阶段；延后一帧注册，避免本次点击自关）。
  const closeBox = e2 => {
    if (box.contains(e2.target)) return;
    box.remove();
    document.removeEventListener('pointerdown', closeBox, true);
  };
  setTimeout(() => document.addEventListener('pointerdown', closeBox, true), 0);
  const sel = box.querySelector('select');
  box.querySelector('[data-cancel]').addEventListener('click', () => box.remove());
  const go = box.querySelector('[data-go]');
  go.addEventListener('click', async () => {
    const who = sel.selectedOptions[0] ? sel.selectedOptions[0].textContent : sel.value;
    go.disabled = true; go.textContent = '测试中…';
    let r;
    try {
      r = await api('models/test', { method: 'POST', body: JSON.stringify({ uid: sel.value, model: id }) });
    } catch (e) {
      box.remove();
      mdTestResults[id] = '<span class="id" style="color:var(--err)">✗ ' + esc(e.message || String(e)) + '</span>';
      renderModels();
      return;
    }
    box.remove();
    finishTest(r, who);
  });
});

// mdTestWho 测出来的结果里「测的是哪个号」的显示文案：优先列表里的昵称，退回落
// 服务端在 auto 模式下回填的昵称 + uid8。
function mdTestWho(r) {
  const acc = (lastAccountsList || []).find(x => x.uid === r.uid);
  const nick = (acc && acc.nickname) || r.account || '';
  const uid8 = String(r.uid || '').slice(0, 8);
  return (nick ? nick + ' · ' : '') + uid8;
}

// mdTestHtml 把一次测试结果（服务端记录同形）转成行内两行 HTML；who 不给时按
// 记录的 uid/account/auto 拼（持久化结果回来后用同一套渲染）。
function mdTestHtml(r, who) {
  // 结论直接用服务端给的三态：通了 / 额度满（给了重置时刻）/ 其它错误带原始回执。
  const head = r.ok ? '✓ ' : (r.limited ? '⏳ 额度满 ' : '✗ ');
  const bits = [(Number(r.elapsed_ms || 0) / 1000).toFixed(1) + 's'];
  // 实扣积分（上游 usage.credit）与调用参考速度（tok/s）：上游没回 usage 就不显示。
  if (r.credit_known) bits.push(trimFixed(Number(r.credit || 0).toFixed(2)) + ' 积分');
  if (Number(r.tps || 0) > 0) bits.push(trimFixed(Number(r.tps).toFixed(0)) + ' tok/s');
  if (r.reset_at) bits.push('重置 ' + fmtLocalDateTime(r.reset_at));
  if (!r.ok && r.detail) bits.push(String(r.detail).slice(0, 60));
  // 点了国际站的模型却选了国内站的号：上游必然 11102/11158，先点名，别让人以为是号坏了。
  if (r.realm_mismatch) bits.push('号在' + (r.account_realm === 'global' ? '国际站' : '国内站'));
  if (!who) who = (r.auto ? '自动 · ' : '') + mdTestWho(r);
  return '<div class="id" style="color:' + (r.ok ? 'var(--ok)' : 'var(--err)') + '">' +
    esc(head + bits.join(' · ')) + '</div><div class="id" style="color:var(--ink-3)">' + esc(who) + '</div>';
}

// mdTestApply 把一次单模型测试的结果写回行内（mdTestResults[id]）并重渲染。
function mdTestApply(id, r, who) {
  mdTestResults[id] = mdTestHtml(r, who);
  renderModels();
}

// 批量测试（模型页头部「批量测试」）：只测「下游可见」的模型，每个都按选号权重
// 自动挑号（与单测单击同一条路径）；测试失败（非额度满 / 非无可用账号）的模型
// 自动设为「下游不可见」（models.hidden），别让坏模型留在 /v1/models 里让客户端踩雷。
// 并发 3：串行太慢（几十个模型 × 1~3s），并发太高容易撞上游限流。
const MD_BATCH_CONCURRENCY = 3;
async function mdBatchTest() {
  if (mdTestingAll) return;
  const targets = mdAll.filter(m => !m.hidden);
  if (!targets.length) { toast('没有下游可见的模型可测', 'err'); return; }
  if (!confirm('将依次测试 ' + targets.length + ' 个「下游可见」模型（按选号权重自动挑号）。\n' +
    '测试失败的模型会自动设为「下游不可见」；额度满 / 号池无可用账号不算失败（不禁用）。\n继续？')) return;
  mdTestingAll = true;
  const btn = $('mdTestAll');
  const btnTxt = btn ? btn.textContent : '';
  if (btn) btn.disabled = true;
  let done = 0, okN = 0, limitedN = 0, failN = 0, errN = 0, cursor = 0;
  const syncBtn = () => { if (btn) btn.textContent = '批量测试 ' + done + '/' + targets.length + '…'; };
  syncBtn();
  const worker = async () => {
    while (cursor < targets.length) {
      const m = targets[cursor++];
      const id = m.id;
      mdTestResults[id] = '<span class="id" style="color:var(--ink-3)">测试中…</span>';
      renderModels();
      let r;
      try {
        r = await api('models/test', { method: 'POST', body: JSON.stringify({ model: id }) });
      } catch (e) {
        errN++; done++; syncBtn();
        mdTestResults[id] = '<span class="id" style="color:var(--err)">✗ ' + esc(e.message || String(e)) + '</span>';
        renderModels();
        continue;
      }
      let note = '';
      if (r.ok) {
        okN++;
      } else if (r.limited) {
        limitedN++;
      } else {
        failN++;
        try {
          await api('model_hidden', { method: 'POST', body: JSON.stringify({ id, hidden: true }) });
          m.hidden = true;
          note = ' · 已禁用';
        } catch (e) {
          note = ' · 禁用失败：' + (e.message || e);
        }
      }
      mdTestApply(id, r, (r.auto ? '自动 · ' : '') + mdTestWho(r) + note);
      done++; syncBtn();
    }
  };
  try {
    await Promise.all(Array.from({ length: Math.min(MD_BATCH_CONCURRENCY, targets.length) }, worker));
  } finally {
    mdTestingAll = false;
    if (btn) { btn.disabled = false; btn.textContent = btnTxt || '批量测试'; }
  }
  const parts = ['可用 ' + okN];
  if (limitedN) parts.push('额度满 ' + limitedN);
  if (failN) parts.push('失败已禁用 ' + failN);
  if (errN) parts.push('请求失败 ' + errN);
  toast('批量测试完成：' + parts.join(' · '), failN || errN ? 'err' : 'ok');
}
function resetModelFilter() {
  mdFilter = { q: '', realm: '', cap: '', effort: '', promo: '', vis: 'visible', sort: 'default' };
  $('mdQ').value = ''; $('mdRealm').value = ''; $('mdCap').value = '';
  $('mdEffort').value = ''; $('mdPromo').value = ''; $('mdVis').value = 'visible'; $('mdSort').value = 'default';
  prefSet('mdSort', '');
  renderModels();
}

// 筛选控件：输入框防抖 120ms（长列表逐字符重排不必每键一次），下拉即时。
let mdQTimer = null;
$('mdQ').oninput = () => {
  clearTimeout(mdQTimer);
  mdQTimer = setTimeout(() => { mdFilter.q = $('mdQ').value.trim(); renderModels(); }, 120);
};
for (const [id, key] of [['mdRealm', 'realm'], ['mdCap', 'cap'], ['mdEffort', 'effort'], ['mdPromo', 'promo'], ['mdVis', 'vis'], ['mdSort', 'sort']]) {
  const el = $(id);
  if (!el) continue;
  // 排序方式记住上次选择（issue #160）：其余筛选项是一次性查询，排序是长期偏好。
  if (key === 'sort' && mdFilter.sort) el.value = mdFilter.sort;
  el.onchange = () => {
    mdFilter[key] = el.value;
    if (key === 'sort') prefSet('mdSort', el.value === 'default' ? '' : el.value);
    renderModels();
  };
}
$('mdReset').onclick = resetModelFilter;
$('btnModels').onclick = () => loadModels(true);
$('mdTestAll').onclick = () => mdBatchTest();

/* ── 日志（频道：全部/任务/对话/系统） ─────────────────────────────── */
let logCh = 'all';
// 运行日志的增量拉取状态（perf）：logRows 是本地窗口，logSeq 是下次增量的起点。
// 常态每 5 秒只传新增行，不再每轮重拉 500 行（~90KB）并重建整块 DOM。
// LOG_ROWS_MAX 与服务端环形缓冲同量级（500）——本地窗口不必更大。
let logRows = [];
let logSeq = 0;
let logCursorAt = null;
const LOG_ROWS_MAX = 500;
// 增量游标最长有效期：超过则改全量拉（服务端环形缓冲只有 500 行，久了会淘汰
// 中间旧行，增量就拿不到「完整的一段」）。
const LOG_CURSOR_MAX_AGE_MS = 5 * 60 * 1000;
// resetLogWindow 丢弃本地窗口，下次改为全量拉（切视图/手动重载时用）。
function resetLogWindow() { logRows = []; logSeq = 0; logCursorAt = null; }
$('logChips').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-ch]');
  if (!b) return;
  logCh = b.dataset.ch;
  document.querySelectorAll('#logChips .chip').forEach(c => c.classList.toggle('on', c === b));
  loadLogs();
});
function setLogTab(tab, reload = true) {
  logTab = tab === 'errors' || tab === 'sys' ? tab : 'events';
  const panes = { events: $('logPaneEvents'), errors: $('logPaneErrors'), sys: $('logPaneSys') };
  for (const [k, el] of Object.entries(panes)) if (el) el.hidden = k !== logTab;
  document.querySelectorAll('#logTabs button[data-ltab]').forEach(b => {
    const on = b.dataset.ltab === logTab;
    b.classList.toggle('on', on);
    b.setAttribute('aria-selected', on ? 'true' : 'false');
  });
  if (logTab === 'sys' && !logRows.length) resetLogWindow();
  if (reload) loadLogs();
}
if ($('logTabs')) $('logTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-ltab]');
  if (b) setLogTab(b.dataset.ltab, true);
});
// logLevel 日志行的颜色级别。先抹掉「空赋值」字段再判：
// `claim_error=""`（值为空 = 这一项没有错误）里带 error 字样，裸匹配会把成功的任务行
// 整行标红；非空赋值（`claim_error="task not completed"`）仍然照常标红。
function logLevel(text) {
  const t = String(text == null ? '' : text).replace(/\b[a-z_]+=(?:""|'')/g, '');
  if (/error|失败|错误/.test(t)) return ' e';
  if (/warn|冷却|熔断/.test(t)) return ' w';
  return '';
}

async function loadLogs() {
  try {
    if (logTab === 'events') {
      await Promise.all([
        api('request_metrics?recent=0').then(renderRequestMetrics).catch(() => renderRequestMetrics({})),
        loadEvents(),
      ]);
      return;
    }
    if (logTab === 'errors') {
      await loadErrorSummary();
      return;
    }
    await loadSysLogs();
    if ($('creditHistDetails')?.open) await loadCreditHistory();
  } catch (e) { /* 概览已提示 */ }
}

async function loadSysLogs() {
  const box = $('logBox');
  if (!box) return;
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
  // 运行日志：常态只传**新增行**（?since=），不再每 5 秒重拉 500 行。
  // logRows 是本地累积的窗口（上限 LOG_ROWS_MAX）；首次加载/手动重载时全量拉
  // （since 置空），之后走增量。
  //
  // 例外：切走很久再回来时，服务端环形缓冲（500 行）可能已经把中间的旧行
  // 淘汰掉了——增量只会拿到「还在环里」的那部分，中间缺一段。因此游标超过
  // LOG_CURSOR_MAX_AGE_MS 就退回全量拉（一次 90KB，换来不缺行）。
  if (logCursorAt && (Date.now() - logCursorAt.getTime()) > LOG_CURSOR_MAX_AGE_MS) {
    resetLogWindow();
  }
  const lq = logSeq ? '?since_seq=' + logSeq : '';
  const d = await api('logs' + lq);
  // 增量合并到本地窗口（增量拉到的行 append；全量拉到的行 replace）。
  const incoming = d.entries || [];
  if (logSeq) {
    logRows = logRows.concat(incoming);
    if (logRows.length > LOG_ROWS_MAX) logRows = logRows.slice(-LOG_ROWS_MAX);
  } else {
    logRows = incoming.slice(-LOG_ROWS_MAX);
  }
  // 下次增量的起点：**服务端给的单调节号 seq**，不是时间戳。
  for (const e of incoming) {
    if (e && typeof e.seq === 'number' && e.seq > logSeq) logSeq = e.seq;
  }
  logCursorAt = new Date();
  const entries = logRows.filter(e => logCh === 'all' || e.ch === logCh);
  setHTML(box, entries.length
    ? entries.map(e => {
      const lvl = logLevel(e.text);
      const t = e.ts ? new Date(e.ts).toLocaleTimeString('zh-CN', { hour12: false }) : '';
      const ch = logCh === 'all' ? '<i class="lch c-' + esc(e.ch) + '">' + ({ task: '任务', chat: '对话', sys: '系统' }[e.ch] || e.ch) + '</i>' : '';
      return '<span class="ln' + lvl + '">' + ch + esc(t + ' ' + remarkSysLog(e.text)) + '</span>';
    }).join('')
    : '<span style="color:var(--ink-3)">暂无日志</span>');
  if (logPin && atEnd) box.scrollTop = box.scrollHeight;
  const counts = {};
  for (const e of logRows) counts[e.ch] = (counts[e.ch] || 0) + 1;
  $('logNote').textContent = logCh === 'all'
    ? '任务 ' + (counts.task || 0) + ' · 对话 ' + (counts.chat || 0) + ' · 系统 ' + (counts.sys || 0)
    : (logCh === 'task' ? '任务' : logCh === 'chat' ? '对话' : '系统') + ' ' + entries.length + ' 行';
}

/* 错误汇总（后端 /panel/api/error_summary?window= 已按时间窗口聚合+排序）：
   主表按「类型」汇总、可展开到账号×模型明细；info 类折叠在下方独立区块。
   「确认」存服务端文件（见 errorack.go），按 key 记确认时刻，再次发生自动回到未确认。 */
let errData = null;
let errWindow = '24h';
let errLevel = 'all';
let errScope = '';
let errSearch = '';
let errOnlyUnacked = false;
const errOpen = new Set();
try {
  const w = localStorage.getItem('wb2api.errWindow');
  if (['1h', '6h', '24h', '7d'].indexOf(w) >= 0) errWindow = w;
} catch (e) { /* 隐私模式 */ }

async function loadErrorSummary() {
  const d = await api('error_summary?window=' + encodeURIComponent(errWindow)).catch(() => null);
  renderErrorSummary(d);
}

function errSevLabel(sev) { return sev === 'bad' ? '严重' : sev === 'warn' ? '警告' : '提示'; }
function errSevCls(sev) { return sev === 'bad' ? 'lv-e' : sev === 'warn' ? 'lv-w' : 'lv-i'; }
function errSpark(buckets) {
  const b = buckets || [];
  if (!b.length) return '—';
  const max = Math.max.apply(null, b.concat([1]));
  return '<span class="err-spark">' + b.map(n =>
    '<i style="height:' + Math.round(n / max * 100) + '%" title="' + n + '"></i>').join('') + '</span>';
}
function errTrend(count, prev) {
  if (!prev) return '新增';
  if (count > prev) return '↑ +' + (count - prev);
  if (count < prev) return '↓ −' + (prev - count);
  return '持平';
}
function errEmptyText(d) {
  if (d.source === 'ring') {
    return '日志落盘未开启：仅内存环' + (d.covered_from_at ? '（覆盖自 ' + d.covered_from_at + '）' : '（窗口内没有日志）');
  }
  if (!d.scanned) return '窗口内没有日志';
  return '窗口内没有 WARN/ERR';
}
function errKeysOf(rows, kind, unacked) {
  return rows.filter(r => r.kind === kind && (unacked ? !r.acked : r.acked)).map(r => r.key).join('\n');
}
function errGroupHTML(g, rows) {
  const open = errOpen.has(g.kind);
  const inv = (g.accounts || g.models)
    ? (g.accounts || 0) + ' 账号' + (g.models ? ' · ' + g.models + ' 模型' : '')
    : '—';
  const cls = 'err-group ' + errSevCls(g.sev) + (g.active ? ' is-active' : '') +
    (g.unacked === 0 ? ' is-acked' : '');
  let html =
    '<tr class="' + cls + '" data-kind="' + esc(g.kind) + '">' +
    '<td>' + errSevLabel(g.sev) + '</td>' +
    '<td>' + esc(g.kind) + '</td>' +
    '<td>' + esc(g.scope || '—') + '</td>' +
    '<td class="num">' + g.count + '</td>' +
    '<td class="num">' + esc(errTrend(g.count, g.prev_count)) + '</td>' +
    '<td>' + esc(inv) + '</td>' +
    '<td>' + esc(g.first || '—') + '</td>' +
    '<td>' + esc(g.last || '—') + '</td>' +
    '<td>' + (g.active ? '<span class="err-tag on">活跃中</span>' : '<span class="err-tag">已停止</span>') + '</td>' +
    '<td>' + errSpark(g.buckets) + '</td>' +
    '<td class="sample" title="' + esc(g.sample_full || g.sample || '') + '">' + esc(g.sample || '') + '</td>' +
    '<td class="err-ops">' +
      '<button class="xs" data-err-open="' + esc(g.kind) + '">' + (open ? '收起' : '展开') + '</button>' +
      (g.unacked > 0
        ? '<button class="xs" data-err-ack="' + esc(errKeysOf(rows, g.kind, true)) + '">确认</button>'
        : '<button class="xs" data-err-unack="' + esc(errKeysOf(rows, g.kind, false)) + '">取消确认</button>') +
    '</td></tr>';
  if (open) {
    rows.filter(r => r.kind === g.kind).forEach(r => {
      html += '<tr class="err-detail ' + errSevCls(r.sev) + (r.acked ? ' is-acked' : '') + '">' +
        '<td></td>' +
        '<td>' + esc(remarkLabel(r.account || '（全局）')) + '</td>' +
        '<td>' + esc(r.model || '—') + '</td>' +
        '<td class="num">' + r.count + '</td>' +
        '<td class="num">' + esc(errTrend(r.count, r.prev_count)) + '</td>' +
        '<td>' + esc(r.code || '—') + '</td>' +
        '<td>' + esc(r.first || '—') + '</td>' +
        '<td>' + esc(r.last || '—') + '</td>' +
        '<td>' + (r.active ? '<span class="err-tag on">活跃中</span>' : '<span class="err-tag">已停止</span>') + '</td>' +
        '<td></td>' +
        '<td class="sample" title="' + esc(r.sample_full || r.sample || '') + '">' + esc(r.sample || '') + '</td>' +
        '<td class="err-ops">' + (r.acked
          ? '<span class="err-tag ok">已确认</span><button class="xs" data-err-unack="' + esc(r.key) + '">取消</button>'
          : '<button class="xs" data-err-ack="' + esc(r.key) + '">确认</button>') + '</td></tr>';
    });
  }
  return html;
}
function errInfoHTML(g, rows) {
  const inv = (g.accounts || g.models)
    ? (g.accounts || 0) + ' 账号' + (g.models ? ' · ' + g.models + ' 模型' : '')
    : '—';
  return '<tr class="err-group ' + errSevCls(g.sev) + '">' +
    '<td>' + esc(g.kind) + '</td>' +
    '<td>' + esc(g.scope || '—') + '</td>' +
    '<td class="num">' + g.count + '</td>' +
    '<td>' + esc(inv) + '</td>' +
    '<td>' + esc(g.last || '—') + '</td>' +
    '<td>' + errSpark(g.buckets) + '</td>' +
    '<td class="sample" title="' + esc(g.sample_full || g.sample || '') + '">' + esc(g.sample || '') + '</td>' +
    '<td class="err-ops">' + (g.unacked > 0
      ? '<button class="xs" data-err-ack="' + esc(errKeysOf(rows, g.kind, true)) + '">确认</button>'
      : '<span class="err-tag ok">已确认</span>') + '</td></tr>';
}
function errMatch(g, rows) {
  if (errScope && g.scope !== errScope) return false;
  if (errOnlyUnacked && !(g.unacked > 0)) return false;
  if (errSearch) {
    const q = errSearch.toLowerCase();
    const own = (g.kind + ' ' + (g.sample || '') + ' ' + (g.sample_full || '')).toLowerCase().indexOf(q) >= 0;
    const sub = rows.some(r => r.kind === g.kind &&
      ((r.account || '') + ' ' + (r.model || '') + ' ' + (r.sample || '')).toLowerCase().indexOf(q) >= 0);
    if (!own && !sub) return false;
  }
  return true;
}
function renderErrTable() {
  const d = errData;
  if (!d) return;
  const groups = d.groups || [];
  const rows = d.rows || [];
  const mainGroups = groups.filter(g => {
    if (errLevel === 'bad' || errLevel === 'warn' || errLevel === 'info') return g.sev === errLevel;
    return g.sev !== 'info'; // 全部 = bad+warn；info 在下方独立区块
  }).filter(g => errMatch(g, rows));
  const infoGroups = errLevel === 'all' ? groups.filter(g => g.sev === 'info').filter(g => errMatch(g, rows)) : [];
  $('errBody').innerHTML = mainGroups.length
    ? mainGroups.map(g => errGroupHTML(g, rows)).join('')
    : '<tr><td colspan="12" class="err-empty">' +
      (groups.length ? '当前筛选下没有匹配项' : errEmptyText(d)) + '</td></tr>';
  const infoWrap = $('errInfoWrap');
  if (infoWrap) {
    infoWrap.hidden = !infoGroups.length;
    if (infoGroups.length) {
      $('errInfoSummary').textContent = '提示 / 正常事件（' + infoGroups.length + ' 类 · ' +
        infoGroups.reduce((a, g) => a + (g.count || 0), 0) + ' 次）';
      $('errInfoBody').innerHTML = infoGroups.map(g => errInfoHTML(g, rows)).join('');
    } else {
      $('errInfoBody').innerHTML = '';
    }
  }
}
function renderErrorSummary(d) {
  errData = d;
  const tabBadge = $('errTabBadge');
  if (!d) {
    if ($('errOverview')) $('errOverview').innerHTML = '';
    if ($('errBody')) $('errBody').innerHTML = '<tr><td colspan="12" class="err-empty">加载失败</td></tr>';
    return;
  }
  const t = d.totals || {};
  if (tabBadge) {
    tabBadge.textContent = String(t.unacked || 0);
    tabBadge.hidden = !(t.unacked > 0);
  }
  if ($('errOverview')) $('errOverview').innerHTML =
    '<span class="err-stat bad"><b>' + (t.bad || 0) + '</b>严重</span>' +
    '<span class="err-stat warn"><b>' + (t.warn || 0) + '</b>警告</span>' +
    '<span class="err-stat"><b>' + (t.info || 0) + '</b>提示</span>' +
    '<span class="err-stat bad"><b>' + (t.active || 0) + '</b>活跃中</span>' +
    '<span class="err-stat ok"><b>' + (t.unacked || 0) + '</b>未确认</span>' +
    '<span class="err-stat"><b>' + (t.rows || 0) + '</b>明细行</span>';
  document.querySelectorAll('#errWindows button[data-win]').forEach(b =>
    b.classList.toggle('on', b.dataset.win === errWindow));
  let note = '窗口 ' + (d.from_at || '—') + ' ~ ' + (d.to_at || '—') +
    ' · 扫描 ' + (d.scanned || 0) + ' 行 · 数据源 ' + (d.source === 'logstore' ? '日志落盘' : '内存环') +
    ' · 截至 ' + (d.updated_at || '—');
  if (d.clamped) note += ' · 窗口被日志保留期截断';
  if (!d.prev_available) note += ' · 无上一窗口对比';
  if (d.ack_error) note += ' · 确认状态异常：' + d.ack_error;
  if ($('errNote')) $('errNote').textContent = note;
  renderErrTable();
}
async function errPostAck(action, keys) {
  keys = (keys || []).filter(k => k);
  if (!keys.length) { toast('没有需要确认的错误'); return; }
  try {
    await api('error_ack', { method: 'POST', body: JSON.stringify({ action: action, keys: keys }) });
  } catch (e) {
    toast(e.message || '操作失败', 'err');
    return;
  }
  await loadErrorSummary();
}
function errClick(ev) {
  const b = ev.target.closest('button');
  if (!b) return;
  if (b.dataset.errOpen != null) {
    const k = b.dataset.errOpen;
    if (errOpen.has(k)) errOpen.delete(k); else errOpen.add(k);
    renderErrTable();
    return;
  }
  if (b.dataset.errAck != null) { errPostAck('ack', b.dataset.errAck.split('\n')); return; }
  if (b.dataset.errUnack != null) { errPostAck('unack', b.dataset.errUnack.split('\n')); return; }
}

function renderRequestMetrics(m) {
  m = m || {};
  const a = m.archive || {};
  if ($('reqStats')) $('reqStats').innerHTML =
    usStat(fmtTok(m.completed), '已完成') +
    usStat(m.success_rate == null ? '—' : Number(m.success_rate).toFixed(1) + '%', '完成成功率') +
    usStat(m.http_success_rate == null ? '—' : Number(m.http_success_rate).toFixed(1) + '%', 'HTTP 成功率') +
    usStat(fmtMs(m.avg_duration_ms), '平均耗时') +
    usStat(String(m.in_flight || 0), '进行中') +
    usStat(fmtTok(a.files), '归档文件');
  if ($('reqNote')) $('reqNote').textContent = a.enabled
    ? 'JSONL 归档 ' + fmtBytes(a.bytes) + (a.dropped_writes ? ' · 丢弃 ' + a.dropped_writes + ' 条' : '') +
      (a.last_error ? ' · 错误：' + a.last_error : '')
    : '仅内存指标，JSONL 归档已关闭';
}

/* ── 积分历史（每次真实查到余额与上次比对，变动即留痕）─────────────────
   纯格式化函数集中在此，便于前端测试按切片断言；变动列 +N / −N（U+2212，
   与请求记录一致），余额用千分位。 */
function creditNum(n) {
  return Number(n || 0).toLocaleString('zh-CN');
}
function creditDeltaText(delta) {
  const d = Number(delta || 0);
  if (d > 0) return '+' + creditNum(d);
  if (d < 0) return '−' + creditNum(-d);
  return '0';
}
function creditTimeText(e) {
  if (!e || !e.time) return '—';
  const d = new Date(e.time);
  return isNaN(d.getTime()) ? '—' : d.toLocaleTimeString('zh-CN', { hour12: false });
}
function creditAccountText(e) {
  e = e || {};
  return e.account ? String(e.account) : (e.uid || '—');
}
function creditBalanceText(e) {
  return creditNum(e && e.after);
}
function creditDescText(e) {
  return '余额 ' + creditNum(e && e.before) + ' → ' + creditNum(e && e.after);
}
function creditEntryText(e) {
  return creditTimeText(e) + ' | ' + creditAccountText(e) + ' | ' + creditDeltaText(e && e.delta) +
    ' | ' + creditBalanceText(e) + ' | ' + creditDescText(e);
}
function creditHistoryNote(entries) {
  entries = entries || [];
  if (!entries.length) return '暂无积分变动记录';
  let net = 0;
  for (const e of entries) net += Number(e && e.delta || 0);
  return entries.length + ' 条 · 净 ' + (net > 0 ? '+' : net < 0 ? '−' : '') + creditNum(Math.abs(net));
}
function renderCreditHistory(d) {
  const body = $('creditBody'), note = $('creditNote');
  if (!body) return;
  if (!d) {
    if (note) note.textContent = '积分历史不可用';
    body.innerHTML = '<tr><td colspan="5" style="color:var(--ink-3)">积分历史不可用</td></tr>';
    return;
  }
  const entries = d.entries || [];
  if (note) note.textContent = creditHistoryNote(entries);
  setHTML(body, entries.length
    ? entries.map(e => '<tr>' +
      '<td>' + esc(creditTimeText(e)) + '</td>' +
      '<td>' + remarkName(e && e.uid, esc(creditAccountText(e))) + '</td>' +
      '<td class="num">' + esc(creditDeltaText(e && e.delta)) + '</td>' +
      '<td class="num">' + esc(creditBalanceText(e)) + '</td>' +
      '<td>' + esc(creditDescText(e)) + '</td>' +
      '</tr>').join('')
    : '<tr><td colspan="5" style="color:var(--ink-3)">暂无积分变动记录</td></tr>');
}
function creditLimitValue() {
  const el = $('creditLimit');
  const n = el ? Number(el.value) : 100;
  return n === 300 || n === 1000 ? n : 100;
}
async function loadCreditHistory() {
  let d = null;
  try { d = await api('credit_history?limit=' + creditLimitValue()); } catch (e) { d = null; }
  renderCreditHistory(d);
}

/* reqMatch 请求记录筛选：q 对 IP/UA/模型/账号/请求 ID 做空格分词的 AND 包含匹配，
   outcome 精确匹配。两者都在已拉取的条目上做（最多 1000 条），不发新请求。 */
function reqMatch(e, f) {
  f = f || reqFilter;
  if (f.outcome && String(e && e.outcome || '') !== f.outcome) return false;
  if (f.q) {
    const text = [e && e.client_ip, e && e.user_agent, e && e.model, e && e.model_eff, e && e.account, e && e.request_id]
      .filter(Boolean).join(' ').toLowerCase();
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  return true;
}

function reqOutcomeTag(e) {
  const outcome = String(e && e.outcome || '');
  const label = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' }[outcome] || outcome || '—';
  const cls = outcome === 'success' ? 'ok'
    : outcome === 'interrupted' ? 'warn'
    : outcome ? 'bad' : 'mute';
  return '<span class="tag ' + cls + '">' + esc(String(e && e.status || '—') + ' ' + label) + '</span>';
}

/* reqModelText 请求记录模型列：请求模型与降级后实际模型是两个不同模型（计价/能力
   都不同，2026-10-25 实案），显示成 requested->effective；未降级保持单值旧格式。 */
function reqModelText(e) {
  const m = e && e.model;
  const eff = e && e.model_eff;
  if (!m) return '—';
  return eff && eff !== m ? m + '->' + eff : m;
}

/* ── 请求记录 CSV 导出 ───────────────────────────────────────────────
   导出的是**当前筛选后的列表**（与表格可见行一致，受「最近 N 条」上限），
   不是归档全量；转义与公式注入防护口径同 kiro2cc 的 usage CSV 导出。 */
/* 列名 time_local：时间按浏览器本地时区输出（与表格、文件名时间戳同口径），
   不是 RFC3339 带 offset 的 UTC 时间；导出后跨机分析需自行换算。 */
const REQ_CSV_HEADER = ['time_local', 'result', 'model', 'account', 'client_ip', 'user_agent', 'duration_ms', 'total_tokens', 'credit', 'request_id'];

/* reqCsvField RFC 4180 字段转义。guardFormula 用于模型 / UA / 账号这类来自客户端或
   上游的文本：以 = + - @ 或制表/回车开头时前置单引号，避免被 Excel / WPS 当公式执行。 */
function reqCsvField(value, guardFormula) {
  const s = String(value == null ? '' : value);
  const guard = guardFormula && /^[=+\-@\t\r]/.test(s);
  if (!guard && !/[",\r\n]/.test(s)) return s;
  return '"' + (guard ? "'" : '') + s.replace(/"/g, '""') + '"';
}

function reqCsvTime(iso) {
  const d = new Date(iso || '');
  if (isNaN(d.getTime())) return '';
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' +
    p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
}

function reqCsvText(rows) {
  const lines = [REQ_CSV_HEADER.join(',')];
  const labels = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' };
  for (const e of rows || []) {
    const model = (e && e.model) || '';
    const eff = (e && e.model_eff) || '';
    const outcome = (e && e.outcome) || '';
    // status 为 0（归档旧行缺字段）时仍保留 outcome 标签，与表格 reqOutcomeTag 同口径。
    const resultLabel = labels[outcome] || outcome;
    const total = Number(e && e.total_tokens || 0) ||
      (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
    lines.push([
      reqCsvField(reqCsvTime(e && e.time), false),
      reqCsvField(e && e.status ? String(e.status) + ' ' + resultLabel : resultLabel, false),
      reqCsvField(!model ? '' : (eff && eff !== model ? model + '->' + eff : model), true),
      reqCsvField(e && e.account, true),
      reqCsvField(e && e.client_ip, true),
      reqCsvField(e && e.user_agent, true),
      reqCsvField(e && e.duration_ms == null ? '' : e.duration_ms, false),
      reqCsvField(total, false),
      reqCsvField(e && e.credit_known ? e.credit : '', false),
      reqCsvField(e && e.request_id, true),
    ].join(','));
  }
  // BOM 让 Excel 按 UTF-8 识别中文；CRLF 是 RFC 4180 的换行。
  return '\uFEFF' + lines.join('\r\n') + '\r\n';
}

/* ── 账号状态清单 CSV（issue #338）─────────────────────────────────────
   与「导出账号」（凭证 JSON）并列：那个含 token、用于换实例；这份**不含任何 token**、
   用于派活/对账/钉群里。范围 = 当前筛选视图（lastVisibleAccounts），选了「待重登」就只导
   那几行。转义与公式注入防护复用 reqCsvField（昵称/禁用原因都是外部来源文本）。 */
const ACC_STATE_HEADER = ['uid', 'nickname', 'realm', 'auth_state', 'disabled_reason', 'session_dead_fails', 'last_fail_at', 'last_success_at'];

function accStateCsvText(rows) {
  const lines = [ACC_STATE_HEADER.join(',')];
  for (const s of rows || []) {
    lines.push([
      reqCsvField(s && s.uid, false),
      reqCsvField(s && s.nickname, true),
      reqCsvField(s && s.realm, false),
      reqCsvField(s && s.auth_state, false),
      reqCsvField(s && s.disabled_reason, true),
      reqCsvField(s && s.session_dead_fails || 0, false),
      reqCsvField(reqCsvTime(s && s.last_err), false),
      reqCsvField(reqCsvTime(s && s.last_success), false),
    ].join(','));
  }
  return '\uFEFF' + lines.join('\r\n') + '\r\n';
}

/* renderRequestTable（已与请求事件表合并；保留此锚点注释以兼容 CSV 导出切片测试）*/
let reqQTimer = null;
if ($('reqQ')) $('reqQ').oninput = () => {
  clearTimeout(reqQTimer);
  reqQTimer = setTimeout(() => { reqFilter.q = $('reqQ').value.trim(); renderEventTable(); }, 150);
};
if ($('reqRange')) trangeBind('reqRange', loadLogs, '0');
if ($('btnReqCsv')) $('btnReqCsv').onclick = () => {
  if (!eventRows.length) { toast('当前列表没有可导出的请求事件', 'err'); return; }
  // 复用模型限流导出的 blob 下载助手（函数声明提升，定义在文件后部不影响）。
  mrlDownload('request-logs-' + mrlStamp() + '.csv', reqCsvText(eventRows), 'text/csv;charset=utf-8');
  toast('已导出 ' + eventRows.length + ' 条', 'ok');
};
if ($('creditHistDetails')) $('creditHistDetails').addEventListener('toggle', () => {
  if ($('creditHistDetails').open) loadCreditHistory();
});
if ($('creditLimit')) $('creditLimit').onchange = loadCreditHistory;
if ($('btnCreditReload')) $('btnCreditReload').onclick = loadCreditHistory;

function requestLogText(e) {
  const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
  const outcomeLabel = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' };
  const token = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  let credit = 'credit —';
  if (e && e.credit_known) {
    const value = Number(e.credit);
    if (Number.isFinite(value)) credit = String(Number(value.toFixed(2))) + ' credit';
  }
  return [
    when,
    String(e && e.status || '—') + ' ' + (outcomeLabel[e && e.outcome] || (e && e.outcome) || '—'),
    e && e.model || '—',
    (e && e.model_eff && e.model_eff !== e.model) ? '⤳ ' + e.model_eff : '',
    remarkLabel(e && e.account) || e && e.account || '—',
    e && e.client_ip || '—',
    e && e.user_agent || '—',
    fmtMs(e && e.duration_ms),
    fmtTok(token) + ' tok',
    credit,
    cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens) === '—' ? '' : '命中 ' + cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens),
    e && e.request_id || '—',
  ].filter(Boolean).join(' | ');
}

/* 缓存命中率纯文本（issue #92 同步）：requestLogText 与积分表/kpi 卡共用。
   自包含（不依赖 trimFixed）：前端纯函数切片测试只截取本段。 */
function cacheRateText(hit, miss) {
  const h = Number(hit || 0), m = Number(miss || 0), total = h + m;
  if (!total) return '—';
  return String(Math.round(h / total * 1000) / 10) + '%';
}

function fmtBytes(bytes) {
  const n = Number(bytes || 0);
  if (n < 1024) return n + ' B';
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
  return (n / 1024 / 1024).toFixed(1) + ' MB';
}
/* 运行日志导出：落盘文件按区间打包成 ZIP。
 * 用 location.href 直接触发下载而不是 fetch+blob——落盘包可能几十 MB，
 * blob 会把整包读进内存再复制一份；href 让浏览器原生流式落盘。
 * 失败（落盘未启用 / 区间无数据）时后端回 JSON 错误，浏览器会把它当文件下载，
 * 所以先 HEAD 一次拿状态码，非 2xx 就读回错误文案弹出来。 */
$('btnLogExport').onclick = async () => {
  const days = $('logExportDays').value || '3';
  const url = 'api/logs/export?days=' + encodeURIComponent(days);
  try {
    const resp = await fetch(url, {method: 'HEAD'});
    if (!resp.ok) {
      // HEAD 不带 body，再 GET 一次拿文案（数据量很小：只有一个错误 JSON）。
      const detail = await fetch(url).then(r => r.text()).catch(() => '');
      let msg = 'HTTP ' + resp.status;
      try { msg = JSON.parse(detail).error || msg; } catch (e) { }
      alert('导出失败：' + msg);
      return;
    }
    location.href = url;
  } catch (e) {
    alert('导出失败：' + e);
  }
};

$('btnLogPin').onclick = () => {
  logPin = !logPin;
  $('btnLogPin').textContent = '自动滚动：' + (logPin ? '开' : '关');
};

/* 错误汇总：窗口切换 / 筛选 / 展开 / 确认（确认状态存服务端，见 errorack.go）。 */
if ($('errWindows')) $('errWindows').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-win]');
  if (!b) return;
  errWindow = b.dataset.win;
  try { localStorage.setItem('wb2api.errWindow', errWindow); } catch (e) { /* 隐私模式 */ }
  document.querySelectorAll('#errWindows button[data-win]').forEach(x => x.classList.toggle('on', x === b));
  loadErrorSummary();
});
if ($('errLevels')) $('errLevels').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-lv]');
  if (!b) return;
  errLevel = b.dataset.lv;
  document.querySelectorAll('#errLevels button[data-lv]').forEach(x => x.classList.toggle('on', x === b));
  renderErrTable();
});
if ($('errScope')) $('errScope').addEventListener('change', ev => { errScope = ev.target.value; renderErrTable(); });
if ($('errSearch')) $('errSearch').addEventListener('input', ev => { errSearch = ev.target.value.trim(); renderErrTable(); });
if ($('errOnlyUnacked')) $('errOnlyUnacked').addEventListener('change', ev => {
  errOnlyUnacked = ev.target.checked;
  renderErrTable();
});
if ($('btnErrAckAll')) $('btnErrAckAll').onclick = () => {
  if (!errData) return;
  errPostAck('ack', (errData.rows || []).filter(r => !r.acked).map(r => r.key));
};
if ($('errBody')) $('errBody').addEventListener('click', errClick);
if ($('errInfoBody')) $('errInfoBody').addEventListener('click', errClick);

/* ── 配置 ─────────────────────────────────────────────────────────── */
const CFG_MAP = {
  listen: ['listen'], api_key: ['api_key'],
  package_detail_limit: ['panel', 'package_detail_limit'],
  update_auto_enabled: ['update', 'auto_enabled'], update_auto_time: ['update', 'auto_time'],
  update_proxy: ['update', 'proxy'], update_mirror: ['update', 'mirror'],
  update_proxy_from_env: ['update', 'proxy_from_env'],
  poll_interval_sec: ['panel', 'poll_interval_sec'],
  checkin_hours: ['schedule', 'checkin_hours'], checkin_enabled: ['schedule', 'checkin_enabled'], growth_hours: ['schedule', 'growth_hours'], growth_enabled: ['schedule', 'growth_enabled'],
  travel_hours: ['schedule', 'travel_hours'], travel_enabled: ['schedule', 'travel_enabled'],
  activity_hours: ['schedule', 'activity_hours'], activity_enabled: ['schedule', 'activity_enabled'],
  web_activity_enabled: ['schedule', 'web_activity_enabled'],
  growth_hours: ['schedule', 'growth_hours'], growth_enabled: ['schedule', 'growth_enabled'],
  growth_concurrency: ['schedule', 'growth_concurrency'],
  include_disabled_in_tasks: ['schedule', 'include_disabled_in_tasks'],
  keepalive_hours: ['schedule', 'keepalive_hours'], keepalive_enabled: ['schedule', 'keepalive_enabled'],
  keepalive_refresh_window: ['schedule', 'keepalive_refresh_window'],
  balance_refresh_enabled: ['schedule', 'balance_refresh_enabled'], balance_refresh_minutes: ['schedule', 'balance_refresh_minutes'],
  task_sweep_enabled: ['schedule', 'task_sweep_enabled'], task_sweep_minutes: ['schedule', 'task_sweep_minutes'],
  account_spread_minutes: ['schedule', 'account_spread_minutes'], account_spread_min_gap_seconds: ['schedule', 'account_spread_min_gap_seconds'],
  balance_refresh_jitter_permill: ['schedule', 'balance_refresh_jitter_permill'], task_sweep_jitter_permill: ['schedule', 'task_sweep_jitter_permill'],
  makeup_cards_per_round: ['schedule', 'makeup_cards_per_round'],
  max_in_flight: ['pool', 'max_in_flight'], max_in_flight_global: ['pool', 'max_in_flight_global'],
  breaker_threshold: ['pool', 'breaker_threshold'],
  min_dispatch_interval: ['pool', 'min_dispatch_interval'], min_dispatch_jitter: ['pool', 'min_dispatch_jitter'],
  dispatch_max_wait: ['pool', 'dispatch_max_wait'],
  degrade_threshold: ['pool', 'degrade_threshold'], degrade_cooldown: ['pool', 'degrade_cooldown'],
  degrade_cooldown_max: ['pool', 'degrade_cooldown_max'],
  cost_explore_interval: ['pool', 'cost_explore_interval'],
  balance_window: ['pool', 'balance_window'],
  credit_floor: ['pool', 'credit_floor'], credit_floor_max_rate: ['pool', 'credit_floor_max_rate'],
  prefer_expiring: ['pool', 'prefer_expiring'], expiring_soon: ['pool', 'expiring_soon'],
  expiring_today_first: ['pool', 'expiring_today_first'],
  expiring_first_days: ['pool', 'expiring_first_days'],
  expiring_first_min_total: ['pool', 'expiring_first_min_total'],
  expiring_first_bypass_sticky: ['pool', 'expiring_first_bypass_sticky'],
  soft_rate: ['cooldown', 'soft_rate'], soft_rate_max: ['cooldown', 'soft_rate_max'],
  breaker_cooldown: ['pool', 'breaker_cooldown'], breaker_cooldown_max: ['pool', 'breaker_cooldown_max'],
  idle_weight_per_hour: ['pool', 'idle_weight_per_hour'], idle_weight_max: ['pool', 'idle_weight_max'],
  reserve_credits: ['pool', 'reserve_credits'], reserve_credits_soft: ['pool', 'reserve_credits_soft'],
  // 主动额度扫描（真计费）：开关与模型白名单要重启，周期/条数/阈值热生效。
  quota_scan_enabled: ['pool', 'quota_scan_enabled'],
  quota_scan_interval_minutes: ['pool', 'quota_scan_interval_minutes'],
  quota_scan_batch: ['pool', 'quota_scan_batch'],
  quota_scan_max_fails: ['pool', 'quota_scan_max_fails'],
  quota_scan_models: ['pool', 'quota_scan_models'],
  ttl: ['session_sticky', 'ttl'],
  // 智能设定会话粘性（按模型缓存时间统计自动调参）与手动按模型 TTL。
  session_smart_ttl: ['session_sticky', 'smart_ttl'],
  session_model_ttl: ['session_sticky', 'model_ttl'],
  session_auto_apply_interval: ['session_sticky', 'auto_apply_interval'],
  session_eval_interval: ['session_sticky', 'eval_interval'],
  session_sample_window: ['session_sticky', 'sample_window'],
  session_min_samples: ['session_sticky', 'min_samples'],
  session_change_threshold_percent: ['session_sticky', 'change_threshold_percent'],
  // 省积分模式（保缓存命中）：开关 + 无空闲/软冷却策略与阈值（保存即热生效）。
  session_saving_mode: ['session_sticky', 'saving_mode'],
  session_saving_credit_floor: ['session_sticky', 'saving_credit_floor'],
  session_saving_busy_policy: ['session_sticky', 'saving_busy_policy'],
  session_saving_wait_seconds: ['session_sticky', 'saving_wait_seconds'],
  session_saving_on_cooldown: ['session_sticky', 'saving_on_cooldown'],
  session_saving_idle_minutes: ['session_sticky', 'saving_idle_minutes'],
  timeout_seconds: ['upstream', 'timeout_seconds'], header_timeout_seconds: ['upstream', 'header_timeout_seconds'],
  idle_timeout_seconds: ['upstream', 'idle_timeout_seconds'], user_agent: ['upstream', 'user_agent'],
  // 设备令牌（X-Device-Token）供给与 #441 长度上限：均在 upstream 段，保存即热生效。
  device_token_max_len: ['upstream', 'device_token_max_len'],
  device_token_file: ['upstream', 'device_token_file'], device_token_intl: ['upstream', 'device_token_intl'],
  device_token_sdk_dir: ['upstream', 'device_token_sdk_dir'], device_token_node: ['upstream', 'device_token_node'],
  prompt_mode: ['prompt', 'mode'], prompt_file: ['prompt', 'file'],
  keep_recent_rounds: ['prompt', 'keep_recent_rounds'],
  sanitize_blacklist_fingerprints: ['features', 'sanitize_blacklist_fingerprints'],
  sanitize_brand_scope: ['features', 'sanitize_brand_scope'],
  redact_enabled: ['features', 'redact_enabled'],
  redact_words: ['features', 'redact_words'],
  redact_allow: ['features', 'redact_allow'],
  embeddings_enabled: ['features', 'embeddings_enabled'],
  tts_enabled: ['features', 'tts_enabled'],
  asr_enabled: ['features', 'asr_enabled'],
  three_d_enabled: ['features', 'three_d_enabled'],
  hosted_web_search_enabled: ['features', 'hosted_web_search_enabled'],
  session_sticky_enabled: ['session_sticky', 'enabled'],
  request_client_info: ['logging', 'request_client_info'],
  request_archive_context: ['logging', 'request_archive_context'],
  ip_blacklist: ['security', 'ip_blacklist'],
  models_hidden: ['models', 'hidden'],
  models_allowed: ['models', 'allowed'],
  models_aliases: ['models', 'aliases'],
  models_bare_realm: ['models', 'bare_realm'],
  models_merge_aliases_in_usage: ['models', 'merge_aliases_in_usage'],
  thinking_enabled: ['thinking', 'enabled'],
  thinking_default_effort: ['thinking', 'default_effort'],
  cn_chat_base: ['cn', 'chat_base'], cn_billing_base: ['cn', 'billing_base'],
  global_chat_base: ['global', 'chat_base'], global_billing_base: ['global', 'billing_base'],
};
/* 「覆盖型」文本字段：空串本身是有意义的取值（= 回落到内置默认），必须照发。
 *
 * 其余文本字段保持「空 = 不下发」的既有语义——那是防误清空的保护，不是 bug：
 * 表单里某个框没填，通常意味着"没改"，把它当成"请清空"会静默抹掉配置。
 *
 * 但覆盖型字段正好相反：清空 = 明确要求回到默认。漏发它们会让面板显示"已保存"
 * 而值其实没变（吸收上游 10e17ef：user_agent 清空后 config.json 里仍是旧值）。
 *
 * 刻意不含 api_key：清空它 = 关闭整个鉴权，误触代价是网关变成无鉴权公开服务。
 * 该字段（以及提示文案"留空 = 不鉴权"与现状不符的问题）单独处理。
 *
 * update_proxy / update_mirror 也是覆盖型（后端空串 = 直连/不设代理，issue #399）。
 */
const CLEARABLE_CFG = new Set(['user_agent', 'prompt_file', 'cn_chat_base', 'cn_billing_base', 'global_chat_base', 'global_billing_base', 'models_bare_realm', 'update_proxy', 'update_mirror', 'device_token_file', 'device_token_sdk_dir', 'device_token_node']);

function dig(obj, path) { return path.reduce((o, k) => (o == null ? undefined : o[k]), obj); }
function put(obj, path, val) {
  let o = obj;
  for (let i = 0; i < path.length - 1; i++) { if (typeof o[path[i]] !== 'object' || o[path[i]] === null) o[path[i]] = {}; o = o[path[i]]; }
  o[path[path.length - 1]] = val;
}

async function loadConfig() {
  try {
    const d = await api('config');
    cfgLoaded = d.config;
    $('cfgPath').textContent = d.path || '';
    const f = $('cfgForm');
    const managed = d.environment_managed_fields || [];
    for (const [name, path] of Object.entries(CFG_MAP)) {
      const el = f.elements[name];
      if (!el) continue;
      el.disabled = managed.includes(path.join('.'));
      el.title = el.disabled ? '此项由启动环境变量设置，请在部署配置中修改。' : '';
      const v = dig(cfgLoaded, path);
      if (el.type === 'checkbox') el.checked = !!v;
      else if (Array.isArray(v)) el.value = v.join(', ');
      // 按模型覆盖档位（对象）：回显成「模型=档位」多行文本，与 textarea 输入同形。
      else if (v && typeof v === 'object') el.value = Object.entries(v).map(([k, x]) => k + '=' + x).join('\n');
      else el.value = v == null ? '' : v;
    }
    markDurationFields(); // 回填后重置校验态（清掉残留红框；现值来自后端必然合法）
    // 思考档位策略是「三选一单选组」（客户端优先 / 网关优先·只档位 / 网关优先·档位+开关），
    // 由两个既有配置键（client_priority + override_scope）推导，格式不变、手改配置仍生效。
    // 无 iterable NodeList 的 DOM 桩（故障注入/老测试）下静默跳过：只影响回显，不影响保存。
    const mode = thinkingModeOf(cfgLoaded.thinking);
    try {
      for (const r of f.querySelectorAll('input[name="thinking_mode"]')) r.checked = r.value === mode;
    } catch (e) { /* DOM 桩没有 NodeList 迭代器 */ }
    $('cfgKey').disabled = !!d.api_key_env_managed;
    $('cfgKey').title = d.api_key_env_managed ? '访问密钥由启动环境变量设置，请在部署配置中修改。' : '';
    $('cfgNote').textContent = managed.length ? '由启动环境管理：' + managed.join('、') : '';
    refreshEffortDowngradeNote(); // 回填后按当前值算一次降级提示
    loadCacheStats(); // 配置页顺带刷新模型缓存时间统计（失败不影响配置回填）
  } catch (e) { toast('读取配置失败：' + e.message, 'err'); }
}

/* 模型缓存时间统计（/panel/api/cache_stats）：每模型样本数、P90/P10、建议 TTL 与当前生效值。
   只读展示；自动应用开关与参数在配置表单里（保存即热生效）。 */
function fmtDurMs(ms) {
  if (!ms || ms <= 0) return '—';
  const s = Math.round(ms / 1000);
  if (s < 60) return s + 's';
  const m = s / 60;
  if (m < 60) return (Math.round(m * 10) / 10) + 'm';
  const h = m / 60;
  if (h < 48) return (Math.round(h * 10) / 10) + 'h';
  return (Math.round(h / 24 * 10) / 10) + 'd';
}
const CACHE_STAT_SOURCE = { manual: '手动', auto: '自动', last_auto: '上一次生效', global: '全局' };
function fmtIsoShort(s) {
  if (!s) return '—';
  const t = new Date(s);
  if (isNaN(t.getTime())) return String(s);
  const p = n => String(n).padStart(2, '0');
  return p(t.getMonth() + 1) + '-' + p(t.getDate()) + ' ' + p(t.getHours()) + ':' + p(t.getMinutes());
}
async function loadCacheStats() {
  const box = $('cacheStatsBox');
  if (!box) return;
  try {
    const d = await api('cache_stats');
    const s = d.data || {};
    const rows = (s.models || []).map(m => {
      const up = m.has_upper ? fmtDurMs(m.invalid_p25_ms) : '—';
      const sug = m.suggestion_ms ? fmtDurMs(m.suggestion_ms)
        : (m.insufficient ? esc(m.insufficient) : '—');
      const activeTip = m.active_valid_samples ? ' title="另有 ' + m.active_valid_samples + ' 次任务内短间隔命中未计入"' : '';
      return '<tr><td>' + esc(m.model) + '</td><td' + activeTip + '>' + (m.valid_samples || 0) + '</td><td>' +
        fmtIsoShort(m.last_valid) + '</td><td>' +
        (m.invalid_samples || 0) + '</td><td>' + fmtIsoShort(m.last_invalid) + '</td><td>' +
        fmtDurMs(m.valid_max_ms) + '</td><td>' + up +
        '</td><td>' + sug + '</td><td>' + fmtDurMs(m.effective_ms) + '</td><td>' +
        esc(CACHE_STAT_SOURCE[m.source] || m.source || '') + '</td><td>' +
        esc(m.next_change_at || '—') + '</td></tr>';
    }).join('');
    box.innerHTML = '<div class="hint" style="margin-bottom:6px">智能设定：' + (s.smart_ttl ? '开启' : '关闭') +
      '；全局 TTL ' + fmtDurMs(s.global_ttl_ms) + '；样本窗口 ' + fmtDurMs(s.sample_window_ms) +
      '；最少有效样本 ' + (s.min_samples || 0) + '；改动阈值 ' + (s.change_threshold_percent || 0) + '%' +
      '；自动调整间隔 ' + fmtDurMs(s.auto_apply_interval_ms) +
      '；评估节拍 ' + fmtDurMs(s.eval_interval_ms) + '（更新于 ' + esc(s.updated_at || '') + '）</div>' +
      (rows ? '<table class="acc"><thead><tr><th>模型</th><th>有效样本</th><th>最近有效</th><th>失效样本</th><th>最近失效</th>' +
        '<th>有效最大</th><th>失效 P25</th><th>建议 TTL</th><th>生效 TTL</th><th>来源</th><th>下次可调整</th></tr></thead><tbody>' +
        rows + '</tbody></table>'
        : '<div class="hint">还没有模型样本：通过网关发起多轮对话（同账号同会话，上游返回缓存命中/未命中）后会自动出现；' +
          '建议值需要该模型累计 ≥' + (s.min_samples || 0) + ' 个有效样本才会显示。</div>');
  } catch (e) {
    box.innerHTML = '<div class="hint">统计不可用：' + esc(e.message) + '</div>';
  }
}

/* 默认网关档位不支持提示：选中档位若高于/低于某些模型的支持范围，网关会按
   「≤ 目标档的最高支持档，没有更低的正档则取最低正档」降级（off 不参与降级）。
   数据来自 /panel/api/models 的 gateway_effort_wanted vs gateway_effort——
   后端用出站同一套 ResolveGatewayEffort 算的，提示与真实注入不会漂移。

   只在「改了默认档」时才需要重算，但模型目录是异步拉的（可能比配置晚到），
   所以两处都调：配置回填后、模型列表加载后。目录为空时静默隐藏（不编造）。 */
function refreshEffortDowngradeNote() {
  const el = $('effortDowngradeNote');
  if (!el) return;
  const sel = $('cfgForm') && $('cfgForm').elements['thinking_default_effort'];
  const want = sel ? String(sel.value || '').trim().toLowerCase() : '';
  const models = (typeof mdAll !== 'undefined' && Array.isArray(mdAll)) ? mdAll : [];
  if (!want || !models.length) { el.textContent = ''; return; }
  // 只统计「真正会降级」的模型：目标档与生效档不同，且生效档非空（空 = 不改写，
  // 比如该模型根本没声明档位，不属于降级）。
  const downgraded = models.filter(m => {
    const got = String(m.gateway_effort || '').trim().toLowerCase();
    const w = String(m.gateway_effort_wanted || '').trim().toLowerCase();
    return got && w === want && got !== want;
  });
  if (!downgraded.length) { el.textContent = ''; return; }
  // 按落点聚合，最多列前三个，其余归到「等 N 个」——几十个模型全列出来会把面板撑爆。
  const byTarget = {};
  for (const m of downgraded) {
    const t = String(m.gateway_effort || '').toLowerCase();
    (byTarget[t] || (byTarget[t] = [])).push(m.id || '');
  }
  const parts = Object.keys(byTarget).sort().map(t => byTarget[t].length + ' 个降到 ' + t);
  el.textContent = '⚠ 当前有 ' + downgraded.length + ' 个模型不支持 ' + want + '：' + parts.join('、') +
    '（逐个模型可在「模型与档位」页的「网关档位」列单独指定）';
}
// thinkingModeOf 由 thinking.client_priority + override_scope 推导三选一的选中项。
// 缺省（未写客户端优先）= 客户端优先，与 config 默认值一致。
function thinkingModeOf(t) {
  t = t || {};
  if (t.client_priority !== false) return 'client';
  return String(t.override_scope || '').toLowerCase() === 'all' ? 'all' : 'level';
}

function collectConfig() {
  const f = $('cfgForm'), out = {};
  for (const [name, path] of Object.entries(CFG_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    let v;
    if (el.type === 'checkbox') v = el.checked;
    else if (el.type === 'number') { v = el.value.trim() === '' ? undefined : Number(el.value); }
    // 硬路由窗口天数是 <select>，但后端字段是整数：显式转 Number（与 number 输入同口径）。
    else if (name === 'expiring_first_days') { v = el.value.trim() === '' ? undefined : Number(el.value); }
    else {
      const raw = el.value.trim();
      // 逗号/空白分隔的列表字段：空 = 显式清空黑名单（空数组照发，否则删不掉条目）。
      // 白名单同款语义（issue #68）：空串显式发空数组 = 关闭白名单。
      if (name === 'models_hidden' || name === 'models_allowed') v = raw.split(/[,，\s]+/).filter(Boolean);
      // 额度扫描模型白名单：同样的列表语义，空串 = 显式发空数组（回落「按实测模型自动选」）。
      else if (name === 'quota_scan_models') v = raw.split(/[,，\s]+/).filter(Boolean);
      // 入站 IP 黑名单（issue #244）：同上，空串 = 发空数组（清空黑名单，不是「没改」）。
      else if (name === 'ip_blacklist') v = raw.split(/[,，\s]+/).filter(Boolean);
      // 出站双向脱敏词表（issue #378）：逗号/中文逗号/换行分隔，空串 = 显式清空。
      else if (name === 'redact_words' || name === 'redact_allow') v = raw.split(/[,，\n]+/).map(s => s.trim()).filter(Boolean);
      // 模型映射（issue #30）："客户端名=真实名" 条目数组，同列表语义；空数组照发 = 清空。
      else if (name === 'models_aliases') v = raw.split(/[,，]+/).map(s => s.trim()).filter(Boolean);
      // 手动按模型 TTL：每行「模型=时长」→ 对象；空 = 显式清空（发 null，后端归一化为空）。
      else if (name === 'session_model_ttl') {
        const o = {};
        for (const line of raw.split(/\n+/)) {
          const t = line.trim();
          if (!t) continue;
          const i = t.indexOf('=');
          if (i > 0) o[t.slice(0, i).trim().toLowerCase()] = t.slice(i + 1).trim();
        }
        v = Object.keys(o).length ? o : null;
      }
      // 覆盖型字段空串照发（见 CLEARABLE_CFG）；其余空 = 不下发。
      else if (raw === '') v = CLEARABLE_CFG.has(name) ? '' : undefined;
      else if (name.endsWith('_hours')) v = raw.split(/[,，\s]+/).filter(Boolean).map(Number);
      else v = raw;
    }
    if (v !== undefined) put(out, path, v);
  }
  // 三选一单选组 → 两个既有键（与 CFG_MAP 互不覆盖：上面只回填了 thinking.enabled）。
  // 老测试桩没有 querySelector（只铺 elements），缺省按客户端优先回填。
  const modeEl = typeof f.querySelector === 'function' ? f.querySelector('input[name="thinking_mode"]:checked') : null;
  const mode = modeEl ? modeEl.value : 'client';
  put(out, ['thinking', 'client_priority'], mode === 'client');
  put(out, ['thinking', 'override_scope'], mode === 'all' ? 'all' : 'level');
  return out;
}
/* Go 时长字段即时校验：空 = 沿用现值（collectConfig 跳过发送）；非空必须是
   ParseDuration 语法（30m / 2h / 600s / 1h30m，可组合可带小数）。与后端
   config.go normalize() 的 time.ParseDuration 同口径，脏值在前端就地标红，
   不再等到保存被拒。裸 "0" 是 time.ParseDuration 的合法写法（返回 0），
   出站节拍三个字段的默认值就是 "0"。 */
const DURATION_RE = /^(0|(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+)$/;
const DURATION_FIELDS = ['soft_rate', 'soft_rate_max', 'breaker_cooldown', 'breaker_cooldown_max',
  'degrade_cooldown', 'degrade_cooldown_max', 'cost_explore_interval', 'balance_window', 'expiring_soon', 'ttl',
  'session_auto_apply_interval', 'session_sample_window',
  'session_eval_interval',
  'keepalive_refresh_window', 'min_dispatch_interval', 'min_dispatch_jitter', 'dispatch_max_wait'];
const DURATION_TIP = '格式应为 Go 时长：30m / 2h / 600s / 1h30m';
function durationBad(name) {
  const el = $('cfgForm').elements[name];
  if (!el) return false;
  const v = el.value.trim();
  return v !== '' && !DURATION_RE.test(v);
}
function markDurationFields() {
  for (const name of DURATION_FIELDS) {
    const el = $('cfgForm').elements[name];
    if (!el) continue;
    const bad = durationBad(name);
    el.classList.toggle('invalid', bad);
    el.title = bad ? DURATION_TIP : '';
  }
}
$('cfgForm').addEventListener('input', ev => {
  if (DURATION_FIELDS.includes(ev.target.name)) markDurationFields();
});
// 改「默认网关档位」时立刻重算降级提示：让操作员在保存前就看到「这一档有几个模型
// 支持、几个会降级」，而不是保存后去事件日志里猜实际生效的档位。
$('cfgForm').addEventListener('change', ev => {
  if (ev.target.name === 'thinking_default_effort') refreshEffortDowngradeNote();
});
$('btnEye').onclick = () => {
  const el = $('cfgKey');
  const show = el.type === 'password';
  el.type = show ? 'text' : 'password';
  $('btnEye').textContent = show ? '隐藏' : '显示';
};
$('btnCfgReload').onclick = loadConfig;
if ($('btnCacheStatsRefresh')) $('btnCacheStatsRefresh').onclick = loadCacheStats;
// cfgRealmFilter 配置页分域切换：all 显示全部；cn/global 仅显示该域专属字段
// （data-realm 标记）。共享配置（无 data-realm）始终显示。保存时仍回传整份配置，
// 故切换仅控制可见性、不丢字段。域名 base 等各域独立配置由此分开关，与账号池
// 已有的 accRealmTabs 同构。
let cfgRealmFilter = 'all';
function applyCfgRealmFilter() {
  // tab 按钮自己也带 data-realm（记录它代表哪个域），必须跳过：否则同一段逻辑在
  // 选「国际版」时会把「全部」「国内版」两个按钮一起隐藏，tab 栏看起来就塌了。
  document.querySelectorAll('#cfgForm [data-realm]').forEach(el => {
    if (el.closest('#cfgRealmTabs')) return;
    const r = el.getAttribute('data-realm');
    el.style.display = (cfgRealmFilter === 'all' || cfgRealmFilter === r) ? '' : 'none';
  });
  const tabs = $('cfgRealmTabs');
  if (tabs) tabs.querySelectorAll('button[data-realm]').forEach(b => b.classList.toggle('on', b.dataset.realm === cfgRealmFilter));
}
if ($('cfgRealmTabs')) {
  $('cfgRealmTabs').addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-realm]');
    if (!btn) return;
    cfgRealmFilter = btn.dataset.realm;
    applyCfgRealmFilter();
  });
  applyCfgRealmFilter();
}
$('cfgForm').onsubmit = async ev => {
  ev.preventDefault();
  // 时长字段脏值拦截：标红 + toast 点名，不发保存请求（后端同样会拒，这里前置）。
  markDurationFields();
  const firstBad = DURATION_FIELDS.find(durationBad);
  if (firstBad) {
    const el = $('cfgForm').elements[firstBad];
    el.focus();
    toast('「' + (el.closest('.fld')?.querySelector('.lb')?.textContent || firstBad) + '」' + DURATION_TIP, 'err');
    return;
  }
  const btn = $('btnCfgSave');
  btn.disabled = true; btn.textContent = '保存中…';
  try {
    const r = await api('config', { method: 'POST', body: JSON.stringify(collectConfig()) });
    const fields = r.restart_required || [];
    const restartNote = fields.length ? '需重启生效：' + fields.join('、') : '';
    toast(fields.length ? '配置已保存，其中 ' + fields.length + ' 项需重启进程生效' : '配置已保存并立即生效', 'ok');
    // 密钥可能已改：本次会话沿用新值，避免下一次轮询被 401。
    // 由启动环境变量托管时不写入本地（避免把无效值当会话密钥）。
    const k = $('cfgKey').value.trim();
    if (k && !r.api_key_env_managed) localStorage.setItem(LS_KEY, k);
    await loadConfig();
    $('cfgNote').textContent = [restartNote, (r.environment_managed_fields || []).length ? '由启动环境管理：' + r.environment_managed_fields.join('、') : ''].filter(Boolean).join('；');
    loadOverview(true);
  } catch (e) { toast('保存失败：' + e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '保存配置'; }
};

/* ── 添加账号 ─────────────────────────────────────────────────────── */
// 导入预览态的暂存：{files: File[], ready: bool, result?: 预览响应}。
// 只活到确认导入或关闭弹窗为止；File 对象本身在浏览器里，再次 POST 时重发即可。
let importPending = null;
function openAdd() {
  $('addVeil').classList.add('on');
  // 重置到登录标签
  switchAddTab('login');
  $('addPick').hidden = false;
  $('addLoad').hidden = true; $('addReady').hidden = true;
  $('addDone').hidden = true; $('addErr').hidden = true;
  $('importDone').hidden = true; $('importErr').hidden = true;
  $('apiKeyDone').hidden = true; $('apiKeyErr').hidden = true;
  $('btnCopyUrl').hidden = true; $('btnOpenUrl').hidden = true;
  $('addQr').hidden = true; $('addQr').innerHTML = ''; // 上一次的 state 已作废，二维码不留
  $('addRoute').hidden = true; $('addRoute').textContent = '';
  if ($('addProxy')) $('addProxy').value = 'auto';
  fillAddProxyOptions();
  api('proxies').then(d => { proxyData = d; fillAddProxyOptions(); }).catch(() => {});
  $('btnStartLogin').hidden = false; $('btnStartLogin').disabled = false;
  $('btnAddApiKey').hidden = true;
  stopPoll();
}
function switchAddTab(tab) {
  document.querySelectorAll('#addTabs .tab').forEach(b => b.classList.toggle('on', b.dataset.tab === tab));
  $('addTabLogin').hidden = tab !== 'login';
  $('addTabImport').hidden = tab !== 'import';
  $('addTabApiKey').hidden = tab !== 'apikey';
  // 页脚按钮随标签切：登录页「获取授权链接」、API Key 页「添加 API Key」、
  // 导入页「确认导入」（仅预览通过后出现，见 renderImportPreview）。
  $('btnAddApiKey').hidden = tab !== 'apikey';
  $('btnStartLogin').hidden = tab !== 'login' || loginState != null;
  $('btnImportCommit').hidden = !(tab === 'import' && importPending && importPending.ready);
}
document.querySelectorAll('#addTabs .tab').forEach(b => {
  b.onclick = () => switchAddTab(b.dataset.tab);
});
function startAddLogin() {
  // 站点（官方域表 cn/intl/workbuddy）：面板只传 site，realm 由后端按站点表决定，
  // 避免前端自己维护一份域表。
  const site = (document.querySelector('input[name="addSite"]:checked') || {}).value || 'cn';
  // 出口：auto = 后端随机挑可用代理；direct = 直连；region:<key> = 按地区分配；其余为指定节点 ID。
  const proxy = ($('addProxy') && $('addProxy').value) || 'auto';
  $('btnStartLogin').disabled = true;
  $('addLoad').hidden = false; $('addErr').hidden = true; $('addRoute').hidden = true;
  api('login/start', { method: 'POST', body: JSON.stringify({ site, proxy }) }).then(r => {
    loginState = r.state;
    loginStartAt = Date.now();
    $('addUrl').textContent = r.url;
    // 手机/异地添加：链接转发常被 IM 预览抓取或截断 state，扫码这条路径不受影响。
    // 超出编码容量（workbuddy 站带 ww_device_nonce 时 157 字节）就只留链接。
    try {
      const M = qrMatrix(r.url);
      // 模块整数像素（4×）：非整数的 viewBox 缩放会把模块边缘糊成半像素，手机更难扫。
      $('addQr').innerHTML = qrSVG(M, (M.length + 8) * 4);
      $('addQr').hidden = false;
    } catch (e) {
      // shortcut: 编码器到 v9（230 字节）为止；更长只可能是部署侧塞了超长 nonce，
      // 那时退回只显示链接。降级必须说出来 —— 静默不显示二维码会被当成 bug 反复报。
      $('addQr').innerHTML = '<span class="note">链接过长，无法生成二维码，请用下方「复制链接」或「在浏览器打开」</span>';
      $('addQr').hidden = false;
    }
    $('addPick').hidden = true; // 选域锁定（会话已按该域发起）
    $('addLoad').hidden = true; $('addReady').hidden = false;
    $('addRoute').hidden = false;
    $('addRoute').textContent = '本次登录出口：' + (r.proxy || '直连');
    $('btnStartLogin').hidden = true;
    $('btnCopyUrl').hidden = false; $('btnOpenUrl').hidden = false;
    pollFails = 0;
  loginTimer = setInterval(pollLogin, 3000);
  }).catch(e => {
    $('addLoad').hidden = true;
    $('btnStartLogin').disabled = false;
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  });
}
function stopPoll() { if (loginTimer) { clearInterval(loginTimer); loginTimer = null; } }
// pollFails 连续查询失败计数：网络抖动不该让用户以为「重新登录没用」。OAuth 可能已经在
// 浏览器侧完成，只是这次没收到结果——停掉轮询账号就永远不入池。
let pollFails = 0;
const POLL_MAX_FAILS = 20;
async function pollLogin() {
  if (!loginState) return;
  try {
    const r = await api('login/poll?state=' + encodeURIComponent(loginState));
    pollFails = 0;
    if (r.fatal) {
      // 上游许可类终态（席位满 / 许可证过期 / 试用到期）：重试无意义，直接把上游
      // 原话给用户（官方 SignLicenseError 行为）。
      stopPoll();
      $('addReady').hidden = true;
      $('addErr').hidden = false;
      $('addErr').textContent = r.message || '登录被上游拒绝';
      return;
    }
    if (r.done) {
      stopPoll();
      $('addReady').hidden = true;
      $('addDone').hidden = false;
      const warn = r.balance_error ? '；但余额校验失败：' + r.balance_error + '（若持续 401，请在浏览器退出腾讯账号后重登）' : '';
      const via = r.proxy ? ' · 出口 ' + r.proxy : '';
      $('addDone').textContent = '已添加 ' + remarkText(r.uid, r.nickname || r.uid) + (r.realm === 'global' ? '（国际版）' : '') + (r.credits >= 0 ? ' · 积分 ' + r.credits + (r.credits_total > 0 ? '/' + r.credits_total : '') : '') + via + '，账号已载入池中' + warn;
      invalidatePackages(); // 凭据换新：缓存里的旧 401 行必须作废
      setTimeout(() => { closeAdd(); loadOverview(true); }, 1600);
    }
    // 浏览器侧一旦显示「登录失败」，这边只会一直 pending 到 15 分钟 TTL，用户盯着
    // 「等待中」不知道要不要重来。90s 后给一次可操作提示，别让他空等。
    if (!r.done && loginStartAt && Date.now() - loginStartAt > 90000 && $('addErr').hidden) {
      $('addErr').hidden = false;
      $('addErr').textContent = '仍在等待浏览器完成登录。若浏览器已显示「登录失败」，请关闭本窗口重新获取授权链接（链接 15 分钟内有效）。';
    }
  } catch (e) {
    if (e.status === 404 || e.status === 410) {
      stopPoll();
      $('addReady').hidden = true;
      $('addErr').hidden = false;
      $('addErr').textContent = '登录会话已过期，请关闭后重新添加';
      return;
    }
    pollFails++;
    if (pollFails >= POLL_MAX_FAILS) {
      stopPoll();
      $('addReady').hidden = true;
      $('addErr').hidden = false;
      $('addErr').textContent = '连续 ' + POLL_MAX_FAILS + ' 次查询失败，已停止轮询：' + e.message + '（授权可能已完成，可关闭后重新添加）';
      return;
    }
    $('addErr').hidden = false;
    $('addErr').textContent = '网络中断，自动重试中（' + pollFails + '/' + POLL_MAX_FAILS + '）：' + e.message;
  }
}
function closeAdd() {
  stopPoll(); loginState = null; $('addVeil').classList.remove('on');
  // 导入预览态一并清掉：关掉弹窗再打开时不该还挂着上一次的文件和「确认导入」。
  importPending = null;
  $('importPreview').hidden = true;
  $('importPreview').innerHTML = '';
  $('btnImportCommit').hidden = true;
  $('importDone').hidden = true;
  $('importErr').hidden = true;
  $('importFile').value = '';
}
$('btnCloseAdd').onclick = closeAdd;
$('btnStartLogin').onclick = startAddLogin;

$('btnAddApiKey').onclick = async () => {
  const token = ($('apiKeyInput').value || '').trim();
  $('apiKeyDone').hidden = true; $('apiKeyErr').hidden = true;
  if (!token) { $('apiKeyErr').hidden = false; $('apiKeyErr').textContent = '请填写 API Key'; return; }
  const btn = $('btnAddApiKey');
  btn.disabled = true;
  try {
    const r = await api('accounts/add_apikey', {
      method: 'POST',
      body: JSON.stringify({
        access_token: token,
        nickname: ($('apiKeyNickname').value || '').trim(),
        uid: ($('apiKeyUid').value || '').trim(),
      }),
    });
    $('apiKeyDone').hidden = false;
    $('apiKeyDone').textContent = '已添加 ' + remarkText(r.uid, r.nickname || r.uid) + '（API Key 账号），账号已载入池中';
    $('apiKeyInput').value = '';
    setTimeout(() => { closeAdd(); loadOverview(true); }, 1600);
  } catch (e) {
    $('apiKeyErr').hidden = false;
    $('apiKeyErr').textContent = '添加失败：' + e.message;
  } finally { btn.disabled = false; }
};
$('btnOpenUrl').onclick = () => open($('addUrl').textContent, '_blank');
$('btnCopyUrl').onclick = () => navigator.clipboard.writeText($('addUrl').textContent)
  .then(() => toast('链接已复制', 'ok'), () => toast('复制失败，请手动选择复制', 'err'));
$('importFile').onchange = async () => {
  const files = Array.from($('importFile').files || []);
  $('importDone').hidden = true; $('importErr').hidden = true;
  importPending = null;
  $('importPreview').hidden = true;
  $('btnImportCommit').hidden = true;
  if (!files.length) return;
  // 导入是不可逆动作（覆盖已有凭据前还要过上游校验），所以分两步：选中文件后先
  // 发一次 dryRun 预览——服务端只做解析、必填、uid 合法性与批内去重，不落盘、
  // 不发上游请求；点「确认导入」才真正写入。
  //
  // 多文件在服务端是整体事务：任一文件不是合法 JSON 或没有任何账号就整体 400，
  // 不做「先把前面那部分导进去」。顺序即选择顺序（先选的优先）。
  importPending = { files, ready: false };
  const label = files.length > 1 ? files.length + ' 个文件' : files[0].name;
  $('importPreview').hidden = false;
  $('importPreview').innerHTML = '<div class="hint">正在校验 ' + esc(label) + '…</div>';
  try {
    const d = await postImport(true);
    importPending.result = d;
    importPending.ready = true;
    renderImportPreview(label, d);
    $('btnImportCommit').hidden = false;
  } catch (e) {
    importPending = null;
    $('importPreview').innerHTML = '<div class="hint" style="color:var(--warn)">校验失败，未导入任何账号：' + esc(e.message) + '</div>';
    $('btnImportCommit').hidden = true;
  }
};
$('btnImportCommit').onclick = async () => {
  if (!importPending || !importPending.ready) return;
  const btn = $('btnImportCommit');
  btn.disabled = true;
  const label = importPending.files.length > 1 ? importPending.files.length + ' 个文件' : importPending.files[0].name;
  try {
    const d = await postImport(false);
    $('importPreview').hidden = true;
    $('importDone').hidden = false;
    $('importDone').textContent = '导入完成（' + label + '）：新增 ' + (d.creates || 0)
      + ' 个，覆盖 ' + (d.overwrites || 0) + ' 个'
      + (d.skipped ? '，跳过 ' + d.skipped + ' 个' : '')
      + (d.warnings && d.warnings.length ? '；其中 ' + d.warnings.length + ' 个凭据落盘失败（新令牌只在内存里，请检查凭证目录后重新导入）' : '');
    if (d.errors && d.errors.length) console.warn('import errors:', d.errors);
    importPending = null;
    $('btnImportCommit').hidden = true;
    invalidatePackages();
    loadOverview(true);
  } catch (e) {
    $('importErr').hidden = false;
    $('importErr').textContent = '导入失败：' + e.message;
    btn.disabled = false;
  }
  $('importFile').value = '';
};

// 预览区：先给一句人话结论（新增/覆盖/跳过），再列具体条目问题。
// 跳过项只列前 20 条——几百条的清单塞进弹窗只会把「结论」顶出视野。
function renderImportPreview(label, d) {
  const bits = ['新增 ' + (d.creates || 0) + ' 个', '覆盖 ' + (d.overwrites || 0) + ' 个'];
  if (d.skipped) bits.push('跳过 ' + d.skipped + ' 个');
  let html = '<div class="hint"><b>' + esc(label) + '</b> · 共 ' + (d.total || 0) + ' 条：' + bits.join('，') + '</div>';
  if (d.overwrites) {
    html += '<div class="hint" style="font-size:12px">覆盖项会先用 refresh 向上游求证新凭据可用，通过才写盘；不通过则保留原有凭据。</div>';
  }
  const errs = d.errors || [];
  if (errs.length) {
    const shown = errs.slice(0, 20);
    html += '<div class="hint" style="font-size:12px;margin-top:4px;color:var(--ink-3)">跳过明细'
      + (errs.length > shown.length ? '（前 ' + shown.length + ' 条，共 ' + errs.length + ' 条）' : '')
      + '：</div><div style="max-height:120px;overflow:auto;font-size:12px;color:var(--ink-2)">'
      + shown.map(e => '<div>' + esc(e) + '</div>').join('') + '</div>';
  }
  if (!d.imported) {
    html += '<div class="hint" style="color:var(--warn)">没有可导入的账号。</div>';
  }
  $('importPreview').innerHTML = html;
}

// 导入请求：多文件按选择顺序塞进同一个 multipart，服务端逐份解码后合并。
function postImport(dryRun) {
  const fd = new FormData();
  for (const f of importPending.files) fd.append('file', f, f.name);
  if (dryRun) fd.append('dryRun', 'true');
  const h = {};
  const k = localStorage.getItem(LS_KEY);
  if (k) h['Authorization'] = 'Bearer ' + k;
  return fetch('api/import/cockpit', { method: 'POST', body: fd, headers: h })
    .then(async r => {
      const d = await r.json().catch(() => ({}));
      if (!r.ok) throw new Error(d.error || ('HTTP ' + r.status));
      return d;
    });
}

/* ── 顶部动作 ─────────────────────────────────────────────────────── */
$('btnAdd').onclick = openAdd;
$('btnRefresh').onclick = async () => {
  if (view === 'proxies') { await loadProxies(); return; }
  const b = $('btnRefresh');
  b.disabled = true; b.title = '刷新中…';
  try {
    await api('balance_all', { method: 'POST' });
    await loadOverview(true);
    toast('余额已从上游刷新', 'ok');
  } catch (e) { toast('刷新失败：' + e.message, 'err'); await loadOverview(true); }
  finally { b.disabled = false; b.title = '刷新'; }
  if (view === 'logs') loadLogs();
};

/* ── 轮询 ─────────────────────────────────────────────────────────── */
// 页面隐藏时暂停轮询（perf）：浏览器把标签页切到后台时，本页仍然每 5 秒打一轮
// 接口 + 重建整张表——用户看不到，却照付网络、CPU 与内存代价。visibilitychange
// 事件在切后台/回前台时触发，这里据此停表与补一次刷新（回前台时数据是旧的，
// 立即补拉一次比空等一个周期更快）。
//
// 代价：无人看时面板数据不更新。这与「自动刷新」的本意不冲突——自动刷新是给
// 「盯着看」的人用的；真需要无人值守的数据，看服务端 /status 与排程日志。
let pageHidden = document.visibilityState === 'hidden';
// pollIntervalMs 自动刷新间隔：缺省 5000ms。服务端 /panel/api/overview 会透出
// config 的 panel.poll_interval_sec（0 = 缺省，负数 = 关闭自动刷新）——首轮
// overview 回来后据此重建定时器。账号多或只把面板当监控用时，调大间隔能显著
// 降低浏览器与服务端负担。
let pollIntervalMs = 5000;
let pollAutoRefresh = true;
document.addEventListener('visibilitychange', () => {
  const nowHidden = document.visibilityState === 'hidden';
  if (nowHidden === pageHidden) return;
  pageHidden = nowHidden;
  if (pageHidden) {
    if (refTimer) { clearInterval(refTimer); refTimer = null; }
    return;
  }
  // 回前台：立刻补拉一次当前视图（不等下一个 tick）。
  refreshVisible();
  startPolling();
});

function refreshVisible() {
  if (pageHidden) return;   // 后台不刷（见上）
  if (view === 'accounts') {
    loadOverview(true);
  }
  else if (view === 'logs') { loadOverview(true); loadLogs(); }
  else if (view === 'proxies') loadProxies(true);
  else if (view === 'taskscenter') { loadOverview(true); reattachQueueView(); }
  // 模型限流映射页的数字是实时额度，同样只在它可见时刷；quiet=true 保住上一屏。
  else if (view === 'modellimits') { loadOverview(true); loadModelLimits(true); }
  // 模型规则页也要刷 overview（到期列吃账户快照，自动档靠这轮刷新触发）。
  else if (view === 'modelrules') { loadOverview(true); }
}
// startPolling（重）建轮询定时器。间隔取 pollIntervalMs（服务端配置可调）；
// pollAutoRefresh=false（配置为负）时不开表——只在用户手动操作时更新。
function startPolling() {
  if (refTimer) { clearInterval(refTimer); refTimer = null; }
  if (pageHidden || !pollAutoRefresh) return;
  refTimer = setInterval(refreshVisible, pollIntervalMs);
}
function start() {
  loadOverview(true);
  startPolling();
}
start();

/* ── 积分任务 ─────────────────────────────────────────────────────── */
let taskUID = null, taskCapabilities = { accept: false, claim: false, automate: false };
let taskJobTimer = null, taskJobPolling = null, taskJobID = null, taskJobGeneration = 0;
// taskAutoTimer 账号任务弹窗的静默刷新定时器（30s），关闭弹窗即停。
let taskAutoTimer = null;
let taskJobsLoading = false;

// 服务端状态与界面反馈共用的纯函数，避免把已提交/失败当成已完成。
/* 签到四态文案（checkin_state 由后端按回执判定，见 upstream.CheckinState）：
   checked = 本次真签到、上游发了积分；already = 今天早就签过、一个积分都没发；
   pending = 上游还在处理；failed = 上游拒签。
   关键：already 和 checked 的事实不同。以前只凭 checkin_done 一律显示「签到已完成」
   （绿色），重复点按钮看起来像能无限刷积分——同类项目 hub#875 在生产 1288 条签到
   记录里就踩了同一个坑（250 条幂等拒绝被报成「签到成功 (+100积分)」）。
   积分数字只取上游这次真实带回的 checkin_credit，取不到就不显示，绝不硬编码。 */
function checkinResultNote(r) {
  if (r.skipped) return { message: r.skip_reason || '该账号不适用签到', severity: '' };
  const balance = r.credits != null ? '，当前积分 ' + r.credits + (r.credits_total > 0 ? '/' + r.credits_total : '') : '';
  const state = r.checkin_state || (r.checkin_done ? 'checked' : 'failed');
  if (state === 'skipped') return { message: r.checkin_message || r.skip_reason || '该账号不适用签到', severity: '' };
  if (state === 'already') return { message: '今天已签到，无需重复，上游不会再发积分' + balance, severity: '' };
  if (state === 'pending') return { message: '签到未完成：上游还在处理，稍后重试' + balance, severity: 'warn' };
  if (state !== 'checked') return { message: '签到未完成：' + (r.checkin_message || '请稍后重试') + balance, severity: 'err' };
  const gain = typeof r.checkin_credit === 'number' ? '，+' + r.checkin_credit + ' 积分' : '';
  if (r.balance_error) return { message: '签到成功' + gain + '；余额刷新失败：' + r.balance_error, severity: 'err' };
  return { message: '签到成功' + gain + balance, severity: 'ok' };
}
// 批量签到里一个号的归类：只有本次真签到才算 ok；今天已签过 / 不适用签到（国际区、企业版、API Key）
// 各自单独计数，处理中（pending）与失败都不算成功。
function checkinBatchResult(r) {
  const n = checkinResultNote(r);
  const state = r.skipped ? 'skipped' : (r.checkin_state || (r.checkin_done ? 'checked' : 'failed'));
  return { ok: state === 'checked', already: state === 'already', skipped: state === 'skipped', text: n.message };
}

function taskOutcomeStatus(item) {
  if (item.claim_error) return 'claim_pending';
  return item.status || (item.claimed ? 'done' : item.skipped ? 'skipped' : 'awaiting_progress');
}

function taskResultSummary(results) {
  const counts = { done: 0, skipped: 0, error: 0, awaiting_progress: 0, claim_pending: 0, accepted: 0 };
  for (const item of results || []) {
    const state = taskOutcomeStatus(item);
    if (Object.prototype.hasOwnProperty.call(counts, state)) counts[state]++;
    else counts.error++;
  }
  const parts = ['已完成 ' + counts.done + ' 项'];
  if (counts.accepted) parts.push('报名已提交 ' + counts.accepted + ' 批');
  if (counts.awaiting_progress) parts.push('等待计分 ' + counts.awaiting_progress + ' 项');
  if (counts.claim_pending) parts.push('领奖待重试 ' + counts.claim_pending + ' 项');
  if (counts.skipped) parts.push('跳过 ' + counts.skipped + ' 项');
  if (counts.error) parts.push('失败 ' + counts.error + ' 项');
  return { message: parts.join('，'), severity: counts.error || counts.claim_pending ? 'err' : counts.awaiting_progress || counts.skipped || !counts.done ? '' : 'ok' };
}

function taskRowPresentation(t, caps) {
  const code = t.task_code || t.code || '';
  const cur = t.current ?? 0, tgt = t.target ?? 0;
  const progress = t.progress_known === false ? '未提供' : tgt ? cur + ' / ' + tgt : cur > 0 ? String(cur) : '—';
  const rewards = [];
  if (t.credit) rewards.push('+' + t.credit + ' 分');
  if (t.energy) rewards.push('+' + t.energy + ' 能');
  if (t.reward_buddy) rewards.push('Buddy');
  const reward = t.reward_known === false ? '未提供' : rewards.join(' ') || '—';
  const state = t.claimed ? '已领取' : t.claimable ? '可领取' : t.locked ? '未解锁'
    : t.accept_status === 'accepted' ? '进行中' : t.status === 'completed' || t.status === 'complete' ? '已完成'
    : t.status === 'available' ? '可在客户端完成' : '未接受';
  // first_buddy 特例（与后端一致）：进度满≠可领，按钮仍走"一键完成"动作链。
  const action = !code || t.claimed || t.locked ? '' : t.claimable && caps.claim && code !== 'first_buddy' ? 'claim'
    : caps.automate && AUTO_TASKS[code] ? 'auto' : t.accept_status !== 'accepted' && caps.accept ? 'accept' : '';
  return { code, progress, reward, state, action };
}

// 可自动完成的任务（与后端 autoActions 表一致）：判据为行为事件、可经网关复现。
// 其余任务需在官方客户端内交互，面板只展示指引（行 title 提示）。
// 注意：任务 code 可能含点号，键一律加引号，否则会被解析成属性访问 + 数字字面量。
const AUTO_TASKS = {
  'chat_5': '上报 5 条对话活跃事件（自动补足差额）',
  'first_buddy': '上报解锁 → 同意协议 → 领取第一只 Buddy',
  'RichMeow_Chat': '桌面指纹事件链上报（已验证可点亮）',
  'Buddy_App': '上报「进入 Buddy 应用」事件链（已验证可点亮）',
  'automation_1': '上报「定时任务创建」事件（已验证可点亮）',
  'Library_read': '上报「读资料库介绍」事件（已验证可点亮）',
  'template_5': '上报「使用模板创建任务」事件组 ×5（三账号实测点亮）',
  'playbook_prompt': '上报「灵感案例做同款发送 Prompt」事件组（三账号实测点亮）',
  'expert_5': '真实专家召唤+使用链 ×5（专家市场+真实 chat，三账号实测点亮）',
  'Expert_team_use_3': '真实专家团召唤+使用链 ×3（三账号实测点亮）',
  'Hp_Appearance': '设置主题 API + 皮肤生效事件（两账号实测点亮）',
  'Expert_lighthouse': '真实轻量云专家召唤+使用链（真实对话 requestId，两账号实测点亮）',
  'WorkBuddy_Valorant': '真实「无畏契约拼豆专家」召唤+使用链（真实对话 requestId，截止 11-15）',
  'expert_use_maidehao': '「中国电商运营专家」召唤+使用链（专家页搜索口径，截止 11-20，+50 分）',
  'expert_use_douyinyin': '「抖音策略师」召唤+使用链（专家页搜索口径，截止 11-20，+50 分）',
  'expert_use_shangjia_xuanchuan': '「商家宣传页与海报设计师」召唤+使用链（专家页搜索口径，截止 11-20，+50 分）',
  'expert_use_bowangwang': '「直播电商教练」召唤+使用链（专家页搜索口径，截止 11-20，+50 分）',
  'skill_1': '真实对话 + skill_info 技能加载事件（实测点亮）',
  'Sequential_Tasks_1': '小程序首对话（小程序口径）：accept → mini 对话上报 → 领奖（+100c+5e）',
  'Sequential_Tasks_2': '小程序选专家对话（小程序口径）：市场专家 id → accept → expert_actual_use 上报 → 领奖（+200c+5e）',
  'Sequential_Tasks_3': '小程序五次对话（小程序口径）：accept → mini 对话上报 ×5（自动补差额）→ 领奖（+300c+5e）',
  'Sequential_Tasks_4': '小程序定时任务（预留，每日零点解锁一环）：accept → 定时任务创建事件 → 领奖（判据待解锁验证）',
  'Sequential_Tasks_5': '小程序使用 GLM5.2（预留）：accept → 带模型字段的 mini 对话上报 → 领奖（判据待解锁验证）',
  'Sequential_Tasks_6': '小程序十次对话（预留）：accept → mini 对话上报 ×target（自动补差额）→ 领奖',
  'Sequential_Tasks_7': '体验灵感功能（预留，疑 PC 口径）：accept → 灵感事件组（PC+mp 双形态）→ 领奖（判据待解锁验证）'
};

function openTasks(uid) {
  taskJobGeneration++;
  if (taskJobTimer) clearInterval(taskJobTimer);
  taskJobTimer = null;
  taskJobID = null;
  taskUID = uid;
  taskCapabilities = { accept: false, claim: false, automate: false };
  $('btnTaskAcceptAll').hidden = true;
  $('btnTaskAutoAll').hidden = true;
  $('taskNote').hidden = true;
  $('taskJobView').hidden = true;
  $('btnTaskAutoAll').disabled = false;
  $('btnTaskAutoAll').textContent = '后台完成可自动任务';
  {
    const a = ((overviewData && overviewData.accounts) || []).find(s => s.uid === uid);
    $('taskWho').textContent = remarkText(uid, (a && a.nickname) || uid.slice(0, 16));
  }
  $('taskVeil').classList.add('on');
  $('btnTaskReload').hidden = false;
  loadTasks();
  loadAccountTaskJob(uid);
  // 弹窗开着期间定时静默刷新：上游任务进度是分钟级聚合，30 秒一轮足够跟上，
  // 又不会让用户为了看到变化去点「重新加载」。
  if (taskAutoTimer) clearInterval(taskAutoTimer);
  // 标签页在后台不刷：弹窗忘了关时，国内版账号每轮是两次上游读（默认 + 小程序口径），国际版一次。
  // typeof 守卫：前端测试在没有 document 的沙箱里求值这一段。
  taskAutoTimer = setInterval(() => {
    if (taskUID === uid && !(typeof document !== 'undefined' && document.hidden)) loadTasks(true);
  }, 30000);
}
function closeTasks() {
  taskJobGeneration++;
  if (taskAutoTimer) clearInterval(taskAutoTimer);
  taskAutoTimer = null;
  $('taskVeil').classList.remove('on'); taskUID = null; taskJobID = null;
  if (taskJobTimer) clearInterval(taskJobTimer);
  taskJobTimer = null;
}
$('btnCloseTask').onclick = closeTasks;
$('btnTaskReload').onclick = () => { loadTasks(); if (taskUID) loadAccountTaskJob(taskUID); };

// 全部接受：把该账号未接受的任务一次性报名（幂等，跳过已接受/已领取）。
$('btnTaskAcceptAll').onclick = async () => {
  if (!taskUID) return;
  const btn = $('btnTaskAcceptAll');
  btn.disabled = true; btn.textContent = '接受中…';
  try {
    const r = await api('accounts/' + encodeURIComponent(taskUID) + '/tasks/accept_all', { method: 'POST' });
    const n = r.accepted || 0;
    if (r.failed && r.failed.length) {
      toast(`已接受 ${n} 个，${r.failed.length} 个被上游拒绝（可重试）`, 'err');
    } else {
      toast(n ? `已接受 ${n} 个任务` : (r.message || '所有任务均已接受'), 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '全部接受'; loadTasks(); }
};

// 后台执行：请求仅启动任务，页面轮询进度；关闭弹窗不影响服务端执行。
$('btnTaskAutoAll').onclick = async () => {
  if (!taskUID || !taskCapabilities.automate) return;
  const uid = taskUID;
  const btn = $('btnTaskAutoAll');
  btn.disabled = true; btn.textContent = '启动中…';
  try {
    const r = await api('accounts/' + encodeURIComponent(uid) + '/tasks/auto_all', { method: 'POST' });
    toast(r.started ? '后台任务已启动，关闭页面后仍会继续执行' : '该账号已有后台任务，已恢复进度显示', 'ok');
    if (taskUID === uid) { taskJobGeneration++; renderAccountTaskJob(r.job); startAccountTaskJobPolling(uid); }
    if (view === 'taskscenter') loadTaskJobs();
  } catch (e) {
    toast(e.message, 'err');
    if (taskUID === uid) { btn.disabled = false; btn.textContent = '后台完成可自动任务'; }
  }
};

function taskJobPresentation(job) {
  const active = ['pending', 'running'].includes(job.status);
  const labels = { pending: '排队中', running: '执行中', finished: '已结束', interrupted: '已中断', error: '执行失败' };
  const trigger = { new_account: '新增账号', daily: '每日定时', manual: '手动启动', resume: '重启续跑' }[job.trigger] || job.trigger || '';
  const progress = '处理 ' + (job.completed || 0) + ' / ' + (job.total || 0) + ' 项';
  const summary = taskResultSummary(job.results || []);
  const current = active && job.current_task ? '正在处理：' + job.current_task : '';
  return { active, trigger, progress, label: labels[job.status] || job.status,
    message: [labels[job.status] || job.status, progress, current, job.error || job.message, summary.message].filter(Boolean).join(' · '),
    severity: job.status === 'error' || job.status === 'interrupted' ? 'err' : summary.severity };
}

function taskJobRows(job) {
  return (job.results || []).map(item => qrowHTML({ code: item.task_code || '', title: item.title, desc: item.desc,
    status: taskOutcomeStatus(item), message: item.message || item.claim_error,
    prog: item.progress_after || item.progress_before || '' })).join('');
}

function renderAccountTaskJob(job) {
  $('taskJobView').hidden = !job;
  if (!job) return;
  taskJobID = job.id;
  const info = taskJobPresentation(job);
  $('taskJobState').className = 'state ' + info.severity;
  $('taskJobState').textContent = info.message;
  $('taskJobResults').innerHTML = taskJobRows(job) || '<div class="hint">等待后台任务开始处理</div>';
  $('btnTaskAutoAll').disabled = info.active;
  $('btnTaskAutoAll').textContent = info.active ? '后台执行中…' : '后台完成可自动任务';
}

async function loadAccountTaskJob(uid) {
  if (taskJobPolling === uid) return;
  taskJobPolling = uid;
  const generation = taskJobGeneration;
  try {
    const d = await api('accounts/' + encodeURIComponent(uid) + '/tasks/job');
    if (taskUID !== uid || taskJobGeneration !== generation) return;
    const previous = taskJobID;
    renderAccountTaskJob(d.job);
    if (d.job && taskJobPresentation(d.job).active) startAccountTaskJobPolling(uid);
    else {
      if (taskJobTimer) clearInterval(taskJobTimer);
      taskJobTimer = null;
      if (previous && d.job && previous === d.job.id) loadTasks();
    }
  } catch (e) {
    if (taskUID === uid && taskJobGeneration === generation) { $('taskJobView').hidden = false; $('taskJobState').className = 'state err'; $('taskJobState').textContent = '后台进度查询失败：' + e.message; }
  } finally {
    if (taskJobPolling === uid) taskJobPolling = null;
    if (taskUID && (taskUID !== uid || taskJobGeneration !== generation) && !taskJobTimer) loadAccountTaskJob(taskUID);
  }
}

function startAccountTaskJobPolling(uid) {
  if (taskJobTimer) clearInterval(taskJobTimer);
  taskJobTimer = setInterval(() => { if (taskUID === uid) loadAccountTaskJob(uid); }, 3000);
}

/* 任务中心：一张卡、一个列表，来源两处——常驻的「后台自动任务」(tasks/jobs) 与
   一次性的「待办扫描/队列」(tasks/scan_all、tasks/queue)。两者都是"某账号的任务
   进展"，行形态也一致（同走 qrowHTML），因此不各渲染一块，而是共用 renderQueue。
   taskCenterOwner 决定列表当前显示谁：queue=扫描结果或本页启动的队列（实时优先），
   jobs=后台自动任务（默认；点「刷新进度」也回到它）。 */
let taskCenterOwner = 'jobs';
async function loadTaskJobs() {
  // go() 顶层调用也会进入此函数，首次 await 前不读取后声明的状态。
  await Promise.resolve();
  if (taskJobsLoading) return;
  taskJobsLoading = true;
  try {
    const d = await api('tasks/jobs');
    const jobs = d.jobs || [];
    $('taskJobsNote').hidden = !!jobs.length && d.auto_enabled !== false;
    $('taskJobsNote').textContent = d.auto_enabled === false ? '自动成长任务已关闭，可在账号任务中手动启动后台执行。' : '新增国区账号后自动执行，每日按成长任务排程继续推进；可在账号任务中手动启动。';
    if (taskCenterOwner !== 'jobs') return; // 队列/扫描结果正占着列表
    const groups = groupsFromJobs(jobs);
    renderQueue(groups, null, jobs.length ? '后台任务还没有结果' : '还没有后台任务记录',
      jobs.length ? '任务刚开始执行，结果出来后会显示在这里。' : '新增国区账号后自动执行；也可以在上面扫描待办并执行。');
  } catch (e) {
    if (taskCenterOwner === 'jobs') renderQueue([], null, '后台任务查询失败', e.message);
  } finally { taskJobsLoading = false; }
}
// 后台任务 → 与扫描/队列同形的分组（共用 qrowHTML 渲染）
function groupsFromJobs(jobs) {
  return jobs.map(job => {
    const info = taskJobPresentation(job);
    return {
      uid: job.uid, nick: job.nickname,
      cnt: info.trigger + ' · ' + info.label + (info.progress ? ' · ' + info.progress : ''),
      tip: info.message, // 明细挂 title（原「后台自动任务」卡的状态行）
      rows: (job.results || []).map(item => ({
        kind: 'job', code: item.task_code || '', title: item.title, desc: item.desc,
        status: taskOutcomeStatus(item), message: item.message || item.claim_error,
        prog: item.progress_after || item.progress_before || '',
      })),
    };
  }).filter(g => g.rows.length);
}
$('btnTaskJobsReload').onclick = () => { taskCenterOwner = 'jobs'; loadTaskJobs(); };

/* ── 实时任务 ─────────────────────────────────────────────────────────
   数据源：GET /panel/api/tasks/live（后端按 TTL 缓存，一行一个账号；只有还有事可做的号才带任务表）。
   为什么要这块：既有的「后台任务」只在作业跑过之后才有内容，「扫描待办」要手动点，
   两者都得有人先动一下，看板永远滞后。这里进页面就自动拉、按间隔自动刷。

   轮询只在「本页可见 + 浏览器在前台」时跑：切走就停，避免后台标签页把上游当靶子练。
   启动只由 go() 在进入本页时调一次（reattachQueueView 会被 5s 全局轮询反复调用）。 */
// 一轮 = 每个启用账号一次上游 GET：默认 2 分钟，可选档位都不低于后端缓存 TTL（1 分钟），
// 再密只是读缓存。
const LIVE_EVERY_CHOICES = [0, 60, 120, 300];
let liveTimer = null, liveEvery = 120, liveLoading = false, liveRetry = null, liveLastKey = '';
function liveTaskRow(t) {
  // 返回行对象，由 renderLiveTasks 统一交给 qrowHTML 渲染一次（返回 HTML 会被渲染两次）。
  // 上游 Task：claimed / claimable 是本地推算，status 是上游原文
  const st = t.claimed ? 'done' : t.claimable ? 'claim_pending' : (t.locked ? 'skipped' : 'scan');
  const prog = (t.progress_known && t.target > 0) ? (t.current + '/' + t.target) : '';
  const gain = (t.credit ? '+' + t.credit + 'c' : '') + (t.energy ? ' +' + t.energy + 'e' : '');
  return {
    code: t.task_code,
    title: t.title,
    desc: t.task_desc || t.description,
    status: st,
    prog: prog,
    message: [t.task_desc || t.description, gain.trim()].filter(Boolean).join(' · '),
  };
}
function renderLiveTasks(d) {
  const list = $('liveList'), empty = $('liveEmpty'), note = $('liveNote');
  const accts = (d && d.accounts) || [];
  // 数据没变就不重画：账号多时一轮是几百个分组，每个间隔重建一遍 DOM 纯属浪费，
  // 还会冲掉用户正在选中的文字。age_sec / cached 每次都变，不进比较。
  const key = JSON.stringify(accts);
  note.hidden = true; // 上一轮失败的提示在恢复后要收起，包括「数据没变」的早退分支
  if (key === liveLastKey && list.innerHTML) {
    $('liveSummary').textContent = liveSummary(accts, d);
    return;
  }
  liveLastKey = key;
  const groups = accts.filter(a => (a.tasks || []).length || a.error).map(a => ({
    uid: a.uid,
    nick: a.nickname || String(a.uid).slice(0, 8),
    cnt: a.error ? '查询失败' : ((a.pending || 0) + ' 待办 · ' + (a.claimable || 0) + ' 可领 · ' + (a.claimed || 0) + ' 已领'),
    tip: a.error || '',
    rows: a.error
      ? [{ code: '(账号)', title: remarkText(a.uid, a.nickname || String(a.uid).slice(0, 8)), status: 'error', message: a.error }]
      : (a.tasks || []).map(liveTaskRow),
  }));
  if (!groups.length) {
    list.innerHTML = ''; empty.style.display = '';
    // 有账号却没有分组 = 全部领完了（只有待办 / 可领 / 失败的号才带任务表或错误）
    empty.querySelector('.t').textContent = accts.length ? '任务都领完了' : (d && d.refreshing) ? '首轮查询中' : '还没有数据';
    empty.querySelector('.d').textContent = accts.length ? '没有待办、可领或查询失败的账号。' : (d && d.refreshing) ? '账号多时首轮要一会儿，查完会自动显示。' : '点「立即刷新」拉一次。';
    $('liveSummary').textContent = liveSummary(accts, d);
    return;
  }
  empty.style.display = 'none';
  list.innerHTML = groups.map(g =>
    '<div class="qgroup" title="' + esc(g.tip) + '"><header><span class="nm">' + remarkName(g.uid, esc(g.nick || String(g.uid).slice(0, 8))) + '</span>' +
    '<span class="cnt">' + esc(g.cnt) + '</span><span class="grow"></span>' +
    '<button class="xs" data-live-uid="' + esc(g.uid) + '">打开任务</button></header>' +
    g.rows.map(qrowHTML).join('') + '</div>').join('');
  $('liveSummary').textContent = liveSummary(accts, d);
}
function liveSummary(accts, d) {
  if (!accts.length) return '';
  let pending = 0, claimable = 0;
  accts.forEach(a => { pending += a.pending || 0; claimable += a.claimable || 0; });
  return accts.length + ' 个账号 · ' + pending + ' 待办 · ' + claimable + ' 可领 · ' +
    ((d && d.age_sec) ? d.age_sec + ' 秒前' : '刚更新') + (d && d.refreshing ? ' · 更新中' : '');
}
async function loadLiveTasks(fresh) {
  if (liveLoading) return;
  liveLoading = true;
  const btn = $('btnLiveReload');
  if (btn) btn.disabled = true;
  if (liveRetry) { clearTimeout(liveRetry); liveRetry = null; }
  try {
    const d = await api('tasks/live' + (fresh ? '?fresh=1' : ''));
    renderLiveTasks(d);
    // 后台那一轮还没跑完（返回的是上一份快照，可能是空的）：几秒后再取一次，不等下一个
    // 轮询间隔，否则卡片总比数据慢一个间隔。这只是读服务端缓存，不产生上游请求；一轮结束
    // refreshing 变 false 就停。
    if (d && d.refreshing) {
      liveRetry = setTimeout(() => { liveRetry = null; if (liveVisible()) loadLiveTasks(false); }, 8000);
    }
  } catch (e) {
    const note = $('liveNote');
    note.hidden = false;
    note.className = 'state err';
    note.textContent = '实时任务查询失败：' + e.message;
  } finally {
    liveLoading = false;
    if (btn) btn.disabled = false;
  }
}
// liveVisible 本页在前台才轮询：切走视图、切到别的标签页都算不可见。
function liveVisible() { return view === 'taskscenter' && !(typeof document !== 'undefined' && document.hidden); }
function liveTasksTick() {
  if (!liveVisible()) return;
  loadLiveTasks(false);
}
let liveVisBound = false;
function startLiveTasks() {
  // 可见性监听只绑一次，且放在这里而不是模块顶层：前端测试会把这一段单独切到
  // 没有 document 的沙箱里求值，顶层绑定会直接 ReferenceError。
  if (!liveVisBound && typeof document !== 'undefined' && document.addEventListener) {
    document.addEventListener('visibilitychange', () => {
      if (!document.hidden && view === 'taskscenter') loadLiveTasks(false);
    });
    liveVisBound = true;
  }
  loadLiveTasks(false);
  if (liveTimer) clearInterval(liveTimer);
  liveTimer = null;
  if (liveEvery > 0) liveTimer = setInterval(liveTasksTick, liveEvery * 1000);
}
if ($('liveEvery')) {
  $('liveEvery').value = String(liveEvery);
  $('liveEvery').onchange = ev => {
    liveEvery = Number(ev.target.value) || 0;
    try { localStorage.setItem('wb2api.liveEvery', String(liveEvery)); } catch (e) { /* 隐私模式 */ }
    if (liveTimer) clearInterval(liveTimer);
    liveTimer = liveEvery > 0 ? setInterval(liveTasksTick, liveEvery * 1000) : null;
  };
  // typeof 守卫同上：前端测试会把这一段单独切出来在无 localStorage 的沙箱里求值。
  const savedRaw = typeof localStorage !== 'undefined' ? localStorage.getItem('wb2api.liveEvery') : null;
  if (savedRaw !== null && savedRaw !== '') {
    const saved = Number(savedRaw);
    if (LIVE_EVERY_CHOICES.includes(saved)) { liveEvery = saved; $('liveEvery').value = String(saved); }
  }
}
if ($('btnLiveReload')) $('btnLiveReload').onclick = () => loadLiveTasks(true);
if ($('liveList')) {
  $('liveList').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-live-uid]');
    if (b) openTasks(b.dataset.liveUid);
  });
}

async function loadTasks(silent) {
  if (!taskUID) return;
  const uid = taskUID;
  const st = $('taskState'), tb = $('taskTable');
  // silent = 定时静默刷新：不闪「查询中」、失败也不清空表格——轮询抖动不该把
  // 用户正在看的列表打空。
  if (!silent) {
    st.hidden = false;
    st.className = 'state';
    st.innerHTML = '<span class="dots">查询中</span>';
    tb.hidden = true;
  }
  try {
    const d = await api('accounts/' + encodeURIComponent(uid) + '/tasks');
    if (taskUID !== uid) return;
    taskCapabilities = d.capabilities || { accept: d.realm !== 'global', claim: d.realm !== 'global', automate: d.realm !== 'global' };
    $('btnTaskAcceptAll').hidden = !taskCapabilities.accept;
    $('btnTaskAutoAll').hidden = !taskCapabilities.automate;
    $('taskNote').textContent = d.message || (d.realm === 'global' ? '国际区任务当前仅支持查询，请在官方客户端完成。' : '');
    $('taskNote').hidden = !$('taskNote').textContent;
    const list = d.tasks || [];
    if (!list.length) {
      st.className = 'state';
      st.textContent = '该账号暂无任务';
      return;
    }
    // 有进度或可领取的排前面，已领取沉底——一眼看到"现在该做什么"。
    list.sort((a, b) => (a.claimed - b.claimed) || (b.claimable - a.claimable) || String(a.task_code).localeCompare(String(b.task_code)));
    $('taskBody').innerHTML = list.map(t => {
      // 进度/奖励/状态/动作统一走 taskRowPresentation（与后端任务结果口径一致）
      const row = taskRowPresentation(t, taskCapabilities);
      const badge = '<span class="tag ' + (t.claimed ? 'ok' : t.claimable ? 'warn' : 'mute') + '">' + esc(row.state) + '</span>';
      const acted = row.action ? '<button class="xs' + (row.action === 'accept' ? '' : ' primary') + '" data-t="' + row.action + '" data-c="' + esc(row.code) + '"' + (row.action === 'auto' && AUTO_TASKS[row.code] ? ' title="' + esc(AUTO_TASKS[row.code]) + '"' : '') + '>' + ({ claim: '领取', auto: '一键完成', accept: '接受' }[row.action]) + '</button>' : '';
      // 操作指引（description/task_desc）挂 title 提示：如何完成交给用户看
      const tip = [t.title, t.task_desc || t.description, t.jump_url ? '跳转：' + t.jump_url : ''].filter(Boolean).join('\n');
      return '<tr title="' + esc(tip) + '"><td class="mark" aria-hidden="true"><i></i></td>' +
        '<td class="who"><div class="nm">' + esc(t.title || row.code) + '</div><div class="id">' + esc(row.code) + (t.tag ? ' · ' + esc(t.tag) : '') + '</div></td>' +
        '<td class="num">' + esc(row.progress) + '</td>' +
        '<td class="num">' + esc(row.reward) + '</td>' +
        '<td>' + badge + '</td>' +
        '<td class="acts">' + acted + '</td></tr>';
    }).join('');
    st.hidden = true;
    tb.hidden = false;
  } catch (e) {
    if (taskUID !== uid) return;
    if (silent) return; // 静默刷新失败：保留上一份列表，别把界面打空
    taskCapabilities = { accept: false, claim: false, automate: false };
    $('btnTaskAcceptAll').hidden = true;
    $('btnTaskAutoAll').hidden = true;
    st.className = 'state err';
    st.textContent = e.message;
  }
}

$('taskBody').addEventListener('click', async ev => {
  const b = ev.target.closest('button[data-t]');
  if (!b || !taskUID) return;
  const kind = b.dataset.t, code = b.dataset.c;
  if (!code || !(kind === 'auto' ? taskCapabilities.automate : taskCapabilities[kind])) return;
  b.disabled = true;
  try {
    if (kind === 'auto') {
      // 一键完成：后端执行动作 → 回读进度 → 汇报（耗时可到分钟级，含真实对话）
      b.textContent = '执行中…';
      const r = await api('accounts/' + encodeURIComponent(taskUID) + '/tasks/auto', {
        method: 'POST', body: JSON.stringify({ task_code: code })
      });
      const status = taskOutcomeStatus(r);
      const severity = status === 'done' ? 'ok' : status === 'error' || status === 'claim_pending' ? 'err' : '';
      toast(r.message || taskResultSummary([r]).message, severity);
      loadOverview(true);
    } else {
      const path = 'accounts/' + encodeURIComponent(taskUID) + '/tasks/' + (kind === 'claim' ? 'claim' : 'accept');
      const body = kind === 'claim' ? { task_code: code } : { task_codes: [code] };
      await api(path, { method: 'POST', body: JSON.stringify(body) });
      toast(kind === 'claim' ? '已领取奖励' : '已接受任务', 'ok');
      if (kind === 'claim') loadOverview(true);
    }
  } catch (e) { toast(e.message, 'err'); }
  finally { loadTasks(); }
});

/* 成长任务队列。lastQueueSeq 记录本页启动过的队列代次：执行结束后的残留 items
   （running=false 但 seq 停在旧值）不再回写视图——否则扫描结果 3 秒后被上一轮
   队列状态覆盖。 */
let queueTimer = null, lastQueueSeq = 0;
const GROWTH_TITLES = {}; // code → 展示名（扫描时从任务列表带出）
$('btnSchoolVouchers').onclick = loadSchoolVouchers;
$('btnVcClose').onclick = () => $('vcVeil').classList.remove('on');
$('btnVcRefresh').onclick = loadSchoolVouchers;

$('btnScanAll').onclick = async () => {
  const b = $('btnScanAll');
  // 停掉队列轮询：显式扫描 = 切到待办视图。否则在途队列的下一 tick 会把扫描
  // 结果冲掉重渲染回队列视图（服务端执行不受影响，只是不再实时回写本视图）。
  if (queueTimer) { clearInterval(queueTimer); queueTimer = null; }
  taskCenterOwner = 'queue';
  b.disabled = true; b.textContent = '扫描中…';
  try {
    const d = await api('tasks/scan_all', { method: 'POST' });
    renderQueue(groupItems(d), null, '未发现可自动执行的待办', '当前扫描范围没有可自动执行的任务；跳过和扫描失败的账号会单独列出。');
  } catch (e) { toast(e.message, 'err'); }
  finally { b.disabled = false; b.textContent = '扫描待办'; }
};
$('btnRunQueue').onclick = async () => {
  const conc = Number($('qcConc').value) || 1;
  if (!confirm('扫描全部账号待办并排队执行（账号并发 ' + conc + '，账号内串行）。\n含真实对话的任务耗时较长，确认继续？')) return;
  const b = $('btnRunQueue');
  taskCenterOwner = 'queue';
  b.disabled = true; b.textContent = '启动中…';
  try {
    const r = await api('tasks/run_queue', { method: 'POST', body: JSON.stringify({ concurrency: conc }) });
    if (!r.started) {
      if (r.scan_accounts) renderQueue(groupItems({ accounts: r.scan_accounts }), null, '未启动任务队列', r.message || '没有可自动执行的待办');
      toast(r.message || '没有可自动执行的待办', r.scan_error_count ? 'err' : '');
      return;
    }
    lastQueueSeq = r.seq || 0;
    toast('队列已启动：' + r.total + ' 项（并发 ' + conc + '）', 'ok');
    startQueuePolling();
  } catch (e) { toast(e.message, 'err'); }
  finally { b.disabled = false; b.textContent = '执行全部待办'; }
};
// 扫描结果 → 分组条目（无执行状态）
function groupItems(d) {
  const groups = [];
  for (const a of (d.accounts || [])) {
    const rows = [];
    for (const t of (a.growth || [])) {
      GROWTH_TITLES[t.task_code] = t.title || t.task_code;
      rows.push({ kind: 'growth', code: t.task_code, prog: t.target ? t.current + '/' + t.target : '—', status: 'scan' });
    }
    if (a.growth_error) rows.push({ kind: 'account', code: '', title: '扫描失败', status: 'error', message: a.growth_error });
    if (a.skipped) rows.push({ kind: 'account', code: '', title: '已跳过', status: 'skipped', message: a.skip_reason || '该账号不适用当前自动任务' });
    if (rows.length) groups.push({ uid: a.uid, nick: a.nickname, rows });
  }
  return groups;
}
const ST_WORDS = { done: '完成', running: '执行中', error: '失败', skipped: '跳过', pending: '排队', scan: '待执行', awaiting_progress: '等待计分', claim_pending: '领奖待重试', accepted: '已接受' };
function taskProgressLabel(value) {
  const progress = String(value ?? '').trim();
  return /^\d+(?:\s*\/\s*\d+)?$/.test(progress) ? progress : '—';
}
// 展示名：上游短中文名 > 扫描缓存 > 本仓中文说明 > 代号兜底。
// 后台任务结果行只带 task_code/desc（实测 24 个码全无 title），不接 desc 就会
// 一路退回代号，与左边那列代号同名。
function qrowHTML(it) {
  const title = it.title || GROWTH_TITLES[it.code] || it.desc || it.code;
  const dotCls = it.status === 'scan' ? 'wait' : it.status === 'running' ? 'run' : it.status === 'error' ? 'err' : it.status === 'skipped' ? 'skip' : it.status === 'done' ? 'done' : 'wait';
  const stWord = it.status === 'scan' ? '待执行' : (ST_WORDS[it.status] || it.status);
  const progress = taskProgressLabel(it.prog);
  return '<div class="qrow" title="' + esc(it.message || '') + '">' +
    '<span class="code">' + esc(it.code) + '</span>' +
    '<span class="name"><span class="t">' + esc(title) + '</span></span>' +
    '<span class="prog" title="' + esc(progress) + '">' + esc(progress) + '</span>' +
    '<span class="st"><span class="qdot ' + dotCls + '"></span>' + stWord + '</span>' +
    '<span class="msg">' + esc(it.message || '') + '</span>' +
    '</div>';
}
/* 任务中心筛选：默认收起「已完成」与「该账号没有此任务」两类噪音行。
   开关只影响渲染，不重新打上游；状态存本机，下次打开沿用。 */
const LS_TC_HIDE_DONE = 'wb2api.tc.hideDone', LS_TC_HIDE_NA = 'wb2api.tc.hideNa';
let tcHideDone = localStorage.getItem(LS_TC_HIDE_DONE) !== '0';
let tcHideNa = localStorage.getItem(LS_TC_HIDE_NA) !== '0';
let tcLastRender = null; // 最近一次 renderQueue 的原始入参，供切换开关时原地重绘
const TC_NA_MESSAGE = '该账号没有此任务';
function tcRowHidden(row) {
  if (tcHideDone && row.status === 'done') return true;
  if (tcHideNa && String(row.message || '').trim() === TC_NA_MESSAGE) return true;
  return false;
}
function renderQueue(groups, progress, emptyTitle, emptyDesc) {
  tcLastRender = { groups, progress, emptyTitle, emptyDesc };
  const rawRows = groups.reduce((n, g) => n + g.rows.length, 0);
  groups = groups
    .map(g => Object.assign({}, g, { rows: g.rows.filter(row => !tcRowHidden(row)) }))
    .filter(g => g.rows.length);
  const hiddenRows = rawRows - groups.reduce((n, g) => n + g.rows.length, 0);
  const empty = $('tcEmpty'), list = $('qcList');
  if (!groups.length) {
    empty.style.display = '';
    if (rawRows) {
      empty.querySelector('.t').textContent = '当前筛选下没有任务';
      empty.querySelector('.d').textContent = '已隐藏 ' + rawRows + ' 行（已完成 / 该账号没有此任务），取消上方勾选即可查看。';
    } else {
      if (emptyTitle) empty.querySelector('.t').textContent = emptyTitle;
      if (emptyDesc) empty.querySelector('.d').textContent = emptyDesc;
    }
    list.innerHTML = '';
    $('qProg').hidden = true; $('tcSummary').textContent = '';
    return;
  }
  empty.style.display = 'none';
  let total = 0;
  list.innerHTML = groups.map(g => {
    total += g.rows.length;
    const tasks = g.rows.filter(row => row.kind !== 'account' && row.kind !== 'job').length;
    // cnt 给后台任务用（"每日定时 · 执行中"）；扫描/队列按任务项数自己算
    const cnt = g.cnt ? g.cnt : (tasks ? tasks + ' 项任务' : '账号状态');
    return '<div class="qgroup" title="' + esc(g.tip || '') + '"><header><span class="nm">' + remarkName(g.uid, esc(g.nick || g.uid.slice(0, 12))) + '</span><span class="cnt">' + esc(cnt) + '</span><span class="grow"></span>' +
      '<button class="xs" data-task-uid="' + esc(g.uid) + '">查看任务</button></header>' +
      g.rows.map(qrowHTML).join('') + '</div>';
  }).join('');
  const taskCount = groups.reduce((sum, group) => sum + group.rows.filter(row => row.kind !== 'account').length, 0);
  $('tcSummary').textContent = taskCount + ' 项任务' + (total > taskCount ? ' · ' + (total - taskCount) + ' 条账号状态' : '') +
    (hiddenRows ? ' · 已隐藏 ' + hiddenRows : '');
  updateProgress(progress);
}
function syncTcFilter(kind) {
  if (kind === 'done') localStorage.setItem(LS_TC_HIDE_DONE, tcHideDone ? '1' : '0');
  if (kind === 'na') localStorage.setItem(LS_TC_HIDE_NA, tcHideNa ? '1' : '0');
  if (tcLastRender) renderQueue(tcLastRender.groups, tcLastRender.progress, tcLastRender.emptyTitle, tcLastRender.emptyDesc);
}
$('tcHideDone').checked = tcHideDone;
$('tcHideNa').checked = tcHideNa;
$('tcHideDone').onchange = ev => { tcHideDone = ev.target.checked; syncTcFilter('done'); };
$('tcHideNa').onchange = ev => { tcHideNa = ev.target.checked; syncTcFilter('na'); };
$('qcList').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-task-uid]');
  if (b) openTasks(b.dataset.taskUid);
});
function updateProgress(q) {
  if (!q || !q.items) { $('qProg').hidden = true; return; }
  const total = q.items.length;
  const done = q.items.filter(it => ['done', 'error', 'skipped', 'awaiting_progress', 'claim_pending'].includes(it.status)).length;
  $('qProg').hidden = false;
  $('qBarFill').style.width = (total ? Math.round(done / total * 100) : 0) + '%';
  $('qProgText').textContent = (q.running ? '执行中 ' : '已结束 ') + done + ' / ' + total;
}
// 队列状态 → 分组（执行时轮询）
function groupsFromQueue(items) {
  const by = new Map();
  for (const it of items) {
    if (!by.has(it.uid)) by.set(it.uid, { uid: it.uid, nick: it.nickname, rows: [] });
    by.get(it.uid).rows.push({
      kind: it.kind, code: it.code, title: it.title || '',
      prog: '',
      status: it.status, message: it.message,
    });
  }
  return Array.from(by.values());
}
function startQueuePolling() {
  if (queueTimer) clearInterval(queueTimer);
  queueTimer = setInterval(async () => {
    let q;
    try { q = await api('tasks/queue'); } catch (e) { return; }
    if (!q.started) return;
    // 只渲染本页启动过的那轮队列（刷新页面后不再接管旧队列）。
    if (lastQueueSeq && q.seq !== lastQueueSeq) return;
    if (q.running) {
      renderQueue(groupsFromQueue(q.items || []), q);
      return;
    }
    // 结束：终态只渲染这一次，随即停表。此后残留的 items（running=false）不再
    // 回写视图——曾把用户刚点开的「扫描待办」结果在下一个 tick 冲掉。
    renderQueue(groupsFromQueue(q.items || []), q);
    clearInterval(queueTimer); queueTimer = null;
    const summary = taskResultSummary(q.items || []);
    toast('任务队列已结束：' + summary.message, summary.severity);
  }, 3000);
}
// reattachQueueView 切回任务中心视图时恢复队列进度：仅当本页启动的队列仍在
// 执行才重新开轮询（残留态/别页队列不接管——视图不被旧结果冲掉）。
function reattachQueueView() {
  // 扫描/队列结果占着列表时不抢视图（同 loadTaskJobs 里的归属闸门）。本函数也被
  // 5s 定时刷新调用，无条件改 owner + 渲染后台任务，会把用户刚查出来的扫描结果
  // 冲成空白（表现为「查完就自己消失」）。切回「后台任务」仍是显式动作：刷新进度
  // 按钮、或本页队列确实在跑时由下面的尾部接管。
  if (taskCenterOwner !== 'queue') {
    taskCenterOwner = 'jobs';
    loadTaskJobs();
  }
  // 全程异步：go() 在顶层（app.js ~143 行）被调用时，本文件下方 let/const
  //（queueTimer/lastQueueSeq 等）尚未初始化——同步读取即 TDZ ReferenceError
  // 使整个脚本中断。await 之后才碰它们（旧 pollQueueOnce 正是靠开头的 await
  // 侥幸安全）。queueTimer 的"已在跑"判定也挪到 await 后，语义不变。
  (async () => {
    try {
      const q = await api('tasks/queue');
      if (queueTimer) return; // 轮询已在跑（跨视图不中断）
      if (q.started && q.running && (!lastQueueSeq || q.seq === lastQueueSeq)) { taskCenterOwner = 'queue'; startQueuePolling(); }
    } catch (e) { /* 静默 */ }
  })();
}

/* ── 用量 ─────────────────────────────────────────────────────────── */
/* 图表用原生 SVG 手绘：面板是 go:embed 单文件、无构建步骤，引入图表库
   就得带上打包器，得不偿失。这里只需要堆叠柱状图，二十行足够。 */

function fmtTok(n) {
  n = Number(n || 0);
  // 与 formatTokenCount 共用 tokenUnitStyle：用量页的总量卡片和账号表的用量列
  // 必须同一套单位，否则同屏出现「1.25B」和「12.5亿」会让人以为是两个数。
  if (typeof tokenUnitStyle !== 'undefined' && tokenUnitStyle === 'zh') {
    // 万进级：万 → 亿 → 万亿 → 亿亿。不含「百万/百亿」（组合词，非独立量级）。
    if (n >= 1e16) return (n / 1e16).toFixed(2) + '亿亿';
    if (n >= 1e12) return (n / 1e12).toFixed(2) + '万亿';
    if (n >= 1e8) return (n / 1e8).toFixed(2) + '亿';
    if (n >= 1e4) return (n / 1e4).toFixed(1) + '万';
    return String(n);
  }
  if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
  return String(n);
}
function fmtMs(ms) {
  ms = Number(ms || 0);
  if (!ms) return '—';
  if (ms >= 1000) return (ms / 1000).toFixed(2) + 's';
  return Math.round(ms) + 'ms';
}
function fmtRate(r) { return r ? Number(r).toFixed(1) + ' tok/s' : '—'; }
function trimFixed(s) {
  if (!String(s).includes('.')) return String(s);
  return String(s).replace(/0+$/, '').replace(/\.$/, '');
}
function fmtCredit(n) {
  const v = Number(n || 0);
  if (!Number.isFinite(v)) return '—';
  return trimFixed(v.toFixed(2));
}
function fmtCreditRatio(v, samples, tokens) {
  if (!samples || !tokens) return '—';
  const n = Number(v || 0);
  if (!Number.isFinite(n)) return '—';
  return trimFixed(n.toFixed(4)) + ' / 1M';
}
function fmtModelRate(rate) {
  const s = String(rate || '').trim();
  return s ? 'x' + s : '—';
}

function usStat(v, k, cls) {
  return '<div class="stat ' + (cls || '') + '"><div class="v">' + esc(v) +
         '</div><div class="k">' + esc(k) + '</div></div>';
}

/* usKpi 用量页的指标卡。比账号池的 .stat 多两样：语义色轨（cls）与副标题（sub，
   放"占比 / 均速率"这类解释性数字）；bar 是卡片内的构成条 HTML，只有需要时才传。 */
function usKpi(v, k, cls, sub, bar, act, actTip) {
  // act：可选动作名，非空时整张卡可点（目前只有「总 token」用它切单位）。
  // 做成整卡可点而不是加小按钮：KPI 卡本身够大，加按钮反而挤；且用户的直觉
  // 就是「点这个数字看看另一种写法」。
  const actAttr = act
    ? ' data-kpi-act="' + esc(act) + '" style="cursor:pointer" title="' +
      esc(actTip || '点击切换单位（英文 / 中文数量级）') + '"'
    : '';
  return '<div class="kpi ' + (cls || '') + '"' + actAttr + '>' +
    '<div class="k">' + esc(k) + '</div>' +
    '<div class="v">' + esc(v) + '</div>' +
    (bar || '') +
    (sub ? '<div class="s">' + esc(sub) + '</div>' : '') +
    '</div>';
}

/* usMixBar prompt/completion 占比条。宽度按百分比而不是固定像素：表列宽随窗口变化，
   像素宽度在窄屏会溢出、宽屏又显得没信息。 */
function usMixBar(prompt, completion, total) {
  const t = Number(total || 0);
  if (!t) return '';
  const pp = Math.max(0, Math.min(100, Number(prompt || 0) / t * 100));
  const pc = Math.max(0, Math.min(100, Number(completion || 0) / t * 100));
  return '<span class="us-mix" title="prompt（输入）' + pp.toFixed(1) + '% · completion（输出）' + pc.toFixed(1) + '%">' +
    '<i class="p" style="width:' + pp.toFixed(2) + '%"></i>' +
    '<i class="c" style="width:' + pc.toFixed(2) + '%"></i>' +
    '</span>';
}

/* usPct 占比文案（0 值不显示 "0.0%"，直接 —，避免一行全是零）。 */
function usPct(part, total) {
  const t = Number(total || 0);
  if (!t) return '—';
  return (Number(part || 0) / t * 100).toFixed(1) + '%';
}

/* usRow 生成一行。mid 是插在「名称」之后、请求数之前的额外单元格（如「域」列）。
   withPerf 控制延迟/速率两列；列开关显式传入，避免调用方改动后与表头错列。 */
function usRow(name, sub, a, mid, withPerf, nameHtml, tail) {
  return '<tr>' +
    '<td class="mark" aria-hidden="true"></td>' +
    '<td>' + (nameHtml || esc(name)) + (sub ? '<div class="note">' + esc(sub) + '</div>' : '') + '</td>' +
    (mid || '') +
    '<td class="num">' + fmtTok(a.requests) + '</td>' +
    '<td class="num">' + (a.errors ? '<span style="color:var(--warn)">' + fmtTok(a.errors) + '</span>' : '—') + '</td>' +
    '<td class="num">' + fmtTok(a.prompt_tokens) + '</td>' +
    '<td class="num">' + fmtHit(a) + '</td>' +
    '<td class="num">' + fmtTok(a.completion_tokens) + '</td>' +
    '<td class="num">' + fmtTok(a.total_tokens) +
      usMixBar(a.prompt_tokens, a.completion_tokens, a.total_tokens) + '</td>' +
    (withPerf
      ? '<td class="num">' + fmtMs(a.avg_latency_ms) + '</td>' +
        '<td class="num">' + fmtRate(a.avg_tokens_per_second) + '</td>'
      : '') +
    (tail || '') +
    '</tr>';
}

/* ── 用量明细：三个维度共用一张表 + 页内切换 ──────────────────────────
   账号 / 模型 / 域三张表此前各自占一个 box，页面纵向拉得很长且表头结构几乎一样。
   现在合成一个 box：表头由维度定义生成，行渲染复用 usRow，切换零请求。 */
const US_DIMS = {
  account: { key: 'by_account', title: '账号', withRealm: true, withPerf: true, span: 12 },
  model: { key: 'by_model', title: '模型', withRealm: false, withPerf: false, span: 9 },
  realm: { key: 'by_realm', title: 'realm', withRealm: false, withPerf: false, span: 8 },
};

// usSortRows 按当前排序字段降序（默认合计 Token，最大者最相关）。
function usSortRows(rows, sort) {
  const out = rows.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  const val = a => sort === 'requests' ? num(a.requests)
    : sort === 'errors' ? num(a.errors)
    : sort === 'latency' ? num(a.avg_latency_ms)
    : num(a.total_tokens);
  out.sort((a, b) => val(b) - val(a));
  return out;
}

function usDimHead(dim) {
  const m = US_DIMS[dim] || US_DIMS.account;
  return '<tr><th class="mark" aria-hidden="true"></th><th>' + esc(m.title) + '</th>' +
    (m.withRealm ? '<th>域</th><th>套餐</th>' : '') +
    '<th class="num">请求</th><th class="num">失败</th>' +
    '<th class="num">Prompt</th><th class="num">缓存命中率</th><th class="num">Completion</th><th class="num">合计</th>' +
    (m.withPerf ? '<th class="num">均延迟</th><th class="num">均速率</th>' : '') +
    (dim === 'model' ? '<th class="num" title="按 DeepSeek 官网价折算（峰谷/周末/节假日口径同 dsh）；未命中官价表的模型显示 —">官网等效成本</th>' : '') +
    '</tr>';
}

/* usTabsHtml 维度切换按钮（带条数徽标）。整段 innerHTML 重写而不是逐个改 class：
   容器的 click 监听是委托式的，换掉子节点不会丢事件，代码也更短。 */
function usTabsHtml(dims, active, counts) {
  return dims.map(([k, label]) => {
    const n = counts ? counts[k] : null;
    return '<button data-dim="' + k + '"' + (k === active ? ' class="on"' : '') + '>' +
      esc(label) + (n == null ? '' : '<span class="cnt">' + n + '</span>') + '</button>';
  }).join('');
}

const US_DIM_TABS = [['account', '按账号'], ['model', '按模型'], ['realm', '按域']];

// 套餐标签（后端 pool.ClassifyPlan 的 PlanKind）：用量明细的套餐列与积分构成页共用。
// unknown 不在表里 → 单元格显示「—」，无法判定就不猜。
const PLAN_LABELS = { free: '免费版', trial: '体验版', activity: '活动号', standard: '标准版' };
// usagePlans: uid → {plan, evidence}，由 warmUsagePlans（见 loadUsage）从
// /panel/api/packages 的结果填充；用量明细「按账号」的套餐列从这里 join。
let usagePlans = {}, usagePlansAt = 0, usagePlansBusy = false;

function renderUsageDim() {
  const d = usageData || {};
  const m = US_DIMS[usDim] || US_DIMS.account;
  const rows = usSortRows(d[m.key] || [], usSort);
  $('usDimTabs').innerHTML = usTabsHtml(US_DIM_TABS, usDim, {
    account: (d.by_account || []).length,
    model: (d.by_model || []).length,
    realm: (d.by_realm || []).length,
  });
  $('usDimHead').innerHTML = usDimHead(usDim);
  // 按模型行的官网等效成本（deepseek_ref_by_model，key 与 by_model 同口径）。
  const dsRefRows = {};
  (d.deepseek_ref_by_model || []).forEach(r => { dsRefRows[r.key] = r; });
  $('usDimBody').innerHTML = rows.map(x => {
    const isAcct = usDim === 'account';
    const key = isAcct ? String(x.key || '').slice(0, 8) : x.key;
    // 账号行：主文本「备注 / 昵称 / uid8」三档回落，另挂 uid8 虚体保证能定位；
    // 副行只在有备注时放昵称——没备注时主文本已经是昵称，副行再写一遍是重复。
    // 套餐列：从 /panel/api/packages 的分类结果 join（warmUsagePlans 后台填充）。
    // 还没拿到或无法判定 → 显示「—」，不猜。
    let planCell = '';
    if (isAcct) {
      const p = usagePlans[x.key];
      const lab = p && PLAN_LABELS[p.plan] ? PLAN_LABELS[p.plan] : '';
      planCell = '<td' + (p && p.evidence ? ' title="' + esc(p.evidence) + '"' : '') + '>' +
        (lab ? esc(lab) : '—') + '</td>';
    }
    return usRow(key,
      isAcct ? (remarkOf(x.key) ? (x.extra || '') : '') : '',
      x,
      isAcct ? '<td class="num">' + esc(x.realm || '') + '</td>' + planCell : '',
      m.withPerf,
      isAcct ? remarkNameWithUID(x.key, esc(key)) : '',
      usDim === 'model' ? usModelCostCell(dsRefRows[x.key]) : '');
  }).join('') || '<tr><td colspan="' + m.span + '" class="empty">暂无数据</td></tr>';
  $('usDimNote').textContent = rows.length + ' 行 · 请求数含失败尝试';
}

/* usModelCostCell 按模型行的「官网等效成本」单元格（data 来自 deepseek_ref_by_model，
   与顶部「100 积分 ≈ 官网价」卡片同一窗口、同一峰谷口径）。 */
function usModelCostCell(r) {
  if (!r) return '<td class="num">—</td>';
  if (!r.has_price) return '<td class="num" title="该模型不在 DeepSeek 官价表内，不折算">—</td>';
  const paid = r.paid_cny != null ? Number(r.paid_cny) : Number(r.cny || 0);
  const tip = 'DeepSeek 官网价折算：本窗口等效 ¥' + Number(r.cny || 0).toFixed(2) +
    (Math.abs(Number(r.cny || 0) - paid) > 0.005 ? '（计费等效 ¥' + paid.toFixed(2) + '，已剔除免费/限免）' : '') +
    (Number(r.per_100_cny) > 0 ? ' · 100 积分 ≈ ¥' + Number(r.per_100_cny).toFixed(2) : '');
  return '<td class="num" title="' + esc(tip) + '">¥' + Number(r.cny || 0).toFixed(2) + '</td>';
}

/* 积分效用字段（免费/限免 credit=0 剔除）：优先读后端 paid_*；旧后端缺字段时回退原字段。 */
function usPaidCreditSamples(row) {
  return row && row.paid_credit_samples != null ? Number(row.paid_credit_samples) : Number((row && row.credit_samples) || 0);
}
function usPaidCreditTok(row) {
  return row && row.paid_credit_tokens != null ? Number(row.paid_credit_tokens) : Number((row && row.credit_tokens) || 0);
}
function usPaidCreditRatio(row) {
  return row && row.paid_credits_per_1m_tokens != null ? row.paid_credits_per_1m_tokens : ((row && row.credits_per_1m_tokens) || 0);
}

/* 积分扣除：按账号 / 按模型两个维度共用一张表（同上，两个 box 合成一个）。 */
function usCreditHead(dim) {
  return dim === 'model'
    ? '<tr><th class="mark" aria-hidden="true"></th><th>模型</th><th>积分倍率</th>' +
      '<th class="num">请求</th><th class="num">扣除积分</th>' +
      '<th class="num">计费样本 Token</th><th class="num">计费积分 / 1M Token</th><th class="num">缓存命中率</th></tr>'
    : '<tr><th class="mark" aria-hidden="true"></th><th>账号</th>' +
      '<th class="num">请求</th><th class="num">扣除积分</th>' +
      '<th class="num">有效样本 Token</th><th class="num">积分 / 1M Token</th><th class="num">缓存命中率</th></tr>';
}

function renderCreditDim() {
  const d = usageData || {};
  $('usCreditHead').innerHTML = usCreditHead(usCreditDim);
  const empty = '暂无积分扣除记录；升级前仅含 Token 的历史不会伪造积分。';
  if (usCreditDim === 'model') {
    const models = d.credit_by_model || [];
    $('usCreditBody').innerHTML = models.map(row =>
      '<tr>' +
        '<td class="mark" aria-hidden="true"></td>' +
        '<td>' + esc(row.key || '—') + '</td>' +
        '<td>' + esc(fmtModelRate(row.rate)) + '</td>' +
        '<td class="num">' + fmtTok(row.requests) + '</td>' +
        '<td class="num">' + fmtCredit(row.credits) + '</td>' +
        '<td class="num">' + fmtTok(usPaidCreditTok(row)) + '</td>' +
        '<td class="num">' + fmtCreditRatio(usPaidCreditRatio(row), usPaidCreditSamples(row), usPaidCreditTok(row)) + '</td>' +
        '<td class="num">' + cacheRateCell(row.cache_hit_tokens, row.cache_miss_tokens) + '</td>' +
      '</tr>'
    ).join('') || '<tr><td colspan="8" class="empty">' + empty + '</td></tr>';
  } else {
    const accounts = d.credit_by_account || [];
    $('usCreditBody').innerHTML = accounts.map(row => {
      const uid = String(row.key || '');
      const account = row.nickname || uid.slice(0, 8) || '—';
      return '<tr>' +
        '<td class="mark" aria-hidden="true"></td>' +
        '<td>' + remarkName(uid, esc(account)) + '<div class="note">' + esc(row.realm || '') + ' · ' + esc(uid.slice(0, 8)) + '</div></td>' +
        '<td class="num">' + fmtTok(row.requests) + '</td>' +
        '<td class="num">' + fmtCredit(row.credits) + '</td>' +
        '<td class="num">' + fmtTok(usPaidCreditTok(row)) + '</td>' +
        '<td class="num">' + fmtCreditRatio(usPaidCreditRatio(row), usPaidCreditSamples(row), usPaidCreditTok(row)) + '</td>' +
        '<td class="num">' + cacheRateCell(row.cache_hit_tokens, row.cache_miss_tokens) + '</td>' +
        '</tr>';
    }).join('') || '<tr><td colspan="7" class="empty">' + empty + '</td></tr>';
  }
  $('usCreditTabs').innerHTML = usTabsHtml([['account', '按账号'], ['model', '按模型']], usCreditDim, {
    account: (d.credit_by_account || []).length,
    model: (d.credit_by_model || []).length,
  });
}

function renderUsage(d) {
  usageData = d || {};
  const t = usageData.totals || {};
  const total = Number(t.total_tokens || 0);
  const pt = Number(t.prompt_tokens || 0);
  const ct = Number(t.completion_tokens || 0);
  const reqs = Number(t.requests || 0);
  const errs = Number(t.errors || 0);
  const okRate = reqs ? (reqs - errs) / reqs * 100 : null;
  // 构成条要的是合法 CSS 宽度，usPct 在无样本时返回 "—"，不能直接拼进 style。
  const pctW = (part) => total ? Math.max(0, Math.min(100, Number(part || 0) / total * 100)).toFixed(2) + '%' : '0%';
  // 八张卡：请求数 / 总 token / 积分 / 平均缓存命中率 是四张主指标（同一行，均用强调色），
  // completion 用成功色（与图表里的绿柱呼应），
  // 失败/延迟只在有值时上语义色——全绿全黄的仪表盘等于没有重点。
  const chTok = Number(t.cache_hit_tokens || 0), cmTok = Number(t.cache_miss_tokens || 0);
  const creditSamples = Number(t.credit_samples || 0);
  $('usStats').innerHTML =
    usKpi(fmtTok(reqs), '请求数', 'c-accent',
      errs ? '其中失败 ' + errs + ' 次' : '全部成功') +
    usKpi(fmtTok(total), '总 token', 'c-accent',
      'prompt ' + usPct(pt, total) + ' · completion ' + usPct(ct, total),
      '<div class="kbar"><i style="width:' + pctW(pt) + ';background:var(--accent)"></i>' +
      '<i style="width:' + pctW(ct) + ';background:var(--ok)"></i></div>', 'tokenUnit') +
    // 积分：按所选窗口累计上游 usage.credit（缺失该字段的历史不参与；样本数为 0 时
    // 明确写「无积分样本」而不是显示 0 —— 没观测到 ≠ 没消耗）。副标题要区分「这个
    // 区间根本没请求」与「有请求但上游没回 usage.credit」：只写「无样本」时用户读不出
    // 是哪种（issue #375 就是这么问上来的）。
    usKpi(creditSamples ? fmtCredit(t.credits) : '—', '总积分', 'c-accent',
      creditSamples ? creditSamples + ' 条样本' : (reqs ? '有请求·上游未回积分' : '本区间无请求')) +
    usKpi(cacheRateText(chTok, cmTok), '平均缓存命中率', 'c-accent',
      (chTok + cmTok) ? '命中 ' + fmtTok(chTok) + ' · 未命中 ' + fmtTok(cmTok) : '无缓存观测样本') +
    usKpi(fmtTok(pt), 'prompt（输入）', 'c-soft', '占比 ' + usPct(pt, total)) +
    usKpi(fmtTok(ct), 'completion（输出）', 'c-ok', '占比 ' + usPct(ct, total)) +
    usKpi(String(errs), '失败尝试', errs ? 'c-warn' : 'c-mute',
      okRate == null ? '—' : (errs ? '成功率 ' + okRate.toFixed(1) + '%' : '成功率 100%')) +
    usKpi(fmtMs(t.avg_latency_ms), '平均延迟', 'c-soft',
      t.avg_tokens_per_second ? '吐字 ' + fmtRate(t.avg_tokens_per_second) : '无速率样本');

  // 卡片、明细表与时序图全部按所选窗口统计（切窗口数字随之变化）；
  // 「全部历史」含 90 天前折叠出的日桶。这里标注当前口径与数据起点。
  const winLabel = trangeLabel('usRange');
  // 服务端回显的实际区间优先（自定义区间下它就是权威口径）；滚动窗口没有回显，
  // 用控件自己的标签。
  const rangeEcho = usageData.window_from
    ? String(usageData.window_from).replace('T', ' ').slice(0, 16) +
      (usageData.window_to ? ' → ' + String(usageData.window_to).replace('T', ' ').slice(0, 16) : ' → 现在')
    : '';
  const note = (rangeEcho || winLabel ? (rangeEcho || winLabel) + ' · ' : '') +
    (usageData.buckets || 0) + ' 个分桶' +
    (usageData.since ? ' · 数据自 ' + usageData.since.replace('T', ' ') : '') +
    (usageData.file_bytes ? ' · 文件 ' + (usageData.file_bytes / 1024).toFixed(1) + ' KB' : '');
  $('usNote').textContent = note;
  $('usNote').title = note; // 窄屏单行截断时靠悬停看全

  // DeepSeek 官网价参考（口径见 internal/usage/deepseek_ref.go，同 dsh 的定价算法）：
  // 100 积分按窗口内 token 构成折算成官网价多少元；点卡片切换参考模型。
  const dref = usageData.deepseek_ref || {};
  const drefMs = Array.isArray(dref.models) ? dref.models : [];
  if (usDsRefIdx >= drefMs.length) usDsRefIdx = 0;
  const drefCur = drefMs[usDsRefIdx] || null;
  const drefVal = drefCur && Number(drefCur.per_100_cny) > 0
    ? '¥' + Number(drefCur.per_100_cny).toFixed(2) : '—';
  // 积分效用已剔除免费/限免（credit=0）：per_100_cny/paid_cny/paid_tokens 来自计费请求。
  const paidCnyCur = drefCur
    ? (drefCur.paid_cny != null ? Number(drefCur.paid_cny) : Number(drefCur.cny || 0)) : 0;
  const allCnyCur = drefCur ? Number(drefCur.cny || 0) : 0;
  const drefSub = drefCur
    ? ('DeepSeek ' + drefCur.label + ' 官价 · 计费等效 ¥' + paidCnyCur.toFixed(2) +
       (allCnyCur > paidCnyCur + 0.005 ? '（已剔除免费/限免）' : '') +
       (drefMs.length > 1 ? ' · 点击切模型' : ''))
    : '本窗口无积分 / token 数据';
  // 1 亿 Token 折算：用计费请求（credit>0）的 token/积分/官网价（免费已剔除）；
  // 旧后端没有 paid_* 字段时回退原全量口径。
  const paidCreditSamples = t.paid_credit_samples != null ? Number(t.paid_credit_samples) : creditSamples;
  const paidCreditTokens = t.paid_credit_tokens != null ? Number(t.paid_credit_tokens) : Number(t.credit_tokens || 0);
  const paidRatio = t.paid_credits_per_1m_tokens != null ? t.paid_credits_per_1m_tokens : t.credits_per_1m_tokens;
  const paidTokensAll = dref.paid_tokens != null ? Number(dref.paid_tokens) : null;
  const payTok = paidTokensAll != null ? paidTokensAll : total;
  const per100M = (v) => payTok > 0 ? v * 1e8 / payTok : null;
  const cr100M = (payTok > 0 && paidCreditSamples > 0) ? per100M(Number(t.credits || 0)) : null;
  const cny100M = (payTok > 0 && paidCnyCur > 0) ? per100M(paidCnyCur) : null;
  const per100MVal = (cr100M == null && cny100M == null) ? '—'
    : (cr100M != null ? trimFixed(cr100M.toFixed(1)) + ' 积分' : '—') + ' ≈ ' +
      (cny100M != null ? '¥' + cny100M.toFixed(2) : '—');
  // 官方单价（元 / 1M tokens，谷价；峰价 ×2）：unit_hit / unit_miss / unit_out，
  // 数字去掉多余 0（0.02 / 1 / 4）。旧接口无单价字段时退回不带单价的副标题。
  const unitTxt = (v) => trimFixed(Number(v || 0).toFixed(6));
  const unitHit = drefCur ? Number(drefCur.unit_hit || 0) : 0;
  const unitMiss = drefCur ? Number(drefCur.unit_miss || 0) : 0;
  const unitOut = drefCur ? Number(drefCur.unit_out || 0) : 0;
  const unitKnown = unitHit > 0 || unitMiss > 0 || unitOut > 0;
  const unitText = unitKnown
    ? ' ' + unitTxt(unitHit) + '/' + unitTxt(unitMiss) + '/' + unitTxt(unitOut) + ' 元/1M（峰×2）'
    : '';
  const per100MSub = (cr100M != null || cny100M != null)
    ? '按计费请求 token（已剔除免费/限免）' + (drefCur ? ' · DeepSeek ' + drefCur.label + ' 官价' + unitText : '')
    : '本窗口无计费 token 数据';
  // 积分扣除的卡片与说明（5 张原有 + 官网价参考 + 1 亿 Token 折算）。
  $('usCreditStats').innerHTML =
    usKpi(fmtCredit(t.credits), '扣除积分', 'c-accent', ' 按上游 usage.credit 累计') +
    usKpi(fmtTok(paidCreditTokens), '计费 Token', 'c-mute', '仅 credit>0 的请求（已剔除免费/限免）') +
    usKpi(fmtCreditRatio(paidRatio, paidCreditSamples, paidCreditTokens),
      '平均积分 / 1M Token', 'c-ok', '按计费样本（已剔除免费/限免）') +
    usKpi(String(paidCreditSamples), '计费积分样本', 'c-mute', '免费/限免（credit=0）已剔除') +
    usKpi(cacheRateText(t.cache_hit_tokens, t.cache_miss_tokens), '缓存命中率', 'c-mute',
      '上游前缀缓存命中 / (命中+未命中)；低命中意味着费用数倍放大') +
    usKpi(drefVal, '100 积分 ≈ 官网价', 'c-ok', drefSub, '', 'dsRef',
      drefMs.length > 1 ? '点击切换 DeepSeek 参考模型：' + drefMs.map(m => m.label).join(' / ') : '按 DeepSeek 官网价折算') +
    // 这张卡的值与副标题都较长（窄屏必裁切）：手写等价 HTML，值降字号、副标题折行。
    '<div class="kpi c-accent" title="' + esc(per100MSub) + '">' +
      '<div class="k">1 亿 Token ≈</div>' +
      '<div class="v sm">' + esc(per100MVal) + '</div>' +
      '<div class="s wrap">' + esc(per100MSub) + '</div>' +
    '</div>';
  $('usCreditNote').textContent =
    (usageData.credit_by_account || []).length + ' 个账号 · ' +
    (usageData.credit_by_model || []).length + ' 个模型倍率分组 · 积分效用已剔除免费/限免（credit=0）';

  renderUsageDim();
  renderCreditDim();
  renderUsageChart(usageData.series || []);
  renderUsageSpeedChart(usageData.series || []);
  renderUsageTtftChart(usageData.series || []);
  // 官网价折算时序（固定按天，不随窗口）：按 usDsRefDays 取近 30 天 / 近一年数据源，
  // 旧后端缺 daily/year 字段时退回窗口口径 deepseek_ref_series。
  renderUsageDeepSeekRefChart(usDsRefRangeSeries(usageData, usDsRefDays), drefCur, usDsRefDays);
  renderUsageHours(usageData.series || []);
}

// 维度切换 / 排序控件。
if ($('usDimTabs')) $('usDimTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-dim]');
  if (!b) return;
  usDim = b.dataset.dim;
  renderUsageDim();
});
if ($('usCreditTabs')) $('usCreditTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-dim]');
  if (!b) return;
  usCreditDim = b.dataset.dim;
  renderCreditDim();
});
if ($('usSort')) $('usSort').onchange = () => {
  usSort = $('usSort').value;
  renderUsageDim();
};
// 「官网价折算 时序」范围切换：近 30 天 / 近一年（均按天，与窗口、模型选择独立）。
if ($('usDsRefRange')) $('usDsRefRange').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-days]');
  if (!b) return;
  usDsRefApplyRange(Number(b.dataset.days));
});
// 「官网价折算 时序」展示额度切换：100 积分 / 4000 积分（同一份数据 ×40 展示，与范围/模型独立）。
if ($('usDsRefUnit')) $('usDsRefUnit').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-credits]');
  if (!b) return;
  usDsRefApplyCredits(Number(b.dataset.credits));
});

/* ── 用量页「使用日历」（GitHub contribution 风格）──────────────────
   固定看近 98 天（~14 周）每天的用量：每格=一天，颜色=当日总 tokens（5 档绿阶），
   空白/无数据=淡虚线槽。悬停/点击出当天明细浮层（与 /api/usage_calendar 配套）。 */

function usCalParse(day) {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(String(day == null ? '' : day));
  if (!m) return null;
  return Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3]));
}
function usCalFmt(ts) {
  const d = new Date(ts);
  return d.getUTCFullYear() + '-' + String(d.getUTCMonth() + 1).padStart(2, '0') + '-' +
    String(d.getUTCDate()).padStart(2, '0');
}
/* usCalDow 周一=0 … 周日=6。 */
function usCalDow(ts) { return (new Date(ts).getUTCDay() + 6) % 7; }
function usCalDayLabel(day) {
  const ts = usCalParse(day);
  if (ts === null) return String(day == null ? '' : day);
  const dow = ['周日', '周一', '周二', '周三', '周四', '周五', '周六'][new Date(ts).getUTCDay()];
  return usCalFmt(ts).slice(5) + ' ' + dow;
}
function usCalIsData(e) {
  return !!e && ((Number(e.requests) || 0) > 0 || (Number(e.total_tokens) || 0) > 0);
}
/* usCalLevel 5 档里的数据档：0 = 无数据（调用方单独标）；有数据按 sqrt(v/max) 分 1~4。 */
function usCalLevel(v, max) {
  v = Number(v) || 0;
  max = Number(max) || 0;
  if (!(max > 0)) return 1;
  const ratio = Math.sqrt(Math.max(0, v) / max);
  if (ratio > 0.75) return 4;
  if (ratio > 0.5) return 3;
  if (ratio > 0.25) return 2;
  return 1;
}
function usCalCellLabel(day, e) {
  if (!usCalIsData(e)) return day + ' 无用量';
  return day + ' 请求 ' + fmtNum(Number(e.requests) || 0) +
    ' · 总 tokens ' + fmtTok(Number(e.total_tokens) || 0);
}
/* usCalTipHtml 当天用量明细浮层（纯函数，便于单测）。 */
function usCalTipHtml(day, e) {
  const head = '<div class="tt-time">' + esc(usCalDayLabel(day)) + '</div>';
  if (!usCalIsData(e)) return head + '<div class="us-cal-tip-row">无用量</div>';
  const req = Number(e.requests) || 0;
  const err = Number(e.errors) || 0;
  const hit = Number(e.cache_hit_tokens) || 0;
  const miss = Number(e.cache_miss_tokens) || 0;
  const den = hit + miss;
  const hitTxt = den > 0 ? (hit / den * 100).toFixed(1).replace(/\.0$/, '') + '%' : '—';
  const cr = Math.round((Number(e.credits) || 0) * 100) / 100;
  return head +
    '<div class="us-cal-tip-row">请求 ' + esc(fmtNum(req) + '（失败 ' + fmtNum(err) + '）') + '</div>' +
    '<div class="us-cal-tip-row">总 tokens ' + esc(fmtTok(Number(e.total_tokens) || 0)) + '</div>' +
    '<div class="us-cal-tip-row">输入 ' + esc(fmtTok(Number(e.prompt_tokens) || 0)) + ' / 输出 ' +
      esc(fmtTok(Number(e.completion_tokens) || 0)) + '</div>' +
    '<div class="us-cal-tip-row">缓存命中 ' + esc(hitTxt) + '</div>' +
    '<div class="us-cal-tip-row">积分 ' + esc(fmtNum(cr)) + '</div>';
}

function usCalTarget(el, host) {
  while (el && el !== host) {
    if (el.getAttribute && el.getAttribute('data-uscal-day')) return el;
    el = el.parentNode;
  }
  return null;
}

/* renderUsageCalendar 画使用日历网格（GitHub contribution 紧凑小格）。
   - 行=周一..周日（左侧一/三/五），列=周（周一为列首），顶部按月标 N月；
   - 范围 = 响应 from..to，首尾补隐形 .us-cal-pad 对齐整周；
   - 固定 12px×12px 小格、gap 3px、月份标签行高 14px；不按容器宽度拉伸/铺满，
     容器 width:max-content，窄屏继续由 .us-cal-scroll 横向滚动；
   - 颜色档位 data-level 0..4：0=无数据空槽，1..4=当日总 tokens 的 sqrt 归一档；
   - 悬停/点击出 .chart-tooltip.us-cal-tip，点击钉住（host._usCalPin 跨重渲染保留）。 */
function renderUsageCalendar(data) {
  const host = $('usCal');
  if (!host) return;
  const note = $('usCalNote');
  const lg = $('usCalLegend');
  function fail(msg) {
    host.innerHTML = '<div class="us-empty">' + msg + '</div>';
    if (note) note.textContent = '—';
    if (lg) lg.innerHTML = '';
    host._usCalPin = null;
    host.onmousemove = null;
    host.onmouseleave = null;
    host.onclick = null;
  }
  if (!data || data.error) {
    fail('读取失败：' + esc((data && data.error) || '未知错误'));
    return;
  }
  const days = Array.isArray(data.days) ? data.days : [];
  const fromDay = data.from || '';
  const toDay = data.to || '';
  if (!days.length || !fromDay || !toDay) {
    fail('暂无用量日历数据');
    return;
  }
  const fromTs = usCalParse(fromDay);
  const toTs = usCalParse(toDay);
  if (fromTs === null || toTs === null || toTs < fromTs) {
    fail('暂无用量日历数据');
    return;
  }
  const DAY = 86400000;
  const startTs = fromTs - usCalDow(fromTs) * DAY;
  const endTs = toTs + (6 - usCalDow(toTs)) * DAY;
  const totalDays = Math.round((endTs - startTs) / DAY) + 1;
  const nWeeks = totalDays / 7;
  const byDay = {};
  let maxTok = 0;
  days.forEach(d => {
    if (!d || !d.day) return;
    byDay[d.day] = d;
    if (usCalIsData(d)) {
      const v = Number(d.total_tokens) || 0;
      if (v > maxTok) maxTok = v;
    }
  });

  // 月份标签：进入新月份的第一周列顶标「N月」。
  const monthLabels = {};
  let lastMonth = '';
  for (let ts = startTs; ts <= endTs; ts += DAY) {
    if (ts < fromTs || ts > toTs) continue;
    const m = new Date(ts).getUTCMonth() + 1;
    if (m !== lastMonth) {
      const wk = Math.floor((ts - startTs) / DAY / 7);
      if (!monthLabels[wk]) monthLabels[wk] = m + '月';
      lastMonth = m;
    }
  }

  // GitHub contribution 风格：固定 12px 小格 + 3px gap + max-content 宽度；不再按
  // 容器宽度拉伸铺满（之前 1fr / 36px 行高又高又大），窄屏交给 .us-cal-scroll 横滑。
  const LABEL_W = 22, GAP = 3, CELL = 12;
  let out = '<div class="us-cal-scroll"><div class="us-cal" role="grid" aria-rowcount="7" aria-colcount="' +
    nWeeks + '" data-weeks="' + nWeeks + '" style="grid-template-columns:' + LABEL_W +
    'px repeat(' + nWeeks + ',' + CELL + 'px);grid-template-rows:14px repeat(7,' + CELL +
    'px);gap:' + GAP + 'px;width:max-content">';
  Object.keys(monthLabels).forEach(wk => {
    out += '<div class="us-cal-month" style="grid-row:1;grid-column:' + (Number(wk) + 2) + '">' +
      esc(monthLabels[wk]) + '</div>';
  });
  [['一', 0], ['三', 2], ['五', 4]].forEach(it => {
    out += '<div class="us-cal-dow" aria-hidden="true" style="grid-row:' + (it[1] + 2) +
      ';grid-column:1">' + it[0] + '</div>';
  });
  for (let idx = 0; idx < totalDays; idx++) {
    const ts = startTs + idx * DAY;
    const rowGrid = (idx % 7) + 2;
    const colGrid = Math.floor(idx / 7) + 2;
    if (ts < fromTs || ts > toTs) {
      out += '<div class="us-cal-pad" aria-hidden="true" style="grid-row:' + rowGrid +
        ';grid-column:' + colGrid + '"></div>';
      continue;
    }
    const day = usCalFmt(ts);
    const e = byDay[day];
    const has = usCalIsData(e);
    const level = has ? usCalLevel(Number(e.total_tokens) || 0, maxTok) : 0;
    out += '<button type="button" class="us-cal-cell' + (has ? '' : ' is-empty') +
      '" data-uscal-day="' + esc(day) + '" data-level="' + level + '" aria-label="' +
      esc(usCalCellLabel(day, has ? e : null)) +
      '" style="grid-row:' + rowGrid + ';grid-column:' + colGrid + '"></button>';
  }
  out += '</div></div><div class="chart-tooltip us-cal-tip" role="tooltip"></div>';
  host.innerHTML = out;

  const nDaysSpan = Math.round((toTs - fromTs) / DAY) + 1;
  const nWeeksSpan = Math.max(1, Math.round(nDaysSpan / 7));
  if (note) {
    const sinceTxt = data.since ? String(data.since).replace(/^[hd]:/, '').slice(0, 10) : '—';
    // GitHub contribution 风格：一年档（>=360 天）直接标「近一年」；短数据保留周数口径。
    const spanTxt = nDaysSpan >= 360 ? '近一年' : ('近 ~' + nWeeksSpan + ' 周');
    note.textContent = spanTxt + '（记录自 ' + sinceTxt +
      '）· 每格一天，色深=当日总 tokens';
  }
  if (lg) {
    let sw = '';
    for (let l = 0; l <= 4; l++) sw += '<i class="us-cal-sw" data-level="' + l + '" aria-hidden="true"></i>';
    lg.innerHTML = '<span class="lg-key">少</span><span class="us-cal-swset">' + sw +
      '</span><span class="lg-key">多</span>' +
      '<span class="lg-sep"></span><span class="lg-key">每格=一天 · 颜色=当日总 tokens（分档）· 空白=无用量</span>';
  }

  const tip = host.querySelector ? host.querySelector('.us-cal-tip') : null;
  function findCell(day) {
    if (!host.querySelector || !day) return null;
    try { return host.querySelector('.us-cal-cell[data-uscal-day="' + day + '"]'); }
    catch (e) { return null; }
  }
  let pinnedEl = host._usCalPin ? findCell(host._usCalPin) : null;
  if (host._usCalPin && !pinnedEl) host._usCalPin = null;
  let hoverEl = null;
  function setHover(cellEl) {
    if (hoverEl && hoverEl.classList) hoverEl.classList.remove('is-hover');
    hoverEl = cellEl || null;
    if (hoverEl && hoverEl.classList) hoverEl.classList.add('is-hover');
  }
  function showTip(day, cellEl) {
    if (!tip) return;
    tip.innerHTML = usCalTipHtml(day, byDay[day]);
    if (tip.classList) tip.classList.add('show');
    if (tip.style && host.getBoundingClientRect && cellEl && cellEl.getBoundingClientRect) {
      const hr = host.getBoundingClientRect();
      const cr = cellEl.getBoundingClientRect();
      let left = cr.left - hr.left + cr.width / 2;
      const w = hr.width || 0;
      if (w > 0) {
        const clampPad = Math.min(90, w / 2);
        left = Math.max(clampPad, Math.min(w - clampPad, left));
      }
      tip.style.left = left + 'px';
      tip.style.top = (cr.top - hr.top) + 'px';
    }
  }
  function hideTip() { if (tip && tip.classList) tip.classList.remove('show'); }
  function syncPinClass(cellEl) {
    if (pinnedEl && pinnedEl !== cellEl && pinnedEl.classList) pinnedEl.classList.remove('is-pinned');
    pinnedEl = cellEl || null;
    if (pinnedEl && pinnedEl.classList) pinnedEl.classList.add('is-pinned');
  }
  if (pinnedEl) {
    syncPinClass(pinnedEl);
    showTip(host._usCalPin, pinnedEl);
  }
  // 属性赋值（非 addEventListener）：innerHTML 重渲染后天然去重。
  host.onmousemove = function (ev) {
    const cellEl = usCalTarget(ev && ev.target, host);
    if (!cellEl) {
      setHover(null);
      if (host._usCalPin && pinnedEl) showTip(host._usCalPin, pinnedEl); else hideTip();
      return;
    }
    setHover(cellEl);
    showTip(cellEl.getAttribute('data-uscal-day'), cellEl);
  };
  host.onmouseleave = function () {
    setHover(null);
    if (host._usCalPin && pinnedEl) showTip(host._usCalPin, pinnedEl); else hideTip();
  };
  host.onclick = function (ev) {
    const cellEl = usCalTarget(ev && ev.target, host);
    if (!cellEl) {
      if (host._usCalPin) {
        host._usCalPin = null;
        syncPinClass(null);
        hideTip();
      }
      return;
    }
    const day = cellEl.getAttribute('data-uscal-day');
    if (host._usCalPin === day) {
      host._usCalPin = null;
      syncPinClass(null);
      hideTip();
    } else {
      host._usCalPin = day;
      syncPinClass(cellEl);
      showTip(day, cellEl);
    }
  };
}

/* renderUsageChart 画堆叠柱状图。
 *
 * x 轴是**真实时间轴**，不是按序号等距。这一点很重要：数据里存在 1 小时的
 * 间隔，也存在 6~8 小时的断档（没请求的时段不产生桶），等距排布会把 8 小时
 * 画得和 1 小时一样宽，让「什么时候用的」完全失真。
 *
 * 另外不再用 preserveAspectRatio="none"：那会把 viewBox 横向拉伸到容器宽度，
 * 柱子和文字都变形。改为固定比例、按容器宽度自适应高度。
 *
 * viewBox 取 1200×200（原 760×180）：SVG 以 width:100% 渲染，高宽比决定实际
 * 高度——旧比例在 1500px 宽的主区里会撑到 ~355px，只有一两根柱子时整块几乎是
 * 空白。宽 viewBox 把同宽度下的高度压到 ~250px，与下方表格的视觉重量相当。
 *
 * 时间轴用本地时间解析（后端返回的就是本地时区），day 点按当天 00:00 参与定位，
 * 与 hour 点在同一个连续轴上——日桶本来就是他那天所有小时的聚合。
 */

/* renderUsageHours 填「积分与 token 按小时」表：直接消费 series 时序点（hour 点
   一小时一行、day 点一行代表当天聚合），最新时段排在最上面。此前这张表只有静态
   表头、没有任何渲染代码，用户永远看到一张空表。token/积分 = 合计 Token ÷ 该时段
   实测扣除积分（兑换率），没有积分样本的时段留 —，不拿 0 顶替。 */
function renderUsageHours(series) {
  const body = $('usHourBody');
  if (!body) return;
  const rows = [];
  for (const p of (series || [])) {
    if (parsePointTime(p) !== null) rows.push(p);
  }
  // 最新时段排最上面。后端 series 是「日桶升序 + 小时桶升序」两段拼接，简单 reverse
  // 对混合窗口会错序，直接按时间戳降序排，与输入顺序解耦。
  rows.sort((a, b) => parsePointTime(b) - parsePointTime(a));
  body.innerHTML = rows.map(p => {
    const tt = Number(p.total_tokens || 0);
    const cr = Number(p.credits || 0);
    return '<tr>' +
      '<td class="mark" aria-hidden="true"></td>' +
      '<td>' + esc(usHourLabel(p)) + '</td>' +
      '<td class="num">' + fmtTok(p.requests) + '</td>' +
      '<td class="num">' + fmtTok(p.prompt_tokens) + '</td>' +
      '<td class="num">' + fmtTok(p.completion_tokens) + '</td>' +
      '<td class="num">' + fmtTok(p.total_tokens) + '</td>' +
      '<td class="num">' + (cr ? fmtCredit(p.credits) : '—') + '</td>' +
      '<td class="num">' + (cr > 0 && tt > 0 ? fmtTok(tt / cr) : '—') + '</td>' +
      '</tr>';
  }).join('') || '<tr><td colspan="8" class="empty">暂无数据</td></tr>';
}

/* usHourLabel 时段列的完整标签：小时桶「MM-DD HH:00」（跨天窗口下只有 HH:00 分不清
   是哪天），日桶「MM-DD」。t 的形态判别与 parsePointTime 同口径（长度 13 = 小时桶）。 */
function usHourLabel(p) {
  const s = p.t.length === 13 ? p.t + ':00:00' : p.t + 'T00:00:00';
  const d = new Date(s);
  if (isNaN(d.getTime())) return p.t;
  const day = (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0');
  return p.scope === 'day' ? day : day + ' ' + String(d.getHours()).padStart(2, '0') + ':00';
}

/* parsePointTime 把后端的 t 解析成毫秒时间戳。 */
function parsePointTime(p) {
  // hour: "2026-09-16T13"  day: "2026-09-16"
  const s = p.t.length === 13 ? p.t + ':00:00' : p.t + 'T00:00:00';
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d.getTime();
}

/* fmtTokTimeLabel 时间桶的短标签，与 x 轴刻度同一口径（日桶 MM-DD，小时桶 HH:00）。 */
function fmtTokTimeLabel(p) {
  const d = new Date(p.t);
  return p.scope === 'day'
    ? (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0')
    : String(d.getHours()).padStart(2, '0') + ':00';
}


/* ── 折线 / 时序图公共悬停：最近点 tooltip + 竖向准线 ─────────────
   参考 postsup drawPersistLine 的成熟实现：
   - 指针坐标按「svg 实际显示宽度」映射回 viewBox 坐标；横轴是真实时间，
     所以按 xs 里每个点的真实 x 找最近点（不能按索引等距反算）。
   - tooltip 用 host.parentElement 里的 .chart-tooltip（CSS 以 opacity + .show
     控制可见性，左/上给数据点坐标，transform 负责上移居中）。
   - 每次渲染后 host._chartHover = meta，并只做 onmousemove/onmouseleave 属性
     赋值（重渲染天然去重，不会叠加监听）。 */
function chartNearestX(xs, mx) {
  let best = 0, bestD = Infinity;
  for (let i = 0; i < xs.length; i++) {
    const d = Math.abs(Number(xs[i]) - mx);
    if (d < bestD) { bestD = d; best = i; }
  }
  return best;
}
function chartTipTime(text) {
  return '<div class="tt-time">' + esc(text == null ? '' : text) + '</div>';
}
function chartTipRow(color, label, val) {
  return '<div class="tt-row"><span class="tt-dot" style="background:' +
    esc(color == null ? '' : color) + '"></span><span class="tt-label">' +
    esc(label == null ? '' : label) + '</span><span class="tt-val">' +
    esc(val == null ? '' : val) + '</span></div>';
}
function chartTooltipOf(host, create) {
  const parent = host && host.parentElement;
  if (!parent) return null;
  let tt = null;
  if (parent.querySelector) tt = parent.querySelector('.chart-tooltip');
  if (tt) return tt;
  if (!create) return null;
  if (typeof document === 'undefined' || !document || typeof document.createElement !== 'function') return null;
  tt = document.createElement('div');
  if (tt) {
    tt.className = 'chart-tooltip';
    if (tt.classList && !tt.classList.contains('chart-tooltip')) tt.classList.add('chart-tooltip');
    if (parent.appendChild) parent.appendChild(tt);
  }
  return tt;
}
function chartHoverHide(host) {
  if (!host) return;
  const st = host._chartHover;
  const tt = chartTooltipOf(host, false);
  if (tt && tt.classList) tt.classList.remove('show');
  const guide = (st && st.guideEl) ||
    (host.querySelector ? host.querySelector('.hoverline') : null);
  if (guide && guide.setAttribute) guide.setAttribute('visibility', 'hidden');
}
function chartHoverMove(host, ev) {
  const st = host && host._chartHover;
  if (!st || !st.xs || !st.xs.length) return;
  const svg = host.querySelector ? host.querySelector('svg') : null;
  const rect = (svg && svg.getBoundingClientRect)
    ? svg.getBoundingClientRect()
    : (host.getBoundingClientRect ? host.getBoundingClientRect() : null);
  if (!rect || !rect.width) return;
  const mx = (ev.clientX - rect.left) / rect.width * st.W;
  const best = chartNearestX(st.xs, mx);
  const guide = st.guideEl || (host.querySelector ? host.querySelector('.hoverline') : null);
  if (guide && guide.setAttribute) {
    guide.setAttribute('x1', mx.toFixed(1));
    guide.setAttribute('x2', mx.toFixed(1));
    if (st.guideY) {
      guide.setAttribute('y1', String(st.guideY[0]));
      guide.setAttribute('y2', String(st.guideY[1]));
    }
    guide.setAttribute('visibility', 'visible');
  }
  const tt = chartTooltipOf(host, true);
  if (!tt) return;
  if (typeof st.tipHtml === 'function') tt.innerHTML = st.tipHtml(best);
  if (tt.classList) tt.classList.add('show');
  const parent = host.parentElement;
  if (tt.style && parent && parent.getBoundingClientRect) {
    const pr = parent.getBoundingClientRect();
    const xPx = st.xs[best];
    const py = typeof st.pointY === 'function' ? st.pointY(best)
      : (st.guideY ? st.guideY[0] : 0);
    const left0 = (rect.left - pr.left) + (xPx / st.W) * rect.width;
    let top0 = (rect.top - pr.top) + (py / (st.H || 1)) * rect.height;
    // tooltip 用 translate(-50%,-100%) 居中悬在 (left, top) 上方（另有 margin-top:-10px）。
    // 旧实现写死 40px 半宽当活动范围，实际 tooltip 宽 250-300px → 贴近卡片左右缘时
    // 溢出一半被父容器 overflow 裁掉。改用实测 offsetWidth/offsetHeight 做 clamp；
    // VM 测试里 offsetWidth=0 → 回退旧的 40px 行为。
    const ttW = Number(tt.offsetWidth) || 0;
    const ttH = Number(tt.offsetHeight) || 0;
    const pad = 8;
    let left;
    if (ttW > 0) {
      if (ttW + 2 * pad <= pr.width) {
        left = Math.max(ttW / 2 + pad, Math.min(pr.width - ttW / 2 - pad, left0));
      } else {
        left = pr.width / 2; // tooltip 比容器还宽：居中，尽量对称裁
      }
    } else {
      left = Math.max(40, Math.min(pr.width - 40, left0));
    }
    // 纵向：tooltip 顶部 = top0 - 10 - ttH，要求 ≥ pad（否则下压 top0）。
    if (ttH > 0) top0 = Math.max(top0, ttH + 10 + pad);
    tt.style.left = left + 'px';
    tt.style.top = top0 + 'px';
  }
}
function chartHoverBind(host, meta) {
  if (!host) return;
  host._chartHover = meta || null;
  if (meta && !meta.guideEl && host.querySelector) {
    try { meta.guideEl = host.querySelector('.hoverline'); } catch (e) { /* 忽略 */ }
  }
  host.onmousemove = meta ? function (ev) { chartHoverMove(host, ev); } : null;
  host.onmouseleave = meta ? function () { chartHoverHide(host); } : null;
  if (!meta) chartHoverHide(host);
}
function chartHoverClear(host) {
  chartHoverBind(host, null);
}

function renderUsageChart(series) {
  const host = $('usChart');

  // 丢掉时间解析不出来的点，而不是让 NaN 传染整张图。
  const pts = [];
  for (const p of series) {
    const t = parsePointTime(p);
    if (t === null) continue;
    const pt = Number(p.prompt_tokens || 0);
    const ct = Number(p.completion_tokens || 0);
    pts.push({ t, scope: p.scope, raw: p.t, pt, ct, tt: Number(p.total_tokens || 0) || (pt + ct),
               ch: Number(p.cache_hit_tokens || 0), cm: Number(p.cache_miss_tokens || 0),
               req: p.requests || 0 });
  }
  if (!pts.length) {
    chartHoverClear(host);
    host.innerHTML = '<div class="us-empty">暂无用量数据。发起一次对话后再刷新。</div>';
    $('usChartNote').textContent = '—';
    return;
  }

  // 缓存命中率 = 命中/(命中+未命中)。没这两个字段的点（旧桶/上游没给）留 null，
  // 曲线在那里断开，不拿 0 顶替——0% 和「没观测到」是两件事。
  let hasHit = false;
  for (const p of pts) {
    p.rate = (p.ch + p.cm) > 0 ? p.ch / (p.ch + p.cm) : null;
    if (p.rate !== null) hasHit = true;
  }

  const W = 1200, H = 200, PL = 58, PR = hasHit ? 34 : 14, PT = 18, PB = 30;
  const iw = W - PL - PR, ih = H - PT - PB;

  const t0 = pts[0].t;
  const t1 = pts[pts.length - 1].t;
  const span = Math.max(1, t1 - t0);

  const max = Math.max(1, ...pts.map(p => p.tt));
  const peak = pts.reduce((a, b) => (b.tt > a.tt ? b : a), pts[0]);
  const avg = pts.reduce((s, p) => s + p.tt, 0) / pts.length;
  $('usChartNote').textContent =
    pts.length + ' 个点 · 峰值 ' + fmtTok(peak.tt) + ' @ ' + fmtTokTimeLabel(peak) +
    ' · 均值 ' + fmtTok(avg);

  // 柱宽取「最小真实间隔」的 70%，并夹在合理区间内——窗口拉到 30 天时柱子会
  // 变细，但不会细到看不见。
  let minGap = Infinity;
  for (let i = 1; i < pts.length; i++) minGap = Math.min(minGap, pts[i].t - pts[i - 1].t);
  if (!isFinite(minGap) || minGap <= 0) minGap = span;
  const slot = iw * (minGap / span);
  const bw = Math.max(2, Math.min(30, slot * 0.7));

  // 首尾各让出半个柱宽：否则第一个点和最后一个点的柱子会各有一半跑到绘图区外
  // （末点柱子贴着卡片右边缘被切掉），刻度仍用同一个 xOf，标签与柱子始终对齐。
  const xOf = t => PL + bw / 2 + (t - t0) / span * Math.max(1, iw - bw);
  const yOf = v => PT + ih - ih * (v / max);

  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" role="img" ' +
            'preserveAspectRatio="xMidYMid meet">';

  // 柱体渐变：顶部实、底部略透，堆叠时两段仍能一眼分清（纯色块并排会糊成一片）。
  // 注意 stop-color 必须走 style 而不是 presentation 属性——Blink/WebKit 不解析
  // 属性里的 var()，写成 stop-color="var(--accent)" 会整条渐变失效（柱子全透明）。
  out += '<defs>' +
    '<linearGradient id="usGradP" x1="0" y1="0" x2="0" y2="1">' +
    '<stop offset="0" style="stop-color:var(--accent);stop-opacity:1"/>' +
    '<stop offset="1" style="stop-color:var(--accent);stop-opacity:.6"/></linearGradient>' +
    '<linearGradient id="usGradC" x1="0" y1="0" x2="0" y2="1">' +
    '<stop offset="0" style="stop-color:var(--ok);stop-opacity:1"/>' +
    '<stop offset="1" style="stop-color:var(--ok);stop-opacity:.6"/></linearGradient>' +
    '</defs>';

  // y 轴网格 + 刻度
  for (let i = 0; i <= 4; i++) {
    const y = PT + ih - (ih * i / 4);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) +
           '" text-anchor="end">' + fmtTok(max * i / 4) + '</text>';
  }

  // 均值参考线：一眼看出"这根是不是异常高"，比只给刻度省心。
  // 标签放左侧：右侧常被峰值柱占用（峰值柱往往就是最后一根），贴左不会被压住。
  if (avg > 0 && avg < max) {
    const y = yOf(avg);
    out += '<line class="avg" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk-avg" x="' + (PL + 5) + '" y="' + (y - 4).toFixed(1) +
           '" text-anchor="start">均值 ' + fmtTok(avg) + '</text>';
  }

  // 柱子
  const yBase = PT + ih;
  for (const p of pts) {
    const x = xOf(p.t) - bw / 2;
    const hTot = ih * (p.tt / max);
    const hP = p.tt ? hTot * (p.pt / p.tt) : 0;
    const hC = Math.max(p.tt && p.ct ? 1 : 0, hTot - hP);
    // 圆角只给堆叠顶端（贴轴的底边保持方角，柱子才像"立"在基线上）。
    // 类名用 usbar 而不是 bar：账号池的积分条是 .bar{height:3px}，而 SVG2 里
    // height 是 rect 的 CSS 几何属性，同名类会把每根柱子压成 3px 高（踩过）。
    // 每根柱子一个 <g>，<title> 作为它的**子元素**：
    //   - <title> 只有作为元素的子节点才是那个元素的悬停提示；挂在 <svg> 根下时浏览器
    //     把它当整图的说明，于是**所有柱子都显示最后一条数据**（issue #128 的
    //     「细节数据好像所有柱状图都相同」）。
    //   - 两个 rect（prompt/completion 堆叠）共用一个 <title>，悬停任一段都是同一份明细。
    out += '<g><title>' + esc(p.raw) + '  ' + fmtTok(p.pt) + ' prompt（输入）/ ' +
           fmtTok(p.ct) + ' completion（输出）/ ' + p.req + ' 次</title>';
    if (hP > 0) out += '<rect class="usbar" x="' + x.toFixed(2) + '" y="' + (yBase - hP).toFixed(2) +
      '" width="' + bw.toFixed(2) + '" height="' + hP.toFixed(2) +
      '" fill="url(#usGradP)"' + (hC > 0 ? '' : ' rx="1.5"') + '/>';
    if (hC > 0) out += '<rect class="usbar" x="' + x.toFixed(2) + '" y="' + (yBase - hP - hC).toFixed(2) +
      '" width="' + bw.toFixed(2) + '" height="' + hC.toFixed(2) +
      '" fill="url(#usGradC)" rx="1.5"/>';
    out += '</g>';
  }

  // 峰值标注：柱子够窄时文字压在柱顶，够宽时贴右侧避免和柱体重叠。
  {
    const px = xOf(peak.t);
    const py = yOf(peak.tt);
    const anchor = px > W - PR - 90 ? 'end' : 'middle';
    out += '<text class="tk-peak" x="' + Math.max(PL, Math.min(W - PR, px)).toFixed(1) +
           '" y="' + Math.max(10, py - 5).toFixed(1) + '" text-anchor="' + anchor + '">' +
           '峰值 ' + fmtTok(peak.tt) + '</text>';
  }

  // x 轴基线画在柱子之后，避免压在柱底
  out += '<line class="ax" x1="' + PL + '" y1="' + yBase + '" x2="' + (W - PR) +
         '" y2="' + yBase + '"/>';

  // x 轴刻度：按真实时间等距取 6 个位置，取该位置**最近的实际柱子**做标签，
  // 所以标签永远落在有数据的点上，不会指到空档里。
  const TICKS = Math.min(6, pts.length);
  const usedLabel = new Set();
  for (let k = 0; k < TICKS; k++) {
    const target = t0 + span * (TICKS === 1 ? 0.5 : k / (TICKS - 1));
    let bi = 0, best = Infinity;
    for (let i = 0; i < pts.length; i++) {
      const d = Math.abs(pts[i].t - target);
      if (d < best) { best = d; bi = i; }
    }
    if (usedLabel.has(bi)) continue;
    usedLabel.add(bi);
    const p = pts[bi];
    // 首尾标签靠边对齐，避免被裁掉
    const cx = xOf(p.t);
    const anchor = cx < PL + 14 ? 'start' : (cx > W - PR - 14 ? 'end' : 'middle');
    out += '<text class="tk" x="' + Math.max(PL, Math.min(W - PR, cx)).toFixed(1) +
           '" y="' + (PT + ih + 15) + '" text-anchor="' + anchor + '">' + esc(fmtTokTimeLabel(p)) + '</text>';
  }

  // 跨天时补一条日期分隔线，让「日界」在长窗口里可见
  let prevDay = null;
  for (const p of pts) {
    const d = new Date(p.t).getDate();
    if (prevDay !== null && d !== prevDay) {
      const x = xOf(p.t).toFixed(1);
      out += '<line class="gl" x1="' + x + '" y1="' + PT + '" x2="' + x + '" y2="' +
             (PT + ih) + '" style="opacity:.45"/>';
    }
    prevDay = d;
  }

  // 命中率曲线：右轴 50-100%；没数据的点用虚线跨过去（见下 hitgap）。
  //
  // 为什么轴从 50% 起而不是 0：命中率实际几乎总在 50% 以上，0-50% 那半屏永远空着，
  // 既浪费垂直空间、又让「60%」看着只有半高（人按容器边界估计位置，会把画面中部
  // 当成均值，从而低估实际值）。截断轴在这里是诚实的——刻度明确写着 50% 起点。
  if (hasHit) {
    // 右轴下限自适应：命中率全部 ≥50% 时仍从 50% 起（0-50% 那半屏不浪费）；一旦存在
    // 更低的真实样本（夜间零缓存小请求常见 30~50%），下限降到 0 —— 以前固定 50%
    // 会把它们钳在底线上，看起来像「曲线跌到 0 / 这里没数据」。
    let rateMin = 1;
    for (const p of pts) if (p.rate !== null && p.rate < rateMin) rateMin = p.rate;
    const RATE_MIN = rateMin >= 0.5 ? 0.5 : 0;
    const yRate = r => PT + ih - ih * ((r - RATE_MIN) / (1 - RATE_MIN));
    const tickPcts = RATE_MIN === 0.5 ? [50, 75, 100] : [0, 25, 50, 75, 100];
    for (const pct of tickPcts) {
      const y = yRate(pct / 100);
      out += '<text class="tk" x="' + (W - PR + 4) + '" y="' + (y + 3.5).toFixed(1) + '">' + pct + '%</text>';
    }
    // 实线只连「相邻且有数据」的点；遇到无观测点（rate=null）或时间空档（相邻桶
    // 间隔超过一个步长）都断开，用虚线跨过去 —— 虚线 = 「这段没数据，跳过」。
    const stepOf = p => (p.scope === 'day' ? 86400e3 : 3600e3);
    const isGap = (a, b) => (b.t - a.t) > 1.5 * Math.max(stepOf(a), stepOf(b));
    let seg = [];
    let prev = null;   // 上一个有数据的点 { t, xy }
    let broken = false; // 上一个有点之后跨过了一个无观测点（rate=null）
    const flush = () => {
      if (seg.length > 1) out += '<polyline class="hitline" points="' + seg.join(' ') + '"/>';
      seg = [];
    };
    for (const p of pts) {
      if (p.rate === null) {
        flush();
        broken = prev !== null;
        continue;
      }
      // 低于 50% 的点钳到底边，而不是冲出绘图区（截断轴的必要处理）。
      const clamped = Math.max(RATE_MIN, p.rate);
      const x = xOf(p.t).toFixed(1), y = yRate(clamped).toFixed(1);
      const xy = x + ',' + y;
      const gap = prev !== null && isGap(prev, p);
      if (prev && (broken || gap)) {
        out += '<polyline class="hitline hitgap" points="' + prev.xy + ' ' + xy + '"/>';
      }
      if (gap) seg = []; // 空档之后另起一段实线
      broken = false;
      out += '<circle class="hitdot" cx="' + x + '" cy="' + y + '" r="1.4"/>';
      seg.push(xy);
      prev = { t: p.t, xy: xy };
    }
    flush();
  }

  out += '<line class="hoverline" x1="0" y1="' + PT + '" x2="0" y2="' + (PT + ih) +
         '" visibility="hidden"/>';
  out += '</svg>';
  host.innerHTML = out;
  chartHoverBind(host, {
    W: W, H: H,
    xs: pts.map(p => xOf(p.t)),
    guideY: [PT, PT + ih],
    pointY: i => yOf(pts[i].tt || 0),
    tipHtml: i => {
      const p = pts[i];
      return chartTipTime(p.raw || fmtTokTimeLabel(p)) +
        chartTipRow('var(--accent)', 'prompt 输入', fmtTok(p.pt)) +
        chartTipRow('var(--ok)', 'completion 输出', fmtTok(p.ct)) +
        chartTipRow('var(--ink-3)', '合计', fmtTok(p.tt)) +
        chartTipRow('var(--ink-3)', '请求数', p.req + ' 次') +
        chartTipRow('color-mix(in srgb, var(--accent) 45%, #8899aa)', '缓存命中率',
          p.rate === null ? '—' : (p.rate * 100).toFixed(1).replace(/\.0$/, '') + '%');
    }
  });
}


/* ── 吐字速率时序图 ───────────────────────────────────────────────
   两种形态：
   - 套餐分组（默认）：usageData.tps_by_account（后端按 uid×时间桶的速率原值
     V/VN）+ usagePlans（uid → 套餐分类）→ 每个套餐一条线。
     组内均值 = ΣV/ΣVN（按样本数加权，不能把各账号的均值再平均）。
   - 兜底（套餐未加载 / 后端没给 tps_by_account）：原来的全局单线 +
     均值虚线 + 峰值。 */

const SPEED_PLAN_ORDER = ['standard', 'trial', 'free', 'activity', 'unknown'];
const SPEED_PLAN_COLORS = {
  standard: 'var(--bh-5)',   // 付费订阅（标准版）
  trial: 'var(--accent)',    // 体验版
  free: 'var(--ok)',         // 免费版
  activity: 'var(--bh-4)',   // 活动号
  unknown: 'var(--ink-3)',   // 未分类 / 套餐未加载
};

// speedGroupOn 吐字速率图「按套餐分组」开关（按钮 #btnSpeedGroup）：true=按套餐分组，
// false=全部账号合计（单线）。默认开；偏好存 localStorage（'1'/'0'）。
let speedGroupOn = !(typeof localStorage !== 'undefined' && localStorage.getItem('wb2api.speedGroup') === '0');

/* speedPlanGroups 把 tps_by_account 按套餐归类、按时间桶加权合并。
   返回 [{plan, label, color, pts:[{t(ms), raw, scope, rate, vn}]}]，按套餐固定顺序排列。
   vn=0 的点 rate=null —— 保持断线（不画成 0 tok/s，与单线形态同口径）。 */
function speedPlanGroups() {
  // typeof 守卫：切片测试（parsePointTime→fmtTokTip）里没有 usageData 声明，
  // 直接引用会 ReferenceError；未定义时按无数据返回空（回落单线形态）。
  const raw = (typeof usageData !== 'undefined' && usageData && usageData.tps_by_account) || [];
  if (!raw.length) return [];
  const acc = {};
  for (const s of raw) {
    const p = usagePlans[s.uid];
    const plan = (p && p.plan) || 'unknown';
    const b = acc[plan] || (acc[plan] = {});
    for (const q of (s.points || [])) {
      const ms = parsePointTime({ t: q.t });
      if (ms === null) continue;
      const e = b[q.t] || (b[q.t] = { t: ms, raw: q.t, scope: q.scope || 'hour', v: 0, vn: 0 });
      e.v += Number(q.v || 0);
      e.vn += Number(q.vn || 0);
    }
  }
  const out = [];
  for (const plan of SPEED_PLAN_ORDER) {
    const b = acc[plan];
    if (!b) continue;
    const pts = [];
    for (const k in b) {
      const e = b[k];
      pts.push({ t: e.t, raw: e.raw, scope: e.scope, vn: e.vn,
                 rate: e.vn > 0 ? e.v / e.vn : null });
    }
    pts.sort((a, c) => a.t - c.t);
    if (pts.length) out.push({ plan: plan, label: PLAN_LABELS[plan] || '未分类',
      color: SPEED_PLAN_COLORS[plan] || 'var(--ink-3)', pts: pts });
  }
  return out;
}

/* drawSpeedLines 画吐字速率折线（一或多条）。
   groups: [{label, color, pts:[{t, raw, scope, rate, vn, req}]}]；
   grouped=true 表示按套餐分组 → 图例换成组名、不画全局均值线、峰值标所属组。 */
function drawSpeedLines(host, note, lg, groups, grouped) {
  const allPts = [];
  for (const g of groups) for (const p of g.pts) allPts.push(p);
  allPts.sort((a, b) => a.t - b.t);

  let peak = null, peakGroup = null;
  for (const g of groups) {
    for (const p of g.pts) {
      if (p.rate === null) continue;
      if (!peak || p.rate > peak.rate) { peak = p; peakGroup = g; }
    }
  }
  if (!peak) {
    chartHoverClear(host);
    host.innerHTML = '<div class="us-empty">暂无速率样本（只有流式且能测到首帧→末帧的请求才计入）。</div>';
    if (note) note.textContent = '—';
    if (lg) lg.innerHTML = '';
    return;
  }

  const W = 1200, H = 160, PL = 58, PR = 14, PT = 16, PB = 28;
  const iw = W - PL - PR, ih = H - PT - PB;
  const t0 = allPts[0].t, t1 = allPts[allPts.length - 1].t;
  const span = Math.max(1, t1 - t0);
  const max = Math.max(1, peak.rate * 1.08);

  const valid = allPts.filter(p => p.rate !== null);
  const avg = valid.reduce((s, p) => s + p.rate, 0) / Math.max(1, valid.length);
  // 分组形态：allPts 是「各组的点」并集，同一个时间桶会被多个组各算一次 ——
  // 备注要数「去重后的时间桶数」，不能用 allPts.length。
  const uniqT = new Set(valid.map(p => p.t));
  if (note) {
    note.textContent = grouped
      ? uniqT.size + ' 个时段 · 按套餐分组 · 峰值 ' + fmtRate(peak.rate) +
        '（' + peakGroup.label + '） @ ' + fmtTokTimeLabel(peak)
      : valid.length + ' 个样本点 · 峰值 ' + fmtRate(peak.rate) + ' @ ' +
        fmtTokTimeLabel(peak) + ' · 均值 ' + fmtRate(avg);
  }

  const xOf = t => PL + (t - t0) / span * iw;
  const yOf = v => PT + ih - ih * (v / max);

  // 悬停按 x 最近点：各序列时间桶取并集（去重升序），缺样本的序列读数显示「—」
  // （保留一行不跳行，便于跨序列对照同一时刻）。
  const hovByGroup = groups.map(g => {
    const m = new Map();
    for (const p of g.pts) m.set(p.t, p);
    return m;
  });
  const hovPts = [];
  {
    const seen = new Set();
    for (const p of allPts) if (!seen.has(p.t)) { seen.add(p.t); hovPts.push(p); }
  }
  const hovYs = hovPts.map(hp => {
    let topRate = null;
    for (const m of hovByGroup) {
      const p = m.get(hp.t);
      if (p && p.rate !== null && (topRate === null || p.rate > topRate)) topRate = p.rate;
    }
    return topRate === null ? PT + ih : yOf(topRate);
  });

  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" role="img" preserveAspectRatio="xMidYMid meet">';

  // y 轴网格 + 刻度（单位 tok/s，标在刻度值上）
  for (let i = 0; i <= 4; i++) {
    const y = PT + ih - (ih * i / 4);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) +
           '" text-anchor="end">' + Math.round(max * i / 4) + '</text>';
  }

  // 均值虚线（单线形态）：与 Token 图同语言（虚线 = 参考线）。
  // 分组形态不画 —— 各组均值不同，画一条「总体均值」会把两组差异抹平。
  if (!grouped && avg > 0 && avg < max) {
    const y = yOf(avg);
    out += '<line class="avg" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk-avg" x="' + (PL + 5) + '" y="' + (y - 4).toFixed(1) +
           '" text-anchor="start">均值 ' + fmtRate(avg) + '</text>';
  }

  // 折线：无观测处（该小时无非流式请求，后端 AvgTPS=0）不画 0 tok/s，改画淡虚线
  // 连两侧端点——时序未断一眼可见，且虚线 ≠ 实测（不冒充「很慢」）。每点小圆点带 <title> 悬停看明细。
  // 用 smoothPath（Fritsch–Carlson 单调保形，和余额图同一套）而不是 polyline：
  // 72 个点铺 1200px 每点 16px，折线拐角会看起来「尖」；单调保形保证极值点
  // 切线=0 → 峰值不被削、也不出现过冲（不会把真实跳变画小或画大）。
  // 折线：无观测处断开（rate=null）改画淡虚线连接两侧端点（同 942bfe1 单线口径）；
  // 分组形态每条线按自己的套餐色（style=stroke）画。每点小圆点带 <title> 悬停看明细。
  let gapCount = 0;
  for (const g of groups) {
    let seg = [];
    let lastValid = null, sawGap = false;
    const flush = () => {
      if (seg.length > 1) {
        out += '<path class="speedline" d="' + smoothPath(seg) + '"' +
               (grouped ? ' style="stroke:' + g.color + '"' : '') + '/>';
      }
      seg = [];
    };
    for (const p of g.pts) {
      if (p.rate === null) { flush(); if (lastValid) sawGap = true; continue; }
      const x = Number(xOf(p.t).toFixed(1)), y = Number(yOf(p.rate).toFixed(1));
      if (sawGap && lastValid) {
        out += '<line class="speedgap"' +
               (grouped ? ' style="stroke:' + g.color + '"' : '') +
               ' x1="' + lastValid.x.toFixed(1) + '" y1="' + lastValid.y.toFixed(1) +
               '" x2="' + x.toFixed(1) + '" y2="' + y.toFixed(1) + '"/>';
        gapCount++;
      }
      sawGap = false;
      lastValid = { x: x, y: y };
      seg.push({ x: x, y: y });
      let tip = esc(p.raw) + '  ' + fmtRate(p.rate);
      if (grouped) tip = esc(g.label) + ' · ' + tip + '（' + p.vn + ' 样本）';
      else tip += ' / ' + p.req + ' 次';
      out += '<circle class="speeddot" cx="' + x.toFixed(1) + '" cy="' + y.toFixed(1) +
             '" r="1.8"' + (grouped ? ' style="fill:' + g.color + '"' : '') +
             '><title>' + tip + '</title></circle>';
    }
    flush();
  }
  if (note && gapCount) {
    note.textContent += ' · 空档 ' + gapCount + ' 段（虚线 = 该小时无非流式速率样本）';
    note.title = note.textContent;
  }

  // 峰值标注
  {
    const px = xOf(peak.t), py = yOf(peak.rate);
    const anchor = px > W - PR - 90 ? 'end' : 'middle';
    out += '<text class="tk-peak" x="' + Math.max(PL, Math.min(W - PR, px)).toFixed(1) +
           '" y="' + Math.max(10, py - 5).toFixed(1) + '" text-anchor="' + anchor + '">峰值 ' +
           fmtRate(peak.rate) + (grouped ? '（' + esc(peakGroup.label) + '）' : '') + '</text>';
  }

  out += '<line class="ax" x1="' + PL + '" y1="' + (PT + ih) + '" x2="' + (W - PR) + '" y2="' + (PT + ih) + '"/>';

  // x 轴刻度：与上图相同口径（6 个位置取最近的实际点）
  const TICKS = Math.min(6, allPts.length);
  const usedLabel = new Set();
  for (let k = 0; k < TICKS; k++) {
    const target = t0 + span * (TICKS === 1 ? 0.5 : k / (TICKS - 1));
    let bi = 0, best = Infinity;
    for (let i = 0; i < allPts.length; i++) {
      const d = Math.abs(allPts[i].t - target);
      if (d < best) { best = d; bi = i; }
    }
    if (usedLabel.has(bi)) continue;
    usedLabel.add(bi);
    const p = allPts[bi];
    const cx = xOf(p.t);
    const anchor = cx < PL + 14 ? 'start' : (cx > W - PR - 14 ? 'end' : 'middle');
    out += '<text class="tk" x="' + Math.max(PL, Math.min(W - PR, cx)).toFixed(1) +
           '" y="' + (PT + ih + 15) + '" text-anchor="' + anchor + '">' + esc(fmtTokTimeLabel(p)) + '</text>';
  }

  out += '<line class="hoverline" x1="0" y1="' + PT + '" x2="0" y2="' + (PT + ih) +
         '" visibility="hidden"/>';
  out += '</svg>';
  host.innerHTML = out;
  chartHoverBind(host, {
    W: W, H: H,
    xs: hovPts.map(p => xOf(p.t)),
    guideY: [PT, PT + ih],
    pointY: i => hovYs[i],
    tipHtml: i => {
      const hp = hovPts[i];
      let html = chartTipTime(hp.raw || fmtTokTimeLabel(hp));
      groups.forEach((g, gi) => {
        const p = hovByGroup[gi].get(hp.t);
        const has = p && p.rate !== null;
        html += chartTipRow(g.color || 'var(--accent)', g.label || '吐字速率',
          has ? fmtRate(p.rate) : '—');
      });
      return html;
    }
  });

  // 图例：分组形态按组名列（顺序同色序），单线形态恢复静态文案。
  if (lg) {
    lg.innerHTML = grouped
      ? groups.map(g => '<i class="sw" style="background:' + g.color + '"></i>' + esc(g.label)).join('')
      : '<i class="sw sw-spd"></i>吐字速率 (tok/s)<span class="sep"></span><i class="sw sw-t"></i>均值';
  }
}

/* renderUsageSpeedChart 吐字速率（tok/s）时序图入口。
 * 数据：套餐分组走 usageData.tps_by_account（后端按 uid×时间桶的速率原值 V/VN）；
 * 没有 tps_by_account（或套餐尚未加载）则退回全局 series 的 avg_tokens_per_second
 * 单线。没观测到速率的桶 rate=null 断线 —— 0 是「很慢」，没测是「不知道」。 */
function renderUsageSpeedChart(series) {
  const host = $('usSpeedChart');
  if (!host) return;
  const note = $('usSpeedNote');
  const lg = $('usSpeedLegend');

  const groups = speedGroupOn ? speedPlanGroups() : [];
  if (groups.length) {
    drawSpeedLines(host, note, lg, groups, true);
    return;
  }

  const pts = [];
  for (const p of series) {
    const t = parsePointTime(p);
    if (t === null) continue;
    const r = Number(p.avg_tokens_per_second || 0);
    pts.push({ t: t, scope: p.scope, raw: p.t, rate: r > 0 ? r : null, req: Number(p.requests || 0) });
  }
  if (!pts.length) {
    host.innerHTML = '<div class="us-empty">暂无用量数据。</div>';
    if (note) note.textContent = '—';
    if (lg) lg.innerHTML = '';
    return;
  }
  const valid = pts.filter(p => p.rate !== null);
  if (!valid.length) {
    host.innerHTML = '<div class="us-empty">暂无速率样本（只有流式且能测到首帧→末帧的请求才计入）。</div>';
    if (note) note.textContent = '—';
    if (lg) lg.innerHTML = '';
    return;
  }
  drawSpeedLines(host, note, lg, [{ label: '', color: 'var(--accent)', pts: pts }], false);
}

/* renderUsageTtftChart 首 token 等待（TTFT）时序折线图。
 *
 * 数据：每桶 avg_ttfb_ms（后端 usage 桶的 TtfbMs/TtfbN 平均）。只有流式请求有
 * 首帧观测 —— 非流式没有「首个 data 帧」→ 该桶无样本 → 断线（不画成 0ms）。
 *
 * 越低越好：图上标「最慢」而非「峰值」。与 Token / 吐字速率图共用同一时间轴
 * 口径；曲线同样走 smoothPath（Fritsch–Carlson 单调保形，不削峰不过冲）。 */
function renderUsageTtftChart(series) {
  const host = $('usTtftChart');
  if (!host) return;
  const note = $('usTtftNote');
  const pts = [];
  for (const p of series) {
    const t = parsePointTime(p);
    if (t === null) continue;
    const ms = Number(p.avg_ttfb_ms || 0);
    pts.push({ t: t, scope: p.scope, raw: p.t, ms: ms > 0 ? ms : null, req: Number(p.requests || 0) });
  }
  if (!pts.length) {
    chartHoverClear(host);
    host.innerHTML = '<div class="us-empty">暂无用量数据。</div>';
    if (note) note.textContent = '—';
    return;
  }
  const valid = pts.filter(p => p.ms !== null);
  if (!valid.length) {
    chartHoverClear(host);
    host.innerHTML = '<div class="us-empty">暂无首 token 等待样本（只有流式请求有首帧观测）。</div>';
    if (note) note.textContent = '—';
    return;
  }

  const W = 1200, H = 160, PL = 58, PR = 14, PT = 16, PB = 28;
  const iw = W - PL - PR, ih = H - PT - PB;
  const t0 = pts[0].t, t1 = pts[pts.length - 1].t;
  const span = Math.max(1, t1 - t0);

  let worst = valid[0];
  let sum = 0;
  for (const p of valid) {
    sum += p.ms;
    if (p.ms > worst.ms) worst = p;
  }
  const avg = sum / valid.length;
  const max = Math.max(1, worst.ms * 1.08);
  if (note) {
    note.textContent = valid.length + ' 个样本点 · 最慢 ' + fmtMs(worst.ms) + ' @ ' +
      fmtTokTimeLabel(worst) + ' · 均值 ' + fmtMs(avg);
  }

  const xOf = t => PL + (t - t0) / span * iw;
  const yOf = v => PT + ih - ih * (v / max);

  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" role="img" preserveAspectRatio="xMidYMid meet">';

  // y 轴网格 + 刻度（单位 ms，标在刻度值上）
  for (let i = 0; i <= 4; i++) {
    const y = PT + ih - (ih * i / 4);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) +
           '" text-anchor="end">' + Math.round(max * i / 4) + '</text>';
  }

  // 均值虚线（与 Token / 吐字速率图同语言：虚线 = 参考线）
  if (avg > 0 && avg < max) {
    const y = yOf(avg);
    out += '<line class="avg" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk-avg" x="' + (PL + 5) + '" y="' + (y - 4).toFixed(1) +
           '" text-anchor="start">均值 ' + fmtMs(avg) + '</text>';
  }

  // 折线：无样本处断线；每点小圆点带 <title> 悬停看明细
  let seg = [];
  const flush = () => {
    if (seg.length > 1) out += '<path class="ttftline" d="' + smoothPath(seg) + '"/>';
    seg = [];
  };
  for (const p of pts) {
    if (p.ms === null) { flush(); continue; }
    const x = Number(xOf(p.t).toFixed(1)), y = Number(yOf(p.ms).toFixed(1));
    seg.push({ x: x, y: y });
    out += '<circle class="ttftdot" cx="' + x.toFixed(1) + '" cy="' + y.toFixed(1) +
           '" r="1.8"><title>' + esc(p.raw) + '  ' + fmtMs(p.ms) + ' / ' + p.req + ' 次</title></circle>';
  }
  flush();

  // 最慢标注（越低越好 → 标最大值）
  {
    const px = xOf(worst.t), py = yOf(worst.ms);
    const anchor = px > W - PR - 90 ? 'end' : 'middle';
    out += '<text class="tk-peak" x="' + Math.max(PL, Math.min(W - PR, px)).toFixed(1) +
           '" y="' + Math.max(10, py - 5).toFixed(1) + '" text-anchor="' + anchor + '">最慢 ' +
           fmtMs(worst.ms) + '</text>';
  }

  out += '<line class="ax" x1="' + PL + '" y1="' + (PT + ih) + '" x2="' + (W - PR) + '" y2="' + (PT + ih) + '"/>';

  // x 轴刻度：与上面几张图相同口径（6 个位置取最近的实际点）
  const TICKS = Math.min(6, pts.length);
  const usedLabel = new Set();
  for (let k = 0; k < TICKS; k++) {
    const target = t0 + span * (TICKS === 1 ? 0.5 : k / (TICKS - 1));
    let bi = 0, best = Infinity;
    for (let i = 0; i < pts.length; i++) {
      const d = Math.abs(pts[i].t - target);
      if (d < best) { best = d; bi = i; }
    }
    if (usedLabel.has(bi)) continue;
    usedLabel.add(bi);
    const p = pts[bi];
    const cx = xOf(p.t);
    const anchor = cx < PL + 14 ? 'start' : (cx > W - PR - 14 ? 'end' : 'middle');
    out += '<text class="tk" x="' + Math.max(PL, Math.min(W - PR, cx)).toFixed(1) +
           '" y="' + (PT + ih + 15) + '" text-anchor="' + anchor + '">' + esc(fmtTokTimeLabel(p)) + '</text>';
  }

  out += '<line class="hoverline" x1="0" y1="' + PT + '" x2="0" y2="' + (PT + ih) +
         '" visibility="hidden"/>';
  out += '</svg>';
  host.innerHTML = out;
  chartHoverBind(host, {
    W: W, H: H,
    xs: pts.map(p => xOf(p.t)),
    guideY: [PT, PT + ih],
    pointY: i => pts[i].ms === null ? PT + ih : yOf(pts[i].ms),
    tipHtml: i => {
      const p = pts[i];
      return chartTipTime(p.raw || fmtTokTimeLabel(p)) +
        chartTipRow('var(--bh-3)', 'TTFT', p.ms === null ? '—' : fmtMs(p.ms)) +
        chartTipRow('var(--ink-3)', '请求数', p.req + ' 次');
    }
  });
}

/* renderUsageDeepSeekRefChart 官网价折算时序折线图（「100 积分 ≈ 官网价」的时序版）。
 *
 * 数据：usageData.deepseek_ref_series 里与当前选中参考模型（上方卡片的点选状态
 * usDsRefIdx / drefCur）ID 相同的那条 series 的 points；y = per_100_cny（元/100 积分）
 * = 该桶 token 按官价折算的人民币 × 100 / 该桶实测积分。峰谷价由后端按桶时刻算好，
 * 前端只画；无积分样本的桶没有 per_100_cny → 断线（不画成 0 元）。 */
function renderUsageDeepSeekRefChart(series, model, days) {
  const host = $('usDsRefChart');
  if (!host) return;
  const note = $('usDsRefNote');
  const list = Array.isArray(series) ? series : [];
  const wantId = model && model.id ? String(model.id) : '';
  const sm = wantId ? list.find(s => s && String(s.id) === wantId) : null;
  const srcPts = sm && Array.isArray(sm.points) ? sm.points : [];
  const pts = [];
  for (const p of srcPts) {
    if (!p) continue;
    const t = parsePointTime(p);
    if (t === null) continue;
    const v = Number(p.per_100_cny || 0);
    pts.push({
      t: t, scope: p.scope, raw: p.t,
      v: v > 0 ? v : null,
      cny: Number(p.cny || 0),
      paidCny: p.paid_cny != null ? Number(p.paid_cny) : Number(p.cny || 0),
      credits: Number(p.credits || 0),
      samples: Number(p.credit_samples || 0),
    });
  }
  const label = (model && model.label) ? String(model.label) : (sm && sm.label ? String(sm.label) : '');
  const rangeTxt = Number(days) === 365 ? '近一年' : '近 30 天';
  // 展示额度：100 / 4000 积分（同一份 per_100_cny 数据，4000 积分 = ×40 展示）。
  const credits = Number(usDsRefCredits) === 4000 ? 4000 : 100;
  const mult = credits / 100;
  const lb = $('usDsRefLegendLb');
  if (lb) lb.textContent = credits + ' 积分 ≈ 官网价';
  if (!pts.length) {
    chartHoverClear(host);
    host.innerHTML = '<div class="us-empty">暂无计费积分样本（免费/限免请求已剔除）。</div>';
    if (note) note.textContent = '—';
    return;
  }
  const valid = pts.filter(p => p.v !== null);
  if (!valid.length) {
    chartHoverClear(host);
    host.innerHTML = '<div class="us-empty">暂无计费积分样本（该参考模型本窗口没有可折算的积分记录）。</div>';
    if (note) note.textContent = '—';
    return;
  }

  const W = 1200, H = 160, PL = 64, PR = 14, PT = 16, PB = 28;
  const iw = W - PL - PR, ih = H - PT - PB;
  const t0 = pts[0].t, t1 = pts[pts.length - 1].t;
  const span = Math.max(1, t1 - t0);

  let hi = valid[0];
  let sum = 0;
  for (const p of valid) {
    sum += p.v;
    if (p.v > hi.v) hi = p;
  }
  const avg = sum / valid.length;
  const max = hi.v * mult * 1.12;
  // 金额刻度：常规值 2 位小数，小面额自动加位（避免整条轴都是 0.00）。
  const tickFmt = (v) => v.toFixed(max >= 1 ? 2 : (max >= 0.1 ? 3 : 4));
  const trimNum = (v) => {
    const s = Number(v || 0).toFixed(4);
    return s.indexOf('.') >= 0 ? s.replace(/0+$/, '').replace(/\.$/, '') : s;
  };
  if (note) {
    note.textContent = rangeTxt + ' · 按天 · 已剔除免费/限免 · ' + credits + ' 积分 ≈ 官网价 · ' +
      (label ? label + ' 官价 · ' : '') + valid.length +
      ' 个样本点 · 最高 ¥' + (hi.v * mult).toFixed(2) + ' @ ' + fmtTokTimeLabel(hi) +
      ' · 均值 ¥' + (avg * mult).toFixed(2);
  }

  const xOf = t => PL + (t - t0) / span * iw;
  const yOf = v => PT + ih - ih * (v * mult / max);

  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" role="img" aria-label="' + credits +
            ' 积分 ≈ 官网价 (¥)" preserveAspectRatio="xMidYMid meet">';
  for (let i = 0; i <= 4; i++) {
    const y = PT + ih - (ih * i / 4);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) +
           '" text-anchor="end">¥' + tickFmt(max * i / 4) + '</text>';
  }
  // 均值虚线（与 Token / TTFT 图同语言：虚线 = 参考线）
  if (avg > 0 && avg * mult < max) {
    const y = yOf(avg);
    out += '<line class="avg" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk-avg" x="' + (PL + 5) + '" y="' + (y - 4).toFixed(1) +
           '" text-anchor="start">均值 ¥' + (avg * mult).toFixed(2) + '</text>';
  }

  // 折线：无样本处断线；每点小圆点带 <title>
  let seg = [];
  const flush = () => {
    if (seg.length > 1) out += '<path class="dsrefline" d="' + smoothPath(seg) + '"/>';
    seg = [];
  };
  for (const p of pts) {
    if (p.v === null) { flush(); continue; }
    const x = Number(xOf(p.t).toFixed(1)), y = Number(yOf(p.v).toFixed(1));
    seg.push({ x: x, y: y });
    // 365 点比 30 点密一个量级：点半径收小，避免糊成一条粗线。
    out += '<circle class="dsrefdot" cx="' + x.toFixed(1) + '" cy="' + y.toFixed(1) +
           '" r="' + (pts.length > 120 ? 1 : 1.8) + '"><title>' + esc(p.raw) + '  ¥' +
           (p.v * mult).toFixed(2) + '</title></circle>';
  }
  flush();

  out += '<line class="ax" x1="' + PL + '" y1="' + (PT + ih) + '" x2="' + (W - PR) + '" y2="' + (PT + ih) + '"/>';
  // x 轴刻度：与上面几张图相同口径（6 个位置取最近的实际点）
  const TICKS = Math.min(6, pts.length);
  const usedLabel = new Set();
  for (let k = 0; k < TICKS; k++) {
    const target = t0 + span * (TICKS === 1 ? 0.5 : k / (TICKS - 1));
    let bi = 0, best = Infinity;
    for (let i = 0; i < pts.length; i++) {
      const d = Math.abs(pts[i].t - target);
      if (d < best) { best = d; bi = i; }
    }
    if (usedLabel.has(bi)) continue;
    usedLabel.add(bi);
    const p = pts[bi];
    const cx = xOf(p.t);
    const anchor = cx < PL + 14 ? 'start' : (cx > W - PR - 14 ? 'end' : 'middle');
    out += '<text class="tk" x="' + Math.max(PL, Math.min(W - PR, cx)).toFixed(1) +
           '" y="' + (PT + ih + 15) + '" text-anchor="' + anchor + '">' + esc(fmtTokTimeLabel(p)) + '</text>';
  }
  out += '<line class="hoverline" x1="0" y1="' + PT + '" x2="0" y2="' + (PT + ih) +
         '" visibility="hidden"/>';
  out += '</svg>';
  host.innerHTML = out;
  chartHoverBind(host, {
    W: W, H: H,
    xs: pts.map(p => xOf(p.t)),
    guideY: [PT, PT + ih],
    pointY: i => pts[i].v === null ? PT + ih : yOf(pts[i].v),
    tipHtml: i => {
      const p = pts[i];
      return chartTipTime(p.raw || fmtTokTimeLabel(p)) +
        chartTipRow('var(--accent)', credits + ' 积分 ≈',
          p.v === null ? '—' : '¥' + (p.v * mult).toFixed(2)) +
        chartTipRow('var(--ink-3)', '该桶计费官网价',
          (p.v === null && p.samples === 0 && p.paidCny === 0) ? '—' : '¥' + p.paidCny.toFixed(2)) +
        chartTipRow('var(--ink-3)', '该桶积分', trimNum(p.credits) + '（' + p.samples + ' 条计费样本）');
    }
  });
}

/* usDsRefRangeSeries 按范围（365 = 近一年 / 其他 = 近 30 天）取「官网价折算 时序」数据源：
   近一年用 deepseek_ref_year，近 30 天用 deepseek_ref_daily，旧后端缺字段时都退回
   窗口口径 deepseek_ref_series。 */
function usDsRefRangeSeries(d, days) {
  const data = d || {};
  if (Number(days) === 365) {
    return data.deepseek_ref_year || data.deepseek_ref_daily || data.deepseek_ref_series || [];
  }
  return data.deepseek_ref_daily || data.deepseek_ref_series || [];
}

/* usDsRefApplyRange 切「官网价折算 时序」范围（30 / 365）：同步 usDsRefDays 与按钮
   on 态，并用缓存 usageData 重画（不发网络请求；模型下标 usDsRefIdx 保持不变）。 */
function usDsRefApplyRange(days) {
  const next = Number(days) === 365 ? 365 : 30;
  const changed = next !== usDsRefDays;
  usDsRefDays = next;
  const tabs = $('usDsRefRange');
  if (tabs && tabs.querySelectorAll) {
    for (const el of tabs.querySelectorAll('button[data-days]')) {
      if (el.classList) el.classList.toggle('on', Number(el.dataset.days) === usDsRefDays);
    }
  }
  if (changed && usageData) renderUsage(usageData);
}

/* usDsRefApplyCredits 切「官网价折算 时序」展示额度（100 / 4000 积分）：同步
   usDsRefCredits、按钮 on 态与 legend 文案，并用缓存 usageData 重画（不发网络请求；
   范围 usDsRefDays 与模型 usDsRefIdx 保持不变）。 */
function usDsRefApplyCredits(credits) {
  const next = Number(credits) === 4000 ? 4000 : 100;
  const changed = next !== usDsRefCredits;
  usDsRefCredits = next;
  const tabs = $('usDsRefUnit');
  if (tabs && tabs.querySelectorAll) {
    for (const el of tabs.querySelectorAll('button[data-credits]')) {
      if (el.classList) el.classList.toggle('on', Number(el.dataset.credits) === usDsRefCredits);
    }
  }
  const lb = $('usDsRefLegendLb');
  if (lb) lb.textContent = usDsRefCredits + ' 积分 ≈ 官网价';
  if (changed && usageData) renderUsage(usageData);
}

// fmtTokTip 图表 tooltip 的数值格式（与柱体标签同口径；前端测试以此为切片标记）。
function fmtTokTip(v) { return fmtTok(v); }

/* 缓存命中率 = 命中/(命中+未命中)，颜色分级（issue #92 同步）：≥90% 绿 /
   80–90% 黄 / <80% 红；样本不足灰（—）。title 带绝对量，供逐项核对。 */
function fmtHit(a) {
  const h = Number(a && a.cache_hit_tokens || 0), m = Number(a && a.cache_miss_tokens || 0);
  return cacheRateCell(h, m);
}

/* cacheRateCell 缓存命中率单元格（积分表等按 (hit, miss) 直传的调用点）。 */
function cacheRateCell(hit, miss) {
  const h = Number(hit || 0), m = Number(miss || 0), total = h + m;
  if (!total) return '—';
  const pct = h / total * 100;
  const color = pct >= 90 ? 'var(--ok)' : (pct >= 80 ? 'var(--warn)' : 'var(--bad)');
  const txt = trimFixed(pct.toFixed(1)) + '%';
  return '<span style="color:' + color + '" title="命中 ' + fmtTok(h) + ' / 未命中 ' + fmtTok(m) + ' tok">' + txt + '</span>';
}

/* warmUsageModelRates 预热模型目录缓存（倍率来源）。旧桶缺倍率时后端只在
   这次请求里能拿到当前倍率做展示回填；失败不阻塞用量统计，10 分钟后再试。 */
let usageRateWarmAt = 0;
async function warmUsageModelRates() {
  if (Date.now() - usageRateWarmAt < 10 * 60 * 1000) return;
  try {
    await api('models');
  } catch (e) {
    // 倍率回填是可选增强；失败不阻塞用量统计，10 分钟后再试。
  }
  usageRateWarmAt = Date.now();
}

async function loadUsage() {
  const q = trangeQuery('usRange', true);
  if (usGran === 'day') {
    q.set('granularity', 'day');
    // 近7天/近30天的小时窗口会跨 8/31 个自然日（首尾都是半天）；按天视图改发
    // 日历日对齐的 from（今天零点往前推 days-1 天），正好 7/30 个日点。
    const h = q.get('hours');
    if (h === '168' || h === '720') {
      const days = h === '720' ? 30 : 7;
      const d = trangeMidnight();
      d.setDate(d.getDate() - (days - 1));
      q.delete('hours');
      q.set('from', String(Math.floor(d.getTime() / 1000)));
    }
  }
  try {
    // 备注取自 overview 快照；深链直接进用量页时先补一次，否则备注列全空。
    if (!overviewData) { try { await loadOverview(true); } catch (e) { /* 备注缺失不影响用量数字 */ } }
    await warmUsageModelRates();
    // 使用日历固定近 98 天、不随窗口筛选变；与主用量请求并行，失败只落日历卡。
    const [d, cal] = await Promise.all([
      api('usage?' + q.toString()),
      api('usage_calendar?days=365').catch(ce => ({ error: (ce && ce.message) || String(ce) })),
    ]);
    renderUsage(d);
    renderUsageCalendar(cal);
    // 套餐列增强：不 await（/panel/api/packages 逐账号查上游较慢），
    // 数据回来后自己重绘按账号表。
    warmUsagePlans();
  } catch (e) {
    // 失败时三块都要清干净：只改图表会留下上一次窗口的数字，看起来像"刷新成功"。
    usageData = null;
    $('usChart').innerHTML = '<div class="us-empty">读取用量失败：' + esc(e.message) + '</div>';
    $('usChartNote').textContent = '—';
    $('usSpeedChart').innerHTML = '<div class="us-empty">读取用量失败：' + esc(e.message) + '</div>';
    $('usSpeedNote').textContent = '—';
    $('usTtftChart').innerHTML = '<div class="us-empty">读取用量失败：' + esc(e.message) + '</div>';
    $('usTtftNote').textContent = '—';
    $('usCal').innerHTML = '<div class="us-empty">读取用量失败：' + esc(e.message) + '</div>';
    $('usCalNote').textContent = '—';
    $('usCalLegend').innerHTML = '';
    $('usStats').innerHTML = '';
    $('usCreditStats').innerHTML = '';
    $('usNote').textContent = '—';
    $('usCreditNote').textContent = '—';
    $('usDimNote').textContent = '—';
    $('usDimHead').innerHTML = '';
    $('usCreditHead').innerHTML = '';
    $('usDimTabs').innerHTML = usTabsHtml(US_DIM_TABS, usDim, null);
    $('usCreditTabs').innerHTML = usTabsHtml([['account', '按账号'], ['model', '按模型']], usCreditDim, null);
    $('usDimBody').innerHTML = '<tr><td colspan="' + (US_DIMS[usDim] || US_DIMS.account).span + '" class="empty">读取用量失败</td></tr>';
    $('usCreditBody').innerHTML = '<tr><td colspan="7" class="empty">读取用量失败</td></tr>';
    $('usHourBody').innerHTML = '<tr><td colspan="8" class="empty">读取用量失败</td></tr>';
  }
}


/* warmUsagePlans 拉账号套餐分类，给用量明细「按账号」的套餐列 join。
   /panel/api/packages 是逐账号实时查上游（一次 60 个包 × N 个号，较慢），所以：
   - 10 分钟节流（Date.now() - usagePlansAt）；并发去重（usagePlansBusy）；
   - 不阻塞用量页渲染：表格先出，数据回来后再重绘一次按账号表；
   - 失败静默保留旧映射 —— 套餐列是增强信息，不能因为它让用量页报错。 */
async function warmUsagePlans() {
  if (usagePlansBusy) return;
  if (Date.now() - usagePlansAt < 10 * 60 * 1000) return;
  usagePlansBusy = true;
  try {
    const d = await api('packages');
    const m = {};
    for (const a of (d.accounts || [])) {
      if (a.uid) m[a.uid] = { plan: a.plan || '', evidence: a.plan_evidence || '' };
    }
    usagePlans = m;
    if (usageData) {
      if (usDim === 'account') renderUsageDim();
      // 速率图也按新套餐信息重画：分组形态依赖 usagePlans。
      renderUsageSpeedChart(usageData.series || []);
    }
  } catch (e) {
    // 失败静默：保留旧映射，等下一轮节流窗口再试。
  }
  usagePlansBusy = false;
  usagePlansAt = Date.now();
}

if ($('btnUsage')) $('btnUsage').onclick = loadUsage;

/* 用量页「按小时 / 按天」视图切换：写回 localStorage 偏好（prefSet），
   切换后重新拉一次用量（后端按天再聚合，权重均值才准确）。 */
function usGranSync() {
  const host = $('usGran');
  if (host && host.querySelectorAll) {
    for (const b of host.querySelectorAll('button[data-gran]')) {
      const on = b.dataset.gran === usGran;
      if (b.classList) b.classList.toggle('on', on);
      if (b.setAttribute) b.setAttribute('aria-pressed', on ? 'true' : 'false');
    }
  }
  const t = $('usHourTitle');
  if (t) t.textContent = '积分与 token 按' + (usGran === 'day' ? '天' : '小时');
}
// 按天视图的窗口下限：今天/24h/3天 太短，按天只有 1~4 个点；自动切近 7 天。
// 近 7 天 / 近 30 天 / 全部历史 / 自定义 保持用户所选。
const US_DAY_MIN_PRESETS = ['today', '24', '72'];
function usDayRangeFix() {
  if (usGran !== 'day') return false;
  const st = trangeState('usRange');
  if (US_DAY_MIN_PRESETS.indexOf(st.preset) >= 0) {
    st.preset = '168';
    trangeRender('usRange');
    return true;
  }
  return false;
}
function usGranSet(v) {
  const next = v === 'day' ? 'day' : 'hour';
  if (next === usGran) return;
  usGran = next;
  prefSet('usGran', next === 'day' ? 'day' : '');
  usGranSync();
  usDayRangeFix();
  loadUsage();
}
if ($('usGran')) {
  $('usGran').addEventListener('click', ev => {
    const b = ev.target && ev.target.closest ? ev.target.closest('button[data-gran]') : null;
    if (b) usGranSet(b.dataset.gran);
  });
  usGranSync();
  usDayRangeFix();
}

// 吐字速率图「按套餐」开关：切换「按账号套餐分组 / 全部账号合计」两种形态。
// 只重绘（用缓存 usageData，不重新请求）；偏好存 localStorage。
if ($('btnSpeedGroup')) {
  const syncSpeedGroupBtn = () => {
    const b = $('btnSpeedGroup');
    if (!b) return;
    b.setAttribute('aria-pressed', speedGroupOn ? 'true' : 'false');
    b.textContent = speedGroupOn ? '按套餐：开' : '按套餐：关';
    b.title = speedGroupOn ? '当前按账号套餐分组（点击切回全部账号合计）' : '当前全部账号合计（点击切换为按账号套餐分组）';
  };
  syncSpeedGroupBtn();
  $('btnSpeedGroup').onclick = () => {
    speedGroupOn = !speedGroupOn;
    try { localStorage.setItem('wb2api.speedGroup', speedGroupOn ? '1' : '0'); } catch (_) {}
    syncSpeedGroupBtn();
    if (usageData) renderUsageSpeedChart(usageData.series || []);
  };
}
// 时间范围控件绑定：任何改动（预设切换 / 自定义起止）都重新拉一次用量。
// 时间范围控件绑定：用户手动选的窗口一律尊重，不在这里偷偷改成近 7 天
//（否则按天视图里点「近 24 小时/近 3 天」会被改回近 7 天，看起来像点了没反应）。
// 仅在切到按天（usGranSet）和首次载入时，才把短窗口兜底到近 7 天。
if ($('usRange')) trangeBind('usRange', loadUsage);

/* ── 积分构成 ─────────────────────────────────────────────────────── */
/* 一个账号的余额是若干积分包之和。包按来源命名（「国内运营裂变包」「拉新权益包」
   「个人体验版」…），面额从 6 到 1500 不等，且**按次发放**。所以两个任务完成度
   完全一致的账号，余额可能差上千——差别只在包里。这里把逐包明细摊开，并给每个
   包名一个稳定配色，跨账号对比时同色即同类。 */

const PK_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6', '#e2607a',
                   '#5aa9e6', '#8fbf3f', '#b58b5a', '#7d8fa8', '#d4785c'];
const PK_ACCOUNT_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6',
                           '#e2607a', '#20a4a4', '#8fbf3f', '#d4785c',
                           '#7c83db', '#c48a2f', '#b45f8c', '#5aa9e6'];

function pkColor(i) { return PK_COLORS[i % PK_COLORS.length]; }


// pkAccountColorMap 按 UID 稳定分配颜色：排序后分配，账号刷新/重排不会换色。
function pkAccountColorMap(list) {
  const uids = (list || [])
    .filter(a => a && !a.error && a.uid)
    .map(a => String(a.uid))
    .sort();
  const colors = new Map();
  uids.forEach((uid, i) => colors.set(uid, PK_ACCOUNT_COLORS[i % PK_ACCOUNT_COLORS.length]));
  return colors;
}

/* pkBySource 把包按名称归并，得到「来源 → 面额/余额/个数」。这是对比的关键视图：
   两个号的差异一定体现在某几个来源的面额上。 */
function pkBySource(packs) {
  const m = new Map();
  for (const p of packs) {
    // 分组键用 code + name，而不是只 name：上游给「首登赠送」和普通活动包用了
    // **同一个 PackageName 和同一个 PackageCode**，只按 name 会把两类混成一类，
    // 那正是当初「两个号为何差 1500」看不出来的原因。这里至少把 code 带进键里，
    // 并在卡片上显示最早的发放时间。
    const k = (p.package_code || '') + '|' + (p.name || '(未命名)');
    const e = m.get(k) || {
      key: k, name: p.name || '(未命名)', code: p.package_code || '',
      n: 0, remain: 0, size: 0, used: 0, minEnd: '', minCreated: '',
    };
    e.n += 1;
    e.remain += Number(p.remain || 0);
    e.size += Number(p.size || 0);
    e.used += Number(p.used || 0);
    const t = (p.end_time || '').slice(0, 10);
    if (t && (!e.minEnd || t < e.minEnd)) e.minEnd = t;
    const c = (p.created_at || '').slice(0, 10);
    if (c && (!e.minCreated || c < e.minCreated)) e.minCreated = c;
    m.set(k, e);
  }
  return [...m.values()].sort((a, b) => b.size - a.size);
}

const PK_DAY_MS = 24 * 3600 * 1000;

const PK_DEFAULT_DETAIL_LIMIT = 5;

function pkDetailLimitValue(raw) {
  const n = Number(raw);
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : PK_DEFAULT_DETAIL_LIMIT;
}

function pkDetailLimit(cfg) {
  return pkDetailLimitValue(cfg && cfg.panel && cfg.panel.package_detail_limit);
}

// pkExpiryMs 包到期毫秒时间戳：到期分布（#59）与明细排序（#61）共用这一份。
function pkExpiryMs(p) {
  const raw = Number(p && p.expires_at);
  if (Number.isFinite(raw) && raw > 0) return raw;
  const text = String((p && p.end_time) || '').trim();
  if (!text) return null;
  let iso = text.includes('T') ? text : text.replace(' ', 'T');
  if (!/(?:Z|[+-]\d\d:\d\d)$/.test(iso)) iso += '+08:00';
  const parsed = Date.parse(iso);
  return Number.isFinite(parsed) ? parsed : null;
}

function pkExpiryText(expiresAt) {
  if (!expiresAt) return '无到期时间';
  const diff = expiresAt - Date.now();
  if (diff <= 0) return '已到期';
  const minutes = Math.max(1, Math.ceil(diff / 60000));
  if (minutes < 60) return '剩余 ' + minutes + ' 分钟';
  const hours = Math.ceil(diff / 3600000);
  if (hours < 24) return '剩余 ' + hours + ' 小时';
  return '剩余 ' + Math.ceil(diff / PK_DAY_MS) + ' 天';
}

function pkExpiryDateTime(expiresAt) {
  if (!expiresAt) return '—';
  return new Date(expiresAt).toLocaleString('zh-CN', {
    timeZone: 'Asia/Shanghai', hour12: false,
    year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit', second: '2-digit',
  });
}

function pkAccountSegments(a, now) {
  let balance = Math.max(0, Number(a.remain || 0));
  const out = [];
  for (const p of a.packages || []) {
    const remain = Number(p.remain || 0);
    if (!Number.isFinite(remain) || remain <= 0 || balance <= 0) continue;
    const amount = Math.min(balance, remain);
    const expiresAt = pkExpiryMs(p);
    out.push({
      amount,
      expiresAt,
      days: expiresAt == null ? null : Math.max(0, Math.ceil((expiresAt - now) / PK_DAY_MS)),
      source: p.name || '积分',
      uid: String(a.uid || ''),
      accountName: a.nickname || String(a.uid || '').slice(0, 8) || '未命名账号',
    });
    balance -= amount;
  }
  return out.sort((x, y) => {
    if (x.expiresAt == null && y.expiresAt != null) return 1;
    if (x.expiresAt != null && y.expiresAt == null) return -1;
    return (x.expiresAt || 0) - (y.expiresAt || 0);
  });
}

// ── 积分到期分布（账号 × 剩余天数矩阵）──────────────────────────────────
// 数据口径与「积分构成」逐包明细一致：pkAccountSegments 在账号内按总余额钳制，
// 无到期时间的永不过期余额不进入到期分布；剩余天数 ceil 到天，已到期统一记 0。
// 行 = 账号，列 = 剩余天数，格子 = 该账号在该桶的到期积分；另出合计列、
// 合计行与累计行。图例点击筛除账号，顶部切换账号域，悬浮格子看批次明细。
const PK_EXPIRY_REALMS = [['all', '全部'], ['cn', '国内'], ['global', '国外']];
const pkHiddenUids = new Set();

function pkExpiryRealmValue() {
  const v = prefGet('pkExpiryRealm');
  return PK_EXPIRY_REALMS.some(r => r[0] === v) ? v : 'all';
}

function pkExpiryBuckets(list, now, hidden) {
  const hide = hidden instanceof Set ? hidden : null;
  const map = new Map();
  let unavailable = 0, total = 0;
  for (const a of list || []) {
    if (!a || a.error || !Number.isFinite(Number(a.remain))) { unavailable++; continue; }
    for (const s of pkAccountSegments(a, now)) {
      if (!Number.isFinite(s.amount) || s.amount <= 0) continue;
      if (s.expiresAt == null) continue;
      if (hide && hide.has(String(s.uid))) continue;
      const key = 'd' + s.days;
      let row = map.get(key);
      if (!row) {
        row = { key: key, days: s.days, credits: 0, segments: [] };
        map.set(key, row);
      }
      row.credits += s.amount;
      row.segments.push(s);
      total += s.amount;
    }
  }
  const rows = [...map.values()].sort((a, b) => a.days - b.days);
  const accMap = new Map();
  for (const row of rows) {
    for (const seg of row.segments) {
      let a = accMap.get(seg.uid);
      if (!a) {
        a = { uid: seg.uid, name: seg.accountName, total: 0, cells: new Map(), segs: new Map() };
        accMap.set(seg.uid, a);
      }
      a.cells.set(row.key, (a.cells.get(row.key) || 0) + seg.amount);
      const bucketSegs = a.segs.get(row.key) || [];
      bucketSegs.push(seg);
      a.segs.set(row.key, bucketSegs);
      a.total += seg.amount;
    }
  }
  const accounts = [...accMap.values()].sort((x, y) =>
    y.total - x.total || x.name.localeCompare(y.name));
  let maxCell = 0;
  for (const a of accounts) {
    for (const v of a.cells.values()) if (v > maxCell) maxCell = v;
    let run = 0;
    a.cumByRow = rows.map(row => {
      run += (a.cells.get(row.key) || 0);
      return run;
    });
  }
  return { rows: rows, total: total, unavailable: unavailable, accounts: accounts, maxCell: maxCell };
}

function pkBucketLabel(row) { return row.days === 0 ? '已到期' : String(row.days); }
function pkBucketCaption(row) { return row.days === 0 ? '已到期' : '剩余 ' + row.days + ' 天'; }
function pkSegExpiry(seg) {
  return pkExpiryDateTime(seg.expiresAt).slice(0, 16) + '（' + pkExpiryText(seg.expiresAt) + '）';
}
/* pkTipAttrs 把提示内容挂到元素属性上，由 #pkExpiry 上的事件委托渲染成 .pk-tip。 */
function pkTipAttrs(title, value, sub, color, list) {
  let s = ' data-tip-title="' + esc(title) + '"';
  if (value) s += ' data-tip-value="' + esc(value) + '"';
  if (sub) s += ' data-tip-sub="' + esc(sub) + '"';
  if (color) s += ' data-tip-color="' + esc(color) + '"';
  if (list && list.length) s += ' data-tip-list="' + esc(JSON.stringify(list)) + '"';
  return s;
}
/* 批次明细：同一账号同一桶里的积分包按到期时间升序，供提示展开。 */
function pkBatchList(segs) {
  return (segs || []).slice().sort((x, y) =>
    x.expiresAt - y.expiresAt || y.amount - x.amount).map(seg => ({
      amount: fmtTok(seg.amount),
      source: seg.source,
      at: pkExpiryDateTime(seg.expiresAt).slice(0, 16),
    }));
}
/* 等宽字体下估算额度列宽：ASCII 记 1ch，中文等全角字符记 2ch。 */
function pkTextWidth(s) {
  let n = 0;
  for (const ch of String(s == null ? '' : s)) n += ch.charCodeAt(0) > 127 ? 2 : 1;
  return n;
}

function pkMatrixHtml(data, colors) {
  const rows = data.rows;
  const accounts = data.accounts;
  let maxCell = 0;
  for (const a of accounts) {
    for (const r of rows) {
      const v = a.cells.get(r.key) || 0;
      if (v > maxCell) maxCell = v;
    }
  }
  maxCell = maxCell || 1;
  // 三套独立热力：矩阵格子按最大格值、右侧合计列按最大账号总额、底部合计行按最大列合计，
  // 各自用自己的上限归一化，三者互不牵连。合计两块走独立灰阶，避免被看成某个账号的颜色。
  const maxRow = Math.max(1, ...accounts.map(a => a.total));
  const maxCol = Math.max(1, ...rows.map(r => r.credits));
  const SUM_HEAT = 'var(--heat-gray)';
  const heat = (color, v, max) => {
    const ratio = Math.min(1, Math.sqrt(v / max));
    return 'color-mix(in srgb, ' + color + ' ' + (12 + Math.round(ratio * 60)) + '%, transparent)';
  };
  if (!accounts.length) return '<div class="pk-expiry-empty">没有会到期的积分</div>';
  // 两级表头：分组标题「剩余天数」跨所有天数列，「账号」「合计」各跨两行。
  const head = '<tr><th class="mx-name" rowspan="2">账号</th>' +
    '<th class="mx-group" colspan="' + rows.length + '">剩余天数</th>' +
    '<th class="mx-sum" rowspan="2">合计</th></tr><tr>' +
    rows.map(r => '<th>' + esc(pkBucketLabel(r)) + '</th>').join('') + '</tr>';
  const body = accounts.map(a => {
    const color = colors.get(a.uid) || '#4f8cff';
    const cells = rows.map(row => {
      const v = a.cells.get(row.key) || 0;
      if (!(v > 0)) return '<td class="mx-zero">·</td>';
      const bg = heat(color, v, maxCell);
      const segs = a.segs.get(row.key) || [];
      let earliest = null;
      for (const seg of segs) {
        if (seg.expiresAt != null && (earliest == null || seg.expiresAt < earliest)) earliest = seg.expiresAt;
      }
      const when = earliest != null
        ? '最早 ' + pkExpiryDateTime(earliest).slice(0, 10)
        : '无到期时间';
      return '<td class="mx-cell" style="background:' + esc(bg) + '"' +
        pkTipAttrs(remarkText(a.uid, a.name), fmtTok(v) + ' 积分',
          pkBucketCaption(row) + ' · ' + when + (segs.length > 1 ? ' · ' + segs.length + ' 个批次' : ''),
          color, pkBatchList(segs)) + '>' + esc(fmtTok(v)) + '</td>';
    }).join('');
    return '<tr data-uid="' + esc(a.uid) + '"><th class="mx-name"><i style="background:' + esc(color) +
      '"></i>' + remarkName(a.uid, esc(a.name)) + '</th>' + cells +
      '<td class="mx-sum"' + (a.total > 0 ? ' style="background:' + esc(heat(SUM_HEAT, a.total, maxRow)) + '"' : '') +
      '>' + esc(fmtTok(a.total)) + '</td></tr>';
  }).join('');
  const foot = '<tr><th class="mx-name">合计</th>' +
    rows.map(r => r.credits > 0
      ? '<td style="background:' + esc(heat(SUM_HEAT, r.credits, maxCol)) + ';color:var(--ink)">' +
        esc(fmtTok(r.credits)) + '</td>'
      : '<td>' + esc(fmtTok(r.credits)) + '</td>').join('') +
    '<td class="mx-sum">' + esc(fmtTok(data.total)) + '</td></tr>';
  // 累计行：从左到右逐桶累加，最后一列即全部会到期积分之和。
  let run = 0;
  const cum = '<tr class="mx-cum"><th class="mx-name">累计</th>' +
    rows.map(r => {
      run += r.credits;
      return '<td>' + esc(fmtTok(run)) + '</td>';
    }).join('') +
    '<td class="mx-sum">' + esc(fmtTok(data.total)) + '</td></tr>';
  return '<div class="pk-mx-wrap"><table class="pk-mx"><thead>' + head + '</thead><tbody>' + body +
    '</tbody><tfoot>' + foot + cum + '</tfoot></table></div>';
}

function pkPillsHtml(data) {
  const in7 = data.rows.filter(r => r.days <= 7).reduce((a, r) => a + r.credits, 0);
  const in30 = data.rows.filter(r => r.days <= 30).reduce((a, r) => a + r.credits, 0);
  const pills = [
    ['warn', '7 天内到期', in7],
    ['warn', '30 天内到期', in30],
    ['', '合计积分', data.total],
  ].map(([cls, label, val]) =>
    '<span class="pk-pill' + (cls && val > 0 ? ' ' + cls : '') + '"><span>' + esc(label) +
    '</span><b>' + esc(fmtTok(val)) + '</b></span>').join('');
  return '<div class="pk-pills">' + pills + '</div>';
}

/* 图例同时是筛选器与高亮入口：点一下把该账号从统计里剔除（可再点恢复），
   悬停只做视觉高亮、不动数字。筛掉的账号仍留在图例里，否则无法恢复。 */
function pkLegendHtml(allData, colors) {
  if (!allData.accounts.length) return '';
  const items = allData.accounts.map(a => {
    const color = colors.get(a.uid) || '#4f8cff';
    const off = pkHiddenUids.has(a.uid);
    return '<button type="button" class="pk-lg' + (off ? ' off' : '') + '" data-lg-uid="' +
      esc(a.uid) + '" aria-pressed="' + (off ? 'false' : 'true') + '"' +
      pkTipAttrs(remarkText(a.uid, a.name), fmtTok(a.total) + ' 积分',
        '点击' + (off ? '恢复' : '筛除'), color) +
      '><i style="background:' + esc(color) + '"></i><span>' +
      remarkName(a.uid, esc(a.name)) + '</span></button>';
  }).join('');
  const reset = pkHiddenUids.size
    ? '<button type="button" class="pk-lg-reset" data-lg-reset="1">显示全部（已筛 ' +
      pkHiddenUids.size + '）</button>'
    : '';
  return '<div class="pk-legend">' + items + reset + '</div>';
}

function pkFootHtml(data) {
  const parts = ['悬停格子看批次明细', '点击图例筛除账号，悬停图例高亮'];
  if (data.unavailable > 0) parts.push(data.unavailable + ' 个账号未获取余额（未计入）');
  return '<div class="pk-foot">' + esc(parts.join(' · ')) + '</div>';
}

function pkSyncRealm(accounts) {
  const seg = $('pkExpiryRealm');
  if (!seg) return;
  const cur = pkExpiryRealmValue();
  const counts = { all: 0, cn: 0, global: 0, other: 0 };
  (accounts || []).forEach(a => {
    counts.all += 1;
    const k = realmOf(a);
    counts[k] = (counts[k] || 0) + 1;
  });
  seg.innerHTML = PK_EXPIRY_REALMS.map(([key, label]) =>
    '<button type="button" data-realm="' + key + '" aria-pressed="' + (key === cur ? 'true' : 'false') +
    '" title="' + esc(label + '：' + (counts[key] || 0) + ' 个账号') + '">' +
    esc(label) + (counts[key] ? ' ' + counts[key] : '') + '</button>').join('');
}

function renderExpiryMatrix(list, now) {
  const host = $('pkExpiry');
  if (!host) return;
  const accounts = list || [];
  const colors = pkAccountColorMap(accounts);
  pkSyncRealm(accounts);
  const realm = pkExpiryRealmValue();
  const scoped = realm === 'all' ? accounts : accounts.filter(a => realmOf(a) === realm);
  // 两套数字：allData 供图例（含被筛掉的账号），data 供矩阵与汇总（已剔除）。
  const allData = pkExpiryBuckets(scoped, now, null);
  const data = pkHiddenUids.size ? pkExpiryBuckets(scoped, now, pkHiddenUids) : allData;
  let main;
  if (!accounts.length) {
    main = '<div class="pk-expiry-empty">没有账号</div>';
  } else if (!scoped.length) {
    main = '<div class="pk-expiry-empty">' + (realm === 'all' ? '没有账号' : '该域没有账号') + '</div>';
  } else if (!allData.total) {
    main = '<div class="pk-expiry-empty">暂无可汇总积分</div>';
  } else if (!data.total) {
    main = '<div class="pk-expiry-empty">已筛除全部账号，点「显示全部」恢复</div>';
  } else {
    main = pkMatrixHtml(data, colors) + pkPillsHtml(data);
  }
  const legend = allData.total ? pkLegendHtml(allData, colors) : '';
  const foot = accounts.length && scoped.length ? pkFootHtml(data) : '';
  host.innerHTML = main + legend + foot;
  // 重绘会替换掉指针下的图例按钮，mouseout 等不到：主动收掉高亮与提示。
  pkHighlight('');
  pkHideTip();
}

/* ── 到期分布交互：图例筛选 / 高亮 + 格子悬浮提示 ─────────────────────
   事件委托挂在 #pkExpiry 上（每次重绘换 innerHTML，挂元素上会随重绘失效），
   提示层挂在 body 下并复用同一节点。 */
let pkExpiryBound = false;
function pkHighlight(uid) {
  const body = $('pkExpiry');
  if (!body) return;
  const on = !!uid;
  if (body.classList) body.classList.toggle('hl', on);
  Array.prototype.forEach.call(body.querySelectorAll('[data-uid]'), el => {
    if (el.classList) el.classList.toggle('on', on && el.getAttribute('data-uid') === uid);
  });
}
function pkTipNode() {
  let el = $('pkTip');
  if (el) return el;
  el = document.createElement('div');
  el.id = 'pkTip';
  el.className = 'pk-tip';
  el.hidden = true;
  document.body.appendChild(el);
  return el;
}
function pkMoveTip(ev) {
  const tip = $('pkTip');
  if (!tip || tip.hidden) return;
  const pad = 14, w = tip.offsetWidth, h = tip.offsetHeight;
  let x = ev.clientX + pad, y = ev.clientY + pad;
  if (x + w > window.innerWidth - 8) x = Math.max(8, ev.clientX - w - pad);
  if (y + h > window.innerHeight - 8) y = Math.max(8, ev.clientY - h - pad);
  tip.style.left = x + 'px';
  tip.style.top = y + 'px';
}
function pkShowTip(el, ev) {
  const tip = pkTipNode();
  const color = el.getAttribute('data-tip-color') || '';
  const val = el.getAttribute('data-tip-value') || '';
  const sub = el.getAttribute('data-tip-sub') || '';
  let listHtml = '';
  const rawList = el.getAttribute('data-tip-list') || '';
  if (rawList) {
    try {
      const items = JSON.parse(rawList);
      if (Array.isArray(items) && items.length) {
        const numW = Math.max(1, ...items.map(it => pkTextWidth(it.amount)));
        listHtml = '<div class="tip-list" style="--tip-num-w:' + numW + 'ch">' + items.map(it =>
          '<div class="tip-row"><b>' + esc(it.amount) + '</b><span class="tip-src">' + esc(it.source) +
          '</span><span class="tip-at">' + esc(it.at) + '</span></div>').join('') + '</div>';
      }
    } catch (e) { listHtml = ''; }
  }
  tip.innerHTML = '<div class="tip-h">' + (color ? '<i style="background:' + esc(color) + '"></i>' : '') +
    esc(el.getAttribute('data-tip-title') || '') + '</div>' +
    (val ? '<div class="tip-v">' + esc(val) + '</div>' : '') +
    (sub ? '<div class="tip-s">' + esc(sub) + '</div>' : '') + listHtml;
  tip.hidden = false;
  pkMoveTip(ev);
}
function pkHideTip() {
  const tip = $('pkTip');
  if (tip) tip.hidden = true;
}
function pkBindExpiry() {
  const body = $('pkExpiry');
  if (pkExpiryBound || !body || !body.addEventListener) return;
  pkExpiryBound = true;
  body.addEventListener('click', ev => {
    const t = ev.target;
    if (!t || !t.closest) return;
    const rerender = () => renderExpiryMatrix((lastPackages && lastPackages.accounts) || [], Date.now());
    if (t.closest('[data-lg-reset]')) {
      pkHiddenUids.clear();
      rerender();
      return;
    }
    const lg = t.closest('[data-lg-uid]');
    if (!lg) return;
    const uid = lg.getAttribute('data-lg-uid');
    if (pkHiddenUids.has(uid)) pkHiddenUids.delete(uid); else pkHiddenUids.add(uid);
    rerender();
  });
  body.addEventListener('mouseover', ev => {
    const t = ev.target;
    if (!t || !t.closest) return;
    const lg = t.closest('[data-lg-uid]');
    if (lg) {
      pkHighlight(lg.getAttribute('data-lg-uid'));
      pkShowTip(lg, ev);
      return;
    }
    const hit = t.closest('[data-tip-title]');
    if (hit) pkShowTip(hit, ev);
  });
  body.addEventListener('mousemove', ev => {
    const t = ev.target;
    if (t && t.closest && t.closest('[data-tip-title]')) pkMoveTip(ev);
  });
  body.addEventListener('mouseout', ev => {
    const t = ev.target;
    if (!t || !t.closest) return;
    const lg = t.closest('[data-lg-uid]');
    if (lg && !lg.contains(ev.relatedTarget)) { pkHighlight(''); pkHideTip(); }
    const hit = t.closest('[data-tip-title]');
    if (hit && !hit.contains(ev.relatedTarget)) pkHideTip();
  });
}
function pkBindRealm() {
  const seg = $('pkExpiryRealm');
  if (!seg || !seg.addEventListener) return;
  seg.addEventListener('click', ev => {
    const b = ev.target.closest ? ev.target.closest('button[data-realm]') : null;
    if (!b || !seg.contains(b)) return;
    const v = b.getAttribute('data-realm');
    if (!PK_EXPIRY_REALMS.some(r => r[0] === v) || v === pkExpiryRealmValue()) return;
    prefSet('pkExpiryRealm', v === 'all' ? '' : v);
    pkHiddenUids.clear();
    renderExpiryMatrix((lastPackages && lastPackages.accounts) || [], Date.now());
  });
}

// pkDetailGroups 只服务单账号逐包明细：正余额包先按到期时间挑选默认展示项，
// 其余正余额包与已用完包分别折叠；同一到期时间按面额降序。
function pkDetailCompare(a, b) {
  const sizeOf = p => {
    const n = Number(p && p.size);
    return Number.isFinite(n) ? n : 0;
  };
  const ea = pkExpiryMs(a), eb = pkExpiryMs(b);
  if (ea == null && eb != null) return 1;
  if (ea != null && eb == null) return -1;
  if (ea != null && eb != null && ea !== eb) return ea - eb;
  return sizeOf(b) - sizeOf(a);
}

function pkDetailGroups(packs, limit) {
  const active = [], used = [];
  let usedSize = 0, restSize = 0, restRemain = 0;
  for (const p of packs || []) {
    const remain = Number(p && p.remain);
    if (remain > 0) {
      active.push(p);
      continue;
    }
    used.push(p);
    const size = Number(p && p.size);
    if (Number.isFinite(size)) usedSize += size;
  }
  active.sort(pkDetailCompare);
  used.sort(pkDetailCompare);
  const visible = active.slice(0, pkDetailLimitValue(limit));
  const rest = active.slice(visible.length);
  for (const p of rest) {
    const size = Number(p && p.size);
    if (Number.isFinite(size)) restSize += size;
    const remain = Number(p && p.remain);
    if (Number.isFinite(remain)) restRemain += remain;
  }
  return { visible, rest, used, restSize, restRemain, usedSize };
}

function renderPackages(d, detailLimit) {
  const list = (d.accounts || []);
  const now = Date.now();
  renderExpiryMatrix(list, now);
  if (!list.length) {
    $('pkSummary').innerHTML = '<div class="empty">没有账号</div>';
    return;
  }

  // 包名 → 稳定色号（跨账号一致，方便肉眼对齐）
  const names = [];
  for (const a of list) for (const s of pkBySource(a.packages || [])) {
    if (!names.includes(s.key)) names.push(s.key);
  }
  names.sort((x, y) => {
    const sz = n => Math.max(...list.map(a => {
      const f = pkBySource(a.packages || []).find(s => s.key === n);
      return f ? f.size : 0;
    }));
    return sz(y) - sz(x);
  });
  const colorOf = n => pkColor(names.indexOf(n));
  // 键 → 展示名，供卡片与明细表共用（同一来源必然同色同名）。
  const labelOf = {};
  for (const a of list) for (const s of pkBySource(a.packages || [])) labelOf[s.key] = s;

  const maxRemain = Math.max(1, ...list.map(a => Number(a.remain || 0)));

  $('pkSummary').innerHTML = list.map(a => {
    if (a.error) {
      return '<div class="pk-card"><div class="who"><span class="nm">' +
        remarkName(a.uid, esc((a.nickname || a.uid.slice(0, 8)))) + '</span>' +
        '<span class="realm">' + esc(a.realm || '') + '</span></div>' +
        '<div class="err">查询失败：' + esc(a.error) + '</div></div>';
    }
    const srcs = pkBySource(a.packages || []);
    const total = Math.max(1, Number(a.size || 0));
    const bar = srcs.map(s =>
      '<i style="width:' + (s.size / total * 100).toFixed(2) + '%;background:' +
      colorOf(s.key) + '" title="' + esc(s.name) + ' ' + fmtTok(s.size) + '"></i>'
    ).join('');
    const legend = srcs.map(s =>
      '<span><i style="background:' + colorOf(s.key) + '"></i>' +
      esc(s.name.replace(/^CodeBuddy/, '')) + ' x' + s.n + ' · ' + fmtTok(s.size) +
      (s.minCreated ? ' · 首发 ' + esc(s.minCreated.slice(5)) : '') + '</span>'
    ).join('');
    return '<div class="pk-card">' +
      '<div class="who"><span class="nm">' + remarkName(a.uid, esc(a.nickname || a.uid.slice(0, 8))) + '</span>' +
      '<span class="realm">' + esc(a.realm || '') + '</span></div>' +
      '<div class="big">' + fmtTok(a.remain) + '</div>' +
      '<div class="sub">共 ' + fmtTok(a.size) + ' · ' + (a.packages || []).length +
      ' 个包 · 占最高 ' + (Number(a.remain || 0) / maxRemain * 100).toFixed(0) + '%' +
      (PLAN_LABELS[a.plan] ? ' · ' + PLAN_LABELS[a.plan] : '') + '</div>' +
      '<div class="mixbar">' + bar + '</div>' +
      '<div class="pk-legend">' + legend + '</div>' +
      '</div>';
  }).join('');

  $('pkNote').textContent = list.length + ' 个账号 · 实时查询上游';

  // 逐包明细：每个账号一个表，包的**面额**列是重点
  $('pkDetail').innerHTML = list.map(a => {
    if (a.error) return '';
    const groups = pkDetailGroups(a.packages || [], detailLimit);
    const rowOf = (p, rowGroup) => {
      const k = (p.package_code || '') + '|' + (p.name || '(未命名)');
      const sub = (p.sub_product_code || '').replace(/^sp_tcaca_codebuddyide_?/, '') ||
                  (p.package_code || '').replace(/^TCACA_/, '');
      return '<tr' + (rowGroup ? ' class="pk-hidden-row pk-' + rowGroup +
        '-row" data-pk-row="' + rowGroup + '" hidden' : '') +
        '><td class="mark" aria-hidden="true"><i style="background:' +
        colorOf(k) + '"></i></td>' +
      '<td>' + esc(p.name || '(未命名)') +
        (sub ? '<div class="note">' + esc(sub) + '</div>' : '') + '</td>' +
      '<td class="num">' + fmtTok(p.size) + '</td>' +
      '<td class="num">' + fmtTok(p.remain) + '</td>' +
      '<td class="num">' + fmtTok(p.used) + '</td>' +
      '<td class="num">' + esc((p.created_at || '').slice(0, 16).replace('T', ' ') || '—') + '</td>' +
      '<td class="num">' + esc((p.end_time || '').slice(0, 10) || '—') + '</td>' +
      '</tr>';
    };
    const groupSummary = (group, label, count, size, remain) =>
      '<tr class="pk-group-summary"><td colspan="7"><button type="button" class="pk-group-toggle"' +
      ' data-pk-group="' + group + '" data-count="' + count + '" data-size="' + size +
      '" data-remain="' + remain + '" aria-expanded="false">' + label + '，展开</button></td></tr>';
    const rows = groups.visible.map(p => rowOf(p, '')).join('');
    const restSummary = groups.rest.length
      ? groupSummary('rest', '其余未用完 ' + groups.rest.length + ' 个包（面额合计 ' +
          fmtTok(groups.restSize) + ' · 剩余 ' + fmtTok(groups.restRemain) + '）',
          groups.rest.length, groups.restSize, groups.restRemain) +
        groups.rest.map(p => rowOf(p, 'rest')).join('')
      : '';
    const usedSummary = groups.used.length
      ? groupSummary('used', '已用完 ' + groups.used.length + ' 个包（面额合计 ' +
          fmtTok(groups.usedSize) + '）', groups.used.length, groups.usedSize, 0) +
        groups.used.map(p => rowOf(p, 'used')).join('')
      : '';
    return '<div class="box"><header><h3>' +
      remarkName(a.uid, esc(a.nickname || a.uid.slice(0, 8))) + ' · ' + esc(a.realm || '') +
      '</h3><span class="grow"></span><span class="note">余额 ' + fmtTok(a.remain) +
      ' / 总额 ' + fmtTok(a.size) + ' · 可用 ' + (groups.visible.length + groups.rest.length) + ' 个包' +
      (groups.used.length ? ' / 已用完 ' + groups.used.length + ' 个' : '') +
      ' · 默认展示最早到期 ' + pkDetailLimitValue(detailLimit) + ' 条</span>' +
      '</header><div class="tbl-wrap"><table class="acc"><thead><tr>' +
      '<th class="mark" aria-hidden="true"></th><th>包名 / 来源</th>' +
      '<th class="num">面额</th><th class="num">剩余</th><th class="num">已用</th>' +
      '<th class="num">发放</th><th class="num">到期</th>' +
      '</tr></thead><tbody>' + rows + restSummary + usedSummary + '</tbody></table></div></div>';
  }).join('');
}

if ($('pkDetail')) $('pkDetail').addEventListener('click', ev => {
  const btn = ev.target.closest('button[data-pk-group]');
  if (!btn) return;
  const body = btn.closest('tbody');
  if (!body) return;
  const group = btn.dataset.pkGroup;
  const expanded = btn.getAttribute('aria-expanded') === 'true';
  body.querySelectorAll('tr[data-pk-row="' + group + '"]').forEach(row => { row.hidden = expanded; });
  const count = btn.dataset.count || '0';
  const size = btn.dataset.size || '0';
  const remain = btn.dataset.remain || '0';
  btn.setAttribute('aria-expanded', String(!expanded));
  if (group === 'rest') {
    btn.textContent = expanded
      ? '其余未用完 ' + count + ' 个包（面额合计 ' + fmtTok(size) + ' · 剩余 ' +
        fmtTok(remain) + '），展开'
      : '收起其余未用完 ' + count + ' 个包';
  } else {
    btn.textContent = expanded
      ? '已用完 ' + count + ' 个包（面额合计 ' + fmtTok(size) + '），展开'
      : '收起已用完 ' + count + ' 个包';
  }
});

/* 到期提醒快照（零上游请求）：吃 /overview 里已有的 credits_expiry_buckets ——
   由签到与余额后台刷新按自然日聚合后写进 state.json，随首页统计一起到。
   此前快照只有「最早一批」，同一天多个包会被少算，扣穿第一批后整行消失；
   现在批次由后端聚合（date/expires_at/remain），与「积分构成」的逐包按日汇总同口径。

   旧 state（升级后尚未跑过一轮余额刷新，或 Redis 快照来自旧版本）没有 buckets，
   退回 credits_earliest_expiry / credits_earliest_remaining 只显示最早一批，保证卡片
   不空白；下一轮刷新后自动变成完整视图。

   剩余天数按自然日算（不再对精确时间戳 ceil——后者会把明天/今天多算一天，
   日均需耗随之偏小）。默认只展开最近到期的 3 个账号，其余收纳。 */
// expCSTDate 把时间戳格式化成 UTC+8 的自然日（YYYY-MM-DD）。上游到期字段与后端
// credits_expiry_buckets.date 都是 +08 口径，前端不能拿浏览器本地时区去截日期。
function expCSTDate(value) {
  const d = value instanceof Date ? value : new Date(value);
  if (isNaN(d.getTime())) return '';
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  }).formatToParts(d);
  const part = t => (parts.find(x => x.type === t) || {}).value || '';
  return part('year') + '-' + part('month') + '-' + part('day');
}

function expBucketList(a) {
  const raw = Array.isArray(a && a.credits_expiry_buckets) ? a.credits_expiry_buckets : [];
  const out = [];
  for (const b of raw) {
    const date = String((b && b.date) || '').slice(0, 10);
    const remain = Number((b && b.remain) || 0);
    if (date && remain > 0) out.push({ date, remain, estimated: !!(b && b.estimated) });
  }
  if (out.length) {
    out.sort((x, y) => (x.date < y.date ? -1 : x.date > y.date ? 1 : 0));
    return out;
  }
  // 旧 state 兜底：只有最早一批。
  const ms = a && a.credits_earliest_expiry ? new Date(a.credits_earliest_expiry).getTime() : NaN;
  const remain = Number((a && a.credits_earliest_remaining) || 0);
  if (Number.isFinite(ms) && remain > 0) {
    return [{ date: expCSTDate(ms), remain }];
  }
  return [];
}

// expDayDiff 按 UTC+8 自然日算剩余天数：今天=0、明天=1。不拿精确时间戳 ceil——
// 那会把明天/今天多算一天，日均需耗随之偏小（旧快照的口径问题）。
function expDayDiff(dateStr) {
  const ms = Date.parse(dateStr + 'T00:00:00+08:00');
  const base = Date.parse(expCSTDate(Date.now()) + 'T00:00:00+08:00');
  if (!Number.isFinite(ms) || !Number.isFinite(base)) return null;
  return Math.round((ms - base) / PK_DAY_MS);
}

// 面板「N 天内合计」的 N 与第一层清仓窗口同源：读取配置 expiring_first_days（1..7，
// 默认 7），不再固定写死 7 天/8 天窗口。配置尚未加载时用后端默认值 7。
function expiryFirstDays() {
  const raw = (typeof cfgLoaded !== 'undefined' && cfgLoaded && cfgLoaded.pool)
    ? Number(cfgLoaded.pool.expiring_first_days) : NaN;
  const n = Number.isFinite(raw) ? Math.floor(raw) : 7;
  return Math.min(7, Math.max(1, n));
}

function renderExpirySnapshot(d) {
  /* 三档：可用（顶部）/ 已暂停（中间）/ 已禁用（底部）。
     - 已禁用：不参与选号、积分无法消耗；余额后台刷新还会跳过它
       （schedule.include_disabled_in_tasks=false），数据停在最后一次成功刷新，日期一过又会被
       days>=0 静默丢掉、看起来像「被消耗了」。→ 单列在底部、不进合计、日均需耗留 —。
     - 已暂停：暂停只影响派发，签到 / 活跃上报 / 保活 / 余额刷新照常跑（pool entry.go 的
       Paused 注释），数据是新的；恢复选号后积分仍可在到期前使用，到期日是真实压力。
       → 单列在中间、照常计入合计与日均。
     两档都保留行内的日期与金额：到期前重登 / 恢复选号是真实的行动信号，不能藏。 */
  const rows = [];
  for (const a of (d && d.accounts) || []) {
    const bs = expBucketList(a).filter(b => {
      const days = expDayDiff(b.date);
      return days !== null && days >= 0;
    });
    if (!bs.length) continue;  // 无未来批次（长期包/已清空）不入表
    rows.push({ a, bs, tier: a.disabled ? 'off' : (a.paused ? 'paused' : 'ok') });
  }
  // 按最早到期日升序；同一天按昵称/uid 兜底，保证多次刷新顺序稳定。
  rows.sort((x, y) => {
    if (x.bs[0].date !== y.bs[0].date) return x.bs[0].date < y.bs[0].date ? -1 : 1;
    const ax = String(x.a.nickname || x.a.uid || '');
    const ay = String(y.a.nickname || y.a.uid || '');
    return ax < ay ? -1 : ax > ay ? 1 : 0;
  });
  // 排序后再分组：组内仍按到期日升序；可用在前、已暂停居中、已禁用垫底。
  const usableRows = rows.filter(r => r.tier === 'ok');
  const pausedRows = rows.filter(r => r.tier === 'paused');
  const offRows = rows.filter(r => r.tier === 'off');
  const EXP_HEAD = 3;  // 默认只展开最近到期的 3 个账号，其余收纳成一行
  /* 「最近到期」这一格分两层（用户反馈：旧版日期 / 随后 N 批 / 7 天内合计 三行
     同字号同颜色，主次分不出来）：
       第一行 = 日期（加大加粗）+「（明天到期）」+「7 天内合计 N」，
       第二行 = 后续批次索引，只给日期与剩余量，弱化到 --ink-3 / 12px。
     该批积分与日均需耗本来就有独立列，这里不再重复一遍；紧急性依旧只由
     「距到期」列着色，不额外加色点。 */
  const rowOf = ({ a, bs, tier }, hidden) => {
    const first = bs[0];
    const days = expDayDiff(first.date);
    const daily = Math.ceil(first.remain / Math.max(1, days));
    const firstDays = expiryFirstDays();
    const week = bs.filter(b => {
      const dd = expDayDiff(b.date);
      return dd !== null && dd >= 0 && dd < firstDays;
    }).reduce((s, b) => s + b.remain, 0);
    // 已禁用号没有「消耗」可言：距到期与金额弱化，日均需耗留 —；日期照常显示（重登截止）。
    // 已暂停号余额是新的、到期日照常计入，所以不弱化，只加标签说明它暂时不参与派发。
    const off = tier === 'off';
    const color = off ? 'var(--ink-3)' : days <= 3 ? 'var(--bad)' : days <= 7 ? 'var(--warn)' : 'var(--ok)';
    const when = days === 0 ? '今天到期' : days === 1 ? '明天到期' : days + ' 天后到期';
    const badge = off
      ? '<span class="tag mute" style="margin-left:6px" title="不参与选号，积分无法消耗；重新登录 / 解禁后可在到期前使用">已禁用·不可消耗</span>'
      : tier === 'paused'
        ? '<span class="tag warn" style="margin-left:6px" title="暂停只影响派发：余额仍在刷新，到期日照常计入合计；恢复选号后可在到期前使用">已暂停 · 暂不消耗</span>'
        : '';
    const head = '<div class="exp-first">' +
      '<span class="exp-date">' + esc(first.date) + '</span>' +
      '<span class="exp-days">（' + when + '）</span>' +
      (week > first.remain ? '<span class="exp-week">' + firstDays + ' 天内合计 <b>' + fmtTok(week) + '</b></span>' : '') +
      (first.estimated ? '<span class="exp-est" title="该日期是按计量周期（CycleEndTime）推算的，不是上游给出的真实扣费截止">按计量周期推算</span>' : '') +
      '</div>';
    const rest = bs.slice(1, 4).map(b => '<span>随后 ' + esc(b.date.slice(5)) + ' · ' +
      fmtTok(b.remain) + '</span>').join('');
    const more = bs.length > 4 ? '<span>等 ' + bs.length + ' 批</span>' : '';
    return '<tr' + (hidden ? ' data-exp-row="' + (off ? 'off' : (tier === 'paused' ? 'paused' : 'rest')) + '" hidden' : '') + '>' +
      '<td>' + remarkName(a.uid, esc(a.nickname || String(a.uid || '').slice(0, 8))) + badge + '</td>' +
      '<td>' + head +
        (rest ? '<div class="exp-batches">' + rest + more + '</div>' : '') + '</td>' +
      '<td class="num" style="color:' + color + '">' +
        (days === 0 ? '今天' : days === 1 ? '明天' : days + ' 天') + '</td>' +
      '<td class="num">' +
        (off ? '<span style="color:var(--ink-3)">' + fmtTok(first.remain) + '</span>' : fmtTok(first.remain)) + '</td>' +
      '<td class="num">' + (off ? '—' : fmtTok(daily)) + '</td>' +
      '</tr>';
  };
  // 跨账号合计（issue #102）：可用 + 已暂停都算——暂停号余额是新的、恢复选号后积分能用，
  // 到期日是真实压力；已禁用号不计入（数据停在最后一次成功刷新，花不出去，计入只会造假压力）。
  // 按 UTC+8 自然日累加「该日到期」。cn/global 的积分不同源，混用时按域分开合计。
  const expRealm = a => (a.realm === 'global' ? 'global' : 'cn');
  const countedRows = usableRows.concat(pausedRows);
  const splitRealm = new Set(countedRows.map(r => expRealm(r.a))).size > 1;
  const dayMap = new Map();
  for (const { a, bs } of countedRows) {
    for (const b of bs) {
      const key = (splitRealm ? expRealm(a) + '|' : '') + b.date;
      let t = dayMap.get(key);
      if (!t) dayMap.set(key, t = { date: b.date, realm: expRealm(a), remain: 0, uids: new Set() });
      t.remain += b.remain;
      t.uids.add(String(a.uid || ''));  // 同一账号同日多批只算一个号
    }
  }
  const dayTotals = [...dayMap.values()].sort((x, y) =>
    (x.date < y.date ? -1 : x.date > y.date ? 1 : 0) || (x.realm < y.realm ? -1 : 1));
  if ($('expTotalNote')) {
    $('expTotalNote').textContent = dayTotals.length
      ? dayTotals.length + ' 个到期日' + (offRows.length ? '（不含已禁用账号）' : '')
      : '暂无';
  }
  $('expTotalBody').innerHTML = dayTotals.map(t => {
    const days = expDayDiff(t.date);
    return '<tr><td>' + esc(t.date) +
      (splitRealm ? ' <span class="tag mute">' + (t.realm === 'global' ? '国际版' : '国内版') + '</span>' : '') +
      '</td>' +
      '<td class="num" style="color:' + (days <= 3 ? 'var(--bad)' : days <= 7 ? 'var(--warn)' : 'var(--ok)') + '">' +
        (days === 0 ? '今天' : days === 1 ? '明天' : days + ' 天') + '</td>' +
      '<td class="num">' + fmtTok(t.remain) + '</td>' +
      '<td class="num">' + t.uids.size + '</td></tr>';
  }).join('');
  // 收纳行沿用「积分构成」页的分组行样式（pk-group-summary / pk-group-toggle）。
  const rest = usableRows.slice(EXP_HEAD);
  const usableHtml = usableRows.length
    ? usableRows.slice(0, EXP_HEAD).map(r => rowOf(r, false)).join('') +
      (rest.length ? '<tr class="pk-group-summary"><td colspan="5">' +
        '<button type="button" class="pk-group-toggle" data-exp-rest data-exp-n="' + rest.length +
        '" aria-expanded="false">其余 ' + rest.length + ' 个账号，展开</button></td></tr>' +
        rest.map(r => rowOf(r, true)).join('') : '')
    : '<tr><td colspan="5">可用账号暂无未来到期批次</td></tr>';
  // 已暂停组单列在中间，默认收起：余额是新的、到期日真实，所以照常计入合计与日均。
  // .exp-est 的样式只挂在 .exp-first 下，分组行里颜色与字号得自带（维护者 #380 合并时补的）。
  const groupRow = (key, n, label, hint, tip) =>
    '<tr class="pk-group-summary"><td colspan="5">' +
    '<div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap">' +
    '<button type="button" class="pk-group-toggle" style="width:auto" data-exp-' + key +
    ' data-exp-n="' + n + '" aria-expanded="false"><span data-exp-lb>' + label + '</span></button>' +
    '<span class="exp-est" style="font-size:11px;color:var(--ink-3);cursor:default" title="' + tip + '">' +
    hint + '</span></div></td></tr>';
  const pausedHtml = pausedRows.length
    ? groupRow('paused', pausedRows.length,
        '已暂停 ' + pausedRows.length + ' 个（不参与选号，仍计入合计），展开',
        '恢复选号后可在到期前使用；到期日照常计入合计与日均',
        '暂停只影响派发：签到 / 活跃上报 / 保活 / 余额刷新照常跑，余额是新的') +
      pausedRows.map(r => rowOf(r, true)).join('')
    : '';
  // 已禁用组垫底，默认收起：数据停在最后一次成功刷新，不进合计、日均留 —。
  const offHtml = offRows.length
    ? groupRow('off', offRows.length,
        '另有 ' + offRows.length + ' 个已禁用账号（不可消耗），展开',
        '积分无法消耗，不计入合计与日均；重新登录 / 解禁后可在到期前使用',
        '余额后台刷新会跳过禁用账号，这些行停在最后一次成功刷新') +
      offRows.map(r => rowOf(r, true)).join('')
    : '';
  $('expBody').innerHTML = usableHtml + pausedHtml + offHtml;
  // 重建 tbody 后恢复用户上次的展开选择（否则下一轮 5s 轮询会把展开收回）。
  applyGroupToggle($('expBody'), 'rest', restOpen.rest);
  applyGroupToggle($('expBody'), 'paused', restOpen.paused);
  applyGroupToggle($('expBody'), 'off', restOpen.off);
  // 数据节奏透明化：界面 5 秒轮询，但卡片只随余额后台刷新更新（默认每 5 分钟）。
  const iv = Number(d && d.balance_refresh_sec) || 0;
  const at = d && d.balance_refreshed_at ? new Date(d.balance_refreshed_at).getTime() : 0;
  let cadence = '未开启后台刷新';
  if (iv > 0) {
    cadence = '每 ' + (iv % 60 === 0 ? iv / 60 + ' 分钟' : iv + ' 秒') + '后台刷新';
    if (Number.isFinite(at) && at > 0) {
      const min = Math.floor((Date.now() - at) / 60000);
      cadence += '，' + (min < 1 ? '刚刚更新' : min + ' 分钟前更新');
    }
  }
  const noteParts = [];
  if (usableRows.length) noteParts.push(usableRows.length + ' 个可用账号有未到期批次');
  if (pausedRows.length) noteParts.push(pausedRows.length + ' 个已暂停（仍计入合计）');
  if (offRows.length) noteParts.push(offRows.length + ' 个已禁用（不计入合计）已单列');
  $('expNote').textContent = noteParts.length
    ? noteParts.join(' · ') + ' · ' + cadence + ' · 明细见「积分构成」'
    : '暂无未来到期批次';
}

/* 到期提醒三档的收起行文案：{n} 由按钮上的 data-exp-n 填。rest = 「其余账号」收纳，
   paused = 已暂停（中间一档），off = 已禁用（底部一档）。三档各存各的展开态，互不牵连。 */
const EXP_GROUP_LABEL = {
  rest: ['其余 {n} 个账号，展开', '收起其余 {n} 个账号'],
  paused: ['已暂停 {n} 个（不参与选号，仍计入合计），展开', '收起已暂停 {n} 个'],
  off: ['另有 {n} 个已禁用账号（不可消耗），展开', '收起 {n} 个已禁用账号'],
};

// 按 restOpen 把指定 tbody 的某个收纳分组落到「展开/收起」状态。渲染重建 innerHTML 后必须
// 调用一次，否则用户上一次的展开选择会丢（5s 轮询每次都会重建）。
function applyGroupToggle(body, key, expanded) {
  if (!body) return;
  const btn = body.querySelector('button[data-exp-' + key + ']');
  if (!btn) return;
  body.querySelectorAll('tr[data-exp-row="' + key + '"]').forEach(row => { row.hidden = !expanded; });
  btn.setAttribute('aria-expanded', String(!!expanded));
  const tpl = (EXP_GROUP_LABEL[key] || EXP_GROUP_LABEL.rest)[expanded ? 1 : 0];
  const text = tpl.replace('{n}', btn.dataset.expN);
  const lb = btn.querySelector('[data-exp-lb]');
  if (lb) lb.textContent = text; else btn.textContent = text;
}

// 收纳行展开/收起（与「积分构成」页 pkDetail 同款：查 data 行 + aria-expanded + 改按钮文案）。
// 监听挂在 tbody 上（渲染替换 innerHTML 不会丢）；到期提醒用本函数。
// 用户选择写进 restOpen[键]，渲染函数重建 tbody 后调 applyGroupToggle 恢复。
function bindGroupToggle(id) {
  const body = $(id);
  if (!body) return;
  body.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-exp-rest],button[data-exp-paused],button[data-exp-off]');
    if (!btn) return;
    const key = btn.hasAttribute('data-exp-rest') ? 'rest'
      : (btn.hasAttribute('data-exp-paused') ? 'paused' : 'off');
    const next = btn.getAttribute('aria-expanded') !== 'true';
    restOpen[key] = next;
    applyGroupToggle(body, key, next);
  });
}
bindGroupToggle('expBody');

/* ── 精简 QR 编码器（券码 + 登录授权链接用）────────────────────────────
   规格子集：byte 模式、ECC L、版本 1-6（v6 两块相等，需交织）、固定掩码 0。
   完整性：规范允许任选掩码（解码器按格式信息位自行去掩码），固定掩码不影响
   可扫描性；已用 python qrcode 库对多输入多版本做逐像素交叉验证
   （强制 byte 模式 + mask 0，5/5 全部 diff=0）。面板 CSP 只允许 self，外链 QR 服务不可用。 */
// GF(256) 对数/指数表（本原多项式 0x11d）
const QR_EXP = new Array(512), QR_LOG = new Array(256);
(() => {
  let x = 1;
  for (let i = 0; i < 255; i++) { QR_EXP[i] = x; QR_LOG[x] = i; x <<= 1; if (x & 0x100) x ^= 0x11d; }
  for (let i = 255; i < 512; i++) QR_EXP[i] = QR_EXP[i - 255];
})();
const gmul = (a, b) => (a && b) ? QR_EXP[QR_LOG[a] + QR_LOG[b]] : 0;

// 各版本参数（下标 = 版本-1）：[数据码字总数, 每块纠错码字数, 块数]，ECC L。
// v1-5 单块（免交织）；v6 两块相等各 68 数据字。授权链接约 108 字节，v5 上限 106
// 差两个字节，正好卡在版本边界上，所以必须补 v6。
const QR_V = [[19, 7, 1], [34, 10, 1], [55, 15, 1], [80, 20, 1], [108, 26, 1], [136, 18, 2], [156, 20, 2], [194, 24, 2], [232, 30, 2]];
// 对齐图案中心坐标（v2+；与定位图案重叠的位置在放置时跳过）
const QR_ALIGN = [[], [6, 18], [6, 22], [6, 26], [6, 30], [6, 34], [6, 22, 38], [6, 24, 42], [6, 26, 46]];
const QR_MASK = (r, c) => (r + c) % 2 === 0; // 掩码模式 0

// 生成多项式（最高次系数在前，g[0] 恒为 1）
function qrGenPoly(deg) {
  let g = [1];
  for (let i = 0; i < deg; i++) {
    const a = QR_EXP[i], ng = new Array(g.length + 1).fill(0);
    ng[0] = g[0];
    for (let j = 1; j < g.length; j++) ng[j] = g[j] ^ gmul(a, g[j - 1]);
    ng[g.length] = gmul(a, g[g.length - 1]);
    g = ng;
  }
  return g;
}

// Reed-Solomon 求余（综合除法），返回 deg 个纠错码字
function rsRem(data, deg) {
  const g = qrGenPoly(deg);
  const res = data.concat(new Array(deg).fill(0));
  for (let i = 0; i < data.length; i++) {
    const f = res[i];
    if (f) for (let j = 0; j < g.length; j++) res[i + j] ^= gmul(g[j], f);
  }
  return res.slice(data.length);
}

// 文本 → 码字流（byte 模式：0100 + 8 位计数 + 数据 + 终止符 + 0xEC/0x11 填充）
function qrDataCodewords(text, dataCap) {
  const bytes = Array.from(new TextEncoder().encode(text));
  const bits = [];
  const push = (val, n) => { for (let i = n - 1; i >= 0; i--) bits.push((val >> i) & 1); };
  push(4, 4);            // byte 模式
  push(bytes.length, 8); // v1-9 计数 8 位
  for (const b of bytes) push(b, 8);
  const cap = dataCap * 8;
  push(0, Math.min(4, cap - bits.length));   // 终止符
  while (bits.length % 8) bits.push(0);
  const out = [];
  for (let i = 0; i < bits.length; i += 8) {
    let v = 0; for (const b of bits.slice(i, i + 8)) v = (v << 1) | b;
    out.push(v);
  }
  for (let p = 0; out.length < dataCap; p ^= 1) out.push(p ? 0x11 : 0xEC);
  return out;
}

// 主入口：text → 布尔矩阵（true=深色模块）
function qrMatrix(text) {
  const bytes = Array.from(new TextEncoder().encode(text));
  // 版本选择：需求 ≈ 2 码字头 + 文本长度，取首个放得下的版本
  let ver = 0;
  for (let v = 0; v < QR_V.length; v++) { if (bytes.length + 2 <= QR_V[v][0]) { ver = v + 1; break; } }
  if (!ver) throw new Error('QR: text too long (>' + (QR_V[QR_V.length - 1][0] - 2) + ' bytes)');
  const [dataCap, ecCap, nblk] = QR_V[ver - 1];
  const n = 17 + 4 * ver;

  const M = Array.from({ length: n }, () => new Array(n).fill(false));
  const F = Array.from({ length: n }, () => new Array(n).fill(false)); // 功能模块占位

  const setF = (r, c, v) => { M[r][c] = v; F[r][c] = true; };
  // 定位图案 + 分隔带
  const finder = (r0, c0) => {
    for (let r = -1; r <= 7; r++) for (let c = -1; c <= 7; c++) {
      const rr = r0 + r, cc = c0 + c;
      if (rr < 0 || cc < 0 || rr >= n || cc >= n) continue;
      const dark = r >= 0 && r <= 6 && c >= 0 && c <= 6 && (r === 0 || r === 6 || c === 0 || c === 6 || (r >= 2 && r <= 4 && c >= 2 && c <= 4));
      setF(rr, cc, dark);
    }
  };
  finder(0, 0); finder(0, n - 7); finder(n - 7, 0);
  // 校正图形（仅贯穿两定位图案之间：8..n-9，不得覆盖定位图案本体）
  for (let r = 8; r <= n - 9; r++) setF(r, 6, r % 2 === 0);
  for (let c = 8; c <= n - 9; c++) setF(6, c, c % 2 === 0);
  // 对齐图案（v2+，只跳过与三个定位图案重叠的位置；v7+ 的中心会落在贯穿线上，
  // 那时按 F 判定会整块漏掉，所以判据只看是否压到定位图案的 9×9 区域）
  const align = QR_ALIGN[ver - 1] || [];
  const hitsFinder = (r, c) =>
    (r <= 8 && c <= 8) || (r <= 8 && c >= n - 9) || (r >= n - 9 && c <= 8);
  for (const ar of align) for (const ac of align) {
    if (hitsFinder(ar, ac)) continue;
    for (let r = -2; r <= 2; r++) for (let c = -2; c <= 2; c++)
      setF(ar + r, ac + c, Math.max(Math.abs(r), Math.abs(c)) !== 1);
  }
  // 暗模块 + 格式信息（ECC L=01，掩码 0）——BCH(15,5) + 0x5412 异或。
  // 位序遵循规范（与 python qrcode 逐位对齐验证）：bit i 从 LSB 起数，
  // 副本一走左上角 L 形、副本二走右下 L 形。
  let fmt = (1 << 3) | 0; // L<<3 | mask
  let rem = fmt << 10;
  for (let i = 14; i >= 10; i--) if ((rem >> i) & 1) rem ^= 0x537 << (i - 10);
  fmt = ((fmt << 10) | rem) ^ 0x5412; // 15 位
  const fb = i => (fmt >> i) & 1;
  // 副本一（左上）：位 0..5 → (i,8)；6 → (7,8)；7 → (8,8)
  for (let i = 0; i <= 5; i++) setF(i, 8, !!fb(i));
  setF(7, 8, !!fb(6)); setF(8, 8, !!fb(7));
  // 副本一续 + 副本二（右下）：位 8..14 → (n-15+i, 8)；位 0..7 → (8, n-1-i)；8 → (8,7)；9..14 → (8,14-i)
  for (let i = 8; i <= 14; i++) setF(n - 15 + i, 8, !!fb(i));
  for (let i = 0; i <= 7; i++) setF(8, n - 1 - i, !!fb(i));
  setF(8, 7, !!fb(8));
  for (let i = 9; i <= 14; i++) setF(8, 14 - i, !!fb(i));
  // 暗模块（恒为深色，位于副本一垂直段末端）
  setF(n - 8, 8, true);
  // 版本信息块（v7+ 必填，18 位 BCH(6,18) 多项式 0x1F25，两份副本：
  // 右上 6×3 与左下转置位置）。低版本没有这块，多写会破坏数据区。
  if (ver >= 7) {
    let vi = ver << 12;
    for (let i = 17; i >= 12; i--) if ((vi >> i) & 1) vi ^= 0x1F25 << (i - 12);
    vi = (ver << 12) | (vi & 0xFFF);
    for (let i = 0; i < 18; i++) {
      const bit = ((vi >> i) & 1) === 1;
      setF((i / 3) | 0, n - 11 + i % 3, bit);
      setF(n - 11 + i % 3, (i / 3) | 0, bit);
    }
  }

  // 数据码字 + 纠错码字 → 位流
  const dcw = qrDataCodewords(text, dataCap);
  // 分块独立算纠错，再按规范交织：先逐列取数据字，再逐列取纠错字（单块时即原顺序）
  const per = dataCap / nblk;
  const blk = Array.from({ length: nblk }, (_, i) => dcw.slice(i * per, (i + 1) * per));
  const ecs = blk.map(b => rsRem(b, ecCap));
  const cw = [];
  for (let i = 0; i < per; i++) for (const b of blk) cw.push(b[i]);
  for (let i = 0; i < ecCap; i++) for (const e of ecs) cw.push(e[i]);
  const bits = [];
  for (const b of cw) for (let i = 7; i >= 0; i--) bits.push((b >> i) & 1);

  // 蛇形放置（成对列，从右向左，跳过第 6 列），写数据时直接异或掩码
  let bi = 0, up = true;
  for (let x = n - 1; x > 0; x -= 2) {
    if (x === 6) x--;
    for (let i = 0; i < n; i++) {
      const r = up ? n - 1 - i : i;
      for (const c of [x, x - 1]) {
        if (F[r][c]) continue;
        const bit = bi < bits.length ? bits[bi++] : 0;
        M[r][c] = bit ? !QR_MASK(r, c) : QR_MASK(r, c);
      }
    }
    up = !up;
  }
  return M;
}

// 矩阵 → SVG（quiet zone 4 模块）
function qrSVG(M, px) {
  const n = M.length, q = 4, total = n + q * 2;
  let s = '<svg viewBox="0 0 ' + total + ' ' + total + '" width="' + px + '" height="' + px + '" shape-rendering="crispEdges" role="img" style="background:#fff">';
  for (let r = 0; r < n; r++) for (let c = 0; c < n; c++)
    if (M[r][c]) s += '<rect x="' + (c + q) + '" y="' + (r + q) + '" width="1" height="1"/>';
  return s + '</svg>';
}

/* ── 开学季券码查询（弹窗，仿活动页 #/prizes?tab=vouchers）──────────── */
/* copyText：clipboard API 只在 secure context（https/localhost）可用，
   远程 http 面板会拿不到 navigator.clipboard → 降级 execCommand。 */
function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) return navigator.clipboard.writeText(text);
  return new Promise((resolve, reject) => {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.cssText = 'position:fixed;opacity:0';
    document.body.appendChild(ta);
    ta.select();
    try { document.execCommand('copy') ? resolve() : reject(new Error('copy failed')); }
    catch (e) { reject(e); }
    finally { ta.remove(); }
  });
}

function vcCard(v) {
  const expired = v.valid_to && new Date(v.valid_to) < new Date();
  return '<div class="vc' + (expired ? ' expired' : '') + '">' +
    '<div class="hd"><span class="nm">' + esc(v.prize_name || v.sku_code || '券') + '</span>' +
    (expired ? '<span class="tag bad">已过期</span>' : '<span class="tag ok">可使用</span>') + '</div>' +
    '<div class="meta">' +
      (v.valid_to ? '有效期至 ' + esc(v.valid_to) : '长期有效') +
      (v.granted_at ? ' · ' + esc(v.granted_at.slice(0, 10)) + ' 抽中' : '') +
    '</div>' +
    '<div class="sep"></div>' +
    '<div class="ft"><span class="lab">券码</span><code>' + esc(v.code || '-') + '</code>' +
    '<span class="acts">' +
      (v.code ? '<button class="xs ghost" data-qr="' + esc(v.code) + '">二维码</button>' : '') +
      '<button class="xs ghost" data-copy="' + esc(v.code || '') + '">复制</button>' +
    '</span></div>' +
    '</div>';
}

async function loadSchoolVouchers() {
  const body = $('vcBody');
  $('vcVeil').classList.add('on');
  body.innerHTML = '<div class="state"><span class="dots">查询中</span></div>';
  $('vcNote').textContent = '';
  try {
    const d = await api('school/vouchers');
    const arr = d.accounts || [];
    const ok = arr.filter(a => !a.error);
    const total = ok.reduce((n, a) => n + (a.vouchers || []).length, 0);
    body.innerHTML = ok.filter(a => (a.vouchers || []).length).map(a =>
      '<div class="vc-acct"><span class="nm">' + remarkName(a.uid, esc(a.nickname || a.uid)) + '</span>' +
      '<span>' + a.vouchers.length + ' 张</span></div>' +
      a.vouchers.map(vcCard).join('')
    ).join('') || '<div class="empty"><div class="big">🎟️</div>还没有抽到券</div>';
    $('vcNote').textContent = total ? total + ' 张券 · ' + ok.filter(a => !(a.vouchers || []).length).length + ' 个账号未抽中' : '';
    const errs = arr.filter(a => a.error);
    if (errs.length) {
      body.insertAdjacentHTML('beforeend', '<div class="note" style="color:var(--warn);margin-top:8px">查询失败：' +
        errs.map(a => remarkName(a.uid, esc(a.nickname || a.uid.slice(0, 8))) + '（' + esc(a.error) + '）').join('、') + '</div>');
    }
    body.querySelectorAll('button[data-copy]').forEach(b => b.onclick = async () => {
      try { await copyText(b.dataset.copy); toast('券码已复制', 'ok'); }
      catch (e) { toast('复制失败，请手动选择券码', 'err'); }
    });
    // 二维码：券码本体编码为 QR（到店出示扫描），点击切换显示/隐藏
    body.querySelectorAll('button[data-qr]').forEach(b => b.onclick = () => {
      const card = b.closest('.vc');
      const old = card.querySelector('.vc-qr');
      if (old) { old.remove(); return; }
      const box = document.createElement('div');
      box.className = 'vc-qr';
      try { box.innerHTML = qrSVG(qrMatrix(b.dataset.qr), 148); }
      catch (e) { box.innerHTML = '<span class="note">二维码生成失败：' + esc(e.message) + '</span>'; }
      card.appendChild(box);
    });
  } catch (e) {
    body.innerHTML = '<div class="state err">' + esc(e.message) + '</div>';
  }
}

// 按需拉取（移植上游 8391a05）：packages 是**逐账号实时查上游**，切进本视图就打一次，
// 账号一多既慢又压上游。有缓存先直接渲染（标注数据年龄），只有首次进入或显式刷新生效。
let lastPackages = null, lastPackagesAt = 0, lastPkLimit = 0;

// invalidatePackages 账号/凭据/余额变更后作废积分构成与到期明细缓存。
// 缓存没有 TTL，不加这一处会把旧 401 行一直顶到用户手点刷新——重新登录后
// 「点检查还是 401」的观感就是这么来的。
function invalidatePackages() { lastPackages = null; lastPackagesAt = 0; }

async function loadPackages(force) {
  if (!force && lastPackages) {
    renderPackages(lastPackages, lastPkLimit);
    const ageMin = Math.floor((Date.now() - lastPackagesAt) / 60000);
    if (ageMin > 0) $('pkNote').textContent = lastPackages.accounts.length + ' 个账号 · ' + ageMin + ' 分钟前的数据，点「刷新」更新';
    return;
  }
  $('pkSummary').innerHTML = '<div class="empty">查询中…（逐账号向上游实时查询）</div>';
  $('pkDetail').innerHTML = '';
  $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">查询中…</div>';
  try {
    const [d, c] = await Promise.all([
      api('packages'),
      api('config').catch(() => null),
    ]);
    lastPackages = d;
    lastPackagesAt = Date.now();
    lastPkLimit = pkDetailLimit(c && c.config);
    renderPackages(d, lastPkLimit);
  } catch (e) {
    $('pkSummary').innerHTML = '<div class="empty">读取失败：' + esc(e.message) + '</div>';
    $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">读取失败：' + esc(e.message) + '</div>';
  }
}

// 「刷新」始终实时查：必须显式 force —— 直接 `onclick = loadPackages` 会把事件对象当真值传进去，恒等于强刷。
if ($('btnPk')) $('btnPk').onclick = () => loadPackages(true);

/* ══ 账号备注（服务端 state.json；账号池 / 用量两个视图共用 overview 里的值）══════
   备注存在服务端（与分组同一条通路），换浏览器 / 清缓存都还在。
   展示层只替换文本并挂 .rm-ghost 虚体，账号标识本身仍由服务端下发；
   备注是纯管理信息，不参与选号 / 计费 / 鉴权。 */
function remarksAll() {
  if (remarksCache) return remarksCache;
  try { remarksCache = JSON.parse(localStorage.getItem(LS_REMARKS)) || {}; }
  catch (e) { remarksCache = {}; }
  return remarksCache;
}
// 账号记录（服务端 overview 快照里的一条），按完整 uid 精确匹配；查不到返回 null。
function accountOf(uid) {
  const u = String(uid == null ? '' : uid);
  if (!u) return null;
  return ((overviewData && overviewData.accounts) || []).find(s => String(s.uid || '') === u) || null;
}
// 备注值取自服务端下发的 overviewData.accounts[].remark（完整 uid）。
function remarkOf(uid) {
  const acc = accountOf(uid);
  return acc ? String(acc.remark || '') : '';
}
// 昵称（auth 文件里的 account.nickname，服务端经 overview 下发）；空 = 上游没给。
function nicknameOf(uid) {
  const acc = accountOf(uid);
  return acc ? String(acc.nickname || '').trim() : '';
}
/* 显示名的判定顺序是「备注 → 昵称 → 调用点自己拼的兜底」，判定收在下面两个函数里。
   为什么收进来：账号名此前由三十多个调用点各拼一份（uid.slice(0,8) / '未命名' /
   uid / "uid 昵称"），同一个账号在不同页面显示不同名字，没写备注的账号尤其明显
   ——备注只在有备注的号上生效，没备注的号各页面显示的是各自的兜底值。 */
/* nameHtml 必须是已转义的 HTML。有备注时返回「备注 + 原标识（浅色虚体）」；
   没备注但有昵称时直接用昵称（不再让各页面各拼各的）。 */
function remarkName(uid, nameHtml) {
  const r = remarkOf(uid);
  if (r) return esc(r) + '<span class="rm-ghost">' + nameHtml + '</span>';
  const nick = nicknameOf(uid);
  return nick ? esc(nick) : nameHtml;
}
/* 纯文本上下文（title / toast / confirm / option / textContent）不能塞 HTML */
function remarkText(uid, name) {
  const r = remarkOf(uid);
  if (r) return r + ' ' + name;
  return nicknameOf(uid) || name;
}
/* 只有一列账号标识的表（限流明细 / 配额扫描 / 用量按账号）用它代替 remarkName：
   这些表没有独立的 uid 列，昵称顶掉 uid 之后就没法定位是哪个号了。有备注时与
   remarkName 一致；没备注时输出「昵称 + 浅色 uid」，两样都留。 */
function remarkNameWithUID(uid, uidHtml) {
  if (remarkOf(uid)) return remarkName(uid, uidHtml);
  const nick = nicknameOf(uid);
  return nick ? esc(nick) + '<span class="rm-ghost">' + uidHtml + '</span>' : uidHtml;
}
/* C 类：只拿得到「昵称(uid8)」标签，按 uid 前 8 位反查；前缀撞车或查不到就原样返回。
   shown 可覆盖展示文本（请求记录表格只显示剥掉括号的昵称，但仍按完整标签反查）。 */
function remarkLabel(acctLabel, shown) {
  const label = String(acctLabel == null ? '' : acctLabel);
  const out = shown == null ? label : String(shown);
  const m = /^(.*)\(([^()]*)\)$/.exec(label);
  if (!m || !m[2] || m[2].length > 8) return out;
  const hits = ((overviewData && overviewData.accounts) || []).filter(s => String(s.uid || '').slice(0, 8) === m[2]);
  if (hits.length !== 1) return out;
  const r = remarkOf(hits[0].uid);
  return r ? r + ' ' + out : out;
}
/* C006：日志行是「昵称(uid8)」自由文本，只按已知标签做精确子串替换（不用正则） */
function remarkSysLog(text) {
  let t = String(text == null ? '' : text);
  for (const s of (overviewData && overviewData.accounts) || []) {
    const nick = String(s.nickname || '').trim();
    if (!nick || !s.remark) continue;
    const label = nick + '(' + String(s.uid || '').slice(0, 8) + ')';
    t = t.split(label).join(remarkOf(s.uid) + ' ' + label);
  }
  return t;
}
/* 旧版本机备注迁移：本地键是 uid 前 8 位，服务端按完整 uid 存。把前缀映射回池内
   账号；前缀撞车（多个账号同前缀）或池里没有的，跳过不猜——宁可漏也不写到错的号上。 */
function remarkMigrateMap(local, accounts) {
  const byPrefix = {};
  for (const s of accounts || []) {
    const p = String(s.uid || '').slice(0, 8);
    if (p) (byPrefix[p] = byPrefix[p] || []).push(s.uid);
  }
  const out = [];
  for (const k of Object.keys(local || {})) {
    const v = String(local[k] || '').trim();
    const hits = byPrefix[k] || [];
    if (v && hits.length === 1) out.push([hits[0], v]);
  }
  return out;
}

/* 编辑器的行来自 overview 缓存（账号池加载过就有）。只列池内账号——账号移出池后
   服务端不再下发它，本机也没有真值可改。 */
function remarkFormRows() {
  return ((overviewData && overviewData.accounts) || [])
    .filter(s => s.uid)
    .map(s => ({ uid: s.uid, who: s.nickname || s.uid, group: s.group || '', remark: s.remark || '' }));
}

/* 备注 / 分组的原始值（保存时只提交真正改动过的行，避免「保存」顺手把几十个账号
   各打一次接口）。 */
let remarkOrig = {};
/* onlyUID 非空时只渲染该账号一行（账号池行内「备注」按钮走这条），避免为改一个号
   在几十行里翻找。 */
function renderRemarkBody(onlyUID) {
  const box = $('remarkBody');
  if (!box) return;
  let rows = remarkFormRows();
  if (onlyUID) rows = rows.filter(r => r.uid === onlyUID);
  remarkOrig = {};
  rows.forEach(r => { remarkOrig[r.uid] = { remark: r.remark, group: r.group }; });
  // 旧版本机备注（uid 前 8 位）只在用户点按钮后逐条上传，不自动写服务端。
  const pending = remarkMigrateMap(remarksAll(), (overviewData && overviewData.accounts) || []);
  box.innerHTML = (rows.length
    ? rows.map(r => '<div class="rm-row"><span class="rm-who" title="' + esc(r.who) + '">' + esc(r.who) + '</span>' +
        '<input type="text" data-uid="' + esc(r.uid) + '" value="' + esc(r.remark) + '" placeholder="备注（留空即清除）" maxlength="24">' +
        '<input type="text" data-guid="' + esc(r.uid) + '" value="' + esc(r.group) + '" placeholder="分组（留空即未分组）" maxlength="24">' +
        '</div>').join('')
    : '<div class="empty">暂无账号：先在「账号池」加载一次账号列表。</div>') +
    (pending.length
      ? '<div class="rm-row"><span class="rm-who">本机旧备注</span>' +
        '<button class="xs" data-rmigrate="1" type="button">把 ' + pending.length + ' 条本机旧备注上传到服务端</button></div>'
      : '');
  const mb = box.querySelector('[data-rmigrate]');
  if (mb) mb.onclick = migrateLocalRemarks;
}
function openRemarks(onlyUID) {
  renderRemarkBody(typeof onlyUID === 'string' ? onlyUID : '');
  if ($('remarkVeil')) $('remarkVeil').classList.add('on');
}
function closeRemarks() { if ($('remarkVeil')) $('remarkVeil').classList.remove('on'); }
/* 保存后重拉 overview（备注/分组都在它里面），用量视图再按新数据重渲染。 */
async function reloadRemarkViews() {
  try { await loadOverview(true); } catch (e) { /* 拉取失败保持旧画面，保存结果由 toast 报 */ }
  if (view === 'usage' && usageData) renderUsage(usageData);
}
async function postRemarks(pairs) {
  let ok = 0;
  const bad = [];
  for (const [uid, remark] of pairs) {
    try { await api('accounts/' + encodeURIComponent(uid) + '/remark', { method: 'POST', body: JSON.stringify({ remark }) }); ok++; }
    catch (e) { bad.push(remarkText(uid, uid.slice(0, 8)) + '：' + e.message); }
  }
  return { ok, bad };
}
async function migrateLocalRemarks() {
  const pending = remarkMigrateMap(remarksAll(), (overviewData && overviewData.accounts) || []);
  if (!pending.length) return;
  const { ok, bad } = await postRemarks(pending);
  // 全部成功才清本地键；部分失败保留，重试只会覆盖同值，无副作用。
  if (!bad.length) {
    try { localStorage.removeItem(LS_REMARKS); } catch (e) { /* 删不掉就下次再传，幂等 */ }
    remarksCache = {};
  }
  await reloadRemarkViews();
  renderRemarkBody('');
  toast(bad.length
    ? '本机备注已上传 ' + ok + ' 条，失败 ' + bad.length + ' 条（' + bad[0] + '）'
    : '本机备注已全部上传到服务端（' + ok + ' 条）', bad.length ? 'err' : 'ok');
}
async function saveRemarkForm() {
  // 备注与分组都是服务端字段：只提交真正改动过的行，其余账号不发请求。
  const changed = [];
  document.querySelectorAll('#remarkBody input[data-uid]').forEach(inp => {
    const uid = inp.getAttribute('data-uid'), v = inp.value.trim();
    if (((remarkOrig[uid] || {}).remark || '') !== v) changed.push([uid, 'remark', { remark: v }]);
  });
  document.querySelectorAll('#remarkBody input[data-guid]').forEach(inp => {
    const uid = inp.getAttribute('data-guid'), v = inp.value.trim();
    if (((remarkOrig[uid] || {}).group || '') !== v) changed.push([uid, 'group', { group: v }]);
  });
  closeRemarks();
  let ok = 0;
  const bad = [];
  for (const [uid, kind, body] of changed) {
    try { await api('accounts/' + encodeURIComponent(uid) + '/' + kind, { method: 'POST', body: JSON.stringify(body) }); ok++; }
    catch (e) { bad.push(remarkText(uid, uid.slice(0, 8)) + '：' + e.message); }
  }
  await reloadRemarkViews();
  if (!changed.length) { toast('没有改动'); return; }
  const head = bad.length
    ? '已更新 ' + ok + ' 项，失败 ' + bad.length + ' 项（' + bad[0] + '）'
    : '已更新 ' + ok + ' 项';
  toast(head, bad.length ? 'err' : 'ok');
}
if ($('btnRemarks')) $('btnRemarks').onclick = () => openRemarks('');
if ($('btnRemarkClose')) $('btnRemarkClose').onclick = closeRemarks;
if ($('btnRemarkClear')) $('btnRemarkClear').onclick = async () => {
  const rows = ((overviewData && overviewData.accounts) || []).filter(s => s.uid && s.remark);
  if (!rows.length) { toast('当前没有备注可清空'); return; }
  const names = rows.slice(0, 5).map(s => remarkText(s.uid, s.nickname || String(s.uid).slice(0, 8))).join('、');
  if (!confirm('将清空服务端 ' + rows.length + ' 个账号的备注：' + names +
    (rows.length > 5 ? ' 等' : '') + '。确认？')) return;
  const { ok, bad } = await postRemarks(rows.map(s => [s.uid, '']));
  await reloadRemarkViews();
  renderRemarkBody('');
  toast(bad.length
    ? '已清空 ' + ok + ' 个，失败 ' + bad.length + ' 个（' + bad[0] + '）'
    : '已清空 ' + ok + ' 个账号的备注', bad.length ? 'err' : 'ok');
};
if ($('btnRemarkSave')) $('btnRemarkSave').onclick = saveRemarkForm;

/* 账号身份色板（8 槽）。槽位 0 = var(--accent)（**主题主色**，浅色主题下
   自动跟随；刻意保留，因为它承载的是"第一条线=当前主题强调色"的既有语义，
   不是与状态语义撞车），槽位 1~7 走 CSS 变量 --bh-1..--bh-7，两套主题各一份。

   ── 各槽色相与选它的理由（色相为实测值） ──────────────────────────
   槽0 227°  var(--accent)   主题主色，非新增取舍
   槽1  58°  黄                语义色的 38°(warn) 与 154°(ok) 之间唯一能放的点
   槽2  96°  黄绿              离三语义色都远（≥46°），最"安全"的槽位
   槽3 135°  绿                在 warn/ok 之间的另一侧，与 58° 相距 77°
   槽4 191°  青                冷色区，与 accent(227°) 相距 36°
   槽5 247°  蓝紫              与 accent 相距 19°，靠明度/饱和度区分（见下）
   槽6 295°  品红              远离所有语义色（≥66°）
   槽7 343°  玫红              与 bad(2.6°) 相距 20°，靠低饱和暖粉区分
   相邻间距：77/40/42/42/42/42/40 度（槽1→槽7 内部链），最小 40°。

   ── 为何避开语义色 ────────────────────────────────────────────────
   绿/红/黄已被状态语义占用（--ok 可用 / --bad 失败 / --warn 限流告警）。
   账号身份色若与它们同色相，同一颜色就有两个互斥含义（"某账号" vs "状态"），
   读者必然误读 —— 这是 §十一"一个视觉通道只承载一种含义"的直接推论。
   故 1~7 槽都把色相放在距 warn/ok/bad 至少 20° 的位置（浅色主题下
   warn 37°、ok 155°、bad 3°，均已核验）。

   ⚠️ 这里有一个**已实测的取舍**，勿轻改：要求「8 色 + 相邻相差距 ≥40° +
   同时避开 全部 4 个语义色(含 accent) ±20°」三者**数学上不可同时成立** ——
   4 个禁区共占 160°，而 8 槽相邻 ≥40° 需要 320° 的弧，160+320 > 360。
   穷举求解证实：若同时避开 accent，最大可实现的相邻最小间距只有 38.5°。
   因此本色板选择：**槽位 0 复用 accent（不视为撞车）**，1~7 槽避开 warn/ok/bad
   且相邻间距 ≥40°。槽 5(247°) 与 accent 相距仅 19° 是这一取舍的唯一代价 ——
   它靠**明显不同的明度/饱和度**（accent 是高饱和靛蓝、槽5 是亮紫）来区分，
   这是 20° 色相判据之外的第二条判据，符合任务"或明度/饱和度明显不同"的允许。

   ── 两套主题（硬编码 hex 必须两套，见 index.html） ────────────────
   对比度实测（深底 #14171f / 浅底 #ffffff，WCAG 对比度）：
     槽1 13.3/4.6  槽2 14.1/4.5  槽3 13.5/4.5  槽4 11.8/4.5
     槽5  6.4/11.8 槽6  7.1/5.9  槽7  6.7/6.4   槽0(var(--accent)) 4.9/5.4
   全部达到非文本对比度 3:1 的要求，且多数 ≥4.5:1。 */
const BH_COLORS = [
  'var(--accent)', 'var(--bh-1)', 'var(--bh-2)', 'var(--bh-3)',
  'var(--bh-4)', 'var(--bh-5)', 'var(--bh-6)', 'var(--bh-7)',
];
/* 域元数据：cn = 国内（CodeBuddy），global = 国际（WorkBuddy）。
   两域的积分不同源、不可互换（连上游 base 与模型目录都不同），
   因此**跨域求和语义不成立** —— 余额趋势与模型页都必须分域展示，
   不做"国内 + 国际"的全局总计。 */
const BH_REALMS = [
  { key: 'cn', label: '国内' },
  { key: 'global', label: '国际' },
];
/* bhRealm 当前选中的域。null = 尚未初始化（首次加载时按数据自动选一个非空域）。 */
let bhRealm = null;
/* realmOf 归一化账号域：空/未知归入 'other'（不静默丢弃，让它可见）。 */
function realmOf(s) {
  const r = (s && s.realm) || '';
  return r === 'cn' || r === 'global' ? r : 'other';
}
/* pickRealm 选择默认域：优先记住的选择，其次第一个有数据的已知域。 */
function pickRealm(rows) {
  const have = {};
  rows.forEach(s => { have[realmOf(s)] = true; });
  const remembered = (function () {
    try { return localStorage.getItem('bhRealm'); } catch (e) { return null; }
  })();
  if (remembered && have[remembered]) return remembered;
  const first = BH_REALMS.find(r => have[r.key]);
  if (first) return first.key;
  return have.other ? 'other' : (BH_REALMS[0] && BH_REALMS[0].key) || 'cn';
}
/* filterRealm 取当前域的账号行。 */
function filterRealm(rows, realm) {
  return rows.filter(s => realmOf(s) === realm);
}
/* renderBalanceChart 画多账号余额折线。
   x 轴按**真实时间比例**排布（30 分钟等间隔），而非数据序号等距——
   因为"什么时候到账/掉分"本身就是这张图要回答的问题。 */
function renderBalanceChart(series) {
  const host = $('bhChart');
  const rows = (series || []).filter(s => (s.points || []).length >= 1);
  if (!rows.length) {
    chartHoverClear(host);
    host.innerHTML = '<div class="us-empty">暂无余额采样。服务每 30 分钟自动记录一点，' +
      '余额刷新后即出现（也可点上方「刷新」立即采样一次）。</div>';
    return;
  }
  let t0 = Infinity, t1 = -Infinity, lo = Infinity, hi = -Infinity;
  rows.forEach(s => s.points.forEach(p => {
    const t = Number(p.t) * 1000;
    if (t < t0) t0 = t;
    if (t > t1) t1 = t;
    const c = Number(p.c);
    if (c < lo) lo = c;
    if (c > hi) hi = c;
  }));
  if (t1 <= t0) t1 = t0 + 1;                  // 单点：给最小跨度，避免除零
  if (hi <= lo) hi = lo + 1;                  // 水平线：撑开一点，否则贴边
  // y 轴下界（20260918 用户反馈"丑"的真实根因）。
  //
  // 现象：坐标轴 1854~7499，但两条线都在 2400 以上 —— 底部一大片空白。
  // 根因：`lo = Math.max(0, lo - pad)` 把下界夹到 0。夹 0 本身是对的
  //       （§十：余额非负，不能画负刻度），但代价是最低值离 0 很远时底部全空。
  //
  // 关键区分（我一开始诊断错了）：所谓"中间空档"实测只有 440/7833 = 5.6%，
  // 不是问题；真正的浪费是 0 ~ 最低值 这段（30.6%）。
  //
  // 修法：下界取 max(0, 最低值-留白)，仅当最低值本身贴近 0（< 轴高 15%）时
  // 才贴 0（那时更符合"余额从 0 起"的直觉）。
  // 不违反 §十：下界仍是真实值域下沿，轴标签是真余额，不产出不可能的刻度。
  const pad = (hi - lo) * 0.12;
  const rawLo = Math.max(0, lo - pad);
  const dataLo = lo;
  hi += pad;
  const AXIS_ZERO_SNAP = 0.15;
  lo = (dataLo <= (hi - rawLo) * AXIS_ZERO_SNAP) ? 0 : rawLo;

  // 坐标系 1:1：W 取容器实际宽度，文字/线宽不再被 CSS 缩放（见 measureWidth 注释）。
  const W = measureWidth(host), H = 200, PL = 52, PR = 12, PT = 12, PB = 26;
  const iw = W - PL - PR, ih = H - PT - PB;
  const X = t => PL + iw * ((t - t0) / (t1 - t0));
  // Y 映射：单段线性（不压缩空档 —— 实测空档仅 5.6%，压缩反而放大它）。
  const Y = c => PT + ih - ih * ((c - lo) / (hi - lo));
  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" preserveAspectRatio="none" role="img">';
  for (let i = 0; i <= 4; i++) {              // y 轴 4 档刻度
    const v = lo + (hi - lo) * i / 4;
    const y = Y(v);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) + '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) + '" text-anchor="end">' +
      fmtNum(Math.round(v)) + '</text>';
  }
  out += '<line class="ax" x1="' + PL + '" y1="' + (PT + ih) + '" x2="' + (W - PR) + '" y2="' + (PT + ih) + '"/>';

  // 轴不从 0 起时**必须显式标注**（§十一：口径不标注会被误读）。
  // 不标的话，读者会把"两线贴得很近/很远"按 0 基线理解，从而**高估相对差距**。
  // 这里画一个标准的"截断轴"符号（轴左下两道斜杠）+ 文字说明。
  if (lo > 0) {
    const yb = PT + ih;
    out += '<path class="axbreak" d="M' + (PL - 4) + ' ' + (yb - 3) + ' l4 -6 M' + (PL + 1) + ' ' +
      (yb - 3) + ' l4 -6" fill="none" stroke-width="1.4"/>';
    out += '<text class="tk" x="' + (PL + 9) + '" y="' + (yb - 4) + '" text-anchor="start">轴不从 0 起</text>';
  }

  const spanDays = (t1 - t0) / 86400000;      // x 轴标签：首/中/末三点
  const fmtT = t => {
    const d = new Date(t);
    const mm = String(d.getMonth() + 1).padStart(2, '0');
    const dd = String(d.getDate()).padStart(2, '0');
    if (spanDays <= 2) return mm + '-' + dd + ' ' + String(d.getHours()).padStart(2, '0') + ':00';
    return mm + '-' + dd;
  };
  // x 轴刻度：与下方「每日变化」图**用同一套刻度密度**（都按天数 / 10 取整）。
  // 为什么必须一致（设计心理学 · 格式塔相似律）：两张图上下排列、共享同一个时间窗，
  // 读者想回答「10-15 那根大绿柱对应上图的哪一段」时靠的是纵向对齐刻度；
  // 旧实现上图固定 3 点、下图按天算 8 点，两张图刻度错位，无法对照。
  const tickCount = Math.max(2, Math.min(10, Math.ceil(spanDays / 3) + 1));
  for (let i = 0; i < tickCount; i++) {
    const t = t0 + (t1 - t0) * (tickCount === 1 ? 0 : i / (tickCount - 1));
    out += '<text class="tk" x="' + X(t).toFixed(1) + '" y="' + (H - 8) +
      '" text-anchor="' + (i === 0 ? 'start' : i === tickCount - 1 ? 'end' : 'middle') + '">' + esc(fmtT(t)) + '</text>';
  }

  // 色板序号只按**健康系列**推进：失效号用灰线但不占号，避免健康号换色。
  let liveIdx = 0;
  const rowColors = [];
  rows.forEach((s, si) => {
    const dead = bhIsDead(s);
    const color = bhColorOf(s.uid, dead ? 0 : liveIdx++, dead);
    rowColors[si] = color;
    // 先降采样再算坐标/画曲线：1434 点铺在 ~1700px 上每点仅 1.19px，
    // 控制点比像素还密，平滑展不开。每 3px 一个点既保留形状又让曲线成形
    // （保留桶内极值，尖峰不丢 —— 见 decimate 注释）。
    const rawPts = decimate(s.points, Math.max(80, Math.round(iw / 3)));
    const pts = rawPts.map(p => ({ x: X(Number(p.t) * 1000), y: Y(Number(p.c)), c: Number(p.c), t: Number(p.t) * 1000, g: p.d }));
    // 平滑 <path>（monotone，不过冲 —— 见 smoothPath 注释）+ 统一线宽/线帽。
    // 线宽按**本图系列数**取档，两处折线共用同一函数，风格不会各走各的。
    out += '<path fill="none" stroke="' + color + '" stroke-width="' + lineWidthFor(rows.length) +
      '" stroke-linecap="round" stroke-linejoin="round" d="' + smoothPath(pts) + '"/>';
    // 点标记：**只标"显著变化"**，不是每个点都画圈。
    //
    // 为何改（20260918 用户反馈"丑"）：原先 delta !== 0 就画圈，151 个采样点
    // × 2 账号 ≈ 300 个绿/红圆点。折线本身已表达趋势，圆点是**重复编码**；
    // 而鲜艳小圆点是人眼**前注意加工**最易捕捉的特征 —— 结果注意力被 300 个点
    // 抓走，反而看不见"线"（想看的趋势）。且相邻点间距 ~7px、圆点直径 6px，
    // 已经糊成一条花带，退化为噪音。
    //
    // 阈值取该账号**自身跨度**的 3%（而非固定值）：水位 4000 的号与 400 的号，
    // "显著"的绝对量不同，用相对值才等价可比。跨度极小时保底 1，避免永不标记。
    const span = Math.max(1, hi - lo);
    const markMin = Math.max(1, span * 0.03);
    // 点数自适应：点数 > POINT_MARK_MAX 时不再逐点画实心小圆（见其注释），
    // 显著变化点仍然标记 —— 两者是不同用途：前者是"采样点"，后者是"事件"。
    const markAll = shouldMarkPoints(pts.length);
    pts.forEach((p, i) => {
      const prev = i > 0 ? pts[i - 1] : null;
      const delta = prev ? p.c - prev.c : 0;
      const sig = prev && Math.abs(delta) >= markMin;
      const up = delta > 0;
      const when = new Date(p.t).toLocaleString('zh-CN', { hour12: false });
      const head = remarkText(s.uid, s.name || s.uid.slice(0, 8)) + '  ' + when + (p.g ? '（日粒度）' : '');
      const tip = head + '\n余额 ' + fmtNum(p.c) +
        (prev ? '\n较上一点 ' + (delta > 0 ? '+' : '') + fmtNum(delta) : '');
      if (sig) {
        // 显著变化：涨=绿、跌=红（唯一允许"借用"语义色的地方 —— 因为它
        // 表达的**就是**涨跌语义，不是账号身份）。
        out += '<circle cx="' + p.x.toFixed(1) + '" cy="' + p.y.toFixed(1) + '" r="2.6" ' +
          'fill="' + (up ? 'var(--ok)' : 'var(--bad)') + '"><title>' + esc(tip) + '</title></circle>';
      } else if (markAll) {
        out += drawPointMarker(p.x, p.y, true, color, tip);
      } else {
        // 点太密：不画圆点，但**保留透明热区**，悬停仍可查任意点。
        // 减少的是视觉噪音，不是信息量 —— 这是"降噪"与"减信息"的关键区别。
        out += drawPointMarker(p.x, p.y, false, color, tip);
      }
    });
    const last = pts[pts.length - 1];          // 末点加大命中圈，便于悬停
    out += '<circle cx="' + last.x.toFixed(1) + '" cy="' + last.y.toFixed(1) + '" r="9" fill="transparent">' +
      '<title>' + esc(remarkText(s.uid, s.name || s.uid.slice(0, 8))) + '  当前 ' + fmtNum(last.c) + '</title></circle>';
  });
  out += '<line class="hoverline" x1="0" y1="' + PT + '" x2="0" y2="' + (PT + ih) +
           '" visibility="hidden"/>';
  out += '</svg>';
  host.innerHTML = out;

  // 悬停：按真实时间最近点（各账号采样时间并集）；某账号该时刻无采样显示「—」。
  const hMs = new Set();
  rows.forEach(s => (s.points || []).forEach(p => hMs.add(Number(p.t) * 1000)));
  const hovTs = [...hMs].sort((a, b) => a - b);
  const hovMaps = rows.map(s => {
    const m = new Map();
    (s.points || []).forEach(p => m.set(Number(p.t) * 1000, Number(p.c)));
    return m;
  });
  const hovYs = hovTs.map(t => {
    for (let i = 0; i < rows.length; i++) {
      if (hovMaps[i].has(t)) return Y(hovMaps[i].get(t));
    }
    return PT + ih;
  });
  chartHoverBind(host, {
    W: W, H: H,
    xs: hovTs.map(t => X(t)),
    guideY: [PT, PT + ih],
    pointY: i => hovYs[i],
    tipHtml: i => {
      const t = hovTs[i];
      let html = chartTipTime(fmtT(t));
      rows.forEach((s, si) => {
        const val = hovMaps[si].has(t) ? fmtNum(hovMaps[si].get(t)) : '—';
        const nm = remarkText(s.uid, s.name || s.uid.slice(0, 8));
        html += chartTipRow(rowColors[si] || 'var(--ink-3)', nm, val);
      });
      return html;
    }
  });

  const lg = $('bhLegend');
  // 账号名加 truncate 包装：超长名（如「汪羽杰（工作相关内容不要发v）」）会挤压卡头，
  // 按 12em 截断 + 省略号，完整名放 title 悬浮可见（识别优先、完整信息可及）。
  if (lg) lg.innerHTML = rows.map((s, i) => {
    const nm = s.name || s.uid.slice(0, 8);
    return '<i class="sw" style="background:' + BH_COLORS[i % BH_COLORS.length] + '"></i>' +
      '<span class="lg-name" title="' + esc(remarkText(s.uid, nm)) + '">' + remarkName(s.uid, esc(nm)) + '</span>';
  }).join(' ');
}
/* ── 「每日变化」日 K 线（蜡烛图）─────────────────────────────────
   用户口径（20261227 二次调整）：每天一根蜡烛，看全体账号合计积分水位的日内
   开/高/低/收；悬停/点蜡烛看当天各账号明细（浮层卡片 + 下方读数条）。

   OHLC 聚合（见 bhDailyAgg）：
     open = Σ first、close = Σ last、high = Σ max、low = Σ min（只累加当天有
     daily 记录的账号）。⚠️ high/low 是各账号日内极值之和（上下包络，不是同一
     时刻的合计水位）；change = close - open（= Σ change）；consumed/gained 同口径。

   颜色：收>开 绿 var(--ok)、收<开 红 var(--bad)、收==开 中性细横线 var(--ink-3)。
   不完整日（任一有记录账号 full=false）：低透明度 + 斜纹。无原生 <title>，
   每根蜡烛带 aria-label；悬停显示最近蜡烛 + 竖向准线 + .bh-daytip 浮层；点击
   钉住（host._bhPin 跨重渲染保留），再点同蜡烛/空白取消。 */

/* bhDailyAgg 按 day 聚合所有账号：返回按日期升序的
   {day, open, high, low, close, change, consumed, gained, full,
    parts:[{uid,name,value,full,dead,current}]}。
   - open/close/high/low = 当天有记录账号的 first/last/max/min 之和；
   - change = close - open；full = 当天所有有记录账号 full!==false；
   - parts 始终包含全部 series（保持传入顺序），当天无记录账号 value=null，
     这样 tip 能逐账号显示 —；当天所有账号都没记录时该 day 不在聚合里。 */
function bhDailyAgg(series) {
  series = series || [];
  const daySet = new Set();
  series.forEach(s => (s.daily || []).forEach(d => { if (d && d.day) daySet.add(d.day); }));
  const days = [...daySet].sort();
  const accByDay = new Map();
  days.forEach(day => accByDay.set(day, {
    open: 0, high: 0, low: 0, close: 0, consumed: 0, gained: 0, full: true, parts: [],
  }));
  series.forEach(s => {
    const dm = new Map();
    (s.daily || []).forEach(d => { if (d && d.day) dm.set(d.day, d); });
    const dead = bhIsDead(s);
    const name = s.name || String(s.uid || '').slice(0, 8);
    const current = s.current == null ? null : Number(s.current);
    days.forEach(day => {
      const a = accByDay.get(day);
      const rec = dm.get(day);
      if (rec) {
        const value = Number(rec.change) || 0;
        const partFull = rec.full !== false;
        a.parts.push({
          uid: s.uid, name: name, value: value,
          full: partFull, dead: dead, current: current,
        });
        a.open += Number(rec.first) || 0;
        a.high += Number(rec.max) || 0;
        a.low += Number(rec.min) || 0;
        a.close += Number(rec.last) || 0;
        a.consumed += Number(rec.consumed) || 0;
        a.gained += Number(rec.gained) || 0;
        if (!partFull) a.full = false;
      } else {
        a.parts.push({
          uid: s.uid, name: name, value: null,
          full: true, dead: dead, current: current,
        });
      }
    });
  });
  return days.map(day => {
    const a = accByDay.get(day);
    return {
      day: day,
      open: a.open, high: a.high, low: a.low, close: a.close,
      change: a.close - a.open,
      consumed: a.consumed, gained: a.gained,
      full: a.full, parts: a.parts,
    };
  });
}

/* 日期工具：统一走 UTC 计算日历日，避免本地时区 DST 让加减一天漂移。 */
function bhDayParse(day) {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(String(day == null ? '' : day));
  if (!m) return null;
  return Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3]));
}
function bhDayFmt(ts) {
  const d = new Date(ts);
  return d.getUTCFullYear() + '-' + String(d.getUTCMonth() + 1).padStart(2, '0') + '-' +
    String(d.getUTCDate()).padStart(2, '0');
}

/* bhDailyDayLabel 把 YYYY-MM-DD 转成「MM-DD 周X」（tip/读数条共用）。 */
function bhDailyDayLabel(day) {
  const ts = bhDayParse(day);
  if (ts === null) return String(day == null ? '' : day);
  const dow = ['周日', '周一', '周二', '周三', '周四', '周五', '周六'][new Date(ts).getUTCDay()];
  return bhDayFmt(ts).slice(5) + ' ' + dow;
}
function bhDailySigned(v) { return (v > 0 ? '+' : '') + fmtNum(v); }

/* bhDailyTipHtml 生成当天分账号明细浮层（纯函数）：
   标题=日期 + 合计净变化（±号，不完整提示）；一行开高低收；可附消耗/到账；
   每账号一行：色点 + 名称(+·已失效) + 当日 change（无数据 —）+ 当前余额小字。 */
function bhDailyTipHtml(e) {
  if (!e) return '';
  let head = '<div class="tt-time">' + esc(bhDailyDayLabel(e.day)) + ' · 合计净变化 ' +
    esc(bhDailySigned(Number(e.change) || 0));
  if (!e.full) head += ' · ⚠ 采样不完整';
  head += '</div>';
  let ohlc = '<div class="tt-ohlc">开 ' + esc(fmtNum(e.open)) +
    ' · 高 ' + esc(fmtNum(e.high)) +
    ' · 低 ' + esc(fmtNum(e.low)) +
    ' · 收 ' + esc(fmtNum(e.close)) + '</div>';
  const hasFlow = (Number(e.consumed) || 0) !== 0 || (Number(e.gained) || 0) !== 0;
  if (hasFlow) {
    ohlc += '<div class="tt-sub">消耗 ' + esc(fmtNum(e.consumed)) +
      ' · 到账 ' + esc(fmtNum(e.gained)) + '</div>';
  }
  let liveIdx = 0;
  let rows = '';
  (e.parts || []).forEach(p => {
    const color = bhColorOf(p.uid, p.dead ? 0 : liveIdx++, p.dead);
    const showName = remarkText(p.uid, p.name || String(p.uid || '').slice(0, 8)) +
      (p.dead ? '·已失效' : '');
    const hasVal = p.value !== null && p.value !== undefined;
    const valTxt = hasVal ? bhDailySigned(Number(p.value) || 0) : '—';
    let cur = '';
    if (p.current !== null && p.current !== undefined) {
      cur = '<span class="tt-cur">当前 ' + esc(fmtNum(p.current)) + '</span>';
    }
    rows += '<div class="tt-row"><span class="tt-dot" style="background:' + esc(color) + '"></span>' +
      '<span class="tt-label' + (p.dead ? ' is-dead' : '') + '">' + esc(showName) + '</span>' +
      '<span class="tt-val">' + esc(valTxt) + cur + '</span></div>';
  });
  return head + ohlc + rows;
}

function bhDailyHintText() { return '鼠标移到蜡烛上查看当天各账号明细 · 点蜡烛钉住'; }

/* bhDailyFocusSummary 钉住时下方读数条摘要。 */
function bhDailyFocusSummary(e) {
  if (!e) return bhDailyHintText();
  let txt = bhDailyDayLabel(e.day) + ' · 收 ' + fmtNum(e.close) +
    ' · 净变化 ' + bhDailySigned(Number(e.change) || 0);
  if (!e.full) txt += ' · 采样不完整';
  return txt;
}

/* bhDailyAria 蜡烛 aria-label：日期、OHLC、净变化、是否不完整 + 各账号明细。 */
function bhDailyAria(e) {
  if (!e) return '';
  let txt = bhDailyDayLabel(e.day) + ' 开 ' + fmtNum(e.open) + ' 高 ' + fmtNum(e.high) +
    ' 低 ' + fmtNum(e.low) + ' 收 ' + fmtNum(e.close) +
    ' 净变化 ' + bhDailySigned(Number(e.change) || 0);
  if (!e.full) txt += ' 采样不完整';
  (e.parts || []).forEach(p => {
    const nm = remarkText(p.uid, p.name || String(p.uid || '').slice(0, 8)) + (p.dead ? '·已失效' : '');
    const val = (p.value === null || p.value === undefined) ? '—' : bhDailySigned(Number(p.value) || 0);
    txt += '；' + nm + ' ' + val;
  });
  return txt;
}

function bhDailySetFocus(focus, text, pinned) {
  if (!focus) return;
  focus.textContent = text;
  if (focus.classList) {
    if (pinned) focus.classList.add('is-pinned'); else focus.classList.remove('is-pinned');
  }
}
function bhKTarget(el, host) {
  while (el && el !== host) {
    if (el.getAttribute && el.getAttribute('data-bh-k-day')) return el;
    el = el.parentNode;
  }
  return null;
}
function bhKNearestX(xs, mx) {
  let best = -1, bestD = Infinity;
  for (let i = 0; i < xs.length; i++) {
    const d = Math.abs(xs[i] - mx);
    if (d < bestD) { bestD = d; best = i; }
  }
  return best;
}

/* renderDailyBars 画「每日变化」单序列日 K 线 SVG（全宽，measureWidth 自适应）。
   x = min..max 的连续日期序号（无数据日留空位、不画蜡烛）；y = min(low)..max(high)
   留 6% 余量（不做 P90 裁剪，影线要真实）。悬停最近蜡烛 + 准线 + 浮层；点击钉住。 */
function renderDailyBars(series) {
  const host = $('bhDaily');
  if (!host) return;
  series = series || [];
  const agg = bhDailyAgg(series);
  if (!agg.length) {
    host.innerHTML = '<div class="us-empty">暂无按日数据（需跨过零点后才出现第一天）。</div>';
    const lg0 = $('bhDailyLegend');
    if (lg0) lg0.innerHTML = '';
    host._bhPin = null;
    bhDailySetFocus($('bhDailyFocus'), bhDailyHintText(), false);
    host.onmousemove = null;
    host.onmouseleave = null;
    host.onclick = null;
    return;
  }
  const byDay = {};
  const validTs = [];
  agg.forEach(e => {
    byDay[e.day] = e;
    const ts = bhDayParse(e.day);
    if (ts !== null) validTs.push(ts);
  });
  if (!validTs.length) {
    host.innerHTML = '<div class="us-empty">暂无按日数据（需跨过零点后才出现第一天）。</div>';
    const lgBad = $('bhDailyLegend');
    if (lgBad) lgBad.innerHTML = '';
    host._bhPin = null;
    bhDailySetFocus($('bhDailyFocus'), bhDailyHintText(), false);
    return;
  }
  let minTs = Infinity, maxTs = -Infinity;
  validTs.forEach(ts => { if (ts < minTs) minTs = ts; if (ts > maxTs) maxTs = ts; });
  const DAY = 86400000;
  const totalDays = Math.round((maxTs - minTs) / DAY) + 1;

  // y 轴范围 = min(low)..max(high) 留 6% 余量；单值/水平时给最小跨度避免除零。
  let lo = Infinity, hi = -Infinity;
  agg.forEach(e => {
    if (e.low < lo) lo = e.low;
    if (e.high > hi) hi = e.high;
    if (e.open < lo) lo = e.open;
    if (e.open > hi) hi = e.open;
    if (e.close < lo) lo = e.close;
    if (e.close > hi) hi = e.close;
  });
  if (!isFinite(lo) || !isFinite(hi)) { lo = 0; hi = 1; }
  const baseSpan = hi > lo ? hi - lo : Math.max(1, Math.abs(hi) * 0.01);
  const pad = baseSpan * 0.06;
  lo -= pad;
  hi += pad;

  const W = measureWidth(host), H = 200, PL = 56, PR = 14, PT = 16, PB = 30;
  const iw = W - PL - PR, ih = H - PT - PB;
  const slot = iw / Math.max(1, totalDays);
  const bw = Math.min(14, Math.max(3, slot * 0.62));
  const Y = v => PT + ih - ih * ((v - lo) / (hi - lo));
  const xOfIdx = idx => PL + slot * (idx + 0.5);

  let out = '<svg class="bh-daily-svg" viewBox="0 0 ' + W + ' ' + H + '" role="img" preserveAspectRatio="xMidYMid meet">';
  out += '<defs><pattern id="bhKPartial" width="4" height="4" patternUnits="userSpaceOnUse" patternTransform="rotate(45)">' +
    '<line x1="0" y1="0" x2="0" y2="4" style="stroke:var(--ink);stroke-width:1" opacity=".6"/></pattern></defs>';

  // y 轴网格 + 刻度（5 档）
  for (let i = 0; i <= 4; i++) {
    const v = lo + (hi - lo) * i / 4;
    const y = Y(v);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
      '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) +
      '" text-anchor="end">' + esc(fmtNum(Math.round(v))) + '</text>';
  }
  out += '<line class="ax" x1="' + PL + '" y1="' + (PT + ih) + '" x2="' + (W - PR) +
    '" y2="' + (PT + ih) + '"/>';

  const xs = [], xsDays = [], dayPos = {};
  agg.forEach(e => {
    const ts = bhDayParse(e.day);
    if (ts === null) return;
    const idx = Math.round((ts - minTs) / DAY);
    const cx = xOfIdx(idx);
    const color = e.close > e.open ? 'var(--ok)' : (e.close < e.open ? 'var(--bad)' : 'var(--ink-3)');
    const yHigh = Y(e.high), yLow = Y(e.low), yOpen = Y(e.open), yClose = Y(e.close);
    xs.push(cx);
    xsDays.push(e.day);
    dayPos[e.day] = { x: cx, y: yHigh };
    let cls = 'bh-k-candle';
    if (e.close > e.open) cls += ' is-up';
    else if (e.close < e.open) cls += ' is-down';
    else cls += ' is-doji';
    if (!e.full) cls += ' is-partial';
    out += '<g class="' + cls + '" data-bh-k-day="' + esc(e.day) + '" role="img" aria-label="' +
      esc(bhDailyAria(e)) + '">';
    out += '<rect class="bh-k-hit" x="' + (cx - slot / 2).toFixed(2) + '" y="' + PT +
      '" width="' + slot.toFixed(2) + '" height="' + ih + '"/>';
    out += '<line class="bh-k-wick" x1="' + cx.toFixed(1) + '" y1="' + yHigh.toFixed(1) +
      '" x2="' + cx.toFixed(1) + '" y2="' + yLow.toFixed(1) + '" stroke="' + color + '" stroke-width="1"/>';
    if (e.close !== e.open) {
      const yTop = Math.min(yOpen, yClose);
      const bodyH = Math.max(1, Math.abs(yOpen - yClose));
      out += '<rect class="bh-k-body" x="' + (cx - bw / 2).toFixed(2) + '" y="' + yTop.toFixed(2) +
        '" width="' + bw.toFixed(2) + '" height="' + bodyH.toFixed(2) + '" fill="' + color + '" rx="0.6"/>';
    } else {
      out += '<line class="bh-k-body bh-k-doji" x1="' + (cx - bw / 2).toFixed(2) + '" x2="' +
        (cx + bw / 2).toFixed(2) + '" y1="' + yClose.toFixed(1) + '" y2="' + yClose.toFixed(1) +
        '" stroke="var(--ink-3)" stroke-width="1.2"/>';
    }
    if (!e.full) {
      const sy = Math.min(yHigh, yLow);
      const sh = Math.max(1, Math.abs(yLow - yHigh));
      out += '<rect class="bh-k-stripe" x="' + (cx - bw / 2).toFixed(2) + '" y="' + sy.toFixed(2) +
        '" width="' + bw.toFixed(2) + '" height="' + sh.toFixed(2) + '" fill="url(#bhKPartial)"/>';
    }
    out += '</g>';
  });

  // x 轴稀疏日期标签（MM-DD）
  const every = Math.max(1,
    Math.ceil(totalDays / Math.max(2, Math.min(10, Math.ceil(totalDays / 3) + 1))));
  for (let idx = 0; idx < totalDays; idx++) {
    if (idx % every !== 0) continue;
    const day = bhDayFmt(minTs + idx * DAY);
    const cx = xOfIdx(idx);
    const anchor = cx < PL + 16 ? 'start' : (cx > W - PR - 16 ? 'end' : 'middle');
    out += '<text class="tk" x="' + cx.toFixed(1) + '" y="' + (H - 10) +
      '" text-anchor="' + anchor + '">' + esc(day.slice(5)) + '</text>';
  }
  out += '<line class="bh-k-cross" x1="0" y1="' + PT + '" x2="0" y2="' + (PT + ih) +
    '" visibility="hidden"/>';
  out += '</svg><div class="chart-tooltip bh-daytip" role="tooltip"></div>';
  host.innerHTML = out;

  const lg = $('bhDailyLegend');
  if (lg) lg.innerHTML =
    '<span class="lg-key"><i class="sw" style="background:var(--ok)"></i>绿=收>开</span>' +
    '<span class="lg-key"><i class="sw" style="background:var(--bad)"></i>红=收<开</span>' +
    '<span class="lg-key"><i class="sw bh-k-lg-wick" aria-hidden="true"></i>— 影线=日内高低</span>' +
    '<span class="lg-key"><i class="sw bh-k-lg-partial" aria-hidden="true"></i>斜纹=采样不完整</span>';

  const focus = $('bhDailyFocus');
  const svg = host.querySelector ? host.querySelector('svg') : null;
  const tip = host.querySelector ? host.querySelector('.bh-daytip') : null;
  const cross = host.querySelector ? host.querySelector('.bh-k-cross') : null;
  if (host._bhPin && !byDay[host._bhPin]) host._bhPin = null;
  function findCandle(day) {
    if (!host.querySelector || !day) return null;
    try { return host.querySelector('.bh-k-candle[data-bh-k-day="' + day + '"]'); }
    catch (e) { return null; }
  }
  let pinnedEl = null;
  if (host._bhPin) pinnedEl = findCandle(host._bhPin);
  let hoverEl = null;
  function setHover(day) {
    if (hoverEl && hoverEl.classList) hoverEl.classList.remove('is-hover');
    hoverEl = day ? findCandle(day) : null;
    if (hoverEl && hoverEl.classList) hoverEl.classList.add('is-hover');
  }
  function setCross(x) {
    if (!cross || !cross.setAttribute) return;
    if (x == null) { cross.setAttribute('visibility', 'hidden'); return; }
    cross.setAttribute('x1', x.toFixed(1));
    cross.setAttribute('x2', x.toFixed(1));
    cross.setAttribute('visibility', 'visible');
  }
  function showTip(day) {
    const e = byDay[day], pos = dayPos[day];
    if (!tip || !e || !pos) return;
    tip.innerHTML = bhDailyTipHtml(e);
    if (tip.classList) tip.classList.add('show');
    const r = svg && svg.getBoundingClientRect ? svg.getBoundingClientRect()
      : (host.getBoundingClientRect ? host.getBoundingClientRect() : null);
    if (tip.style && r && host.getBoundingClientRect) {
      const hr = host.getBoundingClientRect();
      let left = (r.left - hr.left) + (pos.x / W) * r.width;
      const w = hr.width || 0;
      if (w > 0) {
        const clampPad = Math.min(80, w / 2);
        left = Math.max(clampPad, Math.min(w - clampPad, left));
      }
      const top = (r.top - hr.top) + (pos.y / H) * r.height;
      tip.style.left = left + 'px';
      tip.style.top = top + 'px';
    }
  }
  function hideTip() { if (tip && tip.classList) tip.classList.remove('show'); }
  function syncFocus() {
    const e = host._bhPin ? byDay[host._bhPin] : null;
    bhDailySetFocus(focus, e ? bhDailyFocusSummary(e) : bhDailyHintText(), !!host._bhPin);
  }
  function syncPinClass(cell) {
    if (pinnedEl && pinnedEl !== cell && pinnedEl.classList) pinnedEl.classList.remove('is-pinned');
    pinnedEl = cell || null;
    if (pinnedEl && pinnedEl.classList) pinnedEl.classList.add('is-pinned');
  }
  syncFocus();
  if (host._bhPin && pinnedEl) {
    syncPinClass(pinnedEl);
    showTip(host._bhPin);
  }
  // 属性赋值（非 addEventListener）：innerHTML 重渲染后天然去重。
  host.onmousemove = function (ev) {
    const r = svg && svg.getBoundingClientRect ? svg.getBoundingClientRect()
      : (host.getBoundingClientRect ? host.getBoundingClientRect() : null);
    if (!r || !r.width) return;
    const mx = ((ev && ev.clientX != null ? ev.clientX : 0) - r.left) / r.width * W;
    const idx = bhKNearestX(xs, mx);
    if (idx < 0) return;
    const day = xsDays[idx];
    setHover(day);
    setCross(xs[idx]);
    showTip(day);
  };
  host.onmouseleave = function () {
    setHover(null);
    setCross(null);
    if (host._bhPin && byDay[host._bhPin]) showTip(host._bhPin);
    else hideTip();
  };
  host.onclick = function (ev) {
    const g = bhKTarget(ev && ev.target, host);
    if (!g) {
      if (host._bhPin) {
        host._bhPin = null;
        syncPinClass(null);
        syncFocus();
        hideTip();
      }
      return;
    }
    const day = g.getAttribute('data-bh-k-day');
    if (!day || !byDay[day]) return;
    if (host._bhPin === day) {
      host._bhPin = null;
      syncPinClass(null);
      syncFocus();
      hideTip();
    } else {
      host._bhPin = day;
      syncPinClass(g);
      syncFocus();
      showTip(day);
    }
  };
}

/* 取某账号的「今日/昨日」变化（用于表格列）。 */
function dayChangeOf(s, which) {
  const d = s.daily || [];
  if (!d.length) return null;
  if (which === 'today') return d[d.length - 1];
  return d.length >= 2 ? d[d.length - 2] : null;
}
function fmtChange(v, full) {
  if (v === null || v === undefined) return '—';
  const txt = (v > 0 ? '+' : '') + fmtNum(v);
  const color = v > 0 ? 'var(--ok)' : v < 0 ? 'var(--bad)' : 'inherit';
  // 不完整日用虚线底 + 提示，避免与完整日直接比较
  return '<span style="color:' + color + (full ? '' : '; opacity:.6') + '"' +
    (full ? '' : ' title="该日采样不完整（当天未结束或中途启用），不宜与完整日直接比较"') + '>' + txt + '</span>';
}
/* monthFlowOf 取某账号**当月**的消耗/到账合计，以及这份合计是否覆盖了整月。
   返回 { consumed, gained, covered, firstDay, today }：
     - consumed/gained：本月已发生部分的下界估计（口径同 Daily，相邻采样差值累加）；
     - covered=false 表示 s.daily 里没有当月 1 号及更早的点 → 窗口没覆盖整月，
       此时数值只是「窗口内那几天」的和，必须淡化并标注，否则会被当成整月值；
     - firstDay 是当月最早有数据的那天，用于标题说明到底从哪天算起。

   为什么不做「全年」：balance 折叠成日粒度后每账号每天只剩 1 个点，虽然
   折叠时已把当日流量写在点上（Point.Consumed/Gained），但 30 天窗口以外的
   日仍受 dayKeep 约束，且 balance_history 的 days 被钳在 30（panel.go）。
   超出窗口的月份这里拿不到数据，故只算本月、且显式标注覆盖范围。 */
function monthFlowOf(s, now) {
  const d = s.daily || [];
  const today = new Date(now || Date.now());
  const ym = today.getFullYear() + '-' + String(today.getMonth() + 1).padStart(2, '0');
  const firstOfMonth = ym + '-01';
  let consumed = 0, gained = 0, n = 0, firstDay = null;
  d.forEach(x => {
    if (!x || typeof x.day !== 'string' || x.day.slice(0, 7) !== ym) return;
    if (typeof x.consumed === 'number') consumed += x.consumed;
    if (typeof x.gained === 'number') gained += x.gained;
    n++;
    if (!firstDay || x.day < firstDay) firstDay = x.day;
  });
  return {
    consumed: consumed,
    gained: gained,
    covered: !!firstDay && firstDay <= firstOfMonth,
    firstDay: firstDay,
    days: n,
  };
}
/* fmtFlow 渲染「消耗/到账」这类恒非负的流量值。
   与 fmtChange 的区别：这些量不表示方向（消耗恒 >=0），故不用涨跌色，
   用中性色 + 弱化不完整日。0 显示为 "–"（无变化比 "0" 更易扫读）。 */
/* fmtFlow 渲染「消耗/到账」单个数值（今日或本月的一行）。
   「无数据」与「零」必须用**不同符号**（§十一 口径标注）。

   事故：原先零值用 en-dash「–」(U+2013)、无数据用 em-dash「—」(U+2014) ——
   两者都是一条横线，12px 下仅差 6px 宽，扫视时无法区分（用户看到「今日消耗 –」
   以为是"没数据"，实际是当天消耗 0）。故：零值显式写 0（灰化），无数据才「—」。
   dim=true 表示该数口径受限（不完整日 / 本月未覆盖整月），淡化 + title 说明。 */
function fmtFlow(v, dim, dimTitle) {
  if (v === null || v === undefined) return '<span class="fl-na">—</span>';
  const n = Number(v);
  if (!n) {
    return '<span class="fl-zero" title="' + (dim ? esc(dimTitle || "该日采样不完整") :
      "该区间无消耗记录（余额未下降过）") + '">0</span>';
  }
  return '<span class="fl-v' + (dim ? ' fl-dim' : '') + '"' +
    (dim ? ' title="' + esc(dimTitle || "该区间采样不完整，为下界估计") + '"' : '') + '>' +
    fmtNum(n) + '</span>';
}
/* fmtFlowCell 把「今日 / 本月」两行合成一个单元格（方案 A：不增列）。
   上行 = 今日（完整度口径同「今日」列），下行 = 本月。
   本月行有两种受限情形，都必须标注而不是静默给数字：
     - 窗口未覆盖整月（monthFlowOf().covered === false）→ 淡化 + 说明起算日；
     - bhWindow 选了「近 24 小时」→ 本月合计几乎等于今日，等于没意义，直接说明。 */
function fmtFlowCell(today, month, key, winDays) {
  const t = fmtFlow(today && today[key], !!today && !today.full,
    '该日采样不完整（当天未结束或中途启用），消耗/到账均为下界估计');
  let m;
  if (!month || !month.days) {
    m = fmtFlow(null); // 本月无任何采样
  } else if (Number(winDays) < 28) {
    // 窗口短于 28 天时「本月」必然不含全月，数字虽真但会误导 —— 只标下标不显示值。
    m = '<span class="fl-na" title="当前窗口不足以覆盖整月，切到「近 30 天」才可看本月值">—</span>';
  } else if (!month.covered) {
    m = fmtFlow(month[key], true,
      '窗口只覆盖本月 ' + String(month.firstDay || '').slice(5) + ' 起，本月值为该区间之和（下界）');
  } else {
    m = fmtFlow(month[key], false);
  }
  return '<td class="num fl" title="上行 今日 / 下行 本月">' +
    '<span class="fl-row">' + t + '</span>' +
    '<span class="fl-row fl-sub">' + m + '</span></td>';
}
function bhCard(k, v, tone) {
  return '<div class="st"><span class="k">' + esc(k) + '</span><span class="v' +
    (tone ? ' ' + tone : '') + '">' + esc(v) + '</span></div>';
}
/* renderRealmSeg 画域切换分段控件。只列出**有数据的域**（避免点了空白页），
   并在按钮上标明账号数，让"这个域有几个号"一眼可见。 */
function renderRealmSeg(all) {
  const seg = $('bhRealmSeg');
  if (!seg) return;
  const count = {};
  all.forEach(s => { const r = realmOf(s); count[r] = (count[r] || 0) + 1; });
  const items = BH_REALMS.filter(r => count[r.key]).concat(
    count.other ? [{ key: 'other', label: '其他' }] : []);
  if (!items.length) { seg.innerHTML = ''; return; }
  seg.innerHTML = items.map(r =>
    '<button type="button" aria-pressed="' + (r.key === bhRealm ? 'true' : 'false') + '" data-realm="' + esc(r.key) + '">' +
    esc(r.label) + ' · ' + count[r.key] + '</button>').join('');
  Array.prototype.forEach.call(seg.querySelectorAll('button'), function (b) {
    b.onclick = function () {
      bhRealm = b.getAttribute('data-realm');
      try { localStorage.setItem('bhRealm', bhRealm); } catch (e) { /* 隐私模式：忽略 */ }
      loadBalance();
    };
  });
}
/* renderBalanceFoot 画「按账号」表的合计行（**域内小计**）。
   口径纪律（§十：不得产出语义错误的数）：
     - 当前 / 净变化 / 今日 / 昨日 / 采样点 —— 可加，给出合计；
     - 最低 / 最高 —— **不可加**！各账号的低谷/高峰不在同一时刻，
       Σ最低 没有任何物理含义（会得出一个从未存在过的水位），故填 "—"。
   不做跨域总计：cn 与 global 的积分不同源、不可互换（见 BH_REALMS）。 */
function renderBalanceFoot(rows, now, winDays) {
  const host = $('bhAccFoot');
  if (!host) return;
  if (!rows.length) { host.innerHTML = ''; return; }
  // 合计行的本月口径与明细行必须**同源**（同一个 now、同一个窗口），
  // 否则行与合计会在"覆盖了几天"上打架。
  const footNow = now, footDays = winDays;
  let cur = 0, chg = 0, pts = 0;
  let todaySum = 0, todayHas = false, ydaySum = 0, ydayHas = false;
  let consSum = 0, consHas = false, gainSum = 0, gainHas = false;
  // 本月合计：逐账号求和（同域绝对量可加），覆盖范围按「是否所有账号都覆盖整月」
  // 取严 —— 只要有一个账号的本月不全，合计就不全，不能当成整月值展示。
  let mcSum = 0, mgSum = 0, mHas = false, mCovered = true, mFirstDay = null;
  rows.forEach(s => {
    cur += Number(s.current || 0);
    chg += Number(s.change || 0);
    pts += (s.points || []).length;
    const t = dayChangeOf(s, 'today'), y = dayChangeOf(s, 'yesterday');
    if (t && typeof t.change === 'number') { todaySum += t.change; todayHas = true; }
    if (y && typeof y.change === 'number') { ydaySum += y.change; ydayHas = true; }
    // 消耗/到账可跨账号相加（都是同域的绝对量），但**同为下界估计**
    if (t && typeof t.consumed === 'number') { consSum += t.consumed; consHas = true; }
    if (t && typeof t.gained === 'number') { gainSum += t.gained; gainHas = true; }
    const mo = monthFlowOf(s, footNow);
    if (mo.days) {
      mHas = true;
      mcSum += mo.consumed;
      mgSum += mo.gained;
      if (!mo.covered) mCovered = false;
      if (mo.firstDay && (!mFirstDay || mo.firstDay < mFirstDay)) mFirstDay = mo.firstDay;
    }
  });
  const num = (v, has) => has
    ? '<td class="num" style="color:' + (v > 0 ? 'var(--ok)' : v < 0 ? 'var(--bad)' : 'inherit') + '">' +
      (v > 0 ? '+' : '') + fmtNum(v) + '</td>'
    : '<td class="num na">—</td>';
  // 可用账号数：该域内**当前真正能干活**的账号（未禁用且未暂停）。
  // 为什么放在合计行：「合计余额」是历史水位之和，可能包含已死号的残留 ——
  // 只看余额会高估可用资源，必须并排给出「这些钱有几个号在扛」。
  let usable = 0;
  rows.forEach(s => {
    const a = acctStateOf(s.uid);
    if (!a) { usable += 1; return; } // 无状态记录：按可用计（不无端扣减）
    if (!a.disabled && !a.paused) usable += 1;
  });
  host.innerHTML = '<tr>' +
    '<td class="mark" aria-hidden="true"></td>' +
    '<td>合计（' + esc(realmLabel(bhRealm)) + '）' +
      '<span class="hint" style="margin-left:8px;color:var(--ink-3)">可用 ' + usable + '/' + rows.length + '</span>' +
    '</td>' +
    '<td class="num">' + fmtNum(cur) + '</td>' +
    // 最低/最高不求和——见函数头注释
    '<td class="num na" title="各账号低谷不在同一时刻，不可相加">—</td>' +
    '<td class="num na" title="各账号高峰不在同一时刻，不可相加">—</td>' +
    '<td class="num" style="color:' + (chg > 0 ? 'var(--ok)' : chg < 0 ? 'var(--bad)' : 'inherit') + '">' +
      (chg > 0 ? '+' : '') + fmtNum(chg) + '</td>' +
    num(todaySum, todayHas) + num(ydaySum, ydayHas) +
    fmtFlowCell({ consumed: consSum, gained: gainSum, full: true }, { consumed: mcSum, gained: mgSum, days: mHas ? 1 : 0, covered: mCovered, firstDay: mFirstDay }, 'consumed', footDays) +
    fmtFlowCell({ consumed: consSum, gained: gainSum, full: true }, { consumed: mcSum, gained: mgSum, days: mHas ? 1 : 0, covered: mCovered, firstDay: mFirstDay }, 'gained', footDays) +
    '<td class="num">' + fmtNum(pts) + '</td>' +
    '</tr>';
}
async function loadBalance() {
  const host = $('bhChart');
  const days = Number(($('bhWindow') || {}).value || 30);
  try {
    const d = await api('balance_history?days=' + days);
    const all = d.series || [];
    // 首次进入（或记忆的域已无数据）时确定默认域；之后保持用户的显式选择。
    if (bhRealm === null || !all.some(s => realmOf(s) === bhRealm)) {
      bhRealm = pickRealm(all);
    }
    renderRealmSeg(all);
    // 失效账号（禁用）**不参与统计**，但保留记录单独列出。
    //
    // 为什么分开：禁用号的余额是历史残留（人已不能干活），混进「当前合计 / 净变化 /
    // 消耗到账」会把死钱算成活钱，运维据此判断容量必然高估。但历史曲线本身有诊断
    // 价值（能看出「哪天开始不更新」），所以不是删掉，而是移出统计区单独陈列。
    // 暂停号不受影响：它照常保号、余额仍会更新，只是暂不接流量。
    const inRealm = filterRealm(all, bhRealm);
    const isDead = s => { const a = acctStateOf(s.uid); return !!(a && a.disabled); };
    const rows = inRealm.filter(s => !isDead(s));
    const deadRows = inRealm.filter(isDead);
    renderBalanceChart(inRealm);  // 折线画全部：失效号用灰线保留历史轨迹（表格才做统计剔除）
    renderDailyBars(inRealm);    // 同上：热力图行也画全，失效号整行降透明度并标「·已失效」
    // 分域小计：同域内可加（语义成立）；**不做跨域总计**——cn 与 global 的
    // 积分不同源、不可互换，相加得出的数没有意义（见 BH_REALMS 注释）。
    let total = 0, delta = 0;
    rows.forEach(s => { total += Number(s.current || 0); delta += Number(s.change || 0); });
    // 可用账号数：未禁用且未暂停（口径与合计行一致，两处必须同源）。
    let usableCount = 0;
    rows.forEach(s => {
      const a = acctStateOf(s.uid);
      if (!a || (!a.disabled && !a.paused)) usableCount += 1;
    });
    const st = $('bhStats');
    if (st) st.innerHTML =
      bhCard('账号', String(rows.length)) +
      // 可用数单列：合计余额可能包含已死号的残留，必须并排看「几个号在扛这些分」。
      bhCard('可用', String(usableCount) + '/' + String(rows.length), usableCount < rows.length ? 'bad' : '') +
      bhCard('当前合计', fmtNum(total)) +
      bhCard('窗口净变化', (delta > 0 ? '+' : '') + fmtNum(delta), delta > 0 ? 'ok' : delta < 0 ? 'bad' : '') +
      bhCard('采样点数', fmtNum(rows.reduce((a, s) => a + (s.points || []).length, 0)));
    const tb = $('bhAccBody');
    const renderRow = (s, i, dead) =>
      '<tr' + (dead ? ' class="bh-dead"' : '') + '><td class="mark"><i class="dot" style="background:' + bhColorOf(s.uid, i, dead) + '"></i></td>' +
      (() => {
        const a = acctStateOf(s.uid);
        // 账号已禁用/暂停：名字后加小标签。曲线仍展示（历史数据有意义），
        // 但要让读者知道「之后不再更新」的原因，否则会把断更误读成没在用。
        const mark = !a ? ''
          : a.disabled ? '<span class="tag bad" style="margin-left:6px">' + esc(disabledKind(a.reason).label) + '</span>'
          : a.paused ? '<span class="tag warn" style="margin-left:6px">暂停选号</span>'
          : '';
        const nm = s.name || s.uid.slice(0, 8);
        const tip = a && a.reason ? remarkText(s.uid, nm) + ' · ' + a.reason : remarkText(s.uid, nm);
        return '<td title="' + esc(tip) + '">' + remarkName(s.uid, esc(nm)) + mark + '</td>';
      })() +
      '<td class="num">' + fmtNum(s.current) + '</td>' +
      '<td class="num">' + fmtNum(s.min) + '</td>' +
      '<td class="num">' + fmtNum(s.max) + '</td>' +
      '<td class="num" style="color:' + (s.change > 0 ? 'var(--ok)' : s.change < 0 ? 'var(--bad)' : 'inherit') + '">' +
        (s.change > 0 ? '+' : '') + fmtNum(s.change) + '</td>' +
      (function () {
        const t = dayChangeOf(s, 'today'), y = dayChangeOf(s, 'yesterday');
        // 本月口径：与窗口脱钩判定覆盖范围（见 monthFlowOf 注释）
        const mo = monthFlowOf(s, d.now);
        return '<td class="num">' + fmtChange(t && t.change, t && t.full) + '</td>' +
               '<td class="num">' + fmtChange(y && y.change, y && y.full) + '</td>' +
               // 消耗/到账：上行今日、下行本月（方案 A，不增列）
               fmtFlowCell(t, mo, 'consumed', days) +
               fmtFlowCell(t, mo, 'gained', days);
      })() +
      '<td class="num">' + (s.points || []).length + '</td></tr>';

    const deadHtml = deadRows.length
      ? '<tr class="bh-sep"><td colspan="11">已失效 ' + deadRows.length + ' 个（不计入上方统计，仅保留历史记录）</td></tr>' +
        deadRows.map((s, i) => renderRow(s, rows.length + i, true)).join('')
      : '';
    const liveHtml = rows.map((s, i) => renderRow(s, i, false)).join('');
    if (tb) tb.innerHTML = (rows.length + deadRows.length) ? (liveHtml + deadHtml)
      : '<tr><td colspan="11"><div class="empty"><div class="big">该域暂无采样</div>' +
        '切到其他域，或等待下一次余额刷新</div></td></tr>';
    renderBalanceFoot(rows, d.now, days);
    const note = $('bhNote');
    if (note) note.textContent = '更新于 ' + new Date(d.now).toLocaleTimeString('zh-CN', { hour12: false });
  } catch (e) {
    if (host) host.innerHTML = '<div class="us-empty">读取余额趋势失败：' + esc(e.message) + '</div>';
  }
}
/* 窗口选择与「刷新」自己没有事件：切换视图才会重跑 loadBalance，
   改了窗口或点刷新都没反应，控件形同摆设（issue #186）。 */
if ($('bhWindow')) $('bhWindow').onchange = loadBalance;
if ($('btnBalHist')) $('btnBalHist').onclick = loadBalance;

/* ── 图表与域标签工具（迁移遗漏，20261021 补齐）── */
const CHART_FALLBACK_W = 760;

/* measureWidth 量容器内容宽（去掉 padding）。
   为什么用 clientWidth-padding 而不用 getBoundingClientRect：
   后者包含 border、且受 CSS transform 影响，算出来的坐标系
   会与 CSS 布局尺寸不一致（一个被 transform 缩放的容器会让图表
   再次被非等比拉伸）。 */
function measureWidth(el) {
  if (!el) return CHART_FALLBACK_W;
  const cs = getComputedStyle(el);
  const pl = parseFloat(cs.paddingLeft) || 0;
  const pr = parseFloat(cs.paddingRight) || 0;
  const w = el.clientWidth - pl - pr;
  return w > 40 ? Math.round(w) : CHART_FALLBACK_W;
}

/* ── 折线共用的三个渲染规则（两处折线图必须一致，故抽成共享函数） ──────
   为什么抽出来：余额趋势图与账号×模型图是**同类图形**（都是"真实时间 x
   轴 + 值 y 轴的多序列折线"）。同一类图形若各写一套线宽/平滑/点标记，
   两处必然逐渐漂移，用户看到的是"同一个面板里两种线风格" —— 这正是
   本次要修的问题本身。故把三者收敛为共享实现，两处只负责传数据。 */

/* lineWidthFor 按**系列数**给线宽：系列多时略细、少时略粗。
   为什么与系列数挂钩：线宽是"信息密度"的补偿手段。1~3 条线时线细会显得
   单薄、且单条线的视觉权重不足以承载注意力；>6 条时线越细越不糊 ——
   60px 高的绘图区里 8 条 2.0px 线会互相吃掉、趋势读不出来。
   这与既有的"点标记按点数自适应"是同一思路：**图形密度决定笔触粗细**。
   分档取整（2.0/1.8/1.5）而非连续函数，是为了让同一系列数在任何容器宽度
   下都得到同一线宽，避免"窗口一拉线宽就变"的抖动感。 */
function lineWidthFor(n) {
  if (n > 6) return 1.5;
  if (n >= 4) return 1.8;
  return 2.0;
}

/* smoothPath 用 **Monotone 三次插值（Fritsch–Carlson）** 生成平滑 <path> 的
   d 属性。入参 pts = [{x, y}, ...]（已投影到屏幕坐标，x 单调递增）。

   ⚠️ 为什么**必须**是 monotone，不能用 Catmull-Rom / 普通三次样条：
   后两者只保证**经过**控制点与一阶连续，**不保证不过冲**。在"余额/用量"
   这类统计图上，过冲会在两个真实点之间画出**数据里不存在的波峰或负值** ——
   例如余额从 4000→4100 的两点之间被样条拱到 4150，用户据此判断"当时冲到
   过 4150"，而成因只是曲线形状。这是**虚构数据**，比"线条不好看"严重得多。
   Fritsch–Carlson 的做法是：先按三点斜率算切线，再把切线限制在相邻割线
   斜率的 3 倍以内（即保证插值函数在每个子区间内单调），于是平滑段
   **始终夹在两端真实值之间**，不会产生局部极值。

   边界：点数 <2 退回直线（无插值意义）；点数 ==2 直接给一条线段
   （两点之间任何"平滑"都是凭空造的弧度）。 */
// decimate 按目标点数降采样，**每个桶保留首/尾/极值**。
//
// 为什么需要：采样是 30 分钟一点，30 天 = 1434 点；画布约 1700px，每点只占 1.19px。
// 控制点比像素还密，贝塞尔曲线根本展不开 —— 平滑算法（Fritsch–Carlson）本身是对的，
// 但输入密度超过显示能力，视觉上依然是锯齿。降采样后每点有 3px 以上空间，曲线才成形。
//
// 为什么不是「每隔 N 个取一个」：那样会**削掉尖峰**——余额突然暴涨/暴跌恰好落在被跳过
// 的点上就看不见了。余额图的价值恰恰在「异常的跳变」，丢尖峰等于丢信息。
// 故每桶保留首点、尾点、以及桶内最大/最小两个极值点。
//
// 顶点数上限 = 桶数 × 4（首尾各一 + 两极值），故实际返回 ≤ maxPts×4/2 量级；
// 传入的 maxPts 按画布宽度/3 估，结果通常落在期望区间内。
function decimate(pts, maxPts) {
  if (!pts || pts.length <= maxPts || maxPts < 4) return pts;
  const bucket = pts.length / maxPts;
  const out = [];
  for (let i = 0; i < pts.length; i += bucket) {
    const seg = pts.slice(i, Math.min(pts.length, Math.ceil(i + bucket)));
    if (!seg.length) break;
    const first = seg[0], last = seg[seg.length - 1];
    let mn = first, mx = first;
    for (const p of seg) {
      if (p.c < mn.c) mn = p;
      if (p.c > mx.c) mx = p;
    }
    out.push(first);
    // 极值点自己就是首尾时不重复 push（避免同点画两次导致切线退化）。
    if (mn !== first && mn !== last) out.push(mn);
    if (mx !== first && mx !== last && mx !== mn) out.push(mx);
    if (last !== first) out.push(last);
  }
  return out;
}
function smoothPath(pts) {
  if (!pts || pts.length < 2) return '';
  if (pts.length === 2) {
    return 'M' + pts[0].x.toFixed(1) + ' ' + pts[0].y.toFixed(1) +
      'L' + pts[1].x.toFixed(1) + ' ' + pts[1].y.toFixed(1);
  }
  const n = pts.length;
  // 1) 相邻割线斜率 d[i] = (y[i+1]-y[i]) / (x[i+1]-x[i])
  const dx = [], dy = [], d = [];
  for (let i = 0; i < n - 1; i++) {
    dx[i] = pts[i + 1].x - pts[i].x;
    dy[i] = pts[i + 1].y - pts[i].y;
    d[i] = dx[i] === 0 ? 0 : dy[i] / dx[i];
  }
  // 2) 各点切线 m[i]：端点用单侧割线，内部点用相邻割线的加权平均
  //    （Fritsch–Carlson 的标准初始化；下一步再对 m 作单调性约束）。
  const m = new Array(n);
  m[0] = d[0];
  m[n - 1] = d[n - 2];
  for (let i = 1; i < n - 1; i++) {
    if (d[i - 1] * d[i] <= 0) {
      m[i] = 0;                     // 极值点/拐点：切线必须为 0，否则必然过冲
    } else {
      m[i] = (d[i - 1] + d[i]) / 2;
    }
  }
  // 3) 单调性约束（本算法的关键）：把每点切线夹到相邻割线的 3 倍以内。
  //    这一步才是"单调保持"的来源；只做第 2 步仍会过冲。
  for (let i = 0; i < n - 1; i++) {
    if (d[i] === 0) {               // 水平段：两端切线都归零，段内恒为常数
      m[i] = 0;
      m[i + 1] = 0;
      continue;
    }
    const a = m[i] / d[i], b = m[i + 1] / d[i];
    const s = a * a + b * b;
    if (s > 9) {                    // 限制在半径 3 的圆内（Fritsch–Carlson 判据）
      const t = 3 / Math.sqrt(s);
      m[i] = t * a * d[i];
      m[i + 1] = t * b * d[i];
    }
  }
  // 4) 转成三次贝塞尔：控制点 = 端点沿切线外推 1/3 段长（与 Hermite 等价）
  let out = 'M' + pts[0].x.toFixed(1) + ' ' + pts[0].y.toFixed(1);
  for (let i = 0; i < n - 1; i++) {
    const c1x = pts[i].x + dx[i] / 3, c1y = pts[i].y + m[i] * dx[i] / 3;
    const c2x = pts[i + 1].x - dx[i] / 3, c2y = pts[i + 1].y - m[i + 1] * dx[i] / 3;
    out += 'C' + c1x.toFixed(1) + ' ' + c1y.toFixed(1) + ' ' +
      c2x.toFixed(1) + ' ' + c2y.toFixed(1) + ' ' +
      pts[i + 1].x.toFixed(1) + ' ' + pts[i + 1].y.toFixed(1);
  }
  return out;
}

/* POINT_MARK_MAX 点标记（实心小圆）的**点数上限**：超过即不画圆点。
   为什么：60 个点 × 每点一个 r=2.2 实心圆，在 ~7px 点距下糊成花带——
   圆点是前注意加工最易捕捉的特征，注意力被它抓走反而看不到"线"（趋势）。
   阈值 30 的经验来源：绘图区宽约 900px 时，30 点在 30px 间距下圆点互不
   粘连，仍能起"采样点"的作用；再多就退化为噪音。
   ⚠️ 不画圆点 ≠ 少给信息：hover 仍靠透明大热区（见 POINT_HIT_R）逐点可查，
   且"显著变化"的点在两个图上都仍然保留标记（降噪 ≠ 减信息）。 */
const POINT_MARK_MAX = 30;
/* POINT_HIT_R 无圆点时使用的**透明热区半径**：圆点不画了，但命中判定不能
   跟着消失，否则 tooltip 只能靠线宽命中、悬停极难触发（线宽仅 1.5~2px）。
   取 6px ≈ 手指/光标可稳定停留的范围，且相邻热区不重叠（点距通常 >12px）。 */
const POINT_HIT_R = 6;

/* shouldMarkPoints 是否画实心圆点（点数自适应）。
   为什么做成函数而不是各处内联比较：这条规则是**两个折线图共有的产品决策**，
   分散写会漂移；且集中一处后"阈值"只有一个真源，调整时不会漏改一处。 */
function shouldMarkPoints(n) {
  return n <= POINT_MARK_MAX;
}

/* drawPointMarker 画一个数据点的标记 + hover 文案。
   marked=true → 实心小圆（能被看见）；false → 透明大热区（不可见但可悬停）。
   两个折线图共用，保证"看不见的点同样查得到值"这一行为在两处一致。 */
function drawPointMarker(x, y, marked, color, title) {
  const r = marked ? 2.6 : 0;
  const t = esc(title);
  if (marked) {
    return '<circle cx="' + x.toFixed(1) + '" cy="' + y.toFixed(1) + '" r="' + r +
      '" fill="' + color + '"><title>' + t + '</title></circle>';
  }
  return '<circle cx="' + x.toFixed(1) + '" cy="' + y.toFixed(1) + '" r="' + POINT_HIT_R +
    '" fill="transparent"><title>' + t + '</title></circle>';
}


/* realmOf 归一化账号域：空/未知归入 'other'（不静默丢弃，让它可见）。 */

function realmLabel(key) {
  const r = BH_REALMS.find(x => x.key === key);
  return r ? r.label : '其他';
}

/* ── 数值格式化（迁移遗漏）── */
function fmtNum(v) {
  const n = Number(v) || 0;
  return n.toLocaleString('zh-CN');
}
/* fmtTokens 人类可读 token 量（额度评估的数量级都是"亿"）。 */
function fmtTokens(n) {
  n = Number(n) || 0;
  if (n >= 1e8) return (n / 1e8).toFixed(2) + ' 亿';
  if (n >= 1e4) return (n / 1e4).toFixed(1) + ' 万';
  return String(n);
}


/* ── 请求事件日志 (Keeper 风格大屏) ────────────────────────────────── */
let rawEventsData = [];
// eventRows 当前筛选后的行序（与表格 data-ev 下标一致）：展开上下文时按它取事件。
let eventRows = [];

async function loadEvents() {
  const tb = $('eventTableBody');
  const limit = ($('eventFilterLimit') && $('eventFilterLimit').value) || 100;
  let query = 'limit=' + limit;
  if (typeof trangeQuery === 'function') {
    const rq = trangeQuery('reqRange', false);
    rq.set('limit', limit);
    query = rq.toString();
  }
  try {
    const res = await api('request_logs?' + query);
    rawEventsData = res.entries || [];
    populateEventFilterOptions(rawEventsData);
    renderEventTable();
  } catch (err) {
    // 不能把失败渲染成「共 0 条事件」——归档没开和查询出错是两回事，用户得知道是哪种。
    rawEventsData = [];
    eventRows = [];
    if ($('eventBadge')) $('eventBadge').textContent = '读取失败';
    if (tb) setHTML(tb, '<tr><td colspan="13" style="text-align:center;padding:20px;color:var(--err);">' +
      (err.status === 501 ? '请求归档未开启，事件日志不可用' : '读取失败: ' + esc(err.message || String(err))) + '</td></tr>');
  }
}

function populateEventFilterOptions(list) {
  const modelSel = $('eventFilterModel');
  const acctSel = $('eventFilterAccount');
  if (!modelSel || !acctSel) return;
  const currModel = modelSel.value;
  const currAcct = acctSel.value;

  const models = new Set();
  const accts = new Set();
  list.forEach(e => {
    if (e.model) models.add(e.model);
    if (e.account) accts.add(e.account);
  });

  let mOpt = '<option value="">全部 (' + models.size + ')</option>';
  models.forEach(m => mOpt += '<option value="' + esc(m) + '"' + (m === currModel ? ' selected' : '') + '>' + esc(m) + '</option>');
  setHTML(modelSel, mOpt);

  let aOpt = '<option value="">全部 (' + accts.size + ')</option>';
  accts.forEach(a => aOpt += '<option value="' + esc(a) + '"' + (a === currAcct ? ' selected' : '') + '>' + esc(remarkLabel(a)) + '</option>');
  setHTML(acctSel, aOpt);
}

// eventOK 请求是否成功：以归档的 outcome/ok 为准（SSE 已提交 200 后失败时外层
// status 仍是 200）；旧归档缺 outcome 才回退状态码。徽章、成功/错误筛选、模型可用都走它。
function eventOK(e) {
  if (!e) return false;
  if (e.outcome) return e.outcome === 'success';
  if (typeof e.ok === 'boolean') return e.ok;
  return e.status >= 200 && e.status < 300;
}

function renderEventTable() {
  const tb = $('eventTableBody');
  if (!tb) return;
  const modelFilter = ($('eventFilterModel') && $('eventFilterModel').value) || '';
  const acctFilter = ($('eventFilterAccount') && $('eventFilterAccount').value) || '';
  const statusFilter = ($('eventFilterStatus') && $('eventFilterStatus').value) || '';
  const effortFilter = ($('eventFilterEffort') && $('eventFilterEffort').value) || '';

  let filtered = rawEventsData.filter(e => {
    if (modelFilter && e.model !== modelFilter) return false;
    if (effortFilter && eventEffortOff(e) !== (effortFilter === 'off')) return false;
    if (acctFilter && e.account !== acctFilter) return false;
    if (statusFilter === 'success' && !eventOK(e)) return false;
    if (statusFilter === '429' && e.status !== 429) return false;
    if (statusFilter === 'error' && eventOK(e)) return false;
    if (typeof reqMatch === 'function' && typeof reqFilter !== 'undefined' && reqFilter && reqFilter.q && !reqMatch(e, { q: reqFilter.q, outcome: '' })) return false;
    return true;
  });

  if ($('eventBadge')) $('eventBadge').textContent = '共 ' + filtered.length + ' 条事件';

  eventRows = filtered;
  if (!filtered.length) {
    setHTML(tb, '<tr><td colspan="13" style="text-align:center;padding:30px;color:var(--ink-3);">没有符合筛选条件的请求事件</td></tr>');
    return;
  }
  const html = filtered.map((e, i) => {
    const d = new Date(e.time);
    const tStr = isNaN(d) ? '-' : (String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0') + ':' + String(d.getSeconds()).padStart(2, '0'));
    const dStr = isNaN(d) ? '' : (d.getFullYear() + '/' + (d.getMonth() + 1) + '/' + d.getDate());

    const acctRaw = e.account || '-';
    const acctClean = acctRaw.replace(/\([^)]*\)/, '');
    const mName = typeof reqModelText === 'function' ? reqModelText(e) : (e.model || '-');
    // 落在哪个域：同名模型两域都有，裸名/前缀/映射改道后「这个请求到底打到了谁」只有
    // realm 能答（issue #320 让用户看这一列，结果表里根本没有）。老归档行没有这个键，
    // 不给标签也不臆测。国内版是常态，但仍标出来——不然「没标签」既可能是 cn 也可能是
    // 升级前的行，用户没法区分。
    const realmTag = e.realm === 'global' ? '<span class="realm-tag">国际版</span>'
      : (e.realm ? '<span class="realm-tag">国内版</span>' : '');
    const effort = e.reasoning_effort || '';
    // 旧归档行没有这个键（不知道客户端发了什么）；新行恒有（空串 = 确认没发）。
    const hasEffortReq = 'reasoning_effort_requested' in e;
    const effortReq = e.reasoning_effort_requested || '';

    let resTag = '<span class="tag-badge tag-success">成功</span>';
    if (!eventOK(e)) {
      if (e.outcome === 'stream_error') {
        resTag = '<span class="tag-badge tag-error">流错误</span>';
      } else if (e.outcome === 'interrupted') {
        resTag = '<span class="tag-badge tag-error">中断</span>';
      } else if (e.status === 429) {
        resTag = '<span class="tag-badge tag-warn">429 限流</span>';
      } else {
        resTag = '<span class="tag-badge tag-error">' + (e.status || '错误') + ' 错误</span>';
      }
    }

    const reqProto = (e.mode === 'stream' || (e.path && e.path.includes('responses'))) ? 'SSE' : 'POST';
    const reqPath = (e.path || '/chat').replace(/^\/v1/, '');

    const durSec = ((e.duration_ms || 0) / 1000).toFixed(1) + 's';
    const ttfbSec = e.ttfb_ms ? '首字延迟 ' + ((e.ttfb_ms) / 1000).toFixed(1) + 's' : '-';

    let tpsStr = '-';
    if (e.completion_tokens > 0) {
      const genMs = Math.max(100, (e.duration_ms || 0) - (e.ttfb_ms || 0));
      tpsStr = ((e.completion_tokens / genMs) * 1000).toFixed(1) + ' t/s';
    }

    const totTok = formatEventNum(e.total_tokens || 0);
    const pTok = formatEventNum(e.prompt_tokens || 0);
    const cTok = formatEventNum(e.completion_tokens || 0);
    const thinkTok = e.reasoning_tokens > 0 ? ('<span class="tok-think" title="思考 Token">🧠 ' + formatEventNum(e.reasoning_tokens) + '</span>') : '';
    let creditTag = '';
    if (e && e.credit_known) {
      const cv = Number(e.credit);
      if (Number.isFinite(cv)) {
        const cStr = typeof trimFixed === 'function' ? trimFixed(cv.toFixed(2)) : String(Number(cv.toFixed(2)));
        creditTag = '<span class="tok-credit" title="实测积分">' + esc(cStr) + ' 积分</span>';
      }
    }

    const cHit = e.cache_hit_tokens || 0;
    const cMiss = e.cache_miss_tokens || 0;
    const cTot = cHit + cMiss;
    const cRate = cTot > 0 ? ((cHit / cTot) * 100).toFixed(2) + '%' : '-';

    const exec = e.executor_type || deriveEventExecutor(e.user_agent);
    const ip = e.client_ip || '-';
    const ua = e.user_agent || '-';

    return '<tr data-ev="' + i + '"' + (e.context ? ' title="点击查看请求上下文"' : '') + '>' +
      '<td class="time-cell"><div class="t-time">' + esc(tStr) + '</div><div class="t-date">' + esc(dStr) + '</div></td>' +
      '<td><div class="acct-cell"><span class="acct-icon"></span><span title="' + esc(remarkLabel(acctRaw)) + '">' + esc(remarkLabel(acctRaw, acctClean)) + '</span></div></td>' +
      '<td class="model-cell"><div class="m-name">' + esc(mName) + realmTag + '</div></td>' +
      '<td>' + eventEffortPill(effort, effortReq, hasEffortReq) + '</td>' +
      '<td>' + resTag + '</td>' +
      '<td><span class="req-tag">' + esc(reqProto) + '</span><div class="req-path-sub">' + esc(reqPath) + '</div></td>' +
      '<td><div class="metric-main">' + esc(durSec) + '</div><div class="metric-sub">' + esc(ttfbSec) + '</div></td>' +
      '<td><div class="metric-main">' + esc(tpsStr) + '</div></td>' +
      '<td class="token-cell"><div class="tok-total">' + esc(totTok) + creditTag + '</div><div class="token-breakdown"><div class="token-breakdown-row"><span class="tok-in">↑ ' + esc(pTok) + '</span></div><div class="token-breakdown-row"><span class="tok-out">↓ ' + esc(cTok) + '</span> ' + thinkTok + '</div></div></td>' +
      '<td class="cache-cell"><div class="cache-rate">' + esc(cRate) + '</div><div class="cache-breakdown"><div><span class="cache-hit">命中 ' + esc(formatEventNum(cHit)) + '</span></div><div><span class="cache-miss">未命中 ' + esc(formatEventNum(cMiss)) + '</span></div></div></td>' +
      '<td><span class="executor-name">' + esc(exec) + '</span></td>' +
      '<td><code class="ip-mono">' + esc(ip) + '</code></td>' +
      '<td><div class="ua-cell" title="' + esc(ua) + '">' + esc(ua) + '</div></td>' +
    '</tr>';
  }).join('');

  setHTML(tb, html);
}

// eventEffortPill 事件页「推理强度」列：「客户端要的」→「网关实际发出去的」两段显示。
// 网关会在客户端没带档位时补模型默认档（thinking 默认档）、按策略改写或就近降级；
// 只显示生效值时整列都是 max，看不出这一档是谁定的（与聊天行日志的
// effort=max->high / effort=- ->max 同一口径）。
//   - 一致：max；不一致（改写/降级）：high→max；客户端没发（网关补默认档）：-→max；都没有：-
//   - hasReq=false 是升级前的老归档行（没有这个键），按旧口径只显示生效值，不臆测。
// 客户端显式关思考的表述：off/none/disabled（与 upstream effortValueOff 同口径）。
function eventEffortOffReq(v) {
  const s = String(v || '').trim().toLowerCase();
  return s === 'off' || s === 'none' || s === 'disabled';
}

// 这一行显示/请求的档位是否「关闭思考」：有生效档看生效档，否则看客户端原始请求。
function eventEffortOff(e) {
  return eventEffortOffReq(e.reasoning_effort || e.reasoning_effort_requested);
}

function eventEffortPill(eff, req, hasReq) {
  if (!hasReq) return '<span class="pill-effort">' + esc(eff || '-') + '</span>';
  if (!eff && !req) return '<span class="pill-effort">-</span>';
  if (!req) return '<span class="pill-effort" title="客户端未携带思考档位，这是网关补的默认档">-→' + esc(eff) + '</span>';
  if (!eff && eventEffortOffReq(req)) return '<span class="pill-effort" title="客户端显式关闭思考（off），网关原样透传。标题生成、上下文摘要、压缩、Timeline 报告等辅助请求常这么发——它们的前缀与主对话不同，缓存命中率天然偏低，不是网关改的">' + esc(req) + '</span>';
  if (!eff) return '<span class="pill-effort" title="客户端要求关闭思考，或该档位模型不支持">' + esc(req) + '</span>';
  if (req === eff) return '<span class="pill-effort">' + esc(eff) + '</span>';
  return '<span class="pill-effort" title="左：客户端请求；右：网关实际发送">' + esc(req) + '→' + esc(eff) + '</span>';
}

// renderEventContext 把一次请求的会话上下文渲染成「角色 + 原文」块。
// 只认 archiveContext 写出的三种键（system / messages / prompt）；content 是数组的
// 多模态块原样 JSON 展示——拆开反而丢掉结构。
function renderEventContext(ctx) {
  if (!ctx) return '<div class="ev-ctx-empty">本次请求没有记录上下文（在「配置 → 日志」打开「记录请求上下文」后新产生的请求才有）</div>';
  const textOf = c => typeof c === 'string' ? c : (c == null ? '' : JSON.stringify(c, null, 2));
  const block = (role, text) => '<div class="ev-ctx-msg"><span class="ev-ctx-role">' + esc(role) + '</span><pre>' + esc(text) + '</pre></div>';
  const parts = [];
  if (ctx.system != null) parts.push(block('system', textOf(ctx.system)));
  if (ctx.prompt != null) parts.push(block('prompt', textOf(ctx.prompt)));
  (ctx.messages || []).forEach(m => parts.push(block((m && m.role) || '?', textOf(m && m.content))));
  return '<div class="ev-ctx">' + parts.join('') + '</div>';
}

// 事件行点击打开上下文弹窗。挂 tbody 一次，重渲染后照样有效。
if ($('eventTableBody')) $('eventTableBody').onclick = ev => {
  const tr = ev.target.closest('tr[data-ev]');
  if (!tr) return;
  const e = eventRows[Number(tr.dataset.ev)] || {};
  // 标题带上请求身份：弹窗遮住表格后，否则看不出打开的是哪一条。
  $('evCtxHint').textContent = [e.time ? fmtLocalDateTime(e.time) : '', e.path, e.model].filter(Boolean).join(' · ');
  setHTML($('evCtxBody'), renderEventContext(e.context));
  $('evCtxVeil').classList.add('on');
};
if ($('btnEvCtxClose')) $('btnEvCtxClose').onclick = () => $('evCtxVeil').classList.remove('on');
// 点遮罩关闭（与其它弹窗一致：只在点在 veil 自身时关，点内容不关）。
if ($('evCtxVeil')) $('evCtxVeil').onclick = ev => { if (ev.target === $('evCtxVeil')) $('evCtxVeil').classList.remove('on'); };

function formatEventNum(n) {
  if (!n || n < 0) return '0';
  if (n >= 1000000) return (n / 1000000).toFixed(2) + 'M';
  if (n >= 1000) return (n / 1000).toFixed(2) + 'K';
  return String(n);
}

function deriveEventExecutor(ua) {
  if (!ua) return 'WorkBuddyExecutor';
  const l = ua.toLowerCase();
  if (l.includes('antigravity')) return 'AntigravityExecutor';
  if (l.includes('codex')) return 'CodexExecutor';
  if (l.includes('claude')) return 'ClaudeCodeExecutor';
  if (l.includes('cursor')) return 'CursorExecutor';
  if (l.includes('continue')) return 'ContinueExecutor';
  if (l.includes('openai') || l.includes('python')) return 'OpenAIClient';
  return 'WorkBuddyExecutor';
}

// 筛选下拉记住上次选择（issue #160）：日志范围和状态是长期偏好，模型/来源是一次性
// 查询——后者每次都会按当前归档重建选项，记住反而容易指向已不存在的事件。
if ($('eventFilterStatus')) {
  const saved = prefGet('eventStatus');
  if (saved) $('eventFilterStatus').value = saved;
}
if ($('eventFilterLimit')) {
  const saved = prefGet('eventLimit');
  if (saved) $('eventFilterLimit').value = saved;
}
if ($('eventFilterEffort')) $('eventFilterEffort').onchange = renderEventTable;
if ($('eventFilterModel')) $('eventFilterModel').onchange = renderEventTable;
if ($('eventFilterAccount')) $('eventFilterAccount').onchange = renderEventTable;
if ($('eventFilterStatus')) $('eventFilterStatus').onchange = () => {
  prefSet('eventStatus', $('eventFilterStatus').value);
  renderEventTable();
};
if ($('eventFilterLimit')) $('eventFilterLimit').onchange = () => {
  prefSet('eventLimit', $('eventFilterLimit').value);
  loadEvents();
};
// 清空归档（issue #160）：删的是磁盘上的事件文件，不可恢复，二次确认后再打。
if ($('btnEventClearLogs')) $('btnEventClearLogs').onclick = async () => {
  if (!confirm('清空归档会删掉归档目录里的全部请求事件文件（不可恢复，导出过的 JSON 不受影响）。确认清空？')) return;
  const b = $('btnEventClearLogs');
  b.disabled = true;
  try {
    const r = await api('request_logs/clear', { method: 'POST' });
    toast('已清空归档：删除 ' + (r.files || 0) + ' 个文件（' + fmtBytes(r.bytes || 0) + '）', 'ok');
    await loadEvents();
  } catch (e) {
    toast('清空失败：' + e.message, 'err');
  } finally { b.disabled = false; }
};
if ($('btnEventClearFilters')) $('btnEventClearFilters').onclick = () => {
  if ($('eventFilterModel')) $('eventFilterModel').value = '';
  if ($('eventFilterAccount')) $('eventFilterAccount').value = '';
  if ($('eventFilterStatus')) $('eventFilterStatus').value = '';
  if ($('eventFilterEffort')) $('eventFilterEffort').value = '';
  if ($('reqQ')) $('reqQ').value = '';
  if (typeof reqFilter !== 'undefined') reqFilter.q = '';
  // 记住的状态也是「筛选条件」的一部分（issue #160 引入的偏好）：只清下拉不清偏好，
  // 下次打开页面 / reload 时会把「错误」重新选回去，用户以为清除筛选没生效。
  // 模型 / 来源两项本来就不落盘（每次按归档重建选项），无需处理。
  prefSet('eventStatus', '');
  renderEventTable();
};
if ($('btnEventRefresh')) $('btnEventRefresh').onclick = loadEvents;
if ($('btnEventExport')) $('btnEventExport').onclick = () => {
  const blob = new Blob([JSON.stringify(rawEventsData, null, 2)], { type: 'application/json' });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = 'request-events-' + new Date().toISOString().slice(0, 10) + '.json';
  a.click();
  URL.revokeObjectURL(url);
};

const PROXY_STATES = { pending: ['warn', '待检测'], healthy: ['ok', '可用'], unhealthy: ['bad', '自动禁用'], disabled: ['bad', '手动禁用'] };
// proxyExitText 出口画像的一行描述（IP · 国家 地区 城市 住宅/机房 · ISP）。空画像返回空串。
function proxyExitText(p) {
  const e = p && p.exit;
  if (!e || !e.ip) return '';
  const kind = ({ residential: '住宅', datacenter: '机房' })[e.ip_type] || '';
  const where = [e.country, e.region, e.city].filter(Boolean).join(' ');
  return ['出口 ' + e.ip, [where, kind].filter(Boolean).join(' '), e.isp || ''].filter(Boolean).join(' · ');
}
// 出口画像推导的地区分组键/显示名（后端 View 的 region_key/region_label）。
function proxyRegionKey(p) { return (p && p.region_key) || ''; }
function proxyRegionLabel(p) { return (p && p.region_label) || '未知地区'; }
function proxyPerProxyCap() {
  const n = Number(proxyData?.health?.max_bindings_per_proxy || 0);
  return Number.isFinite(n) && n > 0 ? n : 0;
}
// 可用于自动分配的节点：启用且未被判不健康（待检测也算，刚导入/重启时还没探测完）。
function proxyUsable(p) { return !!p && p.enabled && p.status !== 'unhealthy'; }
function proxyGroups(list) {
  const map = new Map();
  for (const p of (list || [])) {
    const key = proxyRegionKey(p);
    let g = map.get(key);
    if (!g) { g = { key, label: proxyRegionLabel(p), proxies: [] }; map.set(key, g); }
    g.proxies.push(p);
  }
  return [...map.values()].sort((a, b) => {
    if (!!a.key !== !!b.key) return a.key ? -1 : 1;  // 未知地区排最后
    return a.label.localeCompare(b.label, 'zh-Hans-CN');
  });
}
function proxyGroupFreeCount(g, cap) {
  return g.proxies.filter(p => proxyUsable(p) && (!cap || Number(p.bound_count || 0) < cap)).length;
}
// proxyChoiceOptionsHtml 按地区分组的 <optgroup> 选项；regionAuto=false 时不生成
// 「固定地区」（realm 默认出口只支持随机/直连/指定节点）。
function proxyChoiceOptionsHtml(list, regionAuto = true) {
  const groups = proxyGroups(list), cap = proxyPerProxyCap();
  const auto = regionAuto ? groups.filter(g => g.key && proxyGroupFreeCount(g, cap) > 0).map(g =>
    '<option value="region:' + esc(g.key) + '">固定地区 · ' + esc(g.label + '（' + proxyGroupFreeCount(g, cap) + ' 个可分配）') + '</option>').join('') : '';
  return (auto ? '<optgroup label="固定地区（地区内自动切换）">' + auto + '</optgroup>' : '') +
    groups.map(g => '<optgroup label="' + esc('代理 · ' + g.label) + '">' +
      g.proxies.map(p => '<option value="' + esc(p.id) + '">' + esc(proxyChoiceLabel(p)) + '</option>').join('') + '</optgroup>').join('');
}
// proxyChoiceLabel 下拉选项文案：名称 · 状态 · 出口信息（有画像时带上 IP，方便按出口选）。
function proxyChoiceLabel(p) {
  const st = PROXY_STATES[p.status]?.[1] || p.status;
  const ex = proxyExitText(p);
  const region = p.region_key ? p.region_label : '';
  return p.name + (region ? ' · ' + region : '') + ' · ' + st + (ex ? ' · ' + ex : '');
}
// fillAddProxyOptions 填充「添加账号」弹窗的出口下拉。只列启用中的节点；
// 缺省保留「自动选择」，手动选直连/节点后登录与落盘后的固定绑定都走同一条出口。
function fillAddProxyOptions() {
  const sel = $('addProxy');
  if (!sel) return;
  const cur = sel.value || 'auto';
  const list = (Array.isArray(proxyData && proxyData.proxies) ? proxyData.proxies : []).filter(p => p.enabled);
  sel.innerHTML = '<option value="auto">自动选择（随机可用代理）</option><option value="direct">直连</option>' +
    proxyChoiceOptionsHtml(list);
  sel.value = [...sel.options].some(o => o.value === cur) ? cur : 'auto';
}
function accountProxyHTML(uid) {
  if (!proxyData) return '';
  const list = Array.isArray(proxyData.proxies) ? proxyData.proxies : [];
  const binding = proxyData.bindings?.[uid] || { mode: 'random' };
  if (!list.length && (!binding.mode || binding.mode === 'random')) return '';
  const selected = binding.mode === 'fixed' ? list.find(p => p.id === binding.proxy_id) : null;
  const current = binding.proxy_id ? list.find(p => p.id === binding.proxy_id) : null;
  const regionKey = binding.mode === 'region' ? (binding.region || '') : '';
  const regionGroup = regionKey ? proxyGroups(list).find(g => g.key === regionKey) : null;
  const regionLabel = regionGroup ? regionGroup.label : (regionKey || '未知地区');
  return '<div class="account-proxy"><select aria-label="账号代理" data-proxy-uid="' + esc(uid) + '">' +
    '<option value="random"' + (binding.mode === 'random' ? ' selected' : '') + '>默认随机</option>' +
    '<option value="direct"' + (binding.mode === 'direct' ? ' selected' : '') + '>直连</option>' +
    (regionKey ? '<option selected value="region:' + esc(regionKey) + '">' + esc('固定地区 · ' + regionLabel + (current ? ' · 当前 ' + current.name : '')) + '</option>' : '') +
    (selected ? '<option selected value="' + esc(selected.id) + '">' + esc(proxyChoiceLabel(selected) + (binding.auto ? ' · 自动分配' : '')) + '</option>' : '') +
    '</select>' +
    (binding.mode === 'fixed' && (!selected || selected.status !== 'healthy' || !selected.enabled) ? '<span class="proxy-binding-error">绑定代理不可用</span>' : '') +
    (binding.mode === 'region' && (!current || current.status === 'unhealthy' || !current.enabled) ? '<span class="proxy-binding-error">' + esc(current ? '当前节点不可用，地区内自动切换中' : '地区内暂无可用代理') + '</span>' : '') +
    '</div>';
}

function populateProxySelect(select) {
  if (!proxyData) return;
  const current = select.value;
  select.innerHTML = '<option value="random">默认随机</option><option value="direct">直连</option>' +
    proxyChoiceOptionsHtml(proxyData.proxies || []);
  if (current.startsWith('region:') && ![...select.options].some(o => o.value === current)) {
    const key = current.slice(7);
    const g = proxyGroups(proxyData.proxies || []).find(x => x.key === key);
    const opt = document.createElement('option');
    opt.value = current;
    opt.textContent = '固定地区 · ' + (g ? g.label : key) + '（当前绑定）';
    select.insertBefore(opt, select.options[2] || null);
  }
  select.value = [...select.options].some(o => o.value === current) ? current : 'random';
}
$('accBody').addEventListener('focusin', ev => {
  if (ev.target.matches('[data-proxy-uid]')) populateProxySelect(ev.target);
});
$('accBody').addEventListener('change', async ev => {
  const select = ev.target;
  if (!select.matches('[data-proxy-uid]')) return;
  const uid = select.dataset.proxyUid, value = select.value;
  const hadFocus = document.activeElement === select;
  select.disabled = true;
  try {
    const body = value === 'random' || value === 'direct' ? { mode: value }
      : value.startsWith('region:') ? { mode: 'region', region: value.slice(7) }
      : { mode: 'fixed', proxy_id: value };
    await api('accounts/' + encodeURIComponent(uid) + '/proxy', { method: 'PUT', body: JSON.stringify(body) });
    toast(value.startsWith('region:') ? '已固定到地区代理组' : '账号代理已保存', 'ok');
  } catch (e) { toast('保存失败：' + e.message, 'err'); }
  finally {
    select.disabled = false;
    const restoreFocus = hadFocus && (document.activeElement === select || document.activeElement === document.body);
    if (restoreFocus) select.blur();
    await loadOverview(true);
    if (restoreFocus) {
      [...$('accBody').querySelectorAll('[data-proxy-uid]')].find(el => el.dataset.proxyUid === uid)?.focus();
    }
  }
});

function proxyIcon(name) {
  const paths = {
    check: '<path d="M22 12h-4l-3 9L9 3l-3 9H2"/>',
    edit: '<path d="m16 3 5 5M4 20l4-1L21 6a2.1 2.1 0 0 0-3-3L5 16z"/>',
    remove: '<path d="M3 6h18M9 6V4h6v2M5 6l1 14h12l1-14M10 10v6M14 10v6"/>',
  };
  return '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">' + paths[name] + '</svg>';
}
function renderProxies() {
  if (!proxyData) return;
  const list = proxyData.proxies || [];
  const groups = proxyGroups(list);
  const groupByKey = new Map(groups.map(g => [g.key, g]));
  const filter = $('proxyRegionFilter');
  if (filter) {
    filter.innerHTML = '<option value="">全部地区</option>' + groups.map(g =>
      '<option value="' + esc(g.key || '__unknown__') + '">' + esc(g.label + '（' + g.proxies.length + '）') + '</option>').join('');
    if (![...filter.options].some(o => o.value === proxyRegion)) proxyRegion = '';
    filter.value = proxyRegion;
  }
  const ordered = groups.flatMap(g => g.proxies);
  const visible = proxyRegion ? ordered.filter(p => proxyRegion === '__unknown__' ? !proxyRegionKey(p) : proxyRegionKey(p) === proxyRegion) : ordered;
  const pages = Math.max(1, Math.ceil(visible.length / 25));
  proxyPage = Math.max(1, Math.min(proxyPage, pages));
  const healthy = list.filter(p => p.status === 'healthy').length;
  $('proxySummary').textContent = list.length + ' 个代理 · ' + groups.length + ' 个地区 · ' + healthy + ' 个可用';
  $('proxyPage').textContent = proxyPage + ' / ' + pages;
  $('proxyPrev').disabled = proxyPage === 1;
  $('proxyNext').disabled = proxyPage === pages;
  $('proxyCheckAll').disabled = !list.length;
  const cap = proxyPerProxyCap();
  const rows = [];
  let lastKey = null;
  for (const p of visible.slice((proxyPage - 1) * 25, proxyPage * 25)) {
    const key = proxyRegionKey(p);
    if (key !== lastKey) {
      lastKey = key;
      const g = groupByKey.get(key) || { label: proxyRegionLabel(p), proxies: [p] };
      const usable = g.proxies.filter(x => proxyUsable(x) && x.status === 'healthy').length;
      const bound = g.proxies.reduce((sum, x) => sum + Number(x.bound_count || 0), 0);
      rows.push('<tr class="proxy-group-head"><td colspan="9"><b>' + esc(g.label) + '</b>' +
        '<span class="note">' + g.proxies.length + ' 个代理 · ' + usable + ' 个可用 · 已绑定 ' + bound + ' 个账号 · ' +
        (cap ? '每代理上限 ' + cap : '每代理不限') + '</span></td></tr>');
    }
    const [tone, text] = PROXY_STATES[p.status] || ['warn', p.status];
    const action = (type, label, disabled = false) => '<button class="icon ghost' + (type === 'remove' ? ' danger' : '') + '" data-proxy-action="' + type + '" data-id="' + esc(p.id) + '" title="' + esc(label) + '" aria-label="' + esc(label + ' ' + p.name) + '"' + (disabled ? ' disabled' : '') + '>' + proxyIcon(type) + '</button>';
    const exitText = proxyExitText(p);
    const exitTitle = p.exit ? [p.exit.country_code, p.exit.asn].filter(Boolean).join(' · ') : '';
    const exitNote = exitText
      ? '<div class="note"' + (exitTitle ? ' title="' + esc(exitTitle) + '"' : '') + '>' + esc(exitText) + '</div>'
      : '';
    const bound = Number(p.bound_count || 0);
    const capTag = cap && bound > cap ? ' <span class="tag bad">超上限</span>'
      : (cap && bound === cap ? ' <span class="tag warn">已满</span>' : '');
    rows.push('<tr><td class="proxy-name"><b>' + esc(p.name) + '</b><div class="note">' + esc(p.protocol.toUpperCase()) + '</div></td>' +
      '<td class="proxy-address">' + esc(p.url) + (p.password_set ? '<div class="note">已设置密码</div>' : '') + exitNote + '</td>' +
      '<td><span class="tag ' + tone + '">' + (p.checking ? '检测中' : esc(text)) + '</span></td>' +
      '<td class="num">' + (p.checked_at && !p.checked_at.startsWith('0001-') ? p.latency_ms + ' ms' : '—') + '</td>' +
      '<td class="note">' + (p.checked_at && !p.checked_at.startsWith('0001-') ? esc(fmtLocalDateTime(p.checked_at)) : '—') + '</td>' +
      '<td class="proxy-error">' + esc(p.last_error || '—') + '</td><td class="num">' + bound + capTag + '</td>' +
      '<td><input type="checkbox" data-proxy-toggle="' + esc(p.id) + '" aria-label="' + esc('启用 ' + p.name) + '"' + (p.enabled ? ' checked' : '') + '></td>' +
      '<td><div class="proxy-actions">' + action('check', '检测', p.checking) + action('edit', '编辑') + action('remove', p.bound_count ? '先解除账号绑定' : '删除', p.bound_count > 0) + '</div></td></tr>');
  }
  setHTML($('proxyBody'), rows.length ? rows.join('') : '<tr><td colspan="9"><div class="empty">' + (proxyRegion ? '该地区没有代理' : '代理池为空') + '</div></td></tr>');
  // realm 级默认出口（issue #39 P3）：选项集与账号行下拉同源。
  const realmOpts = '<option value="random">默认随机</option><option value="direct">直连</option>' +
    proxyChoiceOptionsHtml(list, false);
  for (const [id, realm] of [['proxyRealmCn', 'cn'], ['proxyRealmGlobal', 'global']]) {
    const sel = $(id);
    if (!sel) continue;
    const b = (proxyData.realms || {})[realm] || { mode: 'random' };
    const want = b.mode === 'fixed' ? b.proxy_id : b.mode;
    sel.innerHTML = realmOpts;
    sel.value = want;
    if (sel.value !== want) sel.value = 'random';  // 绑的代理已删 → 显示「默认随机」
  }
  if (!proxySettingsDirty) {
    const s = proxyData.health;
    $('proxyHealthURL').value = s.url;
    $('proxyInterval').value = s.interval_seconds;
    $('proxyTimeout').value = s.timeout_seconds;
    $('proxyFailures').value = s.failure_threshold;
    $('proxySuccesses').value = s.success_threshold;
    $('proxyMaxBindings').value = s.max_bindings_per_proxy || 0;
    $('proxyRebindMinutes').value = s.rebind_minutes || 0;
  }
}
async function loadProxies(quiet = false) {
  if (proxyLoading) return;
  proxyLoading = true;
  try {
    proxyData = await api('proxies');
    renderProxies();
  } catch (e) {
    $('proxySummary').textContent = '读取失败：' + e.message;
    if (!quiet) toast(e.message, 'err');
  } finally { proxyLoading = false; }
}
$('proxyAdd').onclick = () => {
  $('proxyImportPanel').open = true;
  $('proxyLines').focus();
};
if ($('proxyAddWarp')) $('proxyAddWarp').onclick = async () => {
  const button = $('proxyAddWarp');
  button.disabled = true;
  try {
    await api('proxies/warp', { method: 'POST' });
    toast('已注册并添加 WARP 节点，正在探测');
    await loadProxies();
  } catch (e) { toast('添加 WARP 失败：' + e.message, 'err'); }
  finally { button.disabled = false; }
};
if ($('proxyRegionFilter')) $('proxyRegionFilter').onchange = ev => {
  proxyRegion = ev.target.value;
  proxyPage = 1;
  renderProxies();
};
$('proxyPrev').onclick = () => { proxyPage--; renderProxies(); };
$('proxyNext').onclick = () => { proxyPage++; renderProxies(); };
$('proxyImport').onclick = async () => {
  const button = $('proxyImport'), lines = $('proxyLines').value;
  if (!lines.trim()) { $('proxyLines').focus(); return; }
  button.disabled = true;
  try {
    const data = await api('proxies', { method: 'POST', body: JSON.stringify({ lines }) });
    const rows = data.results || [];
    $('proxyImportResults').textContent = '添加 ' + rows.filter(r => r.status === 'added').length + ' 个 · 重复 ' + rows.filter(r => r.status === 'duplicate').length + ' 个 · 无效 ' + rows.filter(r => r.status === 'invalid').length + ' 个' +
      rows.filter(r => r.status === 'invalid').map(r => '\n第 ' + r.line + ' 行：' + r.error).join('');
    const inputLines = lines.split('\n');
    $('proxyLines').value = rows.filter(r => r.status === 'invalid').map(r => inputLines[r.line - 1]).join('\n');
    await loadProxies();
  } catch (e) { toast('添加失败：' + e.message, 'err'); }
  finally { button.disabled = false; }
};
$('proxyCheckAll').onclick = async () => {
  const button = $('proxyCheckAll');
  button.disabled = true;
  try { await api('proxies/check', { method: 'POST' }); toast('检测已排队', 'ok'); await loadProxies(); }
  catch (e) { toast(e.message, 'err'); }
  finally { button.disabled = false; }
};
$('proxyBody').addEventListener('click', async ev => {
  const button = ev.target.closest('button[data-proxy-action]');
  if (!button) return;
  const { id, proxyAction: action } = button.dataset;
  const item = proxyData?.proxies.find(p => p.id === id);
  if (!item) return;
  if (action === 'edit') {
    proxyEditID = id;
    $('proxyName').value = item.name;
    $('proxyURL').value = item.url;
    $('proxyPassword').value = '';
    $('proxyEditor').hidden = false;
    $('proxyName').focus();
    return;
  }
  button.disabled = true;
  try {
    await api('proxies/' + encodeURIComponent(id) + (action === 'check' ? '/check' : ''), { method: action === 'check' ? 'POST' : 'DELETE' });
    if (action === 'remove' && proxyEditID === id) { proxyEditID = null; $('proxyEditor').hidden = true; }
    toast(action === 'check' ? '检测已排队' : '代理已删除', 'ok');
    await loadProxies();
  } catch (e) { toast(e.message, 'err'); }
  finally { button.disabled = false; }
});
$('proxyBody').addEventListener('change', async ev => {
  const input = ev.target;
  if (!input.matches('[data-proxy-toggle]')) return;
  input.disabled = true;
  try {
    await api('proxies/' + encodeURIComponent(input.dataset.proxyToggle), { method: 'PATCH', body: JSON.stringify({ enabled: input.checked }) });
    await loadProxies();
  } catch (e) { input.checked = !input.checked; toast(e.message, 'err'); }
  finally { input.disabled = false; }
});
$('proxyCancel').onclick = () => {
  const id = proxyEditID;
  proxyEditID = null;
  $('proxyEditor').hidden = true;
  $('proxyPassword').value = '';
  const origin = [...$('proxyBody').querySelectorAll('[data-proxy-action="edit"]')].find(el => el.dataset.id === id);
  (origin || $('proxyAdd')).focus();
};
$('proxySave').onclick = async () => {
  if (!proxyEditID) return;
  const button = $('proxySave');
  button.disabled = true;
  try {
    await api('proxies/' + encodeURIComponent(proxyEditID), { method: 'PATCH', body: JSON.stringify({
      name: $('proxyName').value, url: $('proxyURL').value, password: $('proxyPassword').value,
    }) });
    await loadProxies();
    $('proxyCancel').click();
    toast('代理已保存', 'ok');
  } catch (e) { toast(e.message, 'err'); }
  finally { button.disabled = false; }
};
$('proxyHealthFields').addEventListener('input', () => { proxySettingsDirty = true; });
$('proxyHealthSave').onclick = async () => {
  const button = $('proxyHealthSave');
  button.disabled = true;
  try {
    await api('proxies/health', { method: 'PUT', body: JSON.stringify({
      url: $('proxyHealthURL').value, interval_seconds: Number($('proxyInterval').value), timeout_seconds: Number($('proxyTimeout').value),
      failure_threshold: Number($('proxyFailures').value), success_threshold: Number($('proxySuccesses').value),
      max_bindings_per_proxy: Number($('proxyMaxBindings').value), rebind_minutes: Number($('proxyRebindMinutes').value),
    }) });
    proxySettingsDirty = false;
    toast('测活设置已保存', 'ok');
    await loadProxies();
  } catch (e) { toast(e.message, 'err'); }
  finally { button.disabled = false; }
};

// realm 级默认出口（issue #39 P3）：账号绑定优先于它，两者都没有才是随机池 / 直连。
for (const [id, realm] of [['proxyRealmCn', 'cn'], ['proxyRealmGlobal', 'global']]) {
  if (!$(id)) continue;
  $(id).onchange = async ev => {
    const v = ev.target.value;
    const body = v === 'random' || v === 'direct' ? { mode: v } : { mode: 'fixed', proxy_id: v };
    try {
      await api('proxies/realm/' + realm, { method: 'PUT', body: JSON.stringify(body) });
      toast((realm === 'cn' ? '国内版' : '国际版') + '默认出口已保存', 'ok');
    } catch (e) { toast('保存失败：' + e.message, 'err'); }
    await loadProxies(true);
  };
}
// >>> modelrules-app
/* ── 模型规则（黑/白名单） ────────────────────────────────────────────
   背景：贵模型只给少数账号用，其余账号只用便宜常用的——一个账号把额度打穿，
   整个池子连便宜模型都跟着不可用。逐条点 model_toggle 太慢（账号 × 模型几十上百
   个组合），所以做成「规则」：一批模型的黑/白名单，挂到账号上即刻生效。
   判定在后端 internal/pool/modelrules.go，与手动单点开关取并集，都优先于自动冷却。 */
let mrRules = [];        // [{id,name,mode,models,note,accounts}]
let mrAssign = {};       // uid -> [ruleId]
let mrCatalog = null;    // [{key,label}] 模型目录，key 带 cn:/global: 前缀
let mrEditing = null;    // 正在编辑的规则对象；null = 新建
let mrAccUid = '';       // 正在配置规则的账号
let mrPick = new Set();  // 编辑弹窗里已勾选的模型 id（带前缀）
let mrApplyRule = null;   // 「应用」弹窗正在处理的规则
let mrApplyPick = new Set(); // 应用弹窗里勾选的 uid（勾上 = 要挂这条规则）

/* 规则同步（issue #409）：N 日内有到期积分的号摘掉规则去烧快到期积分，没有到期的号
   挂满全部规则养着。纯前端用 overview 已有的本地快照（零额外上游请求）；阈值与
   自动档存本机偏好，按东八区自然日（含今天与第 N 天）。 */
let mrExpDays = (() => {
  const raw = prefGet('mrExpDays');
  return raw === '' ? 7 : mrNormDays(raw);
})();
let mrAutoMode = (() => {
  const v = prefGet('mrAutoMode');
  return v === 'mount' || v === 'exec' ? v : 'off';
})();
let mrSyncBusy = false;
const mrSyncWaiters = [];
const mrAutoFailAt = {}; // uid -> 上次失败时刻（自动模式 30s 冷却，防坏号每轮重发）
const MR_AUTO_COOLDOWN_MS = 30000;

/* 模型目录：一次拿全，**保留 cn:/global: 前缀**——两边的同名模型是两套上游、
   两拨账号，剥掉前缀就分不清「禁的是哪一个」了。失败不抛给调用方：
   规则列表仍可用（只是勾选面板为空），并给一条可见提示。 */
async function mrLoadCatalog() {
  if (mrCatalog) return mrCatalog;
  const seen = new Map();
  try {
    const d = await api('models');
    for (const m of (d.models || [])) {
      const id = String(m.id || '').trim();
      if (!id || seen.has(id)) continue;
      seen.set(id, { key: id, label: m.name || id });
    }
  } catch (e) {
    toast('模型目录读取失败：' + e.message, 'err');
  }
  mrCatalog = [...seen.values()].sort((a, b) => a.key.localeCompare(b.key));
  return mrCatalog;
}

async function loadModelRules() {
  const box = $('mrRuleList');
  // 账号列取自 overview（与「账号池」页同一份快照）；深链直接进本页时先补一次。
  if (!overviewData) { try { await loadOverview(true); } catch (e) { /* 失败就空着，下面渲染空态 */ } }
  if (!mrRules.length) box.innerHTML = '<div class="empty"><div class="big">读取中…</div></div>';
  try {
    const d = await api('model_rules');
    mrRules = d.rules || [];
    mrAssign = d.assignments || {};
  } catch (e) {
    box.innerHTML = '<div class="empty"><div class="big">读取失败</div>' + esc(e.message) + '</div>';
    return;
  }
  renderRuleList();
  renderRuleAccounts();
  mrLoadCatalog();
}

function renderRuleList() {
  const box = $('mrRuleList');
  $('mrRuleNote').textContent = mrRules.length ? mrRules.length + ' 条' : '';
  if (!mrRules.length) {
    box.innerHTML = '<div class="empty"><div class="big">还没有规则</div>新建一条，勾一批模型，再挂到账号上</div>';
    return;
  }
  box.innerHTML = mrRules.map(r => {
    const deny = r.mode !== 'allow';
    const chips = r.models.slice(0, 10).map(m => '<span class="chip">' + esc(m) + '</span>').join('');
    const more = r.models.length > 10 ? '<span class="chip mute">+' + (r.models.length - 10) + '</span>' : '';
    // 带 cn:/global: 前缀的模型只对该域账号生效（跨域账号挂上等于没挂，见
    // pool.recomputeRulesLocked），卡片上标出来，避免「明明挂了白名单却没生效」。
    const realms = Array.from(new Set(r.models.map(m => {
      const i = String(m).indexOf(':');
      return i > 0 ? String(m).slice(0, i) : '';
    })));
    const scoped = realms.every(Boolean) && realms.length > 0;
    const realmTag = scoped
      ? '<span class="note" title="带 ' + esc(realms.join('/')) + ': 前缀的模型只对该域账号生效，跨域账号挂上等于没挂">仅 ' + esc(realms.join('/')) + ' 域</span>'
      : '';
    return '<div class="rule" data-id="' + esc(r.id) + '">' +
      '<div class="rule-hd">' +
        '<span class="tag ' + (deny ? 'bad' : 'ok') + '">' + (deny ? '黑名单' : '白名单') + '</span>' +
        '<b class="rule-nm">' + esc(r.name) + '</b>' +
        '<span class="note">' + r.models.length + ' 个模型 · ' + (r.accounts || 0) + ' 个账号</span>' +
        (r.min_credits > 0 ? '<span class="note" title="带积分线的黑名单：账号积分低于该值时才禁用这些模型，高积分的号不受影响">积分 &lt; ' + r.min_credits + ' 才生效</span>' : '') +
        realmTag +
        '<span class="grow"></span>' +
        '<button class="xs" data-act="apply">应用</button>' +
        '<button class="xs" data-act="edit">编辑</button>' +
        '<button class="xs" data-act="del">删除</button>' +
      '</div>' +
      '<div class="chips rule-models">' + chips + more + '</div>' +
      (r.note ? '<div class="hint rule-note">' + esc(r.note) + '</div>' : '') +
    '</div>';
  }).join('');
}

// >>> mr-expiry-helpers
function mrNormDays(n) {
  const v = Number(n);
  if (!Number.isFinite(v)) return 7;
  return Math.max(0, Math.min(365, Math.round(v)));
}

/* 某账号未来 N 个自然日内的到期批次（含今天与第 N 天，第 N+1 天不算）。口径同
   「积分到期提醒」：东八区自然日 + 后端按日聚合；旧 state 没有 buckets 退回最早一批。 */
function mrExpiryInfo(s) {
  const out = { sum: 0, days: [] };
  for (const b of expBucketList(s || {})) {
    const d = expDayDiff(b.date);
    if (d === null || d < 0 || d > mrExpDays) continue;
    out.days.push({ date: b.date, remain: b.remain, estimated: !!b.estimated });
    out.sum += b.remain;
  }
  out.sum = Math.round(out.sum * 100) / 100;
  return out;
}

/* 该号在规则上该做什么：N 日内有到期 → 清空去烧快到期积分；没有 → 挂满全部规则。
   返回 null = 已是目标状态。mode='mount'（自动仅挂载档）绝不发 ids:[]。 */
function mrRulePlan(s, mode) {
  const info = mrExpiryInfo(s);
  const cur = mrAssign[s.uid] || [];
  const all = (mrRules || []).map(r => r.id);
  if (info.sum > 0) {
    if (mode === 'mount' || !cur.length) return null; // 仅挂载档不摘；没挂过无需清
    return { ids: [], act: 'clear' };
  }
  if (!all.length || all.every(id => cur.includes(id))) return null;
  return { ids: all.slice(), act: 'mount' };
}

/* 列头合计：只按当前表格实际渲染出来的账号行算。disabled 号快照冻结（不刷余额），
   与账号池「积分到期提醒」禁用号单列、不进合计同口径，从合计里剔除（issue #409 回帖）。 */
function mrExpSummary(list) {
  const out = { accounts: 0, sum: 0, byDate: {} };
  for (const s of list || []) {
    if (s.disabled) continue;
    const info = mrExpiryInfo(s);
    if (!(info.sum > 0)) continue;
    out.accounts++;
    out.sum = Math.round((out.sum + info.sum) * 100) / 100;
    for (const b of info.days) {
      out.byDate[b.date] = Math.round(((out.byDate[b.date] || 0) + b.remain) * 100) / 100;
    }
  }
  return out;
}
// <<< mr-expiry-helpers

function renderMrExpHead(list) {
  const th = $('mrExpHead');
  if (!th) return;
  if ($('mrExpLabel')) $('mrExpLabel').textContent = mrExpDays + ' 日到期';
  if ($('mrExpMinus')) $('mrExpMinus').disabled = mrExpDays <= 0;
  if ($('mrExpPlus')) $('mrExpPlus').disabled = mrExpDays >= 365;
  const sum = mrExpSummary(list);
  const lines = [sum.accounts + ' 个账号 ' + mrExpDays + ' 日内有到期' +
    (sum.accounts ? ' · 合计 ' + fmtCredit(sum.sum) : '')];
  Object.keys(sum.byDate).sort().forEach(date => {
    lines.push(date.slice(5) + ' · ' + fmtCredit(sum.byDate[date]));
  });
  th.title = lines.join('\n');
}

function mrExpCell(s) {
  const info = mrExpiryInfo(s);
  if (s.disabled) {
    // disabled 号快照冻结：数值照显示但灰显，title 注明，避免误读成「还能烧」（issue #409 回帖）。
    if (!(info.sum > 0)) {
      return '<td class="num" title="禁用号，快照冻结；未来 ' + mrExpDays + ' 天内无到期积分"><span class="mr-dash">-</span></td>';
    }
    const tip = '禁用号，快照冻结\n' + info.days.map(b => b.date.slice(5) + ' · ' + fmtCredit(b.remain) +
      (b.estimated ? '（推算）' : '')).join('\n');
    return '<td class="num" style="cursor:help;color:var(--ink-3)" title="' + esc(tip) + '">' + esc(fmtCredit(info.sum)) + '</td>';
  }
  if (!(info.sum > 0)) {
    return '<td class="num" title="未来 ' + mrExpDays + ' 天内无到期积分"><span class="mr-dash">-</span></td>';
  }
  const tip = info.days.map(b => b.date.slice(5) + ' · ' + fmtCredit(b.remain) +
    (b.estimated ? '（推算）' : '')).join('\n');
  return '<td class="num" style="cursor:help" title="' + esc(tip) + '">' + esc(fmtCredit(info.sum)) + '</td>';
}

// >>> mr-sync-core
function mrAcquireSync(wait) {
  if (!mrSyncBusy) { mrSyncBusy = true; return Promise.resolve(true); }
  if (!wait) return Promise.resolve(false);
  return new Promise(res => mrSyncWaiters.push(res));
}

function mrReleaseSync() {
  const next = mrSyncWaiters.shift();
  if (next) next(true); else mrSyncBusy = false;
}

function mrFailBrief(fails) {
  if (!fails.length) return '';
  const shown = fails.slice(0, 3).map(f => String(f.uid).slice(0, 8) + ' ' + f.msg).join('；');
  return '（失败 ' + fails.length + ' 个：' + shown + (fails.length > 3 ? '…' : '') + '）';
}

/* 逐个串行同步：单个失败不中断其余号。自动档每发一个前重读当前档——切「关」停发后续、
   从「执行」切「仅挂载」跳过去勾，已发出的撤不回；失败号 30s 冷却由调用方记在
   mrAutoFailAt。 */
async function mrSyncRun(mode, isAuto) {
  const accounts = ((overviewData && overviewData.accounts) || []).slice();
  let cleared = 0, mounted = 0;
  const fails = [];
  for (const s of accounts) {
    if (s.disabled) continue; // disabled 号不发写请求（issue #409 回帖口径）；恢复后下一轮快照自然对齐
    let m = mode;
    if (isAuto) {
      if (mrAutoMode === 'off') break;
      m = mrAutoMode === 'mount' ? 'mount' : 'exec';
      if (mrAutoFailAt[s.uid] && Date.now() - mrAutoFailAt[s.uid] < MR_AUTO_COOLDOWN_MS) continue;
    }
    const plan = mrRulePlan(s, m);
    if (!plan) continue;
    try {
      const d = await api('accounts/' + encodeURIComponent(s.uid) + '/model_rules', {
        method: 'POST', body: JSON.stringify({ ids: plan.ids }),
      });
      mrAssign[s.uid] = Array.isArray(d && d.ids) ? d.ids : plan.ids;
      if (plan.act === 'clear') cleared++; else mounted++;
      delete mrAutoFailAt[s.uid];
    } catch (e) {
      fails.push({ uid: s.uid, msg: e.message });
      if (isAuto) mrAutoFailAt[s.uid] = Date.now();
    }
  }
  const changed = cleared + mounted;
  if (changed > 0) {
    renderRuleAccounts();
    loadModelRules();
  }
  if (isAuto) {
    if (changed > 0) {
      toast('已去勾 ' + cleared + ' 个、打勾 ' + mounted + ' 个' + mrFailBrief(fails), fails.length ? 'err' : 'ok');
    }
    return { cleared, mounted, fails };
  }
  if (!changed && !fails.length) toast('无需执行', 'ok');
  else toast('已去勾 ' + cleared + ' 个、打勾 ' + mounted + ' 个' + mrFailBrief(fails), fails.length ? 'err' : 'ok');
  return { cleared, mounted, fails };
}

async function mrManualExec() {
  const btn = $('mrExecBtn');
  if (btn) btn.disabled = true;
  try {
    if (!(await mrAcquireSync(true))) return;
    try { await mrSyncRun('exec', false); } finally { mrReleaseSync(); }
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function mrAutoTick() {
  if (view !== 'modelrules' || mrAutoMode === 'off') return;
  if (!(await mrAcquireSync(false))) return; // 手动正在跑 → 本轮跳过
  try { await mrSyncRun('exec', true); } finally { mrReleaseSync(); }
}
// <<< mr-sync-core

function mrSetExpDays(n) {
  const v = mrNormDays(n);
  if (v === mrExpDays) return;
  mrExpDays = v;
  prefSet('mrExpDays', String(v));
  if (view === 'modelrules') renderRuleAccounts();
}

/* 账号状态列（issue #409 回帖）：只读展示，口径照抄账号池页状态格与优先级——
   disabled > paused > 冷却（cool_kind 定名）> 保留积分 > 疑似登录失效 > 可用；
   另带今日额度已满 / 不可续期两枚附加标与模型限流小标。单模型限流 ≠ 账号不可用，
   不参与任何同步判定。 */
function mrStatusCell(s) {
  const bl = (new Date(s.breaker_until || 0) - Date.now()) / 1000;
  const dg = (new Date(s.degrade_until || 0) - Date.now()) / 1000;
  const cool = Math.max(s.cool_remaining_sec || 0, bl > 0 ? bl : 0, dg > 0 ? dg : 0);
  let tag;
  if (s.disabled) {
    tag = '<span class="tag bad">' + (ACC_STATES.find(([k]) => k === s.auth_state)?.[1] || '已禁用') + '</span>';
  } else if (s.paused) {
    tag = '<span class="tag warn">已暂停选号</span>';
  } else if (cool > 0) {
    const kind = s.cool_kind === 'breaker' ? '熔断'
      : (dg > (s.cool_remaining_sec || 0) ? '连败降权' : (s.cool_kind === 'hard_credit' ? '积分冷却' : '限流冷却'));
    tag = '<span class="tag warn">' + kind + ' · ' + dur(cool) + '</span>';
  } else if (s.reserve_blocked) {
    tag = '<span class="tag warn">保留积分</span>';
  } else if (s.auth_state === 'session_dead') {
    tag = '<span class="tag warn">疑似登录失效 · 待重登</span>';
  } else {
    tag = '<span class="tag ok">可用</span>';
  }
  if (s.daily_credit_capped) {
    tag += '<span class="tag bad" style="margin-left:6px" title="今日已满额，网关已停止给它派单，次日 0 点（北京时间）恢复">今日额度已满</span>';
  }
  // 禁用原因两行：类别+时长（谁来处置、多久了）/ 原始 reason —— 与账号池页同款。
  const dk = s.disabled ? disabledKind(s.reason) : null;
  const dAge = s.disabled ? disabledAge(s.disabled_at) : '';
  const note = s.reason
    ? '<div class="hint" style="font-size:11px;color:var(--ink-3);margin-top:3px">' +
      (dk ? '<span class="tag ' + dk.tone + '" style="margin-right:6px">' + esc(dk.label) + '</span>' : '') +
      (dAge ? '<span style="margin-right:6px">' + esc(dAge) + '</span>' : '') +
      (dk && dk.action ? '<span>' + esc(dk.action) + '</span>' : '') +
      '<div style="margin-top:2px;opacity:.85">' + esc(s.reason) + '</div></div>'
    : '';
  const renewNote = s.renew_dead
    ? '<div class="hint" style="font-size:11px;color:var(--ink-3);margin-top:3px">' +
      '<span class="tag bad" style="margin-right:6px">不可续期' +
      (s.renew_dead_kind ? ' · ' + esc(s.renew_dead_kind) : '') + '</span>' +
      (s.access_expires
        ? esc(pkExpiryText(new Date(s.access_expires).getTime())) + '后断服务，需重新登录'
        : 'access token 到期即断服务，需重新登录') + '</div>'
    : '';
  const rateLimits = rateLimitRowsHtml(s.rate_limited_models, Date.now(), s.realm);
  return '<td>' + tag + note + renewNote + rateLimits + '</td>';
}

/* mrStatusPlain 该号状态格是否只剩绿色「可用」且无任何气泡/附加标签（列头 K 计数口径）。 */
function mrStatusPlain(s) {
  if (!s || s.disabled || s.paused || s.reserve_blocked || s.renew_dead || s.daily_credit_capped) return false;
  if (s.auth_state === 'session_dead') return false;
  const bl = (new Date(s.breaker_until || 0) - Date.now()) / 1000;
  const dg = (new Date(s.degrade_until || 0) - Date.now()) / 1000;
  if (Math.max(s.cool_remaining_sec || 0, bl > 0 ? bl : 0, dg > 0 ? dg : 0) > 0) return false;
  if ((s.rate_limited_models || []).length) return false;
  return true;
}

/* 状态列头：K = 可用且无气泡、且未挂规则的账号数；悬停给出 A/B/K 拆分。 */
function renderMrStatusHead(list) {
  const th = $('mrStatusHead');
  if (!th) return;
  let a = 0, b = 0;
  for (const s of list || []) {
    if (!mrStatusPlain(s)) continue;
    a++;
    if ((mrAssign[s.uid] || []).length) b++;
  }
  const k = a - b;
  th.textContent = '账号状态 - ' + k;
  th.title = '可用且无气泡状态 ' + a + ' 个，其中已挂规则 ' + b + ' 个，可用未挂规则 ' + k + ' 个';
}

function renderRuleAccounts() {
  const tb = $('mrAccBody');
  const list = ((overviewData && overviewData.accounts) || []).slice().sort((a, b) => String(a.uid).localeCompare(String(b.uid)));
  const byId = new Map(mrRules.map(r => [r.id, r]));
  $('mrAccNote').textContent = list.length ? list.length + ' 个账号' : '';
  renderMrExpHead(list);
  renderMrStatusHead(list);
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="6"><div class="empty"><div class="big">账号池是空的</div>先到「账号池」添加账号</div></td></tr>';
    return;
  }
  tb.innerHTML = list.map(s => {
    const ids = mrAssign[s.uid] || [];
    const chips = ids.map(id => {
      const r = byId.get(id);
      if (!r) return '';
      return '<span class="tag ' + (r.mode === 'allow' ? 'ok' : 'bad') + '">' + esc(r.name) + '</span>';
    }).filter(Boolean).join(' ');
    const short = String(s.uid).length > 16 ? String(s.uid).slice(0, 16) + '…' : String(s.uid);
    const nm = remarkName(s.uid, s.nickname ? esc(s.nickname) : '<span style="color:var(--ink-3)">未命名</span>');
    // 积分余额（issue #291）：规则大多与余额挂钩，省得来回切「账号池」。口径与
    // 账号池同源（pool.Status.credits）：disabled 时是可用量 0，冻结快照在 credits_raw，
    // 故 title 里一并给出，避免「明明还有额度却显示 0」的误读。
    const cred = s.credits == null ? '—' : String(s.credits);
    const credTip = s.credits == null ? '余额未知' :
      '可用 ' + cred + (s.credits_total > 0 ? ' / 总额 ' + s.credits_total : '') +
      (s.disabled && s.credits_raw > 0 ? '\n已禁用：可用 0，冻结快照 ' + s.credits_raw : '');
    return '<tr>' +
      '<td class="who"><div class="nm">' + nm + (s.realm === 'global' ? ' <span class="realm-tag">国际版</span>' : '') + '</div>' +
        '<div class="id">' + esc(short) + '</div></td>' +
      mrStatusCell(s) +
      mrExpCell(s) +
      '<td class="num" style="cursor:help" title="' + esc(credTip) + '">' + esc(cred) + '</td>' +
      '<td>' + (chips || '<span class="mr-dash">-</span>') + '</td>' +
      '<td class="num"><button class="xs" data-uid="' + esc(s.uid) + '">配置</button></td>' +
    '</tr>';
  }).join('');
}

/* 规则编辑弹窗。rule 为空 = 新建；models 预勾选。 */
async function openRuleDlg(rule) {
  mrEditing = rule || null;
  mrPick = new Set(rule ? rule.models : []);
  $('ruleTitle').textContent = rule ? '编辑规则 · ' + rule.name : '新建规则';
  $('ruleName').value = rule ? rule.name : '';
  $('ruleMode').value = rule ? (rule.mode === 'allow' ? 'allow' : 'deny') : 'deny';
  $('ruleCredits').value = rule && rule.min_credits > 0 ? String(rule.min_credits) : '';
  $('ruleQ').value = '';
  $('ruleVeil').classList.add('on');
  $('rulePick').innerHTML = '<div class="empty"><div class="big">读取模型目录…</div></div>';
  await mrLoadCatalog();
  renderRulePick();
}

function renderRulePick() {
  const q = ($('ruleQ').value || '').trim().toLowerCase();
  const cat = mrCatalog || [];
  const list = q ? cat.filter(m => m.key.toLowerCase().includes(q) || String(m.label).toLowerCase().includes(q)) : cat;
  const box = $('rulePick');
  if (!list.length) {
    box.innerHTML = '<div class="empty"><div class="big">没有匹配的模型</div>' + (cat.length ? '换个关键词' : '模型目录是空的，可能上游不可达') + '</div>';
    updateRuleCount();
    return;
  }
  box.innerHTML = list.map(m => {
    const on = mrPick.has(m.key);
    return '<label class="pick' + (on ? ' on' : '') + '" data-key="' + esc(m.key) + '">' +
      '<input type="checkbox"' + (on ? ' checked' : '') + '>' +
      '<span class="pk-nm">' + esc(m.key) + '</span>' +
    '</label>';
  }).join('');
  const scope = $('pickScopeNote');
  if (scope) scope.textContent = q ? '全选/反选只作用于筛出的 ' + list.length + ' 个' : '';
  updateRuleCount();
}

function updateRuleCount() {
  const n = mrPick.size;
  $('ruleCount').textContent = n ? '已选 ' + n + ' 个模型' : '还没勾任何模型';
}

function closeRuleDlg() { $('ruleVeil').classList.remove('on'); }

async function saveRule() {
  const name = ($('ruleName').value || '').trim();
  if (!name) { toast('先给规则起个名字', 'err'); $('ruleName').focus(); return; }
  if (!mrPick.size) { toast('至少勾一个模型', 'err'); return; }
  const mode = $('ruleMode').value;
  const minCredits = Math.max(0, Math.floor(Number($('ruleCredits').value || 0)) || 0);
  if (mode === 'allow' && minCredits > 0) {
    toast('积分线只支持黑名单：白名单配积分线会变成「低分号只能用这几个」', 'err');
    return;
  }
  const body = {
    id: mrEditing ? mrEditing.id : '',
    name,
    mode,
    models: [...mrPick],
    min_credits: minCredits,
  };
  try {
    await api('model_rules', { method: 'POST', body: JSON.stringify(body) });
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
    return;
  }
  closeRuleDlg();
  toast('已保存规则「' + name + '」', 'ok');
  loadModelRules();
}

/* 按规则批量挂账号（规则卡片上的「应用」）。
   勾选集合就是「这条规则要挂到哪些账号」：勾上 = 挂、取消 = 摘，
   保存时只把「变了的那部分账号」发给后端（一个请求搞定，不用逐个账号弹窗）。 */
function openAccPickDlg(rule) {
  mrApplyRule = rule;
  const picked = new Set();
  Object.keys(mrAssign || {}).forEach(uid => {
    if ((mrAssign[uid] || []).includes(rule.id)) picked.add(uid);
  });
  mrApplyPick = picked;
  $('accPickTitle').textContent = '应用规则 · ' + rule.name;
  $('accPickQ').value = '';
  $('accPickVeil').classList.add('on');
  renderAccPick();
}

function accPickRows() {
  const q = ($('accPickQ').value || '').trim().toLowerCase();
  const list = ((overviewData && overviewData.accounts) || []).slice();
  list.sort((a, b) => String(a.nickname || a.uid).localeCompare(String(b.nickname || b.uid)));
  if (!q) return list;
  return list.filter(s => String(s.uid).toLowerCase().includes(q) ||
    String(s.nickname || '').toLowerCase().includes(q) ||
    String((typeof remarkOf === 'function' && remarkOf(s.uid)) || '').toLowerCase().includes(q));
}

function renderAccPick() {
  const box = $('accPickList');
  const rows = accPickRows();
  if (!rows.length) {
    box.innerHTML = '<div class="empty"><div class="big">没有匹配的账号</div></div>';
    updateAccPickCount();
    return;
  }
  box.innerHTML = rows.map(s => {
    const on = mrApplyPick.has(s.uid);
    const nm = remarkName(s.uid, s.nickname ? esc(s.nickname) : '<span style="color:var(--ink-3)">未命名</span>');
    const realm = s.realm === 'global' ? ' <span class="realm-tag">国际版</span>' : '';
    return '<label class="pick' + (on ? ' on' : '') + '" data-uid="' + esc(s.uid) + '">' +
      '<input type="checkbox"' + (on ? ' checked' : '') + '>' +
      '<span class="pk-nm">' + nm + realm + '</span>' +
      '<span class="pk-rm">' + esc(String(s.uid).slice(0, 8)) + '</span>' +
    '</label>';
  }).join('');
  updateAccPickCount();
}

function updateAccPickCount() {
  const n = mrApplyPick.size;
  $('accPickCount').textContent = n ? '已勾 ' + n + ' 个账号' : '还没勾任何账号';
}

function bulkAccPick(mode) {
  accPickRows().forEach(s => {
    const on = mode === 'all' ? true : mode === 'none' ? false : !mrApplyPick.has(s.uid);
    if (on) mrApplyPick.add(s.uid); else mrApplyPick.delete(s.uid);
    const el = $('accPickList').querySelector('.pick[data-uid="' + s.uid + '"]');
    if (!el) return;
    el.classList.toggle('on', on);
    const cb = el.querySelector('input');
    if (cb) cb.checked = on;
  });
  updateAccPickCount();
}

async function saveAccPick() {
  const rule = mrApplyRule;
  if (!rule) return;
  const all = ((overviewData && overviewData.accounts) || []);
  const add = [], del = [];
  all.forEach(s => {
    const had = (mrAssign[s.uid] || []).includes(rule.id);
    const want = mrApplyPick.has(s.uid);
    if (want && !had) add.push(s.uid);
    if (!want && had) del.push(s.uid);
  });
  if (!add.length && !del.length) { $('accPickVeil').classList.remove('on'); return; }
  try {
    if (add.length) {
      await api('model_rules/apply', { method: 'POST', body: JSON.stringify({ id: rule.id, uids: add, assigned: true }) });
    }
    if (del.length) {
      await api('model_rules/apply', { method: 'POST', body: JSON.stringify({ id: rule.id, uids: del, assigned: false }) });
    }
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
    return;
  }
  $('accPickVeil').classList.remove('on');
  toast('已应用「' + rule.name + '」：新增 ' + add.length + ' 个、移除 ' + del.length + ' 个账号', 'ok');
  loadModelRules();
}

/* 账号挂规则 */
function openAccRuleDlg(uid) {
  mrAccUid = uid;
  const s = ((overviewData && overviewData.accounts) || []).find(x => x.uid === uid) || {};
  $('accRuleTitle').textContent = '配置规则 · ' + remarkText(uid, s.nickname || String(uid).slice(0, 16));
  $('accRuleVeil').classList.add('on');
  renderAccRulePick();
}

function renderAccRulePick() {
  const ids = new Set(mrAssign[mrAccUid] || []);
  const box = $('accRuleList');
  if (!mrRules.length) {
    box.innerHTML = '<div class="empty"><div class="big">还没有规则</div>先到左栏新建一条</div>';
    return;
  }
  box.innerHTML = mrRules.map(r => {
    const on = ids.has(r.id);
    return '<label class="pick' + (on ? ' on' : '') + '" data-id="' + esc(r.id) + '">' +
      '<input type="checkbox"' + (on ? ' checked' : '') + '>' +
      '<span class="pk-nm">' + esc(r.name) + '</span>' +
      '<span class="pk-rm">' + (r.mode === 'allow' ? '白名单' : '黑名单') + ' · ' + r.models.length + ' 模型</span>' +
    '</label>';
  }).join('');
}

async function saveAccRule() {
  const ids = [...$('accRuleList').querySelectorAll('.pick.on')].map(el => el.dataset.id);
  try {
    await api('accounts/' + encodeURIComponent(mrAccUid) + '/model_rules', {
      method: 'POST', body: JSON.stringify({ ids }),
    });
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
    return;
  }
  $('accRuleVeil').classList.remove('on');
  toast('已更新该账号的规则', 'ok');
  loadModelRules();
}

$('btnRuleNew').onclick = () => openRuleDlg(null);
$('btnRuleCancel').onclick = closeRuleDlg;
$('btnRuleSave').onclick = saveRule;
$('ruleQ').oninput = renderRulePick;
$('btnAccPickCancel').onclick = () => $('accPickVeil').classList.remove('on');
$('btnAccPickSave').onclick = saveAccPick;
$('accPickQ').oninput = renderAccPick;
$('accPickList').addEventListener('change', e => {
  const label = e.target.closest('.pick');
  if (!label) return;
  const uid = label.dataset.uid;
  if (e.target.checked) mrApplyPick.add(uid); else mrApplyPick.delete(uid);
  label.classList.toggle('on', e.target.checked);
  updateAccPickCount();
});
Array.from(document.querySelectorAll('.rbar button[data-accpick]')).forEach(btn => {
  btn.onclick = () => bulkAccPick(btn.dataset.accpick);
});
$('btnAccRuleCancel').onclick = () => $('accRuleVeil').classList.remove('on');
$('btnAccRuleSave').onclick = saveAccRule;

$('rulePick').addEventListener('change', e => {
  const label = e.target.closest('.pick');
  if (!label) return;
  const key = label.dataset.key;
  if (e.target.checked) mrPick.add(key); else mrPick.delete(key);
  label.classList.toggle('on', e.target.checked);
  updateRuleCount();
});

/* 全选 / 取消选择 / 反选：只作用于「当前看得见的模型」（搜索过滤后就是过滤结果），
   免得用户筛完再点全选却把没显示的也一起选中。 */
function bulkPick(mode) {
  const labels = Array.from(document.querySelectorAll('#rulePick .pick'));
  labels.forEach(label => {
    const key = label.dataset.key;
    const on = mode === 'all' ? true : mode === 'none' ? false : !mrPick.has(key);
    if (on) mrPick.add(key); else mrPick.delete(key);
    label.classList.toggle('on', on);
    const cb = label.querySelector('input');
    if (cb) cb.checked = on;
  });
  updateRuleCount();
}
Array.from(document.querySelectorAll('.pick-bar button[data-pick]')).forEach(btn => {
  btn.onclick = () => bulkPick(btn.dataset.pick);
});

$('accRuleList').addEventListener('change', e => {
  const label = e.target.closest('.pick');
  if (label) label.classList.toggle('on', e.target.checked);
});

$('mrRuleList').addEventListener('click', async e => {
  const btn = e.target.closest('button[data-act]');
  if (!btn) return;
  const card = btn.closest('.rule');
  const rule = mrRules.find(r => r.id === card.dataset.id);
  if (!rule) return;
  if (btn.dataset.act === 'apply') { openAccPickDlg(rule); return; }
  if (btn.dataset.act === 'edit') { openRuleDlg(rule); return; }
  if (btn.dataset.act === 'del') {
    if (!confirm('删除规则「' + rule.name + '」？挂了它的账号会立刻恢复按原逻辑选号。')) return;
    try {
      await api('model_rules/delete', { method: 'POST', body: JSON.stringify({ id: rule.id }) });
    } catch (err) {
      toast('删除失败：' + err.message, 'err');
      return;
    }
    toast('已删除规则「' + rule.name + '」', 'ok');
    loadModelRules();
  }
});

$('mrAccBody').addEventListener('click', e => {
  const btn = e.target.closest('button[data-uid]');
  if (btn) openAccRuleDlg(btn.dataset.uid);
});

/* 到期列天数「−/+」与一键执行/自动档（issue #409）。切换自动档只存偏好、不立即执行，
   等下一轮 overview 刷新渲染完成后由 mrAutoTick 触发。 */
if ($('mrExpMinus')) $('mrExpMinus').onclick = () => mrSetExpDays(mrExpDays - 1);
if ($('mrExpPlus')) $('mrExpPlus').onclick = () => mrSetExpDays(mrExpDays + 1);
if ($('mrExecBtn')) $('mrExecBtn').onclick = () => { mrManualExec(); };
if ($('mrAutoMode')) {
  const sel = $('mrAutoMode');
  sel.value = mrAutoMode;
  sel.onchange = () => {
    const v = sel.value;
    mrAutoMode = (v === 'mount' || v === 'exec') ? v : 'off';
    prefSet('mrAutoMode', mrAutoMode === 'off' ? '' : mrAutoMode);
  };
}
if ($('mrExpLabel')) $('mrExpLabel').textContent = mrExpDays + ' 日到期';
if ($('mrExpHead')) renderMrExpHead([]);
// <<< modelrules-app

// >>> modellimits-app
/* ── 模型限流映射（配额 + 降级链） ───────────────────────────────────────────
   运营要一眼看出「哪个域哪个模型还剩多少、吃紧时降到哪」。
   数字全部来自后端 internal/ratelimit 的 View；面板只做筛选、展开与编辑，
   只碰 internal/ratelimit/README.md 里的四个端点：
   GET model_limits、POST model_limits/policy|preview|export。 */
let mrlView = null;           // 最近一次拿到的 ratelimit.View
let mrlRows = [];             // 当前渲染的行（筛选后）
let mrlExpanded = new Set();  // 展开了账号明细的行 key
let mrlShowAll = new Set();   // 明细里点过「展开全部」的行 key
let mrlRealm = 'all';         // 域过滤
let mrlQ = '';                // 搜索词
let mrlTightOnly = false;     // 仅看吃紧
let mrlManualOnly = false;    // 仅看手动
let mrlEditing = null;        // 弹窗正在编辑的行（null = 新增）
let mrlFallback = {};         // GET model_limits 返回的 fallback 路由表
let mrlEvents = [];           // 最近的真实限流事件快照

// 与 Go 侧 ratelimit.LimitSource* 常量保持同一组 JSON 值；前端只在渲染时映射标签。
const MRL_EVENT_SOURCE = Object.freeze({
  upstream6004: 'upstream_6004',
  upstream429: 'upstream_429',
  localQuota: 'local_quota',
  localHold: 'local_hold',
  poolCredit: 'pool_credit',
});


// >>> modellimits-pure
/* 纯渲染函数（不碰页面状态，node+vm 可以单独跑）：
   limitRowHtml / limitDetailHtml / chainHtml / policyPayload。 */
function mrlKey(row) {
  return String((row && row.realm) || '') + '|' + String((row && row.model) || '');
}

function mrlRealmLabel(realm) {
  if (realm === 'cn') return '国内版';
  if (realm === 'global') return '国际版';
  return realm ? String(realm) : '全部';
}

function mrlWindowLabel(sec) {
  const s = Number(sec || 0);
  if (!s) return '—';
  if (s % 86400 === 0) return String(s / 86400) + ' 天';
  if (s % 3600 === 0) return String(s / 3600) + ' 小时';
  return String(s) + ' 秒';
}

/* 占用比例是 0..1 的小数（见 internal/ratelimit/README.md 的 pool.pct）：
   文本如实显示真实占比（超额就写 157.0%），进度条视觉封顶 100%；
   超过 80% 转黄、超过 95% 转红（用真实值判，超额必红）。 */
function mrlPctRaw(pct) {
  const v = Number(pct || 0);
  return Number.isFinite(v) && v > 0 ? v * 100 : 0;
}

function mrlPct(pct) {
  return Math.min(100, mrlPctRaw(pct));
}

function mrlPctClass(pct) {
  const p = mrlPctRaw(pct);
  if (p > 95) return 'bad';
  if (p > 80) return 'warn';
  return '';
}

function mrlBarHtml(pct) {
  const p = mrlPct(pct);
  const cls = mrlPctClass(pct);
  return '<div class="ml-bar' + (cls ? ' ' + cls : '') + '"><i style="width:' + p.toFixed(1) + '%"></i></div>';
}

function mrlStateTag(state, observe) {
  if (observe) return '<span class="tag mute">仅观察</span>';
  if (state === 'locked') return '<span class="tag bad">全部号满</span>';
  if (state === 'partial') return '<span class="tag warn">部分号满</span>';
  return '<span class="tag ok">正常</span>';
}

function mrlAvailabilityTag(pv, observe) {
  if (observe) return '<span class="tag mute">仅观察</span>';
  const total = Number(pv.routable_accounts || 0);
  const limited = Math.min(total, Math.max(0, Number(pv.limited_accounts || 0)));
  if (!total) return '<span class="tag bad">无可用账号</span>';
  const avail = Math.max(0, total - limited);
  if (!avail) return '<span class="tag bad">0/' + total + ' 可用</span>';
  if (limited > 0) return '<span class="tag warn">' + avail + '/' + total + ' 可用（' + limited + ' 满）</span>';
  return '<span class="tag ok">' + avail + '/' + total + ' 可用</span>';
}

function mrlChainSourceLabel(src) {
  if (src === 'manual') return '自定义链';
  if (src === 'fallback') return '路由表';
  if (src === 'auto-zero') return '免费优先';
  if (src === 'auto-cheap') return '智能兜底';
  return '直接 429';
}

function mrlChainModeLabel(mode) {
  if (mode === 'fallback') return '用路由表兜底';
  if (mode === 'zero') return '优先免费模型';
  if (mode === 'auto') return '自动挑选';
  return '不使用备用模型';
}

function mrlChainStepHtml(step) {
  const st = step || {};
  const free = !!st.zero_rate;
  const rate = free ? '免费' : (st.has_rate && st.rate !== '' && st.rate != null ? '×' + String(st.rate) : '');
  const tip = st.reason ? ' title="' + esc(String(st.reason)) + '"' : '';
  return '<span class="st' + (free ? ' free' : '') + '"' + tip + '>' + esc(String(st.model || '?')) +
    (rate ? '<b>' + esc(rate) + '</b>' : '') + '</span>';
}

/* 全满后兜底：直接 429，或一条带箭头的备用模型链；末尾标来源。 */
function chainHtml(chain, source) {
  const list = Array.isArray(chain) ? chain.filter(Boolean) : [];
  const tag = source && source !== 'none' ? '<span class="src">' + esc(mrlChainSourceLabel(source)) + '</span>' : '';
  if (!list.length) return '<span class="ml-chain"><span class="tag mute">直接返回 429</span>' + tag + '</span>';
  return '<span class="ml-chain"><span class="ar">→</span>' +
    list.map(mrlChainStepHtml).join('<span class="ar">→</span>') + tag + '</span>';
}

/* 冷却时间按本机时区显示（后端给的是 RFC3339）。 */
function mrlUntilLabel(iso) {
  const s = String(iso || '');
  if (!s) return '—';
  const d = new Date(s);
  const t = d.getTime();
  if (!Number.isFinite(t)) return esc(s);
  const p = n => String(n).padStart(2, '0');
  return p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
}

/* 窗口边界这类可选时间：空就不显示；有值就转本机 HH:MM（不甩 RFC3339 原文）。 */
function mrlClockLabel(iso) {
  const s = String(iso || '');
  if (!s) return '';
  const d = new Date(s);
  const t = d.getTime();
  if (!Number.isFinite(t)) return '';
  const p = n => String(n).padStart(2, '0');
  return p(d.getHours()) + ':' + p(d.getMinutes());
}

/* 建议重试秒数 → 人话（后端只在已吃紧时才给这个值，0 表示没建议）。 */
function mrlRetryLabel(sec) {
  const n = Math.round(Number(sec || 0));
  if (!Number.isFinite(n) || n <= 0) return '';
  if (n < 60) return '建议 ' + String(n) + ' 秒后重试';
  if (n < 3600) {
    const m = Math.floor(n / 60);
    const s = n % 60;
    return '建议 ' + String(m) + ' 分' + (s ? ' ' + String(s) + ' 秒' : '') + '后重试';
  }
  const h = Math.floor(n / 3600);
  const m = Math.floor((n % 3600) / 60);
  return '建议 ' + String(h) + ' 小时' + (m ? ' ' + String(m) + ' 分' : '') + '后重试';
}

function limitRowHtml(row) {
  const r = row || {};
  const observe = !!(typeof mrlView !== 'undefined' && mrlView && mrlView.policy && mrlView.policy.only_observe);
  const free = !!r.zero_rate;
  const rateCell = free
    ? '<span class="tag ok">免费</span>'
    : (r.has_rate && r.rate !== '' && r.rate != null ? '×' + esc(String(r.rate)) : '<span class="ml-dim">未知</span>');
  const srcCell = (r.source === 'manual'
    ? '<span class="tag warn">手动</span>'
    : '<span class="tag mute" title="跟随上游只观测：额度到线也不拦截、不改道；只有上游 6004 且配了备用模型才会降级">跟随上游·不拦截</span>') +
    (observe ? ' <span class="tag mute">仅观察</span>' : '');
  const q = r.quota || {};
  const pool = r.pool || {};
  const quotaCell = '<span>' + esc(formatTokenCount(q.token_per_account)) + '</span>' +
    (q.inferred ? ' <span class="tag mute">推算</span>' : '');
  const poolCell = '<span>' + esc(formatTokenCount(pool.quota_tokens)) + '</span>' +
    mrlBarHtml(pool.pct) +
    '<div class="ml-bar-k">已用 ' + esc(formatTokenCount(pool.used_tokens)) +
      ' · 剩 ' + esc(formatTokenCount(pool.remaining_tokens)) +
      ' · ' + mrlPctRaw(pool.pct).toFixed(1) + '%</div>';
  const routable = Number(r.routable_accounts || 0);
  const limited = Math.min(routable, Number(r.limited_accounts || 0));
  const upLimited = Math.min(limited, Number(r.upstream_limited_accounts || 0));
  const localLimited = Math.min(limited, Number(r.local_limited_accounts || 0));
  const avail = Math.max(0, routable - limited);
  const full = routable > 0 && avail === 0;
  const state = observe ? '<span class="tag mute">仅观察</span>'
    : full ? '<span class="tag bad">全部号满</span>'
    : (limited > 0 || r.limit_state === 'partial') ? '<span class="tag warn">部分号满</span>'
    : '<span class="tag ok">正常</span>';
  const qReset = mrlClockLabel(r.quota_reset_at);
  const retry = mrlRetryLabel(r.retry_after_sec);
  const orderLabel = r.limit_order === 'model_first' ? '先换模型' : '先换号';
  const accCell = '<div class="ml-avail"><b>' + String(avail) + '/' + String(routable) + '</b> 可用' +
      (limited ? ' <span class="tag warn">' + String(limited) + ' 满</span>' : '') + '</div>' +
    '<div class="ml-sub">' + state + '</div>' +
    ((upLimited || localLimited)
      ? '<div class="ml-sub">上游 ' + String(upLimited) + ' · 本地 ' + String(localLimited) + '</div>'
      : '') +
    '<div class="ml-sub">模型限流：' + esc(orderLabel) + '</div>' +
    (qReset ? '<div class="ml-sub">最早滚出 ' + esc(qReset) + '</div>' : '') +
    (retry ? '<div class="ml-sub warn">' + esc(retry) + '</div>' : '');
  return '<tr data-key="' + esc(mrlKey(r)) + '">' +
    '<td><span class="realm-tag">' + esc(mrlRealmLabel(r.realm)) + '</span></td>' +
    '<td><div class="ml-nm">' + esc(String(r.model || '(整域)')) + '</div>' +
      (r.note ? '<div class="ml-dim">' + esc(String(r.note)) + '</div>' : '') + '</td>' +
    '<td class="num">' + rateCell + '</td>' +
    '<td>' + srcCell + '</td>' +
    '<td class="num">' + esc(mrlWindowLabel(r.window_sec || q.window_sec)) + '</td>' +
    '<td class="num">' + quotaCell + '</td>' +
    '<td>' + poolCell + '</td>' +
    '<td>' + accCell + '</td>' +
    '<td>' + chainHtml(r.chain, r.chain_source) +
      (r.degrading ? ' <span class="tag mute">降级中</span>' : '') + '</td>' +
    '<td class="c-acts"><button class="xs" data-act="edit">设限</button></td>' +
  '</tr>';
}

/* 账号行的限流来源：上游 6004 / 上游 429 / 本地配额，不能都揉成「吃紧」。 */
function mrlAccountLimitTag(acc) {
  const a = acc || {};
  const src = String(a.limit_source || '');
  const upstream = !!a.upstream_limited || src.indexOf('upstream_') === 0;
  const local = !!a.local_limited;
  const out = [];
  if (upstream) {
    out.push('<span class="tag bad">' + (src === 'upstream_6004' ? '上游 6004' : '上游 429') + '</span>');
  }
  if (local) out.push('<span class="tag warn">本地配额</span>');
  return out.length ? out.join(' ') : '<span class="tag ok">正常</span>';
}

/* 展开行：账号明细。超过 8 个默认只给前 8 个，后面点「展开全部」。 */
function limitDetailHtml(row, showAll) {
  const r = row || {};
  const list = Array.isArray(r.accounts) ? r.accounts : [];
  const cut = showAll ? list.length : Math.min(list.length, 8);
  const cells = list.slice(0, cut).map(a => {
    const acc = a || {};
    const limited = mrlAccountLimitTag(acc);
    const routable = acc.routable ? '' : ' <span class="tag mute">不可路由</span>';
    const why = acc.reason ? '<div class="ml-why">' + esc(String(acc.reason)) + '</div>' : '';
    const accReset = mrlClockLabel(acc.quota_reset_at);
    const usedCredit = Number(acc.credit_samples || 0) > 0 ? fmtCredit(acc.credits) : '—';
    return '<tr>' +
      '<td>' + remarkNameWithUID(acc.uid, esc(String(acc.uid || ''))) + routable + '</td>' +
      '<td class="num">' + esc(formatTokenCount(acc.tokens)) + '</td>' +
      '<td class="num">' + esc(formatTokenCount(acc.remaining_tokens)) + '</td>' +
      '<td class="num">' + mrlPctRaw(acc.pct).toFixed(1) + '%</td>' +
      '<td>' + limited + why + '</td>' +
      '<td>' + esc(mrlUntilLabel(acc.until)) +
        (accReset ? '<div class="ml-sub">额度滚出 ' + esc(accReset) + '</div>' : '') + '</td>' +
      '<td class="num">' + esc(usedCredit) + '</td>' +
      '<td class="num">' + esc(acc.credits_left == null ? '—' : String(acc.credits_left)) + '</td>' +
    '</tr>';
  }).join('');
  const table = list.length
    ? '<table class="ml-acct"><thead><tr><th>账号</th><th class="num">已用</th><th class="num">剩余</th>' +
      '<th class="num">占比</th><th>状态</th><th>冷却至</th><th class="num">已用积分</th><th class="num">剩余积分</th></tr></thead><tbody>' +
      cells + '</tbody></table>'
    : '<div class="hint">这个模型当前没有账号明细</div>';
  const more = list.length > 8
    ? (showAll
      ? '<button class="xs" data-acc="less">收起</button>'
      : '<button class="xs" data-acc="more">展开全部 ' + String(list.length) + ' 个</button>')
    : '';
  return '<tr class="ml-det" data-det="' + esc(mrlKey(r)) + '"><td colspan="10">' + table +
    '<div class="ml-det-foot"><span class="hint">共 ' + String(list.length) + ' 个账号，其中吃紧 ' +
    String(Number(r.limited_accounts || 0)) + ' 个</span><span class="grow"></span>' + more +
    '</div></td></tr>';
}

/* 单号例外：每行 uid=token，忽略空行与注释；非法行直接丢弃，由后端校验兜底。 */
function mrlAccountOverrides(text) {
  const out = [];
  String(text || '').split(/[\n,，]+/).forEach(line => {
    const s = String(line || '').trim();
    if (!s || s.startsWith('#')) return;
    const i = s.indexOf('=');
    if (i <= 0 || i === s.length - 1) return;
    const uid = s.slice(0, i).trim();
    const tok = Math.round(Number(s.slice(i + 1).trim()));
    if (!uid || !Number.isFinite(tok) || tok <= 0) return;
    out.push({ uid: uid, token_quota: tok });
  });
  return out;
}

/* 该行是否显式覆盖了 6004 顺序；没有覆盖时，弹窗显示「跟随全局」而不是把
   当前生效值写成显式值（否则一次保存会把全局默认冻结在这一个模型上）。 */
function mrlExplicitOrder(row) {
  const p = (mrlView && mrlView.policy) || {};
  const realm = String((row && row.realm) || '').toLowerCase();
  const model = String((row && row.model) || '').toLowerCase();
  for (const o of (p.overrides || [])) {
    if (String(o.realm || '').toLowerCase() === realm && String(o.model || '').toLowerCase() === model) {
      return o.limit_order || '';
    }
  }
  return '';
}

/* 表单 → policy upsert 的 limit 体（预览与保存共用同一份口径）。 */
function policyPayload(f) {
  const src = f || {};
  const chain = String(src.chain || '').split(/[\n,，]+/).map(s => s.trim()).filter(Boolean);
  const num = (v, min) => {
    const n = Number(v || 0);
    if (!Number.isFinite(n)) return min;
    return n < min ? min : n;
  };
  const tok = Math.round(num(src.token_quota_per_account, 0));
  const pct = Math.min(100, Math.round(num(src.token_quota_pct, 0)));
  return {
    realm: String(src.realm || '').trim(),
    model: String(src.model || '').trim(),
    source: src.source === 'manual' ? 'manual' : 'follow',
    window_sec: Math.round(num(src.window_sec, 0)),
    token_quota_per_account: tok,
    token_quota_pct: pct,
    credit_quota_per_account: num(src.credit_quota_per_account, 0),
    credit_quota_per_pool: num(src.credit_quota_per_pool, 0),
    on_hit: src.on_hit || 'degrade',
    limit_order: src.limit_order || '',
    account_overrides: mrlAccountOverrides(src.account_overrides),
    chain_mode: src.chain_mode || 'off',
    chain: chain,
    note: String(src.note || '').trim(),
  };
}
/* 行排序：池级已用额度降序优先（一眼看到谁在烧钱），已用相同按剩余可用额度升序
   （与后端 sortRows 同口径）。 */
function mrlSortRows(rows) {
  return rows.slice().sort((a, b) => {
    const pa = a && a.pool || {}, pb = b && b.pool || {};
    if (Number(pa.used_tokens || 0) !== Number(pb.used_tokens || 0)) {
      return Number(pb.used_tokens || 0) - Number(pa.used_tokens || 0);
    }
    if (Number(pa.remaining_tokens || 0) !== Number(pb.remaining_tokens || 0)) {
      return Number(pa.remaining_tokens || 0) - Number(pb.remaining_tokens || 0);
    }
    return String((a && a.full_name) || (a && a.model) || '').localeCompare(String((b && b.full_name) || (b && b.model) || ''));
  });
}
// <<< modellimits-pure

/* 汇总卡：每域一张（账号 / 可路由 / 剩余积分 / 吃紧模型 / 降级中模型），
   外加一张全局卡（窗口 tokens 与请求数）。 */
function mrlStatCell(k, val, cls) {
  return '<div class="ml-sc-f"><div class="ml-sc-k">' + esc(k) + '</div><div class="ml-sc-v' +
    (cls ? ' ' + cls : '') + '">' + esc(val) + '</div></div>';
}

function mrlCredit(v) {
  const n = Number(v || 0);
  if (!Number.isFinite(n)) return '0';
  return n >= 1000 ? formatTokenCount(n) : String(Math.round(n * 10) / 10);
}

function mrlFirstWindow() {
  const rows = (mrlView && mrlView.rows) || [];
  for (let i = 0; i < rows.length; i++) {
    if (rows[i] && rows[i].window_sec) return rows[i].window_sec;
  }
  return 86400;
}

function mrlSummaryCard(realm, s) {
  const sum = s || {};
  const limited = Number(sum.limited_models || 0);
  const degrading = Number(sum.degrading_models || 0);
  return '<div class="ml-sc">' +
    '<div class="ml-sc-hd"><span class="realm-tag">' + esc(mrlRealmLabel(realm)) + '</span>' +
      '<span class="ml-sc-nm">' + String(Number(sum.models || 0)) + ' 个模型</span></div>' +
    '<div class="ml-sc-gd">' +
      mrlStatCell('可用 / 总账号', String(Number(sum.routable || 0)) + ' / ' + String(Number(sum.accounts || 0)), '') +
      mrlStatCell('剩余积分', mrlCredit(sum.credits), '') +
      mrlStatCell('受限模型', String(limited), limited ? 'warn' : '') +
      mrlStatCell('降级中', String(degrading), degrading ? 'warn' : '') +
      mrlStatCell('模型数', String(Number(sum.models || 0)), '') +
    '</div></div>';
}

function mrlTotalsCard(t) {
  const tot = t || {};
  const limited = Number(tot.limited_models || 0);
  const degrading = Number(tot.degrading_models || 0);
  return '<div class="ml-sc">' +
    '<div class="ml-sc-hd"><span class="tag mute">全局</span>' +
      '<span class="ml-sc-nm">窗口 ' + esc(mrlWindowLabel(mrlFirstWindow())) + ' · 共 ' +
      String(Number(tot.models || 0)) + ' 个模型</span></div>' +
    '<div class="ml-sc-gd">' +
      mrlStatCell('窗口 tokens', formatTokenCount(tot.tokens), '') +
      mrlStatCell('窗口请求', String(Number(tot.requests || 0)), '') +
      mrlStatCell('受限模型', String(limited), limited ? 'warn' : '') +
      mrlStatCell('降级中模型', String(degrading), degrading ? 'warn' : '') +
      mrlStatCell('可用 / 总账号', String(Number(tot.routable || 0)) + ' / ' + String(Number(tot.accounts || 0)), '') +
      mrlStatCell('剩余积分', mrlCredit(tot.credits), '') +
    '</div></div>';
}

function renderMrlSummary() {
  const box = $('mrlSummary');
  if (!box) return;
  const v = mrlView;
  if (!v) { box.innerHTML = ''; return; }
  const summary = v.summary || {};
  const realms = (v.realms && v.realms.length) ? v.realms.slice() : Object.keys(summary);
  const cards = realms.map(r => mrlSummaryCard(r, summary[r] || {}));
  cards.push(mrlTotalsCard(v.totals || {}));
  box.innerHTML = cards.join('');
}

/* 工具条：预设下拉与域过滤的选项跟着后端给的 View 走。 */
function syncMrlMode() {
  const box = $('mrlMode');
  if (!box) return;
  const observe = !!((mrlView && mrlView.policy && mrlView.policy.only_observe));
  box.querySelectorAll('button[data-mode]').forEach(btn => {
    const on = (btn.dataset.mode === 'observe') === observe;
    btn.classList.toggle('on', on);
    btn.classList.toggle('observe', on && observe);
  });
}

function syncMrlPresets() {
  const sel = $('mrlPreset');
  if (!sel) return;
  const presets = (mrlView && mrlView.presets) || [];
  const cur = String((mrlView && mrlView.policy && mrlView.policy.preset) || 'follow');
  sel.innerHTML = presets.length
    ? presets.map(p => '<option value="' + esc(String(p.id)) + '">' + esc(String(p.name || p.id)) + '</option>').join('')
    : '<option value="follow">跟随上游</option>';
  sel.value = cur;
  const hit = presets.find(p => String(p.id) === cur);
  sel.title = hit && hit.note ? String(hit.note) : '';
}

function syncMrlOrder() {
  const sel = $('mrlOrder');
  if (!sel) return;
  const def = ((mrlView && mrlView.policy && mrlView.policy.default) || {}).limit_order || 'account_first';
  sel.value = def === 'model_first' ? 'model_first' : 'account_first';
}

function syncMrlRealmOptions() {
  const sel = $('mrlRealm');
  if (!sel) return;
  const realms = (mrlView && mrlView.realms && mrlView.realms.length) ? mrlView.realms.slice() : ['cn', 'global'];
  sel.innerHTML = ['<option value="all">全部域</option>'].concat(
    realms.map(r => '<option value="' + esc(String(r)) + '">' + esc(mrlRealmLabel(r)) + '</option>')).join('');
  if (mrlRealm !== 'all' && realms.indexOf(mrlRealm) < 0) mrlRealm = 'all';
  sel.value = mrlRealm;
}

function syncMrlDlgRealms() {
  const sel = $('mrlDlgRealm');
  if (!sel) return;
  const realms = (mrlView && mrlView.realms && mrlView.realms.length) ? mrlView.realms.slice() : ['cn', 'global'];
  sel.innerHTML = realms.map(r => '<option value="' + esc(String(r)) + '">' + esc(mrlRealmLabel(r)) + '</option>').join('');
}

/* 行的筛选：域 + 搜索词 + 仅看吃紧 + 仅看手动。 */
function mrlFilteredRows() {
  const rows = (mrlView && mrlView.rows) || [];
  const q = String(mrlQ || '').trim().toLowerCase();
  const out = [];
  rows.forEach(row => {
    if (!row) return;
    if (mrlRealm !== 'all' && String(row.realm || '') !== mrlRealm) return;
    if (mrlTightOnly && !(row.degrading || row.limit_state === 'partial' || row.limit_state === 'locked' || Number(row.limited_accounts || 0) > 0)) return;
    if (mrlManualOnly && row.source !== 'manual') return;
    if (q) {
      const hay = (String(row.model || '') + ' ' + String(row.full_name || '') + ' ' + String(row.realm || '')).toLowerCase();
      if (hay.indexOf(q) < 0) return;
    }
    out.push(row);
  });
  return mrlSortRows(out);
}

function renderMrlRows() {
  const tb = $('mrlBody');
  if (!tb) return;
  const total = ((mrlView && mrlView.rows) || []).length;
  if (!mrlView) {
    tb.innerHTML = '<tr><td colspan="10"><div class="empty"><div class="big">还没有数据</div>后端还没返回限流视图</div></td></tr>';
    return;
  }
  mrlRows = mrlFilteredRows();
  const gen = mrlView.generated ? fmtLocalDateTime(parseAPITime(mrlView.generated)) : '';
  $('mrlTblNote').textContent = (mrlRows.length === total ? String(total) + ' 个模型' : String(mrlRows.length) + ' / ' + String(total) + ' 个模型') +
    (gen ? ' · 生成于 ' + gen : '');
  if (!mrlRows.length) {
    tb.innerHTML = '<tr><td colspan="10"><div class="empty"><div class="big">没有匹配的模型</div>换个筛选条件，或点「刷新」重新取一次</div></td></tr>';
    return;
  }
  tb.innerHTML = mrlRows.map(row => {
    const key = mrlKey(row);
    return limitRowHtml(row) + (mrlExpanded.has(key) ? limitDetailHtml(row, mrlShowAll.has(key)) : '');
  }).join('');
}

function renderMrlFoot() {
  const box = $('mrlFoot');
  if (!box) return;
  const parts = [];
  const fb = mrlFallback || {};
  const keys = Object.keys(fb);
  if (keys.length) parts.push('备用模型路由表：' + keys.map(k => k + ' → ' + fb[k]).join('，'));
  const notes = (mrlView && mrlView.notes) || [];
  notes.forEach(n => parts.push(String(n)));
  // 口径说明常驻脚注：窗口边界与额度恢复不是一回事，不写清楚就会被读成「到点就有额度」。
  parts.push('窗口口径：按整点小时桶近似；「最早滚出时间」只表示最早有多少额度离开窗口，不等于到点就恢复（上游从该号该模型第一次请求起算，滚动 24 小时）');
  box.textContent = parts.join(' · ');
}

function mrlEventSourceLabel(src) {
  switch (String(src || '')) {
    case MRL_EVENT_SOURCE.upstream6004: return '<span class="tag bad">上游 6004</span>';
    case MRL_EVENT_SOURCE.upstream429: return '<span class="tag bad">上游 429</span>';
    case MRL_EVENT_SOURCE.localQuota: return '<span class="tag warn">本地配额</span>';
    case MRL_EVENT_SOURCE.localHold: return '<span class="tag warn">本地拦截</span>';
    case MRL_EVENT_SOURCE.poolCredit: return '<span class="tag warn">池级积分</span>';
    default: return '<span class="tag mute">' + esc(String(src || '未知')) + '</span>';
  }
}

function mrlEventSuggested(ev) {
  if (String((ev && ev.source) || '') !== MRL_EVENT_SOURCE.upstream6004) return 0;
  const tokens = Number((ev && ev.tokens) || 0);
  return tokens > 0 ? Math.max(1, Math.floor(tokens * 0.95)) : 0;
}

function renderMrlEvents() {
  const tb = $('mrlEventBody');
  if (!tb) return;
  const list = Array.isArray(mrlEvents) ? mrlEvents.slice(0, 30) : [];
  const note = $('mrlEventNote');
  if (note) note.textContent = list.length ? '最近 ' + String(list.length) + ' 条' : '';
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="10"><div class="empty"><div class="big">还没有限流事件</div>' +
      '真实上游 6004 / 429 或本地 429 触发后会记录在这里</div></td></tr>';
    return;
  }
  tb.innerHTML = list.map(ev => {
    const e = ev || {};
    const reset = mrlUntilLabel(e.reset_at);
    const reason = String(e.reason || '');
    const shown = reason.length > 120 ? reason.slice(0, 120) + '…' : reason;
    const sug = mrlEventSuggested(e);
    const cnt = Math.max(1, Math.floor(Number(e.count || 0)));
    const tokText = Number(e.tokens || 0) > 0 ? formatTokenCount(e.tokens) : '—';
    const tokCell = tokText === '—'
      ? '<span class="ml-dim">—</span>'
      : (String(e.scope || '') === 'pool' ? '<span class="ml-dim">池</span> ' : '') + esc(tokText);
    const btn = sug > 0
      ? '<button class="xs" data-mrl-suggest="1" data-realm="' + esc(String(e.realm || '')) +
        '" data-model="' + esc(String(e.model || '')) + '" data-uid="' + esc(String(e.uid || '')) +
        '" data-quota="' + String(sug) + '" title="按触发时已用的 95% 生成单号例外">应用 ' +
        esc(formatTokenCount(sug)) + '</button>'
      : '<span class="ml-dim">—</span>';
    return '<tr>' +
      '<td>' + esc(mrlUntilLabel(e.at)) + '</td>' +
      '<td><span class="realm-tag">' + esc(mrlRealmLabel(e.realm)) + '</span></td>' +
      '<td>' + esc(String(e.model || '')) + '</td>' +
      '<td>' + esc(String(e.uid || '—')) + '</td>' +
      '<td>' + mrlEventSourceLabel(e.source) + '</td>' +
      '<td class="num">' + String(cnt) + '</td>' +
      '<td class="num">' + tokCell + '</td>' +
      '<td class="num">' + esc(Number(e.credit_samples || 0) > 0 ? fmtCredit(e.credits) : '—') + '</td>' +
      '<td>' + esc(reset || '—') + (shown ? '<div class="ml-why" title="' + esc(reason) + '">' + esc(shown) + '</div>' : '') + '</td>' +
      '<td>' + btn + '</td>' +
      '</tr>';
  }).join('');
}

async function applyMrlSuggestion(btn) {
  const realm = btn.dataset.realm || '';
  const model = btn.dataset.model || '';
  const uid = btn.dataset.uid || '';
  const quota = Number(btn.dataset.quota || 0);
  if (!realm || !model || !uid || !(quota > 0)) return;
  if (!confirm('把 ' + uid + ' 在 ' + model + ' 上的单号配额设为 ' + formatTokenCount(quota) + '？')) return;
  let d;
  try {
    d = await api('model_limits/policy', {
      method: 'POST',
      body: JSON.stringify({ op: 'account_quota', realm, model, uid, token_quota: quota }),
    });
  } catch (e) {
    toast('应用建议配额失败：' + e.message, 'err');
    return;
  }
  toast('已写入单号例外：' + uid + ' = ' + formatTokenCount(quota), 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
}

function applyMrlView(v) {
  mrlView = v || null;
  syncMrlMode();
  syncMrlPresets();
  syncMrlOrder();
  syncMrlRealmOptions();
  renderMrlSummary();
  renderMrlRows();
  renderMrlFoot();
  renderMrlEvents();
}

/* 轮询时传 quiet=true：失败保留上一屏数字（闪成空态比过期数字更糟）。 */
async function loadModelLimits(quiet) {
  const tb = $('mrlBody');
  if (!quiet && !mrlView && tb) tb.innerHTML = '<tr><td colspan="10"><div class="empty"><div class="big">读取中…</div></div></td></tr>';
  let d;
  try {
    d = await api('model_limits' + (quiet ? '' : '?refresh=1'));
  } catch (e) {
    if (!quiet && tb) tb.innerHTML = '<tr><td colspan="10"><div class="empty"><div class="big">读取失败</div>' + esc(e.message) + '</div></td></tr>';
    return;
  }
  mrlFallback = d.fallback || {};
  mrlEvents = Array.isArray(d.events) ? d.events : [];
  applyMrlView(d.view || null);
}

/* 找到这一行当前生效的那层限流设置（域+模型 > 域 > 模型 > 全局默认）。 */
function mrlLimitOf(realm, model) {
  const pol = (mrlView && mrlView.policy) || {};
  const list = pol.overrides || [];
  const pick = (r, m) => list.find(l => String(l.realm || '') === r && String(l.model || '') === m);
  const exact = pick(String(realm || ''), String(model || ''));
  if (exact) return { limit: exact, scope: '域+模型' };
  const byRealm = pick(String(realm || ''), '');
  if (byRealm) return { limit: byRealm, scope: '仅域' };
  const byModel = pick('', String(model || ''));
  if (byModel) return { limit: byModel, scope: '仅模型' };
  return { limit: pol.default || null, scope: '全局默认' };
}

function openMrlDlg(row) {
  mrlEditing = row || null;
  syncMrlDlgRealms();
  const realm = row ? String(row.realm || '') : (mrlRealm !== 'all' ? mrlRealm : 'cn');
  const model = row ? String(row.model || '') : '';
  const found = mrlLimitOf(realm, model);
  const lim = found.limit || {};
  $('mrlDlgTitle').textContent = row ? '设置额度与降级 · ' + (row.model || '(整域)') : '新增额度与降级';
  $('mrlDlgSub').textContent = '当前继承「' + found.scope + '」；保存后只影响「' +
    realm + (model ? ' + ' + model : ' 整域') + '」这一层。单账号配额 = 每个号各自上限；本模型号池总配额（积分）= 这个模型所有号合计。';
  $('mrlDlgRealm').value = realm;
  $('mrlDlgModel').value = model;
  $('mrlDlgSource').value = lim.source === 'manual' ? 'manual' : 'follow';
  $('mrlDlgOnHit').value = lim.on_hit || 'degrade';
  $('mrlDlgChainMode').value = lim.chain_mode || 'fallback';
  $('mrlDlgOrder').value = mrlExplicitOrder(row);
  $('mrlDlgWindow').value = lim.window_sec ? String(lim.window_sec) : '86400';
  $('mrlDlgTok').value = lim.token_quota_per_account ? String(lim.token_quota_per_account) : '0';
  $('mrlDlgTokPct').value = lim.token_quota_pct ? String(lim.token_quota_pct) : '0';
  $('mrlDlgCreditAcc').value = lim.credit_quota_per_account ? String(lim.credit_quota_per_account) : '0';
  $('mrlDlgCreditPool').value = lim.credit_quota_per_pool ? String(lim.credit_quota_per_pool) : '0';
  $('mrlDlgNote').value = lim.note || '';
  $('mrlDlgChain').value = (lim.chain || []).join('\n');
  $('mrlDlgAccOverrides').value = (lim.account_overrides || []).map(o => String(o.uid || '') + '=' + String(o.token_quota || 0)).join('\n');
  syncMrlDlgLinked();
  renderMrlDraftPreview();
  $('mrlVeil').classList.add('on');
}

/* 全满选 429 = 不用备用模型：备用来源和手动链一起置灰，和后端 hold 语义一致。
   6004 顺序仍保留：它决定“单个号被限流时先换号还是先换模型”，不是全满动作。 */
function syncMrlDlgLinked() {
  const chainMode = $('mrlDlgChainMode');
  const chain = $('mrlDlgChain');
  const hold = $('mrlDlgOnHit').value === 'hold';
  const modeField = $('mrlDlgChainModeField');
  const chainField = $('mrlDlgChainField');
  if (hold) {
    if (!chain.disabled) {
      chain.dataset.holdValue = chain.value;
      chain.value = '';
    }
    chain.disabled = true;
    chain.placeholder = '已选 429，不使用备用模型';
    chainMode.disabled = true;
    if (modeField) modeField.classList.add('is-disabled');
    if (chainField) chainField.classList.add('is-disabled');
    const mf = $('mrlDlgOrderModelFirst');
    if (mf) {
      mf.disabled = true;
      if ($('mrlDlgOrder').value === 'model_first') {
        $('mrlDlgOrder').dataset.holdValue = 'model_first';
        $('mrlDlgOrder').value = 'account_first';
      }
    }
    $('mrlDlgChainModeHint').textContent = '已选择直接返回 429，因此不使用备用模型。';
    $('mrlDlgChainHint').textContent = '已选 429，不使用备用模型。';
    $('mrlDlgOrderHint').textContent = '429 不使用备用模型，6004 只能先换号。';
    syncMrlSourceHint();
    return;
  }
  if (chain.disabled && chain.dataset.holdValue != null) {
    chain.value = chain.dataset.holdValue;
    delete chain.dataset.holdValue;
  }
  chain.disabled = false;
  chain.placeholder = '例如：deepseek-v4-flash, hy4flash-free';
  chainMode.disabled = false;
  const mf = $('mrlDlgOrderModelFirst');
  if (mf) {
    mf.disabled = false;
    if ($('mrlDlgOrder').dataset.holdValue) {
      $('mrlDlgOrder').value = $('mrlDlgOrder').dataset.holdValue;
      delete $('mrlDlgOrder').dataset.holdValue;
    }
  }
  if (modeField) modeField.classList.remove('is-disabled');
  if (chainField) chainField.classList.remove('is-disabled');
  $('mrlDlgOrderHint').textContent = '仅上游 6004 生效；本地配额到顶直接跳过该号。';
  if (!chainMode.value || chainMode.value === 'off') chainMode.value = 'fallback';
  syncMrlSourceHint();
  syncMrlChainModeHint();
  syncMrlChainHint();
}

function syncMrlSourceHint() {
  const hint = $('mrlDlgSourceHint');
  if (!hint) return;
  const source = $('mrlDlgSource').value;
  const pass = $('mrlDlgOnHit').value === 'passthrough';
  if (source !== 'manual') {
    hint.textContent = '只统计，不跳过账号，也不返回本地 429。';
  } else if (pass) {
    hint.textContent = '放行：本地不跳过任何号，也不返回本地 429；右侧「全满动作」不生效。';
  } else {
    hint.textContent = '启用后，超额号在选号前被跳过；所有号都满了，再执行右侧「当所有账号都不可用时」的动作。';
  }
}

function syncMrlChainModeHint() {
  const hint = $('mrlDlgChainModeHint');
  if (!hint) return;
  const mode = $('mrlDlgChainMode').value;
  if (mode === 'fallback') {
    hint.textContent = '用 config.json 的 pool.model_fallback 路由表；本页不提供编辑，自定义顺序优先。';
  } else if (mode === 'zero') {
    hint.textContent = '自动按倍率挑：优先 0 倍率（免费）模型，自定义顺序优先。';
  } else if (mode === 'auto') {
    hint.textContent = '自动按倍率挑：优先免费，其次最便宜的付费模型；自定义顺序优先。';
  } else {
    hint.textContent = '不使用备用模型；全满或 6004 无链时直接 429。';
  }
}

function syncMrlChainHint() {
  const hint = $('mrlDlgChainHint');
  if (!hint) return;
  const chainEl = $('mrlDlgChain');
  if (chainEl.value.trim()) {
    hint.textContent = '当前生效：自定义顺序；上面的「备用模型来源」不生效。';
  } else {
    hint.textContent = '逗号或换行分隔；留空就按上面的「备用模型来源」自动匹配。';
  }
}

/* 本地草稿预览：不调后端，字段一改就更新；点「预览」时再用后端结果覆盖，
   这样用户不用先保存也能看到「保存后会怎样」。 */
function mrlRowOf(realm, model) {
  const rows = (mrlView && mrlView.rows) || [];
  return rows.find(r => String(r.realm || '') === String(realm || '') &&
    String(r.model || '').toLowerCase() === String(model || '').toLowerCase()) || null;
}

function mrlDraftPreview() {
  const f = readMrlForm();
  const row = mrlRowOf(f.realm, f.model);
  const routable = row ? Number(row.routable_accounts || 0) : 0;
  const accounts = row && Array.isArray(row.accounts) ? row.accounts : [];
  const tok = Math.max(0, Math.round(Number(f.token_quota_per_account || 0)));
  const inferred = tok <= 0;
  const pctIn = Math.min(100, Math.max(0, Math.round(Number(f.token_quota_pct || 0))));
  let base = inferred
    ? Number((row && row.quota && row.quota.token_per_account) || (f.realm === 'global' ? 100000000 : 200000000))
    : tok;
  const savedPct = Number((row && row.quota && row.quota.token_quota_pct) || 0);
  if (inferred && savedPct > 0) base = Math.round(base * 100 / savedPct);
  const per = pctIn > 0 ? Math.round(base * pctIn / 100) : base;
  const ovs = {};
  mrlAccountOverrides(f.account_overrides).forEach(o => { ovs[o.uid] = Number(o.token_quota || 0); });
  let poolQuota = 0;
  let overCount = 0;
  let excluded = 0;
  const hasOverrides = Object.keys(ovs).length > 0;
  accounts.forEach(a => {
    if (!a || !a.routable) return;
    const q = ovs[a.uid] > 0 ? ovs[a.uid] : per;
    if (ovs[a.uid] > 0) overCount++;
    if (hasOverrides) poolQuota += q;
    if (q > 0 && Number(a.tokens || 0) >= q) excluded++;
  });
  if (!hasOverrides) poolQuota = per * routable;
  if (!poolQuota) poolQuota = per * routable;
  const used = Number((row && row.pool && row.pool.used_tokens) || 0);
  const pct = poolQuota > 0 ? used / poolQuota * 100 : 0;
  const noFallback = f.on_hit === 'hold' || f.chain_mode === 'off';
  const chain = noFallback ? [] : String(f.chain || '').split(/[\n,，]+/).map(s => s.trim()).filter(Boolean);
  let chainSource = chain.length ? 'manual' : 'none';
  let steps = chain.map(m => ({ model: m }));
  if (!noFallback && !chain.length && f.chain_mode === 'fallback') {
    const key = f.realm + ':' + f.model;
    const target = (mrlFallback || {})[key] || (mrlFallback || {})[f.model];
    if (target) { steps = [{ model: target }]; chainSource = 'fallback'; }
  }
  if (!noFallback && !chain.length && (f.chain_mode === 'auto' || f.chain_mode === 'zero') && row &&
      Array.isArray(row.chain) && String(row.chain_source || '').startsWith('auto')) {
    steps = row.chain;
    chainSource = row.chain_source || 'auto';
  }
  let state = 'ok';
  if (routable > 0 && excluded >= routable) state = 'locked';
  else if (excluded > 0) state = 'partial';
  return {
    realm: f.realm, model: f.model, limit: {
      source: f.source, on_hit: f.on_hit, chain_mode: f.chain_mode,
      limit_order: f.limit_order, window_sec: Number(f.window_sec || 0),
      token_quota_per_account: tok, token_quota_pct: pctIn,
      account_overrides: Object.keys(ovs).map(uid => ({ uid: uid, token_quota: ovs[uid] })),
    },
    quota: { token_per_account: per, token_quota_pct: pctIn, inferred: inferred, window_sec: Number(f.window_sec || 0) },
    pool: { quota_tokens: poolQuota, used_tokens: used, pct: pct },
    routable_accounts: routable, limited_accounts: excluded, limit_state: state, limit_order: f.limit_order || 'account_first',
    chain: steps, chain_source: chainSource, degrading: false, _overCount: overCount,
  };
}

function renderMrlDraftPreview() {
  const box = $('mrlPreview');
  if (!box) return;
  renderMrlPreview(mrlDraftPreview());
}

function readMrlForm() {
  return {
    realm: $('mrlDlgRealm').value,
    model: $('mrlDlgModel').value,
    source: $('mrlDlgSource').value,
    on_hit: $('mrlDlgOnHit').value,
    chain_mode: $('mrlDlgChainMode').value,
    limit_order: $('mrlDlgOrder').value,
    account_overrides: $('mrlDlgAccOverrides').value,
    window_sec: $('mrlDlgWindow').value,
    token_quota_per_account: $('mrlDlgTok').value,
    token_quota_pct: $('mrlDlgTokPct').value,
    credit_quota_per_account: $('mrlDlgCreditAcc').value,
    credit_quota_per_pool: $('mrlDlgCreditPool').value,
    note: $('mrlDlgNote').value,
    chain: $('mrlDlgChain').value,
  };
}

async function saveMrlLimit() {
  const body = policyPayload(readMrlForm());
  if (!body.realm) { toast('先选域', 'err'); return; }
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'upsert', limit: body }) });
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
    return;
  }
  $('mrlVeil').classList.remove('on');
  toast('已保存 ' + (body.model || body.realm + ' 整域') + ' 的限流设置', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
}

/* 恢复默认：把整份策略打回「跟随上游」（后端 op=reset）。
   动的是全部手动覆盖与手动降级链，所以先问一句——问不出来就别动。 */
async function resetMrlPolicy() {
  if (!confirm('恢复默认策略？所有手动限流覆盖与手动降级链都会被清空，回到「跟随上游」。此操作不可撤销。')) return;
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'reset' }) });
  } catch (e) {
    toast('恢复默认失败：' + e.message, 'err');
    return;
  }
  toast('已恢复默认策略', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
}

async function deleteMrlLimit() {
  const body = policyPayload(readMrlForm());
  if (!body.realm) { toast('先选域', 'err'); return; }
  if (!confirm('删除 ' + (body.model || body.realm + ' 整域') + ' 这一层的覆盖？删掉后回落到上一层（域 / 全局默认）。')) return;
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'delete', realm: body.realm, model: body.model }) });
  } catch (e) {
    toast('删除失败：' + e.message, 'err');
    return;
  }
  $('mrlVeil').classList.remove('on');
  toast('已删除覆盖', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
}

function renderMrlPreview(p) {
  const pv = p || {};
  const lim = pv.limit || {};
  const q = pv.quota || {};
  const pool = pv.pool || {};
  const globalObserve = !!((mrlView && mrlView.policy && mrlView.policy.only_observe));
  const observe = globalObserve || lim.source !== 'manual';
  const routable = Number(pv.routable_accounts || 0);
  const overCount = Number(pv._overCount != null ? pv._overCount : (lim.account_overrides || []).length);
  const per = Number(q.token_per_account || 0);
  const poolQuota = Number(pool.quota_tokens || 0);
  const used = Number(pool.used_tokens || 0);
  const pct = Number(pool.pct || 0);
  const held = lim.on_hit === 'hold';
  const pass = lim.on_hit === 'passthrough';
  const chainSteps = !held && Array.isArray(pv.chain) ? pv.chain.filter(Boolean) : [];
  const orderText = pv.limit_order === 'model_first' ? '先换模型（保持账号）' : '先换号（保持模型）';
  let whenFull;
  if (lim.on_hit === 'hold') whenFull = '直接返回 429';
  else if (lim.on_hit === 'passthrough') whenFull = '放行，不处理';
  else whenFull = chainSteps.length ? '换备用模型' : '没有备用模型，直接返回 429';
  const winSec = Number(q.window_sec || lim.window_sec || 0);
  const period = winSec === 86400 ? '24 小时' : mrlWindowLabel(winSec);
  const quotaPct = Math.round(Number(q.token_quota_pct || 0));
  const perText = '<b>' + esc(formatTokenCount(per)) + '</b> token' +
    (q.inferred
      ? (quotaPct > 0 ? '（上游 ' + String(quotaPct) + '%）' : '（按上游推算）')
      : (quotaPct > 0 ? '（×' + String(quotaPct) + '%）' : ''));
  const quotaLine = overCount
    ? '单号按各自配额合计，本模型号池 <b>' + esc(formatTokenCount(poolQuota)) + '</b>；' +
      String(routable) + ' 个可用号；本周期已用 <b>' + esc(formatTokenCount(used)) + '</b>（' + pct.toFixed(1) + '%）。'
    : '单号 <b>' + perText + '</b> × <b>' + String(routable) + '</b> 个可用号 = 本模型号池 <b>' +
      esc(formatTokenCount(poolQuota)) + '</b>；本周期已用 <b>' + esc(formatTokenCount(used)) + '</b>（' + pct.toFixed(1) + '%）。';
  const localLine = observe
    ? '只统计，不跳过账号，也不触发本地 429。'
    : pass
      ? '放行，不跳过账号，也不触发本地 429；请求按原选号逻辑继续，由上游自行判断。'
      : '单号用到 <b>' + perText + '</b> 后自动跳过；全部 <b>' + String(routable) +
        '</b> 个号都不可用时，<b>' + esc(whenFull) + '</b>。';
  const chainLine = held
    ? '<span class="tag mute">不使用（429 不使用备用模型）</span>'
    : chainSteps.length
      ? chainHtml(chainSteps, pv.chain_source)
      : '<span class="tag mute">无（直接 429）</span>';
  const chainModeLabel = held ? '不使用（429）' : mrlChainModeLabel(lim.chain_mode || 'fallback');
  const sixLine = esc(orderText) + '；备用来源：' + esc(chainModeLabel) + '；备用链：' + chainLine +
    (!held && pv.limit_order === 'model_first' && chainSteps.length ? '；链走完回原模型换下一个号' : '');
  $('mrlPreview').innerHTML =
    '<div class="ml-pv-hd">保存后会怎样 ' + mrlAvailabilityTag(pv, observe) +
      (pv.degrading ? ' <span class="tag mute">会降级</span>' : '') + '</div>' +
    '<div class="ml-pv-box">' +
      '<div class="ml-pv-line"><b>额度核算：</b>' + quotaLine + '</div>' +
      '<div class="ml-pv-line"><b>限流模式：</b>' + localLine + '</div>' +
      '<div class="ml-pv-line"><b>切换与兜底：</b>' + sixLine + '</div></div>' +
    '<ul class="ml-pv-list">' +
      '<li><b>适用：</b>' + esc(String(pv.realm || '') + (pv.model ? ' · ' + pv.model : ' · 全部模型')) + '</li>' +
      '<li><b>单号独立配额：</b>' + (overCount ? String(overCount) + ' 个号有单独上限' : '未填') + '</li>' +
      '<li><b>统计周期：</b>' + esc(period) + '</li>' +
      (held ? '<li><b>429 行为：</b>不调用上游，直接返回限流错误，并带预计恢复时间。</li>' : '') +
      '<li><b>上游模型限流时：</b>' + esc(orderText) + '</li>' +
    '</ul>';
}

async function previewMrlLimit() {
  const body = policyPayload(readMrlForm());
  if (!body.realm || !body.model) { toast('预览需要域 + 模型', 'err'); return; }
  const box = $('mrlPreview');
  box.innerHTML = '<div class="hint">推算中…</div>';
  let d;
  try {
    d = await api('model_limits/preview', { method: 'POST', body: JSON.stringify({ realm: body.realm, model: body.model, limit: body }) });
  } catch (e) {
    box.innerHTML = '<div class="hint">预览失败：' + esc(e.message) + '</div>';
    return;
  }
  renderMrlPreview(d.preview || {});
}

/* 导出：Blob + a.download，文件名带时间戳（同一分钟导出两次也不打架）。 */
function mrlStamp() {
  const d = new Date();
  const p = n => String(n).padStart(2, '0');
  return String(d.getFullYear()) + p(d.getMonth() + 1) + p(d.getDate()) + '-' +
    p(d.getHours()) + p(d.getMinutes()) + p(d.getSeconds());
}

function mrlDownload(name, text, type) {
  const blob = new Blob([text], { type: type });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 2000);
}

async function mrlExport(format) {
  let d;
  try {
    d = await api('model_limits/export', { method: 'POST', body: JSON.stringify({ format: format }) });
  } catch (e) {
    toast('导出失败：' + e.message, 'err');
    return;
  }
  const stamp = mrlStamp();
  if (format === 'markdown') {
    mrlDownload('model_limits_' + stamp + '.md', String(d.markdown || ''), 'text/markdown;charset=utf-8');
    toast('已导出 Markdown', 'ok');
    return;
  }
  mrlDownload('model_limits_' + stamp + '.json', JSON.stringify(d.bundle || {}, null, 2), 'application/json');
  toast('已导出 JSON', 'ok');
}

/* ── 事件绑定 ─────────────────────────────────────────────────────── */
$('btnMrlRefresh').addEventListener('click', () => loadModelLimits(false));
$('btnMrlNew').addEventListener('click', () => openMrlDlg(null));
$('btnMrlExportJson').addEventListener('click', () => mrlExport('bundle'));
$('btnMrlExportMd').addEventListener('click', () => mrlExport('markdown'));
$('btnMrlReset').addEventListener('click', resetMrlPolicy);
$('btnMrlCancel').addEventListener('click', () => $('mrlVeil').classList.remove('on'));
$('btnMrlSave').addEventListener('click', saveMrlLimit);
$('btnMrlDelete').addEventListener('click', deleteMrlLimit);
$('btnMrlPreview').addEventListener('click', previewMrlLimit);

$('mrlMode').addEventListener('click', async e => {
  const btn = e.target.closest('button[data-mode]');
  if (!btn) return;
  const observe = btn.dataset.mode === 'observe';
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'mode', observe: observe }) });
  } catch (err) {
    toast('切换全局模式失败：' + err.message, 'err');
    return;
  }
  toast(observe ? '已切到「仅观察」：本地不拦、不改道' : '已切到「生效」：手动限流开始工作', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
});

/* 填成固定值：把当前比例算成一个 token 数；之后不再跟随上游变化。 */
$('mrlDlgTok90').addEventListener('click', () => {
  const realm = $('mrlDlgRealm').value;
  const model = $('mrlDlgModel').value;
  const row = mrlRowOf(realm, model);
  let base = realm === 'global' ? 100000000 : 200000000;
  let savedPct = 0;
  if (row && row.quota && row.quota.inferred && Number(row.quota.token_per_account) > 0) {
    base = Number(row.quota.token_per_account);
    savedPct = Number(row.quota.token_quota_pct || 0);
    if (savedPct > 0) base = Math.round(base * 100 / savedPct);
  }
  const typed = Math.max(0, Math.round(Number($('mrlDlgTok').value || 0)));
  if (typed > 0) base = typed;
  const pct = Math.round(Number($('mrlDlgTokPct').value || 0));
  if (pct <= 0 || pct > 100) {
    toast('先在右侧填 1-100 的比例', 'err');
    return;
  }
  $('mrlDlgTok').value = String(Math.round(base * pct / 100));
  $('mrlDlgTokPct').value = '0';
  renderMrlDraftPreview();
});

['mrlDlgOnHit', 'mrlDlgChainMode', 'mrlDlgSource'].forEach(id => {
  const el = $(id);
  if (!el) return;
  const refresh = () => {
    syncMrlDlgLinked();
    renderMrlDraftPreview();
  };
  el.addEventListener('change', refresh);
  el.addEventListener('input', refresh);
});
['mrlDlgRealm', 'mrlDlgModel', 'mrlDlgOrder', 'mrlDlgWindow',
  'mrlDlgTok', 'mrlDlgTokPct', 'mrlDlgCreditAcc', 'mrlDlgCreditPool', 'mrlDlgNote',
  'mrlDlgChain', 'mrlDlgAccOverrides'].forEach(id => {
  const el = $(id);
  if (el) {
    el.addEventListener('input', () => {
      if (id === 'mrlDlgChain') syncMrlChainHint();
      renderMrlDraftPreview();
    });
    el.addEventListener('change', renderMrlDraftPreview);
  }
});

$('mrlEventBody').addEventListener('click', e => {
  const btn = e.target.closest('button[data-mrl-suggest]');
  if (btn) applyMrlSuggestion(btn);
});

$('mrlPreset').addEventListener('change', async e => {
  const id = String(e.target.value || '');
  if (!id) return;
  const opt = e.target.options[e.target.selectedIndex];
  const label = opt ? String(opt.textContent || id) : id;
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'preset', id: id }) });
  } catch (err) {
    toast('切换预设失败：' + err.message, 'err');
    return;
  }
  toast('已切到预设「' + label + '」', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
});

$('mrlOrder').addEventListener('change', async e => {
  const order = String(e.target.value || 'account_first');
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'order', realm: '', model: '', limit_order: order }) });
  } catch (err) {
    toast('切换模型限流后的顺序失败：' + err.message, 'err');
    return;
  }
  toast(order === 'model_first' ? '默认已改为先换模型' : '默认已改为先换号', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
});

$('mrlRealm').addEventListener('change', e => {
  mrlRealm = String(e.target.value || 'all');
  renderMrlRows();
});

$('mrlQ').addEventListener('input', e => {
  mrlQ = String(e.target.value || '');
  renderMrlRows();
});

$('mrlTight').addEventListener('change', e => {
  mrlTightOnly = !!e.target.checked;
  $('mrlTightLbl').classList.toggle('on', mrlTightOnly);
  renderMrlRows();
});

$('mrlManual').addEventListener('change', e => {
  mrlManualOnly = !!e.target.checked;
  $('mrlManualLbl').classList.toggle('on', mrlManualOnly);
  renderMrlRows();
});

/* 表格里的点击：先认按钮（设限 / 展开全部），再认整行（展开明细）。 */
$('mrlBody').addEventListener('click', e => {
  const act = e.target.closest('button[data-act]');
  if (act) {
    const tr = act.closest('tr[data-key]');
    if (!tr) return;
    const row = mrlRows.find(r => mrlKey(r) === tr.dataset.key);
    if (row) openMrlDlg(row);
    return;
  }
  const accBtn = e.target.closest('button[data-acc]');
  if (accBtn) {
    const det = accBtn.closest('tr.ml-det');
    if (!det) return;
    const key = det.dataset.det;
    if (accBtn.dataset.acc === 'more') mrlShowAll.add(key); else mrlShowAll.delete(key);
    renderMrlRows();
    return;
  }
  const tr = e.target.closest('tr[data-key]');
  if (!tr) return;
  const key = tr.dataset.key;
  if (mrlExpanded.has(key)) { mrlExpanded.delete(key); mrlShowAll.delete(key); } else { mrlExpanded.add(key); }
  renderMrlRows();
});
// <<< modellimits-app

/* ── 主动额度扫描 ─────────────────────────────────────────────────── */
// 视图只读快照 + 一个手动触发按钮。扫描本身在后台跑，前端轮询即可看进度：
// 手动触发回 202 后立刻返回，running=true 期间每 3 秒刷一次，结束就停。
let qsTimer = null;
let qsRows = [];

// 状态取自后端 last_result（Result* 常量），不是前端猜的：
// 注意 last_kind 是上游原始 code/原因摘要，成功时是空串——读它会恒显「未知」（issue #342）。
//   ok=可用 / quota=额度满 / busy=上游繁忙(不算满) / transient=网络抖动 / denied=凭据失效
const QS_KINDS = {
  ok: ['<span class="tag ok">可用</span>', ''],
  quota: ['<span class="tag bad">额度满</span>', '等重置窗口'],
  busy: ['<span class="tag">上游繁忙</span>', '不算额度满'],
  transient: ['<span class="tag">抖动</span>', '下次重试'],
  denied: ['<span class="tag bad">凭据失效</span>', '该号需重新登录'],
};

function qsState(row) {
  if (!row.last_try) return ['<span class="tag">未扫过</span>', ''];
  return QS_KINDS[row.last_result] || ['<span class="tag">未知</span>', ''];
}

function renderQuotaScan(d) {
  qsRows = d.rows || [];
  const en = !!d.enabled;
  const note = $('qsNote');
  if (note) {
    if (!en) note.textContent = '未启用（配置 pool.quota_scan_enabled）';
    else if (d.running) note.textContent = '扫描中…';
    else if (d.last_run) note.textContent = '上次手动扫描：' + ago(d.last_run) + '，发出 ' + (d.last_sent || 0) + ' 条';
    else note.textContent = '周期 ' + (d.interval || 0) + ' 分钟 / 每轮 ' + (d.batch || 0) + ' 条';
  }
  const btn = $('btnQuotaScan');
  if (btn) {
    btn.disabled = !en || !!d.running;
    btn.textContent = d.running ? '扫描中…' : '立即扫描一次';
  }
  const st = $('qsStats');
  if (st) {
    const total = qsRows.length;
    const ok = qsRows.filter(r => r.last_result === 'ok').length;
    const blocked = qsRows.filter(r => r.last_result === 'quota').length;
    st.innerHTML =
      '<div class="st"><span class="k">配额线</span><b>' + total + '</b></div>' +
      '<div class="st"><span class="k">可用</span><b>' + ok + '</b></div>' +
      '<div class="st"><span class="k">已满</span><b>' + blocked + '</b></div>';
  }
  const q = (($('qsQ') || {}).value || '').trim().toLowerCase();
  const rows = !q ? qsRows : qsRows.filter(r =>
    String(r.uid || '').toLowerCase().includes(q) || String(r.model || '').toLowerCase().includes(q));
  const tb = $('qsBody');
  if (!tb) return;
  if (!rows.length) {
    tb.innerHTML = '<tr><td colspan="9" class="hint">' +
      (en ? '还没有扫描记录——点右上角「立即扫描一次」，或等下一个周期。' : '功能未启用。') + '</td></tr>';
    return;
  }
  tb.innerHTML = rows.map(r => {
    const [tag, why] = qsState(r);
    return '<tr>' +
      '<td><code>' + remarkNameWithUID(r.uid, esc(String(r.uid || '').slice(0, 12))) + '</code></td>' +
      '<td>' + esc(r.model || '') + '</td>' +
      '<td>' + esc(r.realm || '—') + '</td>' +
      '<td>' + tag + '</td>' +
      '<td>' + ago(r.last_try) + '</td>' +
      '<td>' + ago(r.last_ok) + '</td>' +
      '<td>' + (r.next_due ? ago(r.next_due).replace('前', '后') : '—') + '</td>' +
      '<td>' + (r.fails || 0) + '</td>' +
      '<td class="hint">' + esc(why || r.last_result || '') + '</td>' +
    '</tr>';
  }).join('');
}

async function loadQuotaScan() {
  try {
    const d = await api('quotascan');
    renderQuotaScan(d);
    // 只在扫描中才继续轮询：扫描一次要几十秒，无限轮询只是白耗请求。
    if (d.running) {
      clearTimeout(qsTimer);
      qsTimer = setTimeout(loadQuotaScan, 3000);
    }
  } catch (e) {
    const note = $('qsNote');
    if (note) note.textContent = '读取失败：' + (e.message || e);
  }
}

async function runQuotaScan() {
  const btn = $('btnQuotaScan');
  if (btn) { btn.disabled = true; btn.textContent = '启动中…'; }
  try {
    await api('quotascan/run', { method: 'POST' });
    await loadQuotaScan();
  } catch (e) {
    // 409 = 已在跑（多标签/双击），刷新一次让按钮回到正确状态即可，不当错误报。
    if (e.status === 409) { await loadQuotaScan(); return; }
    const note = $('qsNote');
    if (note) note.textContent = '触发失败：' + (e.message || e);
    if (btn) { btn.disabled = false; btn.textContent = '立即扫描一次'; }
  }
}

/* 一键解除 11140 风控连坐暂停（域级）。后端幂等：本来没暂停就回空 map。 */
async function releaseRestriction() {
  const btn = $('btnRestrictRelease'), note = $('restrictNote');
  if (btn) btn.disabled = true;
  try {
    const r = await api('restriction/release', { method: 'POST' });
    const rel = r.released || {};
    const names = { cn: '国内版', global: '国际版' };
    const realms = Object.keys(rel);
    if (note) note.textContent = realms.length
      ? '已解除：' + realms.map(k => (names[k] || k) + '（原剩余 ' + rel[k] + '）').join('、')
      : '当前没有域处于暂停';
  } catch (e) {
    if (note) note.textContent = '解除失败：' + (e.message || e);
  } finally {
    if (btn) btn.disabled = false;
  }
}

/* 事件绑定放在本块末尾：前端测试会按函数边界切片跑 node 校验，
   绑定写在别人切片里会引用到尚未定义的函数（实测 packages 用例 ReferenceError）。 */
if ($('btnRestrictRelease')) $('btnRestrictRelease').onclick = releaseRestriction;
if ($('btnQuotaScan')) $('btnQuotaScan').onclick = runQuotaScan;
if ($('qsQ')) $('qsQ').oninput = () => renderQuotaScan({ rows: qsRows, enabled: true });

/* ── 客户端接入 ───────────────────────────────────────────────────── */
/* 只向服务端要「路径 + 片段」，不写盘：面板可能在容器里，碰不到客户端机器。
   密钥由服务端从当前生效配置里取，这里不落 localStorage、不进 URL。 */
let acClients = [];

async function loadAgentConfig() {
  const note = $('acNote');
  try {
    if (!acClients.length) {
      const d = await api('agent_config');
      acClients = d.clients || [];
      const sel = $('acClient');
      if (sel && !sel.options.length) {
        sel.innerHTML = acClients.map(c =>
          '<option value="' + esc(c.id) + '">' + esc(c.label) + '（' + esc(c.protocol) + '）</option>'
        ).join('');
      }
    }
    await genAgentConfig();
  } catch (e) {
    if (note) note.textContent = '读取失败：' + (e.message || e);
  }
}

async function genAgentConfig() {
  const note = $('acNote');
  const sel = $('acClient');
  const client = sel ? sel.value : '';
  if (!client) return;
  let q = 'client=' + encodeURIComponent(client);
  const base = $('acBase') ? $('acBase').value.trim() : '';
  const model = $('acModel') ? $('acModel').value.trim() : '';
  if (base) q += '&base_url=' + encodeURIComponent(base);
  if (model) q += '&model=' + encodeURIComponent(model);
  // OpenCode 2.x 的自定义 provider 只能在 models 段列模型，不给就是空 provider（issue #417）。
  if (client === 'opencode') {
    if (!mdAll.length) { try { const md = await api('models'); mdAll = md.models || []; } catch (e) { /* 拿不到就只列默认模型 */ } }
    if (mdAll.length) q += '&models=' + encodeURIComponent(mdAll.map(m => m.id).filter(Boolean).join(','));
  }
  if (note) note.textContent = '生成中…';
  try {
    const d = await api('agent_config?' + q);
    renderAgentConfig(d.result);
    if (note) note.textContent = '';
  } catch (e) {
    if (note) note.textContent = '生成失败：' + (e.message || e);
  }
}

function renderAgentConfig(res) {
  const out = $('acOut');
  if (!out) return;
  if (!res) { out.innerHTML = ''; return; }
  const files = (res.files || []).map((f, i) =>
    '<div class="box"><header><h3>' + esc(f.path) + '</h3>' +
    '<span class="note">' + esc(f.format) + ' · ' + esc(f.mode === 'merge' ? '并入现有文件' : f.mode) + '</span>' +
    '<span class="grow"></span>' +
    '<button type="button" class="xs" data-ac-copy="' + i + '">复制</button></header>' +
    '<div class="pad"><pre class="ac-pre" id="acPre' + i + '">' + esc(f.content) + '</pre></div></div>'
  ).join('');
  const notes = (res.notes || []).map(n => '<li>' + esc(n) + '</li>').join('');
  out.innerHTML =
    '<div class="box"><header><h3>连接信息</h3><span class="grow"></span>' +
    '<span class="note">' + esc(res.label || res.client) + '</span></header>' +
    '<div class="pad">' +
    '<div class="grid2">' +
    '<label class="fld"><span class="lb">根地址（不带 /v1）</span>' +
    '<input readonly value="' + esc(res.root_url) + '"></label>' +
    '<label class="fld"><span class="lb">OpenAI 兼容地址</span>' +
    '<input readonly value="' + esc(res.base_url) + '"></label>' +
    '</div>' +
    (res.key_included ? '' : '<div class="hint">网关未启用鉴权，片段里的密钥是占位符，可原样保留。</div>') +
    (notes ? '<ul class="hint">' + notes + '</ul>' : '') +
    '</div></div>' + files;
  out.querySelectorAll('[data-ac-copy]').forEach(btn => {
    btn.onclick = () => copyAgentFile(btn.dataset.acCopy);
  });
}

async function copyAgentFile(i) {
  const pre = $('acPre' + i);
  if (!pre) return;
  try {
    await navigator.clipboard.writeText(pre.textContent);
    toast('已复制');
  } catch (e) {
    toast('复制失败：' + (e.message || e), 'bad');
  }
}

if ($('btnAcGen')) $('btnAcGen').onclick = () => genAgentConfig();
if ($('acClient')) $('acClient').onchange = () => genAgentConfig();
pkBindRealm();
pkBindExpiry();
