package panel

// 省积分模式前端（顶栏 chip + 配置表单字段 + 清空占用）测试：
// 1) chip 关闭/开启/满占用文案与 on/full 类；点击 POST session_saving、成功 toast、overview 刷新跟随；
// 2) 失败 toast + 恢复按钮；3) 清空占用按钮 confirm/POST/成功与失败；
// 4) 配置表单 6 个字段映射/收集；5) index.html 控件与提示文案。

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestSavingModeFrontendChip(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; saving mode frontend test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf("let overviewSig = ''");
const end = src.indexOf('/* summarizeRealmCredits');
if (start < 0 || end < 0 || end <= start) throw new Error('overview slice not found');

function mkClassList() {
  const on = {};
  return {
    add: k => { on[k] = true; },
    remove: k => { delete on[k]; },
    contains: k => !!on[k],
    toggle: (k, v) => { if (v === undefined) { if (on[k]) delete on[k]; else on[k] = true; } else if (v) on[k] = true; else delete on[k]; },
  };
}
const chip = { textContent: '', title: '', disabled: false, classList: mkClassList(), onclick: null };
const resetBtn = { disabled: false, onclick: null };
let confirmResult = true;
const confirmMsgs = [];
const inert = new Proxy(function () {}, {
  get(t, k) { if (k === Symbol.toPrimitive) return () => ''; return inert; },
  set() { return true; }, apply() { return inert; }, construct() { return inert; }, has() { return true; },
});
const calls = { api: [], toast: [] };
const baseOverview = {
  total: 3, healthy: 2, cooling: 0, disabled: 0, paused: 0, sticky_sessions: 0,
  redis_mode: 'memory', in_flight_full: 0, uptime_sec: 60, version: 'v-test',
  accounts: [], model_locks: [], weights: {}, rescue_today: {}, update: {},
  saving_mode: false, saving_occupied: 0, saving_total: 3,
};
let currentOverview = Object.assign({}, baseOverview);
let failToggle = false;
let failReset = false;
const ctx = {
  Math, Object, Array, JSON, Number, String, Console: console, console,
  overviewData: null, weightMap: {}, proxyData: null, view: 'accounts',
  $: id => id === 'btnSavingMode' ? chip : (id === 'btnSavingReset' ? resetBtn : inert),
  confirm: msg => { confirmMsgs.push(msg); return confirmResult; },
  api: async (path, opts) => {
    calls.api.push({ path, method: (opts && opts.method) || 'GET', body: (opts && opts.body) || '' });
    if (path === 'overview') return JSON.parse(JSON.stringify(currentOverview));
    if (path === 'session_saving_reset') {
      if (failReset) throw new Error('reset failed');
      currentOverview = Object.assign({}, currentOverview, { saving_occupied: 0 });
      return { ok: true, cleared: 4 };
    }
    if (path === 'session_saving') {
      if (failToggle) throw new Error('denied');
      const enabled = JSON.parse(opts.body).enabled;
      currentOverview = Object.assign({}, currentOverview, {
        saving_mode: enabled,
        saving_occupied: enabled ? 1 : 0,
        saving_total: 3,
      });
      return { ok: true, saving_mode: enabled };
    }
    throw new Error('unexpected api ' + path);
  },
  toast: (msg, cls) => calls.toast.push({ msg, cls }),
  summarizeRealmCredits: () => ({ total: { rem: 0, exp7: 0, earliestDays: 0 }, cn: {}, global: {} }),
  formatRealmCreditVal: () => '0',
  renderRealmCreditTile: () => {},
  renderExpirySnapshot: () => {},
  renderAccounts: () => {},
  renderModelLocks: () => {},
};
vm.createContext(ctx);
vm.runInContext("'use strict';\nlet overviewData = null, weightMap = {}, proxyData = null, view = 'accounts';\n" +
  src.slice(start, end) +
  '\nthis.loadOverview=loadOverview; this.renderSavingChip=renderSavingChip; this.getOverview=()=>overviewData;',
  ctx);

(async () => {
  // ① 关闭态：文案「省积分模式 · 关」+ 无 on 类。
  await ctx.loadOverview(true);
  const offOk = chip.textContent === '省积分模式 · 关' && !chip.classList.contains('on') &&
    chip.title.includes('已关闭') && chip.title.includes('保存即生效');
  // ④ overview 刷新带开启字段 → chip 跟随 occupied/total + on 类。
  currentOverview = Object.assign({}, currentOverview, { saving_mode: true, saving_occupied: 1, saving_total: 3 });
  await ctx.loadOverview(true);
  const onOk = chip.textContent === '省积分模式 · 1/3' && chip.classList.contains('on') &&
    !chip.classList.contains('full') &&
    chip.title.includes('已开启') && chip.title.includes('每账号同一时刻仅服务一个会话') &&
    chip.title.includes('自动释放') && chip.title.includes('清空会话占用');
  // 满占用（3/3）→ 「（满）」+ full 类。
  currentOverview = Object.assign({}, currentOverview, { saving_occupied: 3, saving_total: 3 });
  await ctx.loadOverview(true);
  const fullOk = chip.textContent === '省积分模式 · 3/3（满）' && chip.classList.contains('on') &&
    chip.classList.contains('full');
  // overview 再变（占用 2/5，非满）→ chip 跟随且移除 full。
  currentOverview = Object.assign({}, currentOverview, { saving_occupied: 2, saving_total: 5 });
  await ctx.loadOverview(true);
  const followOk = chip.textContent === '省积分模式 · 2/5' && chip.classList.contains('on') &&
    !chip.classList.contains('full');

  // ③ 点击关闭：POST {"enabled":false}，成功 toast、chip 回关闭。
  calls.api.length = 0; calls.toast.length = 0;
  assert.strictEqual(typeof chip.onclick, 'function', 'chip onclick 未绑定');
  await chip.onclick();
  const closeCall = calls.api.find(x => x.path === 'session_saving');
  const closeOk = !!closeCall && closeCall.body === JSON.stringify({ enabled: false }) &&
    calls.api.some(x => x.path === 'overview') &&
    calls.toast.length > 0 && calls.toast[0].cls === 'ok' &&
    calls.toast[0].msg.includes('省积分模式已关闭') &&
    chip.textContent === '省积分模式 · 关' && !chip.classList.contains('on') &&
    ctx.getOverview().saving_mode === false;
  // 点击开启：POST {"enabled":true}，成功后 1/3 + on 类 + toast。
  calls.api.length = 0; calls.toast.length = 0;
  await chip.onclick();
  const openCall = calls.api.find(x => x.path === 'session_saving');
  const openOk = !!openCall && openCall.body === JSON.stringify({ enabled: true }) &&
    calls.api.some(x => x.path === 'overview') &&
    calls.toast.length > 0 && calls.toast[0].cls === 'ok' &&
    calls.toast[0].msg.includes('省积分模式已开启') &&
    chip.textContent === '省积分模式 · 1/3' && chip.classList.contains('on') &&
    ctx.getOverview().saving_mode === true;

  // ③ 失败：toast err，按钮恢复/状态保持。
  calls.api.length = 0; calls.toast.length = 0;
  failToggle = true;
  await chip.onclick();
  const failOk = calls.toast.length > 0 && calls.toast[calls.toast.length - 1].cls === 'err' &&
    calls.toast[calls.toast.length - 1].msg.includes('切换省积分模式失败') &&
    calls.toast[calls.toast.length - 1].msg.includes('denied') &&
    chip.disabled === false && chip.textContent === '省积分模式 · 1/3' && chip.classList.contains('on') &&
    !chip.classList.contains('full');

  // 清空会话占用：取消 confirm 不发请求。
  assert.strictEqual(typeof resetBtn.onclick, 'function', 'reset onclick 未绑定');
  confirmResult = false; calls.api.length = 0; calls.toast.length = 0;
  await resetBtn.onclick();
  const resetCancelOk = calls.api.length === 0 && calls.toast.length === 0 &&
    resetBtn.disabled === false && confirmMsgs.length === 1 &&
    confirmMsgs[0].includes('清空') && confirmMsgs[0].includes('前缀缓存');
  // 失败：toast err，按钮恢复。
  confirmResult = true; failReset = true; calls.api.length = 0; calls.toast.length = 0;
  await resetBtn.onclick();
  const resetCallFail = calls.api.find(x => x.path === 'session_saving_reset');
  const resetFailOk = !!resetCallFail && resetCallFail.method === 'POST' &&
    resetCallFail.body === '{}' && resetBtn.disabled === false &&
    calls.toast.length > 0 && calls.toast[calls.toast.length - 1].cls === 'err' &&
    calls.toast[calls.toast.length - 1].msg.includes('清空会话占用失败') &&
    calls.toast[calls.toast.length - 1].msg.includes('reset failed');
  // 成功：toast 含 cleared 数字、调用 loadOverview 刷新、按钮恢复、chip 跟随占用归零。
  currentOverview = Object.assign({}, currentOverview, { saving_mode: true, saving_occupied: 3, saving_total: 3 });
  await ctx.loadOverview(true);
  failReset = false; confirmResult = true; calls.api.length = 0; calls.toast.length = 0;
  await resetBtn.onclick();
  const resetCallOk = calls.api.find(x => x.path === 'session_saving_reset');
  const resetOk = !!resetCallOk && resetCallOk.method === 'POST' && resetCallOk.body === '{}' &&
    calls.api.some(x => x.path === 'overview') &&
    calls.toast.length > 0 && calls.toast[0].cls === 'ok' &&
    calls.toast[0].msg.includes('已清空会话占用（4 条）') &&
    resetBtn.disabled === false && chip.textContent === '省积分模式 · 0/3' &&
    !chip.classList.contains('full');

  process.stdout.write(JSON.stringify({ offOk, onOk, fullOk, followOk, closeOk, openOk, failOk,
    resetCancelOk, resetFailOk, resetOk }));
})().catch(e => { console.error(e); process.exit(1); });`
	f, err := os.CreateTemp(t.TempDir(), "saving-chip-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("saving chip node test failed: %v\n%s", err, out)
	}
	const want = `{"offOk":true,"onOk":true,"fullOk":true,"followOk":true,"closeOk":true,"openOk":true,"failOk":true,"resetCancelOk":true,"resetFailOk":true,"resetOk":true}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("saving chip=%s\nwant %s", strings.TrimSpace(string(out)), want)
	}
}

func TestSavingModeConfigFields(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; saving mode config test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const cs = src.indexOf('const CFG_MAP =');
const ce = src.indexOf('/* Go 时长字段即时校验');
if (cs < 0 || ce < 0 || ce <= cs) throw new Error('CFG_MAP slice not found');
const elements = {
  session_saving_mode: { type: 'checkbox', checked: true },
  session_saving_credit_floor: { type: 'number', value: '7' },
  session_saving_busy_policy: { type: 'select-one', value: 'error' },
  session_saving_wait_seconds: { type: 'number', value: '5' },
  session_saving_on_cooldown: { type: 'select-one', value: 'switch' },
  session_saving_idle_minutes: { type: 'number', value: '45' },
};
const form = { elements, querySelector: () => null };
const ctx = { $: id => id === 'cfgForm' ? form : null, String, Number, Object, Array, JSON };
vm.createContext(ctx);
vm.runInContext(src.slice(cs, ce) + '\nthis.collectConfig=collectConfig; this.CFG_MAP=CFG_MAP;', ctx);
const got = ctx.collectConfig();
const ss = got.session_sticky || {};
const wantMap = {
  session_saving_mode: 'saving_mode',
  session_saving_credit_floor: 'saving_credit_floor',
  session_saving_busy_policy: 'saving_busy_policy',
  session_saving_wait_seconds: 'saving_wait_seconds',
  session_saving_on_cooldown: 'saving_on_cooldown',
  session_saving_idle_minutes: 'saving_idle_minutes',
};
const mapOk = Object.keys(wantMap).every(k => Array.isArray(ctx.CFG_MAP[k]) &&
  ctx.CFG_MAP[k][0] === 'session_sticky' && ctx.CFG_MAP[k][1] === wantMap[k]);
const collectOk = ss.saving_mode === true && ss.saving_credit_floor === 7 &&
  ss.saving_busy_policy === 'error' && ss.saving_wait_seconds === 5 &&
  ss.saving_on_cooldown === 'switch' && ss.saving_idle_minutes === 45;
process.stdout.write(JSON.stringify({ mapOk, collectOk, ss }));`
	f, err := os.CreateTemp(t.TempDir(), "saving-cfg-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("saving config node test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `"mapOk":true`) || !strings.Contains(string(out), `"collectOk":true`) {
		t.Fatalf("saving config=%s", out)
	}
}

func TestSavingModeHTMLAndMapping(t *testing.T) {
	htmlRaw, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlRaw)
	for _, name := range []string{
		`name="session_saving_mode"`,
		`name="session_saving_busy_policy"`,
		`name="session_saving_wait_seconds"`,
		`name="session_saving_on_cooldown"`,
		`name="session_saving_credit_floor"`,
		`name="session_saving_idle_minutes"`,
		`id="btnSavingMode"`,
		`id="btnSavingReset"`,
	} {
		if !strings.Contains(html, name) {
			t.Errorf("index.html 缺少 %s", name)
		}
	}
	for _, want := range []string{
		"开启后每个账号同一时刻仅服务一个会话",
		"无空闲号",
		"429 软冷却",
		"等待空闲号（推荐）",
		"直接报错",
		"退化为共享号",
		"等待原号（推荐）",
		"立刻换号",
		"会话空闲释放（分钟）",
		"静置超过该分钟数即释放账号占用",
		"不影响关闭省积分模式时的缓存粘性 TTL",
		"清空会话占用",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html 省积分模式说明/选项缺少 %q", want)
		}
	}
	sub := strings.Index(html, `id="subMeta"`)
	chip := strings.Index(html, `id="btnSavingMode"`)
	gh := strings.Index(html, `id="btnGitHub"`)
	if sub < 0 || chip < 0 || gh < 0 || !(sub < chip && chip < gh) {
		t.Errorf("顶栏 chip 顺序不对: subMeta=%d btnSavingMode=%d btnGitHub=%d", sub, chip, gh)
	}

	appRaw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	app := string(appRaw)
	for _, want := range []string{
		`session_saving_mode: ['session_sticky', 'saving_mode']`,
		`session_saving_credit_floor: ['session_sticky', 'saving_credit_floor']`,
		`session_saving_busy_policy: ['session_sticky', 'saving_busy_policy']`,
		`session_saving_wait_seconds: ['session_sticky', 'saving_wait_seconds']`,
		`session_saving_on_cooldown: ['session_sticky', 'saving_on_cooldown']`,
		`session_saving_idle_minutes: ['session_sticky', 'saving_idle_minutes']`,
	} {
		if !strings.Contains(app, want) {
			t.Errorf("app.js CFG_MAP 缺少 %s", want)
		}
	}
	// 防止 onclick 绑定被误删：chip 点击必须接到 toggleSavingMode。
	if !strings.Contains(app, "$('btnSavingMode').onclick = toggleSavingMode") {
		t.Error("app.js 未把 #btnSavingMode 的 onclick 绑定到 toggleSavingMode")
	}
	if !strings.Contains(app, "$('btnSavingReset').onclick = resetSavingOccupancy") {
		t.Error("app.js 未把 #btnSavingReset 的 onclick 绑定到 resetSavingOccupancy")
	}
}
