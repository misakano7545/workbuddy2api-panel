package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestNavCollapseMarkupAndScopedCSS 钉住桌面侧栏收起入口与 CSS 作用域。
//
// 背景（2026-12-18）：主区被 228px 侧栏长期占着，需要一个按钮把侧栏收成 64px
// 图标栏。收起规则必须限定在 ≥761px，否则会和 ≤760px 的抽屉导航（#btnNav /
// .nav-scrim）互相打架；按钮必须带 aria-controls / aria-expanded，桌面收起后
// 还要靠它展开。导航项补 title，收起后只留图标时悬停可读名称。
func TestNavCollapseMarkupAndScopedCSS(t *testing.T) {
	raw, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)

	for _, want := range []string{
		`<nav class="nav" id="sideNav">`,
		`id="btnNavCollapse"`,
		`aria-controls="sideNav"`,
		`aria-expanded="true"`,
		`title="收起侧栏"`,
		`@media (min-width: 761px) {`,
		`.nav {`,
		`transition: width .15s ease;`,
		`html.nav-collapsed .nav { width: 64px; }`,
		`html.nav-animating .topbar {`,
		`html.nav-animating .main { background-image: none; }`,
		`.nav-collapse { display: none; }`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html 缺少 %q", want)
		}
	}
	// 性能优化回归：动画不能退回成过渡 grid-template-columns（每帧两条轨道 + 整页重排）。
	if strings.Contains(html, "transition: grid-template-columns") {
		t.Error("index.html 又用 transition: grid-template-columns 了（动画每帧重排整页，改回过渡 .nav 的 width）")
	}
	// 展开过渡期间 nav 宽度从 64→228，标签/分组标题/状态卡不能折行：
	// 一旦折行，.nav ul 的 scrollHeight 会在中间宽度突增，侧栏内部滚动条闪现。
	for _, sel := range []string{".nav a", ".nav .nav-sec", ".nav .sig", ".brand-version"} {
		rule, ok := cssRule(html, sel)
		if !ok {
			t.Errorf("index.html 找不到 %s 规则", sel)
			continue
		}
		if !strings.Contains(rule, "white-space: nowrap") || !strings.Contains(rule, "overflow: hidden") {
			t.Errorf("%s 必须 nowrap + overflow hidden，否则展开动画窄宽度时会折行撑高触发侧栏滚动条闪现: %s", sel, rule)
		}
	}
	if rule, ok := cssRule(html, ".nav ul"); !ok || !strings.Contains(rule, "overflow-x: hidden") {
		t.Errorf(".nav ul 需要 overflow-x: hidden，避免 nowrap 文本在过渡中撑出横向滚动条: %q", rule)
	}

	// 每个导航链接都要有 title：收起后链接文字 font-size:0 隐藏，只靠 title 提示。
	linkRe := regexp.MustCompile(`<a href="#[a-z]+" data-view="[a-z]+"[^>]*>`)
	links := linkRe.FindAllString(html, -1)
	if len(links) < 10 {
		t.Fatalf("导航链接数量异常：%d", len(links))
	}
	for _, a := range links {
		if !strings.Contains(a, `title="`) {
			t.Errorf("导航链接缺 title（收起图标栏后悬停无名称）：%s", a)
		}
	}
}

// TestThemeBootRestoresNavCollapsed 验证首屏预热脚本在样式表解析前恢复侧栏状态。
//
// 只靠 app.js 会在刷新时先按展开画一帧再收起（闪烁）；内联脚本被 CSP 拦截，
// 所以恢复逻辑挂在同源 theme.js 上。同时验证隐私模式下读 localStorage 抛错
// 不阻断主题设置（默认展开）。
func TestThemeBootRestoresNavCollapsed(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping theme boot test")
	}
	script := `const fs = require('fs'), vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
function run(stored, throws) {
  const added = [];
  const documentElement = {
    attrs: {},
    setAttribute(k, v) { this.attrs[k] = v; },
    classList: { add(c) { added.push(c); } },
  };
  const ctx = {
    window: { matchMedia: () => ({ matches: false }) },
    document: { documentElement },
    localStorage: {
      getItem(k) {
        if (throws) throw new Error('denied');
        return k === 'wb2api.navCollapsed' ? stored : null;
      },
    },
  };
  vm.createContext(ctx);
  vm.runInContext(src, ctx);
  return { added, theme: documentElement.attrs['data-theme'] };
}
process.stdout.write(JSON.stringify({
  on: run('1', false),
  off: run(null, false),
  denied: run('1', true),
}));`
	f, err := os.CreateTemp(t.TempDir(), "theme-nav-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "theme.js").CombinedOutput()
	if err != nil {
		t.Fatalf("theme.js node test failed: %v\n%s", err, out)
	}
	type themeRun struct {
		Added []string `json:"added"`
		Theme string   `json:"theme"`
	}
	var raw struct {
		On     themeRun `json:"on"`
		Off    themeRun `json:"off"`
		Denied themeRun `json:"denied"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		t.Fatalf("bad node output: %v\n%s", err, out)
	}
	if len(raw.On.Added) != 1 || raw.On.Added[0] != "nav-collapsed" {
		t.Fatalf("storage=1 应加 nav-collapsed，得到 %v", raw.On.Added)
	}
	if raw.On.Theme != "dark" {
		t.Fatalf("storage=1 主题应为 dark（保留原主题预热），得到 %q", raw.On.Theme)
	}
	if len(raw.Off.Added) != 0 {
		t.Fatalf("storage 空时不应加收起类，得到 %v", raw.Off.Added)
	}
	if len(raw.Denied.Added) != 0 || raw.Denied.Theme != "dark" {
		t.Fatalf("存储抛错时应默认展开且主题仍生效，得到 %+v", raw.Denied)
	}
}

// TestAppJSNavCollapseToggle 行为测试：切换类名 / aria / 持久化 / 状态卡 tooltip，
// 以及 localStorage 抛错时不崩、按钮缺失时不绑事件。
func TestAppJSNavCollapseToggle(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; nav collapse JS test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf("const navCollapseBtn = $('btnNavCollapse');");
const end = src.indexOf('/* ── 请求', start);
assert.ok(start >= 0 && end > start, 'nav collapse block not found');
const slice = src.slice(start, end);

function makeEnv(opts) {
  opts = opts || {};
  const classes = new Set(opts.classes || []);
  const store = Object.assign({}, opts.store || {});
  const btn = opts.noBtn ? null : {
    title: '', 'aria-expanded': '', onclick: null,
    setAttribute(k, v) { this[k] = v; },
  };
  const sig = { title: '' };
  const els = {
    navState: { textContent: '服务正常' },
    navVer: { textContent: 'v1.2.3' },
    navRedis: { textContent: 'Redis 镜像' },
  };
  if (btn) els.btnNavCollapse = btn;
  const ctx = {
    document: { documentElement: { classList: {
      contains: c => classes.has(c),
      toggle: (c, on) => { if (on) classes.add(c); else classes.delete(c); },
      add: c => classes.add(c),
      remove: c => classes.delete(c),
    } } },
    localStorage: {
      getItem(k) {
        if (opts.throws) throw new Error('denied');
        return Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null;
      },
      setItem(k, v) {
        if (opts.throws) throw new Error('denied');
        store[k] = String(v);
      },
      removeItem(k) {
        if (opts.throws) throw new Error('denied');
        delete store[k];
      },
    },
    $: id => els[id] || null,
    navEl: { querySelector: sel => sel === '.sig' ? sig : null },
    LS_NAV_COLLAPSED: 'wb2api.navCollapsed',
    matchMedia: () => ({ matches: !!opts.reduce }),
    setTimeout, clearTimeout,
  };
  vm.createContext(ctx);
  vm.runInContext("'use strict';\n" + slice +
    '\nthis.setNavCollapsed=setNavCollapsed; this.navCollapsed=navCollapsed;', ctx);
  return { ctx, btn, sig, classes, store };
}

(async () => {
// 默认展开：init 已同步按钮文案和状态卡 tooltip
let e = makeEnv();
assert.strictEqual(e.btn.title, '收起侧栏');
assert.strictEqual(e.btn['aria-expanded'], 'true');
assert.strictEqual(e.sig.title, '服务正常 · v1.2.3 · Redis 镜像');
assert.strictEqual(typeof e.btn.onclick, 'function');
// 点一次 → 收起 + 持久化
e.btn.onclick();
assert.ok(e.classes.has('nav-collapsed'));
assert.ok(e.classes.has('nav-animating'), '点击应临时加 nav-animating 关模糊/渐变');
assert.strictEqual(e.store['wb2api.navCollapsed'], '1');
assert.strictEqual(e.btn.title, '展开侧栏');
assert.strictEqual(e.btn['aria-expanded'], 'false');
assert.strictEqual(e.ctx.navCollapsed(), true);
// 再点 → 展开 + 删除存储键
e.btn.onclick();
assert.ok(!e.classes.has('nav-collapsed'));
assert.ok(!Object.prototype.hasOwnProperty.call(e.store, 'wb2api.navCollapsed'));
assert.strictEqual(e.btn.title, '收起侧栏');
assert.strictEqual(e.btn['aria-expanded'], 'true');

// 刷新恢复：存储=1 时按钮/类名直接进入收起态
e = makeEnv({ store: { 'wb2api.navCollapsed': '1' }, classes: ['nav-collapsed'] });
assert.ok(e.classes.has('nav-collapsed'));
assert.strictEqual(e.btn.title, '展开侧栏');
assert.strictEqual(e.btn['aria-expanded'], 'false');

// 存储抛错：默认展开且不崩，切换只在本次会话生效
e = makeEnv({ throws: true });
assert.ok(!e.classes.has('nav-collapsed'));
e.btn.onclick();
assert.ok(e.classes.has('nav-collapsed'));

// prefers-reduced-motion：不加动画期临时类
e = makeEnv({ reduce: true });
e.btn.onclick();
assert.ok(e.classes.has('nav-collapsed'));
assert.ok(!e.classes.has('nav-animating'));

// 动画期临时类约 200ms 后自动移除（连点重新计时）
e = makeEnv();
e.btn.onclick();
e.btn.onclick();
assert.ok(e.classes.has('nav-animating'));
await new Promise(r => setTimeout(r, 260));
assert.ok(!e.classes.has('nav-animating'), '200ms 后应移除 nav-animating');

// 按钮缺失（旧 DOM/局部测试桩）：初始化与切换都不应抛异常
e = makeEnv({ noBtn: true });
e.ctx.setNavCollapsed(true, false);
assert.ok(e.classes.has('nav-collapsed'));
process.stdout.write('nav collapse js ok');
})().catch(err => { console.error(err && err.stack ? err.stack : err); process.exit(1); });
`
	f, err := os.CreateTemp(t.TempDir(), "nav-collapse-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("nav collapse node test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "nav collapse js ok") {
		t.Fatalf("nav collapse 未通过:\n%s", out)
	}
}

// TestNavCollapseOverviewSyncsTooltip 确认 overview 刷新后会同步状态卡 title。
func TestNavCollapseOverviewSyncsTooltip(t *testing.T) {
	src, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(src)
	state := strings.Index(js, "$('navState').textContent =")
	sync := strings.Index(js, "if (typeof navSigTitle === 'function') navSigTitle();")
	if state < 0 || sync < 0 || sync < state {
		t.Fatalf("loadOverview 应在更新 navState 后同步 navSigTitle（state@%d sync@%d）", state, sync)
	}
}
