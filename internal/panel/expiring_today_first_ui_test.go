package panel

import (
	"os"
	"strings"
	"testing"
)

// TestExpiringTodayFirstPanelControl：面板配置页必须有「到期积分优先清仓」开关与
// 清仓窗口下拉（覆盖后端合法域 1..7 全部天数，避免配置写 4/5/6 时下拉回显为空），
// 且 CFG_MAP 把它们映射到 pool.expiring_today_first / pool.expiring_first_days
// （缺一保存时会被静默丢弃）。
func TestExpiringTodayFirstPanelControl(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	h := string(html)
	if !strings.Contains(h, `name="expiring_today_first"`) {
		t.Fatal("index.html 缺少 expiring_today_first 开关")
	}
	if !strings.Contains(h, "到期积分优先清仓") {
		t.Fatal("index.html 缺少开关文案")
	}
	if !strings.Contains(h, `name="expiring_first_days"`) {
		t.Fatal("index.html 缺少 expiring_first_days 窗口下拉")
	}
	for _, want := range []string{
		`<option value="1">`, `<option value="2">`, `<option value="3">`,
		`<option value="4">`, `<option value="5">`, `<option value="6">`, `<option value="7">`,
	} {
		if !strings.Contains(h, want) {
			t.Fatalf("index.html 清仓窗口缺少选项 %s", want)
		}
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"expiring_today_first: ['pool', 'expiring_today_first']",
		"expiring_first_days: ['pool', 'expiring_first_days']",
		"name === 'expiring_first_days'",
	} {
		if !strings.Contains(string(js), want) {
			t.Fatalf("app.js 缺少 %q", want)
		}
	}
}
