package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeviceTokenLimitFormDefaults(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	script := `const fs=require('fs'),vm=require('vm'),assert=require('assert/strict');
const src=fs.readFileSync(process.argv[2],'utf8');
const start=src.indexOf('const CFG_MAP'),end=src.indexOf('/* Go 时长字段即时校验');
assert(start>=0 && end>start);
const field=()=>({type:'number',_value:'',get value(){return this._value},set value(v){this._value=String(v)}});
const limit=field(),timeout=field();
const form={elements:{device_token_max_len:limit,timeout_seconds:timeout}};
const hosts={cfgForm:form,cfgPath:{},cfgKey:{},cfgNote:{},btnCfgSave:{}};
let config;
const ctx={cfgLoaded:null,$:id=>hosts[id],api:async()=>({config}),markDurationFields(){},
 toast:message=>{throw Error(message)}};
vm.createContext(ctx);vm.runInContext(src.slice(start,end),ctx);
ctx.loadCacheStats=()=>{};ctx.refreshEffortDowngradeNote=()=>{};
(async()=>{
 for(const value of [undefined,0,4096,65536]) {
  config={upstream:{device_token_max_len:value}};
  await ctx.loadConfig();
  assert.equal(limit.value,value==null || value===0 ? '' : String(value));
 }
 for(const [value,expected] of [['',0],['0',0],['4096',4096]]) {
  limit.value=value;
  const submitted=ctx.collectConfig();
  assert.equal(submitted.upstream.device_token_max_len,expected);
  assert.equal(Object.hasOwn(submitted.upstream,'timeout_seconds'),false);
  config=submitted;await ctx.loadConfig();
  assert.equal(limit.value,expected===0 ? '' : String(expected),'save and reload');
 }
 console.log('device token form checks passed');
})().catch(e=>{console.error(e);process.exit(1)});`
	path := filepath.Join(t.TempDir(), "device-token-form.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, path, "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "device token form checks passed") {
		t.Fatalf("device token form checks did not finish:\n%s", out)
	}
}
