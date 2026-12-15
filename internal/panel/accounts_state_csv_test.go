// 账号状态清单导出（issue #338）：与凭证导出并列、不含 token、范围=当前筛选视图。
package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestAppJSAccountStateCsv 钉住 CSV 的列序、BOM/CRLF 与转义口径（复用 reqCsvField）。
func TestAppJSAccountStateCsv(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; account state csv test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const REQ_CSV_HEADER');
const end = src.indexOf('/* renderRequestTable');
if (start < 0 || end < 0) throw new Error('csv helpers not found');
const ctx = { Date, Number, String, Math, RegExp, isNaN };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.accStateCsvText=accStateCsvText;', ctx);
const rows = [
  { uid: '204af49d-1111', nickname: '=SUM(A1)', realm: 'cn', auth_state: 'reauth',
    disabled_reason: 'refresh 验证失败, 12153', session_dead_fails: 3,
    last_err: new Date(2026, 11, 7, 9, 8, 7).toISOString(), last_success: '' },
  { uid: '85329a86-2222', nickname: '小御坂', realm: 'global', auth_state: 'ok', session_dead_fails: 0 },
];
process.stdout.write(ctx.accStateCsvText(rows).replace(/\uFEFF/g, '<BOM>'));`
	f, err := os.CreateTemp(t.TempDir(), "acc-state-csv-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("account state csv node test failed: %v\n%s", err, out)
	}
	want := "<BOM>uid,nickname,realm,auth_state,disabled_reason,session_dead_fails,last_fail_at,last_success_at\r\n" +
		"204af49d-1111,\"'=SUM(A1)\",cn,reauth,\"refresh 验证失败, 12153\",3,2026-12-07 09:08:07,\r\n" +
		"85329a86-2222,小御坂,global,ok,,0,,\r\n"
	if got := string(out); got != want {
		t.Fatalf("account state csv=%q want %q", got, want)
	}
}

// TestAppJSAccountStateFilterWiring 钉住「筛选与 tag 都取 auth_state」：前端另立判据就会
// 重新出现「/healthz 说 6 个、面板数不出 6 个」的分叉（issue #338）。
func TestAppJSAccountStateFilterWiring(t *testing.T) {
	js := readPanelFile(t, "app.js")
	html := readPanelFile(t, "index.html")
	for _, want := range []string{
		`id="accStateFilter"`, `id="btnAccStateCsv"`,
		`(s.auth_state || '') === accStateFilter`,
		`s.auth_state === 'session_dead'`,
		`accStateCsvText(lastVisibleAccounts)`,
	} {
		if !strings.Contains(html, want) && !strings.Contains(js, want) {
			t.Errorf("缺少 %q", want)
		}
	}
	// tag 不许再自己读计数：那正是与 /healthz 分叉的来源。
	if strings.Contains(js, "s.session_dead_fails > 0) { cls") {
		t.Error("行内 tag 仍按 session_dead_fails 判定，应与 /healthz 同取 auth_state")
	}
}

func readPanelFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestAccountsStateFilterRenders 真跑 renderAccounts：状态筛选只留该状态的行，tag 文案随 auth_state 变。
//
// 为什么必须跑真实渲染：这两处坏掉都不报错——筛选写错等于下拉形同虚设，tag 退回旧判据
// 就等于 /healthz 说 6 个、面板数不出来（issue #338 的原始症状）。
func TestAccountsStateFilterRenders(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; accounts state filter test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function renderAccounts(list) {');
const e = src.indexOf('// renderModelLocks');
if (s < 0 || e < 0) throw new Error('renderAccounts block not found');
const stubs = {
  document: { activeElement: null },
  lastAccountsList: [], accRealmFilter: 'all',
  accGroupFilter: '', lastVisibleAccounts: [], syncGroupFilter: () => {},
  syncStateFilter: () => {}, accStateFilter: '',
  ACC_STATES: [['reauth', '待重登'], ['restricted', '上游封禁'], ['renew_dead', '续期失效'],
    ['session_dead', '疑似登录失效'], ['disabled', '其它禁用'], ['ok', '正常']],
  esc: x => String(x == null ? '' : x),
  remarkName: (uid, name) => name,
  rateLimitRowsHtml: () => '',
  disabledKind: () => null, disabledAge: () => '',
  ago: () => '刚刚', dur: () => '1m',
  formatTokenCount: () => '0', formatLatency: () => '-', formatRate: () => '-',
  accountProxyHTML: () => '',
  wCell: () => '<td></td>',
  inFlightCell: () => '<td></td>',
  els: {},
};
const el = k => (stubs.els[k] = stubs.els[k] || { textContent: '', value: '', innerHTML: '', querySelectorAll: () => [] });
Object.assign(stubs, { $: el, setHTML: (node, html) => { node.innerHTML = html; } });
vm.createContext(stubs);
vm.runInContext('let lastAccountsList = []; let accRealmFilter = "all";\n' + src.slice(s, e) +
  '\nthis.render = renderAccounts;', stubs);
const acct = (uid, extra) => Object.assign({
  uid, nickname: uid, realm: 'cn', credits: 100, credits_total: 200,
  success_count: 1, err_total: 0, in_flight: 0,
}, extra || {});
const pool = [
  acct('u1', { disabled: true, auth_state: 'reauth', reason: 'refresh 验证失败' }),
  acct('u2', { disabled: true, auth_state: 'reauth', reason: '12153 登录失效' }),
  acct('u3', { disabled: true, auth_state: 'restricted', reason: '11140 banned' }),
  acct('u4', { auth_state: 'session_dead', session_dead_fails: 2 }),
  acct('u5', { auth_state: 'ok' }),
];
const html = () => el('accBody').innerHTML;
const has = (uid) => html().indexOf(uid) >= 0;
const out = {};
stubs.render(pool);
out.all = ['u1', 'u2', 'u3', 'u4', 'u5'].filter(has);
out.reauthTag = html().split('u3')[0].indexOf('待重登') >= 0;
out.restrictedTag = html().indexOf('上游封禁') >= 0;
stubs.accStateFilter = 'reauth';
stubs.render(pool);
out.reauthRows = ['u1', 'u2', 'u3', 'u4', 'u5'].filter(has);
stubs.accStateFilter = 'ok';
stubs.render(pool);
out.okRows = ['u1', 'u2', 'u3', 'u4', 'u5'].filter(has);
process.stdout.write(JSON.stringify(out));`
	f, err := os.CreateTemp(t.TempDir(), "accstate-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("node failed: %v\n%s", err, out)
	}
	var got struct {
		All           []string `json:"all"`
		ReauthRows    []string `json:"reauthRows"`
		OkRows        []string `json:"okRows"`
		ReauthTag     bool     `json:"reauthTag"`
		RestrictedTag bool     `json:"restrictedTag"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	if len(got.All) != 5 {
		t.Errorf("不筛选时应渲染 5 行，实际 %v", got.All)
	}
	if !got.ReauthTag {
		t.Error("已禁用的 reauth 号 tag 必须是「待重登」——否则与 /healthz 的 reauth_required 分叉")
	}
	if !got.RestrictedTag {
		t.Error("restricted 号 tag 应为「上游封禁」")
	}
	if len(got.ReauthRows) != 2 || got.ReauthRows[0] != "u1" || got.ReauthRows[1] != "u2" {
		t.Errorf("筛 reauth 应只剩 u1/u2，实际 %v", got.ReauthRows)
	}
	if len(got.OkRows) != 1 || got.OkRows[0] != "u5" {
		t.Errorf("筛 ok 应只剩 u5，实际 %v", got.OkRows)
	}
}
