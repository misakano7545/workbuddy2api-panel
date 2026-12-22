package panel

import (
	"os"
	"strings"
	"testing"
)

// TestAddAccountProxySelectorWiring 钉住「添加账号弹窗可选出口」的前后端接线：
// 弹窗里要有出口下拉（自动 / 直连 / 节点），发起登录时把选择作为 proxy 传给后端；
// 选项文案要带出口画像，方便按出口 IP 选。
func TestAddAccountProxySelectorWiring(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(html)
	for _, want := range []string{
		`id="addProxy"`,
		`<option value="auto">`,
		`<option value="direct">直连</option>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html 缺少 %q（添加账号弹窗的出口选择）", want)
		}
	}

	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	for _, want := range []string{
		`JSON.stringify({ site, proxy })`,
		`function fillAddProxyOptions()`,
		`function proxyExitText(p)`,
		`function proxyChoiceLabel(p)`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app.js 缺少 %q（出口选择 / 出口画像接线）", want)
		}
	}
}
