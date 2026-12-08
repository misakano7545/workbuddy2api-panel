// 账号状态清单导出（issue #338）：与凭证导出并列、不含 token、范围=当前筛选视图。
package panel

import (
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
