package panel

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/ratelimit"
)

func TestConfigSaveRefreshesFallbackChain(t *testing.T) {
	fallback := map[string]string{"m1": "old"}
	tr := ratelimit.NewTracker(ratelimit.TrackerConfig{
		Path: filepath.Join(t.TempDir(), "limits.json"),
		Deps: ratelimit.Deps{
			Models:   func(string) []string { return []string{"m1"} },
			Fallback: func() map[string]string { return fallback },
		},
	})
	tr.Refresh()
	p := pool.New("")
	t.Cleanup(p.Close)
	fail := false
	pn := New(Config{
		Pool: p, ModelLimits: tr, APIKey: "test-key",
		SaveConfig: func(raw []byte) ([]string, error) {
			if fail {
				return nil, fmt.Errorf("config is read-only")
			}
			var submitted struct {
				Pool struct {
					Fallback map[string]string `json:"model_fallback"`
				} `json:"pool"`
			}
			if err := json.Unmarshal(raw, &submitted); err != nil {
				return nil, err
			}
			fallback = submitted.Pool.Fallback
			return nil, nil
		},
	})
	if got := tr.NextChainTarget("cn", "m1", nil); got != "old" {
		t.Fatalf("initial target = %q", got)
	}
	for _, tc := range []struct{ body, want string }{
		{`{"pool":{"model_fallback":{"cn:m1":"new"}}}`, "new"},
		{`{"pool":{"model_fallback":{}}}`, ""},
	} {
		code, body := mlDo(t, pn, "POST", "/panel/api/config", tc.body)
		if code != 200 {
			t.Fatalf("save status=%d body=%s", code, body)
		}
		// 无需 GET ?refresh=1 或定时器，实际请求使用的链缓存也应立即更新。
		if got := tr.NextChainTarget("cn", "m1", nil); got != tc.want {
			t.Fatalf("target = %q, want %q", got, tc.want)
		}
	}
	fail = true
	code, _ := mlDo(t, pn, "POST", "/panel/api/config", `{"pool":{"model_fallback":{"m1":"rejected"}}}`)
	if code != 400 || tr.NextChainTarget("cn", "m1", nil) != "" {
		t.Fatal("failed save changed the active fallback chain")
	}
}

func TestFallbackEditorFrontend(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	const script = `
const fs = require('fs'), vm = require('vm'), assert = require('assert/strict');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('// 路由表独立编辑'), end = src.indexOf('function mrlEventSourceLabel', start);
assert(start >= 0 && end > start);
const calls = [], notices = [], classes = new Set(['on']);
let rows = [], rejectSave = false, rejectRead = false, pausedSave = null, refreshes = 0;
const save = { disabled: false }, cancel = { disabled: false }, open = { disabled: false };
const body = {
  appendChild(row) { rows.push(row); },
  set innerHTML(v) { assert.equal(v, ''); rows = []; },
  querySelectorAll() { return rows; },
  querySelector() { return rows[0]?.querySelector('[data-fallback-from]'); },
};
const error = { textContent: '' };
const veil = {
  classList: { add(c) { classes.add(c); }, remove(c) { classes.delete(c); } },
  querySelectorAll() { return [save, cancel, ...rows.flatMap(r => r.inputs)]; },
};
function row(from, to) {
  const inputs = [{ value: from, focus() {} }, { value: to }];
  return { inputs, querySelector(s) { return inputs[s === '[data-fallback-to]' ? 1 : 0]; } };
}
const els = { mrlFallbackBody: body, mrlFallbackError: error, mrlFallbackVeil: veil,
  btnMrlFallbackSave: save, btnMrlFallbackCancel: cancel, btnMrlFallback: open };
const ctx = {
  $: id => els[id], mrlFallback: {}, esc: s => String(s).replaceAll('"', '&quot;'),
  document: { createElement() {
    const r = row('', '');
    Object.defineProperty(r, 'innerHTML', { set(html) {
      const vals = [...html.matchAll(/value="([^"]*)"/g)].map(m => m[1]);
      r.inputs.forEach((el, i) => el.value = vals[i]);
    } });
    return r;
  } },
  toast: (...args) => notices.push(args),
  renderMrlFoot() { refreshes++; },
  async loadModelLimits() { refreshes++; }, async loadOverview() { refreshes++; },
  async api(path, options) {
    calls.push([path, options]);
    if (path === 'model_limits') {
      if (rejectRead) throw new Error('offline');
      return { fallback: { 'global:m1': 'm3', m1: 'm2' } };
    }
    assert.equal(path, 'config');
    if (rejectSave) throw new Error('disk full');
    if (pausedSave) await pausedSave;
    return { ok: true };
  },
};
vm.createContext(ctx);
vm.runInContext(src.slice(start, end), ctx);
const plain = v => JSON.parse(JSON.stringify(v));
(async () => {
  assert.deepEqual(plain(ctx.mrlFallbackTable([[' m1 ', ' m2 '], ['global:m1', 'm3'], ['', '']])), { m1: 'm2', 'global:m1': 'm3' });
  assert.deepEqual(plain(ctx.mrlFallbackTable([['__proto__', 'm2']])), { ['__proto__']: 'm2' });
  for (const input of [ [['m1','']], [['','m2']], [['m1','m1']], [['cn:m1','m1']],
    [['m 1','m2']], [['m1','m 2']], [['m*','m2']], [['cn:','m2']], [['bad:m1','m2']],
    [['m1','global:m2']], [['m1','m2'],[' m1 ','m3']] ]) {
    assert.throws(() => ctx.mrlFallbackTable(input));
  }
  await ctx.openMrlFallback();
  assert.equal(open.disabled, false);
  assert.deepEqual(rows.map(r => r.inputs.map(i => i.value)), [['global:m1','m3'],['m1','m2']]);
  assert(classes.has('on'));
  rows = [row('m1', 'm2'), row('m1', 'm3')];
  const beforeInvalid = calls.length;
  await ctx.saveMrlFallback();
  assert.equal(calls.length, beforeInvalid);
  assert.match(error.textContent, /来源模型重复/);
  rows = [row('cn:m1', 'm4')];
  rejectSave = true;
  await ctx.saveMrlFallback();
  assert.match(error.textContent, /disk full/);
  assert(classes.has('on'));
  assert.equal(rows[0].inputs[1].value, 'm4');
  assert.equal(save.disabled, false);
  rejectSave = false;
  let release;
  pausedSave = new Promise(resolve => { release = resolve; });
  const pending = ctx.saveMrlFallback();
  assert.equal(save.disabled, true);
  assert.equal(cancel.disabled, true);
  const beforeDouble = calls.length;
  await ctx.saveMrlFallback();
  assert.equal(calls.length, beforeDouble);
  release();
  await pending;
  pausedSave = null;
  assert(!classes.has('on'));
  assert.deepEqual(JSON.parse(calls.at(-1)[1].body), { pool: { model_fallback: { 'cn:m1': 'm4' } } });
  assert.equal(refreshes, 3);
  assert.equal(error.textContent, '');
  rows = [];
  await ctx.saveMrlFallback();
  assert.deepEqual(JSON.parse(calls.at(-1)[1].body), { pool: { model_fallback: {} } });
  classes.delete('on');
  rejectRead = true;
  await ctx.openMrlFallback();
  assert(!classes.has('on'));
  assert.equal(open.disabled, false);
  assert.match(notices.at(-1)[0], /offline/);
})().catch(e => { console.error(e); process.exitCode = 1; });
`
	path := filepath.Join(t.TempDir(), "fallback-editor.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("fallback editor failed: %v\n%s", err, out)
	}
}
