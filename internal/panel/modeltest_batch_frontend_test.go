package panel

import (
	"os"
	"strings"
	"testing"
)

// TestModelBatchTestWiring 钉住模型页「批量测试」接线：按钮存在、只测下游可见模型、
// 失败自动 model_hidden 禁用（额度满不算失败而是照常展示）。
func TestModelBatchTestWiring(t *testing.T) {
	htmlBytes, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	appBytes, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, app := string(htmlBytes), string(appBytes)
	for _, want := range []string{`id="mdTestAll"`, `id="btnModels"`, `id="mdVis"`, `<option value="visible" selected>仅可见</option>`} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html 缺少 %q", want)
		}
	}
	for _, want := range []string{
		`$('mdTestAll').onclick = () => mdBatchTest();`,
		`async function mdBatchTest()`,
		`const targets = mdAll.filter(m => !m.hidden);`,
		`r = await api('models/test', { method: 'POST', body: JSON.stringify({ model: id }) });`,
		`await api('model_hidden', { method: 'POST', body: JSON.stringify({ id, hidden: true }) });`,
		`else if (r.limited)`, `api('model_tests')`, `mdTestResults[id] = mdTestHtml(mt.tests[id]);`, `if (f.vis === 'visible' && m.hidden) return false;`, `data-fav-id`, `api('model_favorite'`, `api('model_favorites')`, `mdFavs = new Set`, `credit_known`, `tok/s`,
	} {
		if !strings.Contains(app, want) {
			t.Errorf("app.js 缺少 %q", want)
		}
	}
}
