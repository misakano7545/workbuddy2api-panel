package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestExpiringDemandPanelControl：配置页的第一层最低总额/bypass 开关、第二层说明、
// 清仓窗口默认 7 天，以及 CFG_MAP 必须映射到对应 pool 字段（缺映射保存时会被静默丢弃）。
func TestExpiringDemandPanelControl(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	h := string(html)
	for _, want := range []string{
		`name="expiring_first_min_total" type="number" min="0"`,
		`name="expiring_first_bypass_sticky"`,
		`硬路由最低到期总额`,
		`硬路由绕过会话粘性`,
		`7 天（默认）`,
		`第二层「快过期积分优先」的窗口`,
	} {
		if !strings.Contains(h, want) {
			t.Fatalf("index.html 缺少 %q", want)
		}
	}
	if strings.Contains(h, "expiring_daily_demand_threshold") {
		t.Fatal("index.html 不应再出现已删除的 expiring_daily_demand_threshold")
	}

	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	jsText := string(js)
	for _, want := range []string{
		"expiring_first_min_total: ['pool', 'expiring_first_min_total']",
		"expiring_first_bypass_sticky: ['pool', 'expiring_first_bypass_sticky']",
		"expiring_first_days: ['pool', 'expiring_first_days']",
		"function expiryFirstDays()",
		"firstDays + ' 天内合计",
	} {
		if !strings.Contains(jsText, want) {
			t.Fatalf("app.js 缺少 %q", want)
		}
	}
	if strings.Contains(jsText, "expiring_daily_demand_threshold") {
		t.Fatal("app.js 不应再出现已删除的 expiring_daily_demand_threshold")
	}
}

// TestExpiryFirstDaysLabelFollowsConfig：面板「N 天内合计」的 N 必须跟随配置
// expiring_first_days（而不是写死 7 天），标签与求和窗口一并变化。
func TestExpiryFirstDaysLabelFollowsConfig(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; expiry label test skipped")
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
ctx.cfgLoaded = {pool:{expiring_first_days:4}};
vm.runInContext("'use strict';\n" +
  'const restOpen = Object.create(null);\n' +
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
const snap = { accounts: [{ uid: 'a', nickname: 'A', credits_expiry_buckets: [
  { date: day(2), remain: 100 }, { date: day(3), remain: 50 }] }] };
const strip = h => h.replace(/<[^>]*>/g, '');
ctx.renderExpirySnapshot(snap);
const four = strip(ctx.expBody.innerHTML);
ctx.cfgLoaded.pool.expiring_first_days = 7;
ctx.renderExpirySnapshot(snap);
const seven = strip(ctx.expBody.innerHTML);
process.stdout.write(JSON.stringify({
  four: four.includes('4 天内合计 150'),
  fourNoSeven: !four.includes('7 天内合计'),
  seven: seven.includes('7 天内合计 150'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "expiry-label-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("expiry label node test failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != `{"four":true,"fourNoSeven":true,"seven":true}` {
		t.Fatalf("N 天内合计标签/窗口未跟随 expiring_first_days: %s", strings.TrimSpace(string(out)))
	}
}
