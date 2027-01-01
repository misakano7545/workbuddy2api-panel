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

// TestAppJSAccountStateFilterWiring 钉住「筛选走 accStateOf 归类、行内 tag 仍取服务端 auth_state」：
// 前端另立判据就会重新出现「/healthz 说 6 个、面板数不出 6 个」的分叉（issue #338）。
func TestAppJSAccountStateFilterWiring(t *testing.T) {
	js := readPanelFile(t, "app.js")
	html := readPanelFile(t, "index.html")
	for _, want := range []string{
		`id="accStateFilter"`, `id="btnAccStateCsv"`,
		`accStateOf(s) === accStateFilter`,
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

// TestAccountsStateFilterRenders 真跑 renderAccounts + 真实 accStateOf 归类：状态筛选只留该档的行，
// 行内 tag 文案仍随服务端 auth_state 变。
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
// 从 accStateOf 起切：下拉计数与筛选都要用真实归类，不能在测试里另抄一份判据。
const s = src.indexOf('/* accStateOf 状态下拉的归类');
const e = src.indexOf('// renderModelLocks');
if (s < 0 || e < 0) throw new Error('accounts block not found');
const stubs = {
  document: { activeElement: null },
  lastAccountsList: [], accRealmFilter: 'all',
  accGroupFilter: '', lastVisibleAccounts: [],
  accStateFilter: '',
  accSel: new Set(), syncAccSelBar: () => {},
  ACC_STATES: [['reauth', '待重登'], ['restricted', '上游封禁'], ['renew_dead', '续期失效'],
    ['session_dead', '疑似登录失效'], ['disabled', '其它禁用'], ['paused', '已暂停选号'], ['ok', '正常']],
  prefGet: () => '', prefSet: () => {},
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
vm.runInContext('let lastAccountsList = []; let accRealmFilter = "all"; let accGroupFilter = ""; let lastVisibleAccounts = [];\n' +
  src.slice(s, e) + '\nthis.render = renderAccounts;', stubs);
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
  acct('u6', { auth_state: 'ok', paused: true }),
  acct('u7', { disabled: true, auth_state: 'disabled', reason: '人工停用' }),
];
const ids = ['u1', 'u2', 'u3', 'u4', 'u5', 'u6', 'u7'];
const html = () => el('accBody').innerHTML;
const has = (uid) => html().indexOf(uid) >= 0;
const out = {};
stubs.render(pool);
out.all = ids.filter(has);
out.reauthTag = html().split('u3')[0].indexOf('待重登') >= 0;
out.restrictedTag = html().indexOf('上游封禁') >= 0;
out.stateOpts = el('accStateFilter').innerHTML;
stubs.accStateFilter = 'reauth';
stubs.render(pool);
out.reauthRows = ids.filter(has);
stubs.accStateFilter = 'disabled';
stubs.render(pool);
out.disabledRows = ids.filter(has);
stubs.accStateFilter = 'paused';
stubs.render(pool);
out.pausedRows = ids.filter(has);
stubs.accStateFilter = 'ok';
stubs.render(pool);
out.okRows = ids.filter(has);
stubs.accStateFilter = 'session_dead';
stubs.render(pool);
out.sessionDeadRows = ids.filter(has);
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
		All            []string `json:"all"`
		ReauthRows     []string `json:"reauthRows"`
		DisabledRows   []string `json:"disabledRows"`
		PausedRows     []string `json:"pausedRows"`
		OkRows         []string `json:"okRows"`
		SessionDeadRow []string `json:"sessionDeadRows"`
		StateOpts      string   `json:"stateOpts"`
		ReauthTag      bool     `json:"reauthTag"`
		RestrictedTag  bool     `json:"restrictedTag"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	if len(got.All) != 7 {
		t.Errorf("不筛选时应渲染 6 行，实际 %v", got.All)
	}
	if !got.ReauthTag {
		t.Error("已禁用的 reauth 号 tag 必须是「待重登」——否则与 /healthz 的 reauth_required 分叉")
	}
	if !got.RestrictedTag {
		t.Error("restricted 号 tag 应为「上游封禁」")
	}
	// 服务端非 ok 的 auth_state 按原因分档（#338 要筛的就是待重登/封禁号），暂停单列，
	// 「正常」只剩真正在选号池里的号。
	for _, want := range []string{"待重登 (2)", "上游封禁 (1)", "其它禁用 (1)", "已暂停选号 (1)", "正常 (1)", "疑似登录失效 (1)"} {
		if !strings.Contains(got.StateOpts, want) {
			t.Errorf("状态下拉缺少 %q：%s", want, got.StateOpts)
		}
	}
	if len(got.ReauthRows) != 2 || got.ReauthRows[0] != "u1" || got.ReauthRows[1] != "u2" {
		t.Errorf("筛待重登应只剩 u1/u2，实际 %v", got.ReauthRows)
	}
	if len(got.DisabledRows) != 1 || got.DisabledRows[0] != "u7" {
		t.Errorf("筛「其它禁用」应只剩 u7，实际 %v", got.DisabledRows)
	}
	if len(got.PausedRows) != 1 || got.PausedRows[0] != "u6" {
		t.Errorf("筛「已暂停选号」应只剩 u6，实际 %v", got.PausedRows)
	}
	if len(got.OkRows) != 1 || got.OkRows[0] != "u5" {
		t.Errorf("筛「正常」应只剩 u5（暂停号不算），实际 %v", got.OkRows)
	}
	if len(got.SessionDeadRow) != 1 || got.SessionDeadRow[0] != "u4" {
		t.Errorf("筛「疑似登录失效」应只剩 u4，实际 %v", got.SessionDeadRow)
	}
}
