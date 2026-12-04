package panel

// 额度扫描视图的前端契约（结构级）。
//
// 为什么用「大括号配对」而不是 strings.Contains：本次实测踩到的缺陷是
//
//	if ($('btnQuotaScan')) $('btnQuotaScan').onclick = runQuotaScan;
//
// 被写进了 runQuotaScan 的**函数体内部**——源码里明明有这行字，字符串断言会绿，
// 但 onclick 永远不执行，用户点「立即扫描一次」毫无反应（真机 DOM 里
// btn.onclick 为 null 才暴露）。所以这里必须判「在函数体之外」。
//
// 渲染逻辑本身（统计计数、空态、未启用禁用）已用真实浏览器 + CDP 验过，
// 不在单测里重复搭一套 DOM 桩。

import (
	"os"
	"strings"
	"testing"
)

// funcBody 返回 name 这个函数定义体的内容（大括号内），找不到返回 false。
func funcBody(src, name string) (string, bool) {
	i := strings.Index(src, "function "+name+"(")
	if i < 0 {
		return "", false
	}
	open := strings.Index(src[i:], "{")
	if open < 0 {
		return "", false
	}
	open += i
	depth := 0
	for j := open; j < len(src); j++ {
		switch src[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[open+1 : j], true
			}
		}
	}
	return "", false
}

func TestQuotaScanBindingOutsideRunFunc(t *testing.T) {
	b, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)

	// 1) 绑定必须存在（否则按钮永远没反应）。
	if !strings.Contains(src, "$('btnQuotaScan').onclick = runQuotaScan") {
		t.Fatalf("找不到「立即扫描一次」的 onclick 绑定")
	}

	// 2) 绑定不能在 runQuotaScan 函数体内——这是本用例存在的唯一理由。
	body, ok := funcBody(src, "runQuotaScan")
	if !ok {
		t.Fatalf("找不到 runQuotaScan 函数定义")
	}
	if strings.Contains(body, "btnQuotaScan').onclick") {
		t.Fatalf("onclick 绑定被写进了 runQuotaScan 函数体内，永远不会执行")
	}

	// 3) 同理，搜索框的 oninput 也不能在函数体内。
	if strings.Contains(body, "qsQ').oninput") {
		t.Fatalf("qsQ 的 oninput 绑定被写进了 runQuotaScan 函数体内")
	}
}

// TestQuotaScanViewWiring 视图接线：导航项、容器、标题都在。
func TestQuotaScanViewWiring(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	h := string(html)
	for _, want := range []string{
		`data-view="quotascan"`, // 导航项
		`id="view-quotascan"`,   // 视图容器
		`id="qsBody"`,           // 表格体
		`id="btnQuotaScan"`,     // 手动触发按钮
		`id="qsStats"`,          // 统计条
	} {
		if !strings.Contains(h, want) {
			t.Fatalf("index.html 缺少 %s", want)
		}
	}
	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	a := string(app)
	for _, want := range []string{
		"quotascan: '额度扫描'",     // TITLES 注册
		"if (v === 'quotascan')",  // go() 分发
		"function renderQuotaScan", // 渲染函数
		"async function loadQuotaScan",
		"async function runQuotaScan",
	} {
		if !strings.Contains(a, want) {
			t.Fatalf("app.js 缺少 %s", want)
		}
	}
}
