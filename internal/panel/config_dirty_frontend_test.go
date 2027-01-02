package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigSaveButtonTracksChanges(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	script := `const fs=require('fs'),vm=require('vm'),assert=require('assert/strict');
const src=fs.readFileSync(process.argv[2],'utf8');
const start=src.indexOf('const CFG_MAP'),end=src.indexOf('/* ── 添加账号');
assert(start>=0 && end>start);
const field=type=>({type,_value:'',get value(){return this._value},set value(v){this._value=String(v)}});
const elements={user_agent:field('text'),timeout_seconds:field('number'),
 checkin_enabled:field('checkbox'),models_hidden:field('text'),api_key:field('password')};
const radios=['client','level','all'].map(value=>({value,checked:false}));
const listeners={};
const form={elements,addEventListener:(event,fn)=>{listeners[event]=fn},
 querySelectorAll:()=>radios,querySelector:()=>radios.find(r=>r.checked)};
const button={disabled:true};
const hosts={cfgForm:form,btnCfgSave:button,cfgPath:{},cfgKey:elements.api_key,cfgNote:{},btnEye:{},btnCfgReload:{}};
let config={upstream:{user_agent:'agent',timeout_seconds:60},
 schedule:{checkin_enabled:false},models:{hidden:[]},thinking:{client_priority:true}};
let posts=0,failRead=false,post=async()=>({});
const ctx={cfgLoaded:null,$:id=>hosts[id]||null,document:{querySelectorAll:()=>[]},
 api:async(_,options)=>{
  if(options?.method==='POST') {
   posts++;
   const result=await post();
   config=JSON.parse(options.body);
   return result;
  }
  if(failRead) throw Error('read failed');
  return {config,environment_managed_fields:[]};
 },toast(){},loadOverview(){},localStorage:{setItem(){}},LS_KEY:'test'};
vm.createContext(ctx);vm.runInContext(src.slice(start,end),ctx);
ctx.loadCacheStats=()=>{};ctx.refreshEffortDowngradeNote=()=>{};
const input=name=>listeners.input({target:elements[name]});
const change=name=>listeners.change({target:elements[name]||{name}});
const submit=()=>form.onsubmit({preventDefault(){}});
(async()=>{
 failRead=true;await ctx.loadConfig();assert.equal(button.disabled,true,'initial read failure');
 failRead=false;await ctx.loadConfig();assert.equal(button.disabled,true,'loaded configuration');
 await submit();assert.equal(posts,0,'unchanged form must not submit');
 elements.user_agent.value='changed';input('user_agent');assert.equal(button.disabled,false);
 elements.user_agent.value=' agent ';input('user_agent');assert.equal(button.disabled,true,'trimmed text unchanged');
 elements.timeout_seconds.value='060';input('timeout_seconds');assert.equal(button.disabled,true,'same numeric value');
 elements.timeout_seconds.value='';input('timeout_seconds');assert.equal(button.disabled,true,'omitted value does not change configuration');
 elements.checkin_enabled.checked=true;change('checkin_enabled');assert.equal(button.disabled,false,'checkbox');
 elements.checkin_enabled.checked=false;change('checkin_enabled');assert.equal(button.disabled,true);
 radios.forEach(r=>r.checked=r.value==='all');change('thinking_mode');assert.equal(button.disabled,false,'radio');
 radios.forEach(r=>r.checked=r.value==='client');change('thinking_mode');assert.equal(button.disabled,true);
 elements.models_hidden.value='model-a';input('models_hidden');assert.equal(button.disabled,false,'list');
 elements.models_hidden.value='';input('models_hidden');assert.equal(button.disabled,true);
 elements.user_agent.value='changed';input('user_agent');
 let rejectPost;post=()=>new Promise((_,reject)=>{rejectPost=reject});
 const saving=submit();assert.equal(button.disabled,true,'saving');
 input('user_agent');assert.equal(button.disabled,true,'input cannot enable during save');
 await submit();assert.equal(posts,1,'duplicate submit ignored');
 rejectPost(Error('write failed'));await saving;assert.equal(button.disabled,false,'failed save can retry');
 post=async()=>({});await submit();assert.equal(posts,2);assert.equal(button.disabled,true,'successful save');
 await submit();assert.equal(posts,2,'saved configuration must not resubmit');
 elements.user_agent.value='another';input('user_agent');assert.equal(button.disabled,false);
 await hosts.btnCfgReload.onclick();assert.equal(button.disabled,true,'reload resets comparison');
 assert.equal(elements.user_agent.value,'changed');
 console.log('config save state checks passed');
})().catch(e=>{console.error(e);process.exit(1)});`
	path := filepath.Join(t.TempDir(), "config-dirty.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, path, "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "config save state checks passed") {
		t.Fatalf("configuration lifecycle checks did not finish:\n%s", out)
	}
}
