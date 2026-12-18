package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestAppJSZhTokenUnitsDeclaredAndFormatting 钉住单位切换的模块级声明与中文格式化。
//
// 回归背景（2026-12-18，上游 9577125）：toggleTokenUnit 与 formatTokenCount 引用了
// tokenUnitStyle / zhTokenUnits，但 cherry-pick 时漏掉了两处模块级声明；页面顶层执行
// 到 btnTokenUnit.textContent 时直接 ReferenceError，整个 app.js 中断，面板停在静态骨架
// （「连接中」、全 —）。VM 顶层冒烟测不到未知全局标识符（vm context 对未声明名返回
// undefined），这里显式断言声明存在并实际跑一遍中文格式化。
func TestAppJSZhTokenUnitsDeclaredAndFormatting(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping JS unit formatting test")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if !strings.Contains(src, "let tokenUnitStyle = 'english';") {
		t.Fatal("app.js 缺少 `let tokenUnitStyle = 'english';` 声明（顶层 ReferenceError 会让面板白板）")
	}
	if !strings.Contains(src, "const zhTokenUnits = [") {
		t.Fatal("app.js 缺少 `const zhTokenUnits = [...]` 声明（切中文会 ReferenceError）")
	}

	if strings.Index(src, "function formatTokenCount(tokens) {") < 0 {
		t.Fatal("找不到 formatTokenCount")
	}

	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const style = process.argv[3];
const dStart = src.indexOf("let tokenUnitStyle = 'english';");
const aStart = src.indexOf('const zhTokenUnits = [', dStart);
const aEnd = src.indexOf('];', aStart) + 2;
const fStart = src.indexOf('function formatTokenCount(tokens) {');
const fEnd = src.indexOf('function formatLatency(ms) {', fStart);
const ctx = {
  localStorage: { getItem: k => (style === 'zh' && k === 'wb2api.tokenUnit') ? 'zh' : null, setItem() {} },
  Number, String, Math,
};
vm.createContext(ctx);
vm.runInContext(src.slice(dStart, aEnd) + '\n' + src.slice(fStart, fEnd) +
  '\n;this.result = { style: tokenUnitStyle, vals: [' +
  'formatTokenCount(999), formatTokenCount(12345), formatTokenCount(999999999), formatTokenCount(1e12), formatTokenCount(1e16)' +
  '] };', ctx);
process.stdout.write(JSON.stringify(ctx.result));
`
	f, err := os.CreateTemp(t.TempDir(), "tokenunit-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()

	run := func(style string) (styleOut string, vals []string) {
		out, err := exec.Command(node, f.Name(), "app.js", style).CombinedOutput()
		if err != nil {
			t.Fatalf("node test failed (%s): %v\n%s", style, err, out)
		}
		var r struct {
			Style string   `json:"style"`
			Vals  []string `json:"vals"`
		}
		if err := json.Unmarshal(out, &r); err != nil {
			t.Fatalf("bad node output: %v\n%s", err, out)
		}
		return r.Style, r.Vals
	}

	st, vals := run("zh")
	if st != "zh" {
		t.Fatalf("localStorage=zh 时 tokenUnitStyle=%q want zh", st)
	}
	wantZh := []string{"999", "1.2万", "10亿", "1万亿", "1亿亿"}
	for i := range wantZh {
		if vals[i] != wantZh[i] {
			t.Fatalf("zh formatTokenCount 输出=%v want %v", vals, wantZh)
		}
	}

	st, vals = run("english")
	if st != "english" {
		t.Fatalf("默认 tokenUnitStyle=%q want english", st)
	}
	if len(vals) < 4 || vals[0] != "999" || vals[1] != "12.3k" || vals[2] != "1b" || vals[3] != "1000b" {
		t.Fatalf("english formatTokenCount 输出=%v", vals)
	}
}
