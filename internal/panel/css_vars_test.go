package panel

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestCSSVarsAllDefined 面板里每个 var(--x) 引用都必须在 index.html（或 app.js 的行内
// style）里被定义过。
//
// 现场（issue #347）：--bh-1..--bh-7 的定义在重构 index.html 时被整段删掉，app.js 的
// BH_COLORS 照旧引用。浏览器对未定义的 var() 静默回落，**没有任何报错**——6 条余额
// 曲线、8610 个数据点、6 个 <path> 全都在 DOM 里，只是颜色全变成同一个（继承值）。
// Go 侧、JS 语法检查、灰度发布都发现不了，只能靠盯定义与引用两侧。
//
// 带字面回退的 var(--x, fallback) 豁免：那本来就是「没定义也要能看」的写法。
// 行内 style 设置自定义属性也是合法路径（app.js 的 --seg-color），故 app.js 里的
// `--x:` 同样算定义。
//
// 变异判据：删掉 :root 里的任意一行 --bh-N，本用例红。
func TestCSSVarsAllDefined(t *testing.T) {
	html := readPanelFile(t, "index.html")
	js := readPanelFile(t, "app.js")

	defined := map[string]bool{}
	propRe := regexp.MustCompile(`(--[a-zA-Z0-9_-]+)\s*:`)
	for _, src := range []string{html, js} {
		for _, m := range propRe.FindAllStringSubmatch(src, -1) {
			defined[m[1]] = true
		}
	}

	// var( 之后紧跟 --name 且以 ) 收尾 ⇒ 没有回退值。（var(--a, var(--b)) 里的外层
	// 不以 ) 收尾，内层 var(--b) 会单独命中，正是想要的。）
	refRe := regexp.MustCompile(`var\(\s*(--[a-zA-Z0-9_-]+)\s*\)`)
	seen := map[string]bool{}
	var missing []string
	for _, src := range []string{html, js} {
		for _, m := range refRe.FindAllStringSubmatch(src, -1) {
			if !defined[m[1]] && !seen[m[1]] {
				seen[m[1]] = true
				missing = append(missing, m[1])
			}
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("这些 CSS 变量被 var() 引用但哪里都没定义（会静默回落成继承值，不报错）：%v", missing)
	}

	// 余额趋势色板是「两套主题各一份」的硬约定：浅底要用 700 系压明度，深底用亮色。
	// 只在其中一套里定义等于另一套静默失效，所以逐套检查，而不是「全文件出现过一次」。
	dark, ok := cssRule(html, ":root")
	if !ok {
		t.Fatal("index.html 里找不到 :root 规则块")
	}
	light, ok := cssRule(html, `[data-theme="light"]`)
	if !ok {
		t.Fatal(`index.html 里找不到 [data-theme="light"] 规则块`)
	}
	for i := 1; i <= 7; i++ {
		name := "--bh-" + strconv.Itoa(i)
		if !strings.Contains(js, "'var("+name+")'") {
			t.Errorf("app.js 的 BH_COLORS 少了 %s 这一槽", name)
		}
		if !strings.Contains(dark, name+":") {
			t.Errorf(":root 缺少 %s —— 深色主题下该槽会静默回落成继承色", name)
		}
		if !strings.Contains(light, name+":") {
			t.Errorf(`[data-theme="light"] 缺少 %s —— 浅色主题下该槽会静默回落成继承色`, name)
		}
	}
}
