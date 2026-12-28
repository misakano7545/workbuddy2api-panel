package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestProxyRegionGroupingWiring 钉住「代理池按地区自动分组」的前端接线：
// 页面有地区筛选与绑号上限/改绑设置，脚本按 region_key 分组、下拉按地区分组，
// 账号与加号都支持 region:<key> 自动分配。
func TestProxyRegionGroupingWiring(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(html)
	for _, want := range []string{
		`id="proxyRegionFilter"`,
		`id="proxyMaxBindings"`,
		`id="proxyRebindMinutes"`,
		`.proxy-group-head td`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html 缺少 %q（地区分组 / 上限 / 改绑设置）", want)
		}
	}

	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	for _, want := range []string{
		`function proxyGroups(list)`,
		`function proxyChoiceOptionsHtml(`,
		`value="region:'`,
		`mode: 'region'`,
		`region: value.slice(7)`,
		`proxy-group-head`,
		`max_bindings_per_proxy: Number($('proxyMaxBindings').value)`,
		`rebind_minutes: Number($('proxyRebindMinutes').value)`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app.js 缺少 %q（地区分组 / 自动分配接线）", want)
		}
	}
}

func TestProxyRegionGroupingScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; region grouping script test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('const PROXY_STATES');
const e = src.indexOf('function populateProxySelect(');
assert.ok(s >= 0 && e > s, 'proxy helpers block not found');
const ctx = {
  Array, Map, Number, String, Boolean,
  esc: x => String(x == null ? '' : x),
  proxyData: { health: { max_bindings_per_proxy: 1 } },
};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(s, e) + '\nthis.proxyGroups=proxyGroups; this.proxyChoiceOptionsHtml=proxyChoiceOptionsHtml; this.proxyChoiceLabel=proxyChoiceLabel; this.accountProxyHTML=accountProxyHTML;', ctx);
const list = [
  {id:'a',name:'A',status:'healthy',enabled:true,region_key:'CN|广东',region_label:'中国 广东',bound_count:1,exit:{ip:'1.1.1.1',country:'中国',region:'广东',city:'深圳',ip_type:'residential',isp:'ISP'}},
  {id:'b',name:'B',status:'healthy',enabled:true,region_key:'CN|广东',region_label:'中国 广东',bound_count:0,exit:null},
  {id:'c',name:'C',status:'healthy',enabled:true,region_key:'CN|浙江',region_label:'中国 浙江',bound_count:1,exit:null},
  {id:'d',name:'D',status:'unhealthy',enabled:true,region_key:'',region_label:'未知地区',bound_count:0,exit:null},
];
assert.deepEqual(ctx.proxyGroups(list).map(g => g.key), ['CN|广东', 'CN|浙江', '']);
const html = ctx.proxyChoiceOptionsHtml(list);
assert.ok(html.includes('value="region:CN|广东"'), '广东还有空位，应有按地区自动分配');
assert.ok(!html.includes('value="region:CN|浙江"'), '浙江已达上限，不应提供自动分配');
assert.ok(!html.includes('value="region:"'), '未知地区不参与按地区自动分配');
assert.ok(html.includes('optgroup label="代理 · 中国 广东"'), '节点应按地区分组');
assert.ok(ctx.proxyChoiceLabel(list[0]).includes('中国 广东'), '选项文案应包含地区');
assert.ok(ctx.proxyChoiceLabel(list[0]).includes('中国 广东 深圳 住宅'), '选项文案应包含省市区信息');
ctx.proxyData = { health: { max_bindings_per_proxy: 1 }, proxies: list, bindings: { u1: { mode: 'region', region: 'CN|广东', proxy_id: 'a', auto: true } } };
const account = ctx.accountProxyHTML('u1');
assert.ok(account.includes('value="region:CN|广东"'), '固定地区绑定应在账号下拉里保留地区选项');
assert.ok(account.includes('固定地区'), '账号下拉应显示固定地区');
assert.ok(account.includes('当前 A'), '账号下拉应显示当前节点');
console.log('OK');`
	f, err := os.CreateTemp(t.TempDir(), "proxyregion-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput(); err != nil {
		t.Fatalf("proxy region grouping test failed: %v\n%s", err, out)
	}
}
