package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestAppJSModelIdCopyButton 「模型与档位」每行模型 ID 后必须有复制图标按钮：
// 点击走 copyText（远程 http 面板也能降级复制）并 toast，失败给出错误提示；
// 图标插在 ID 与可用性标签之间，且不得干扰行内原有的「测」按钮点击路径。
func TestAppJSModelIdCopyButton(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; model copy button test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');

// 1) 行渲染切片：与 gateway effort 测试同口径。
const start = src.indexOf('function mdRowHtml');
const end = src.indexOf('function renderModels');
if (start < 0 || end < 0) throw new Error('mdRowHtml region not found');
const esc = s => String(s == null ? '' : s)
  .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
  .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
const rowCtx = {
  esc,
  rateCell: () => '<td>RATE</td>',
  outCell: () => '<td>OUT</td>',
  mdAvailabilityTag: () => ' <span class="tag ok md-avail">可用</span>',
  BUSY_WORDS: {},
};
vm.createContext(rowCtx);
vm.runInContext("'use strict';\n" + src.slice(start, end) + '\nthis.mdRowHtml=mdRowHtml;', rowCtx);
const html = rowCtx.mdRowHtml({ id: 'global:gpt-6.2-sol', name: 'GPT', supported_efforts: [], image_generation: false }, null);
const midEnd = html.indexOf('</span>');
const copyIdx = html.indexOf('data-copy-id="global:gpt-6.2-sol"');
const availIdx = html.indexOf('md-avail');
const tricky = rowCtx.mdRowHtml({ id: 'cn:a"b&c', name: '', supported_efforts: [], image_generation: false }, null);

// 2) 点击处理：从 mdBody 的 click 监听里按大括号配对截出 async ev => { ... }。
function extractHandler(source, marker) {
  const m = source.indexOf(marker);
  if (m < 0) throw new Error('marker not found: ' + marker);
  const open = source.indexOf('{', m);
  let depth = 0, quote = '', escaped = false, line = false, block = false;
  for (let i = open; i < source.length; i++) {
    const c = source[i], n = source[i + 1];
    if (line) { if (c === '\n') line = false; continue; }
    if (block) { if (c === '*' && n === '/') { block = false; i++; } continue; }
    if (quote) {
      if (escaped) { escaped = false; continue; }
      if (c === '\\') { escaped = true; continue; }
      if (c === quote) quote = '';
      continue;
    }
    if (c === '/' && n === '/') { line = true; i++; continue; }
    if (c === '/' && n === '*') { block = true; i++; continue; }
    if (c === "'" || c === '"' || c === '\x60') { quote = c; continue; }
    if (c === '{') depth++;
    else if (c === '}' && --depth === 0) return source.slice(open, i + 1);
  }
  throw new Error('unbalanced click handler');
}
const body = extractHandler(src, "$('mdBody').addEventListener('click'");
let handler = null;
const calls = { copy: [], toast: [] };
let copyImpl = async text => { calls.copy.push(text); };
const ctx = {
  copyText: text => copyImpl(text),
  toast: (msg, cls) => calls.toast.push({ msg, cls }),
  $: id => ({ addEventListener: (ev, fn) => { if (ev === 'click') handler = fn; } }),
  mdTestResults: {},
  renderModels() {},
  lastAccountsList: [],
  api: async () => { throw new Error('unexpected api call'); },
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n$('mdBody').addEventListener('click', async ev => " + body + ");", ctx);
if (!handler) throw new Error('click handler not bound');

async function run() {
  const copyBtn = {
    dataset: { copyId: 'global:gpt-6.2-sol' },
    closest: sel => sel === 'button[data-copy-id]' ? copyBtn : null,
  };
  await handler({ target: copyBtn });
  const copyOk = calls.copy.length === 1 && calls.copy[0] === 'global:gpt-6.2-sol';
  const toastOk = calls.toast.length === 1 && calls.toast[0].cls === 'ok' &&
    calls.toast[0].msg.includes('已复制模型 ID：global:gpt-6.2-sol');

  // 非复制目标：不得触发复制，也不得进入「测」分支（api 未被调用）。
  const beforeCopy = calls.copy.length, beforeToast = calls.toast.length;
  await handler({ target: { closest: () => null } });
  const nonCopyIgnored = calls.copy.length === beforeCopy && calls.toast.length === beforeToast;

  // 复制失败：toast 走 err 分支，不抛出。
  copyImpl = async () => { throw new Error('denied'); };
  await handler({ target: copyBtn });
  const failToast = calls.toast.length === beforeToast + 1 &&
    calls.toast[calls.toast.length - 1].cls === 'err' &&
    calls.toast[calls.toast.length - 1].msg.includes('复制失败');

  process.stdout.write(JSON.stringify({
    hasCopy: copyIdx >= 0,
    afterMid: midEnd >= 0 && copyIdx > midEnd,
    beforeAvail: availIdx >= 0 && copyIdx < availIdx,
    hasSvg: html.includes('class="mid-copy"') && html.includes('<svg '),
    hasTitle: html.includes('title="复制模型 ID"'),
    hasAria: html.includes('aria-label="复制模型 ID global:gpt-6.2-sol"'),
    escaped: tricky.includes('data-copy-id="cn:a&quot;b&amp;c"') && !tricky.includes('data-copy-id="cn:a"b'),
    copyOk, toastOk, nonCopyIgnored, failToast,
  }));
}
run().catch(e => { console.error(e); process.exit(1); });`
	f, err := os.CreateTemp(t.TempDir(), "model-copy-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("model copy node test failed: %v\n%s", err, out)
	}
	var got map[string]bool
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("解析 node 输出失败: %v\n%s", err, out)
	}
	for _, k := range []string{"hasCopy", "afterMid", "beforeAvail", "hasSvg", "hasTitle", "hasAria", "escaped", "copyOk", "toastOk", "nonCopyIgnored", "failToast"} {
		if !got[k] {
			t.Errorf("模型 ID 复制按钮检查未通过：%s=false，输出=%s", k, strings.TrimSpace(string(out)))
		}
	}
}
