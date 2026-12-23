package panel

// 模型缓存时间统计的前端行为测试（node + vm，与其它 app.js 切片测试同做法）：
// 1) 手动按模型 TTL 文本域（每行「模型=时长」）收集成对象，空 = 显式清空（null）；
// 2) loadCacheStats 渲染每模型行，样本不足时显示原因。

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const cacheStatFrontendScript = `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');

// ── collectConfig 切片 ──
const cs = src.indexOf('const CFG_MAP =');
const ce = src.indexOf('/* Go 时长字段即时校验');
if (cs < 0 || ce < 0) throw new Error('config helpers not found');
const elements = {
  session_model_ttl: { type: 'textarea', value: 'DeepSeek-V4.1-Flash=15m\nglobal:glm-5.3=1h\n' },
  session_smart_ttl: { type: 'checkbox', checked: true },
  session_min_samples: { type: 'number', value: '30' },
  session_auto_apply_interval: { type: 'text', value: '12h' },
  session_eval_interval: { type: 'text', value: '15m' },
  ttl: { type: 'text', value: '45m' },
};
const form = { elements };
const ctx = { $: () => form, String, Number, Object, Array, JSON };
vm.createContext(ctx);
vm.runInContext(src.slice(cs, ce) + '\nthis.collectConfig = collectConfig; this.CFG_MAP = CFG_MAP;', ctx);
const got = ctx.collectConfig();

// 清空文本域 → 显式 null。
elements.session_model_ttl.value = '';
const cleared = ctx.collectConfig();

// ── loadCacheStats 切片 ──
const ls = src.indexOf('function fmtDurMs');
const le = src.indexOf('/* 默认网关档位不支持提示');
if (ls < 0 || le < 0) throw new Error('cache stats helpers not found');
const box = { innerHTML: '' };
const statCtx = {
  $: () => box,
  esc: s => String(s == null ? '' : s),
  api: async () => ({ data: {
    smart_ttl: true, global_ttl_ms: 1800000, auto_apply_interval_ms: 21600000,
    sample_window_ms: 259200000, min_samples: 20, change_threshold_percent: 20,
    updated_at: '2026-12-01T00:00:00Z',
    models: [
      { model: 'cn:m1', valid_samples: 25, invalid_samples: 6, valid_p90_ms: 60000, valid_max_ms: 2400000,
        active_valid_samples: 300, invalid_p25_ms: 3600000, has_upper: true, suggestion_ms: 3000000,
        effective_ms: 3000000, source: 'auto', last_valid: '2026-12-01T03:00:00Z',
        last_invalid: '2026-12-01T02:00:00Z', next_change_at: '2026-12-01T06:00:00Z' },
      { model: 'cn:m2', valid_samples: 3, invalid_samples: 0, has_upper: false,
        effective_ms: 1800000, source: 'global', insufficient: '有效样本不足' },
    ],
  } }),
};
vm.createContext(statCtx);
vm.runInContext(src.slice(ls, le) + '\nthis.loadCacheStats = loadCacheStats;', statCtx);
statCtx.loadCacheStats().then(() => {
  console.log(JSON.stringify({
    got, cleared, html: box.innerHTML,
    hasMap: ['session_smart_ttl', 'session_model_ttl', 'session_auto_apply_interval', 'session_eval_interval',
      'session_sample_window', 'session_min_samples', 'session_change_threshold_percent']
      .every(k => k in ctx.CFG_MAP),
  }));
});
`

func TestCacheStatFrontend(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; cache stat frontend test skipped")
	}
	f, err := os.CreateTemp(t.TempDir(), "cachestat-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(cacheStatFrontendScript); err != nil {
		t.Fatal(err)
	}
	f.Close()
	raw, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("cache stat node test failed: %v\n%s", err, raw)
	}
	var out struct {
		Got     map[string]any `json:"got"`
		Cleared map[string]any `json:"cleared"`
		HTML    string         `json:"html"`
		HasMap  bool           `json:"hasMap"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析 node 输出失败: %v\n%s", err, raw)
	}
	if !out.HasMap {
		t.Error("CFG_MAP 缺少模型缓存时间统计字段")
	}
	ss, _ := out.Got["session_sticky"].(map[string]any)
	if ss == nil {
		t.Fatalf("collectConfig 未产出 session_sticky: %+v", out.Got)
	}
	mt, _ := ss["model_ttl"].(map[string]any)
	if mt == nil || mt["deepseek-v4.1-flash"] != "15m" || mt["global:glm-5.3"] != "1h" {
		t.Errorf("model_ttl 收集不对: %+v", ss["model_ttl"])
	}
	if ss["smart_ttl"] != true || ss["min_samples"] != float64(30) ||
		ss["auto_apply_interval"] != "12h" || ss["eval_interval"] != "15m" || ss["ttl"] != "45m" {
		t.Errorf("session_sticky 其它字段不对: %+v", ss)
	}
	ssClear, _ := out.Cleared["session_sticky"].(map[string]any)
	if v, ok := ssClear["model_ttl"]; !ok || v != nil {
		t.Errorf("空文本域应显式发 null 清空，got %v (present=%v)", v, ok)
	}
	for _, want := range []string{"cn:m1", "cn:m2", "自动", "全局", "样本不足", "有效最大", "失效 P25", "建议 TTL", "最近有效", "最近失效", "未计入"} {
		if !strings.Contains(out.HTML, want) {
			t.Errorf("统计表格缺少 %q:\n%s", want, out.HTML)
		}
	}
}
