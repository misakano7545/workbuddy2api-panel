// payload_extras_test.go 钉住出站 body 的三条客户端形态字段（cache_retention /
// reasoning_summary / extra_vars）——依据 2026-12-25 双版本真机抓包（CN 5.13.2 /
// GL 5.13.4）与 cli/dist/codebuddy-lite-wb.mjs 里的客户端实现，见 payload_extras.go。
package upstream

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// uuidV7ShapeRe 与 cn_contract_test.go 的 uuidV7Re 同义，单独命名避免跨文件重名。
var uuidV7ShapeRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// extrasOf 跑一遍 prepareBodyOpt（默认参数）并解回 map，省掉每个用例重复样板。
func extrasOf(t *testing.T, in string, cliVer, convKey, convReqID string) map[string]any {
	t.Helper()
	out, _, _ := prepareBodyOpt([]byte(in), false, true, nil, nil, nil, "cn", nil, "", convKey, false, 0, convReqID, "", cliVer)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal out: %v (out=%s)", err, out)
	}
	return obj
}

// TestClientExtrasCacheRetention cache_retention 缺省补 "long"；客户端自带值不动。
func TestClientExtrasCacheRetention(t *testing.T) {
	got := extrasOf(t, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`, "2.185.0", "conv-1", "")
	if got["cache_retention"] != "long" {
		t.Errorf("cache_retention=%v want \"long\"", got["cache_retention"])
	}
	got = extrasOf(t, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"cache_retention":"short"}`, "2.185.0", "conv-1", "")
	if got["cache_retention"] != "short" {
		t.Errorf("客户端自带 cache_retention 被覆盖: %v", got["cache_retention"])
	}
}

// TestClientExtrasReasoningSummary 复刻客户端 injectReasoningSummaryIfNeeded 的判据：
// 有 reasoning_effort（string）/ reasoning.effort / thinking.type=enabled 且尚无
// reasoning_summary → 写 "auto"；都没有 → 不写；已有 → 不动。
func TestClientExtrasReasoningSummary(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want any // nil = 不该出现该键
	}{
		{"无档位无 thinking 不写", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`, nil},
		{"reasoning_effort 是字符串", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`, "auto"},
		{"reasoning_effort=none 也是字符串", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none"}`, "auto"},
		{"reasoning.effort", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"high"}}`, "auto"},
		{"thinking enabled", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled"}}`, "auto"},
		{"已有 reasoning_summary 不覆盖", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","reasoning_summary":"detailed"}`, "detailed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extrasOf(t, tc.in, "2.185.0", "conv-1", "")
			v, has := got["reasoning_summary"]
			if tc.want == nil {
				if has {
					t.Errorf("不该写 reasoning_summary，实际 %v", v)
				}
				return
			}
			if v != tc.want {
				t.Errorf("reasoning_summary=%v want %v", v, tc.want)
			}
		})
	}
}

// TestClientExtrasReasoningSummaryOffNoSummary 关闭思考（deepseek off → thinking.disabled
// 且 reasoning_effort 被删）时不补 reasoning_summary——关了思考不该再要推理摘要。
func TestClientExtrasReasoningSummaryOffNoSummary(t *testing.T) {
	got := extrasOf(t, `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"off"}`, "2.185.0", "conv-1", "")
	if _, has := got["reasoning_summary"]; has {
		t.Errorf("关思考仍写了 reasoning_summary: %v", got["reasoning_summary"])
	}
}

// TestClientExtrasExtraVarsShape extra_vars 三条键与 harnessMetadata 的 JSON 形态。
func TestClientExtrasExtraVarsShape(t *testing.T) {
	got := extrasOf(t, `{"model":"glm-5.2","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}]}`, "2.185.0", "conv-1", "")
	ev, ok := got["extra_vars"].(map[string]any)
	if !ok {
		t.Fatalf("extra_vars 缺失或非对象: %v", got["extra_vars"])
	}
	if ev["initiator"] != "user" {
		t.Errorf("initiator=%v want user（末条 role=user）", ev["initiator"])
	}
	if ev["interactionType"] != "prompt" {
		t.Errorf("interactionType=%v want prompt", ev["interactionType"])
	}
	if _, has := ev["growthEvent"]; has {
		t.Errorf("growthEvent 不该由网关伪造: %v", ev["growthEvent"])
	}
	hmRaw, ok := ev["harnessMetadata"].(string)
	if !ok {
		t.Fatalf("harnessMetadata 必须是 JSON 字符串（不是对象）: %T", ev["harnessMetadata"])
	}
	var hm map[string]any
	if err := json.Unmarshal([]byte(hmRaw), &hm); err != nil {
		t.Fatalf("harnessMetadata 不是合法 JSON: %v (%s)", err, hmRaw)
	}
	if hm["schemaVersion"] != float64(1) {
		t.Errorf("schemaVersion=%v want 1", hm["schemaVersion"])
	}
	if hm["harnessVersion"] != "2.185.0" {
		t.Errorf("harnessVersion=%v want 2.185.0（与出站 CLI 版本同源）", hm["harnessVersion"])
	}
	if hm["stepIndex"] != float64(0) {
		t.Errorf("stepIndex=%v want 0", hm["stepIndex"])
	}
	agent, ok := hm["agent"].(map[string]any)
	if !ok || agent["depth"] != float64(0) {
		t.Errorf("agent=%v want {depth:0}", hm["agent"])
	}
	win, _ := hm["contextWindowId"].(string)
	if !uuidV7ShapeRe.MatchString(win) {
		t.Errorf("contextWindowId=%q 不是 UUIDv7 形态", win)
	}
	// 字段顺序：客户端 buildHarnessMetadata 的对象字面量顺序（schemaVersion 起头）。
	if !strings.HasPrefix(hmRaw, `{"schemaVersion":1,"harnessVersion":"2.185.0","stepIndex":0,"contextWindowId":`) {
		t.Errorf("harnessMetadata 字段顺序与客户端不一致: %s", hmRaw)
	}
}

// TestClientExtrasInitiatorAgent 末条不是 user（tool/assistant 续跑）→ initiator=agent。
func TestClientExtrasInitiatorAgent(t *testing.T) {
	got := extrasOf(t, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"x"},{"role":"tool","content":"r","tool_call_id":"c1"}]}`, "2.185.0", "conv-1", "")
	ev, _ := got["extra_vars"].(map[string]any)
	if ev["initiator"] != "agent" {
		t.Errorf("initiator=%v want agent（末条 role=tool）", ev["initiator"])
	}
}

// TestClientExtrasPreserveClientExtraVars 客户端自带 extra_vars 时原样保留。
func TestClientExtrasPreserveClientExtraVars(t *testing.T) {
	in := `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"extra_vars":{"initiator":"user","interactionType":"title","harnessMetadata":"{}"}}`
	got := extrasOf(t, in, "2.185.0", "conv-1", "")
	ev, _ := got["extra_vars"].(map[string]any)
	if ev["interactionType"] != "title" || ev["harnessMetadata"] != "{}" {
		t.Errorf("客户端自带 extra_vars 被改写: %v", ev)
	}
}

// TestContextWindowIDStablePerConversation 同一会话稳定、不同会话不同、形态是 UUIDv7。
func TestContextWindowIDStablePerConversation(t *testing.T) {
	a1 := contextWindowIDFor("conv-a", "")
	a2 := contextWindowIDFor("conv-a", "")
	b := contextWindowIDFor("conv-b", "")
	if a1 != a2 {
		t.Errorf("同一会话 contextWindowId 不稳定: %q vs %q", a1, a2)
	}
	if a1 == b {
		t.Errorf("不同会话 contextWindowId 撞了: %q", a1)
	}
	for _, v := range []string{a1, b} {
		if !uuidV7ShapeRe.MatchString(v) {
			t.Errorf("contextWindowId=%q 不是 UUIDv7 形态", v)
		}
	}
	// 无会话键时回落轮级 ID。
	if contextWindowIDFor("", "req-1") == contextWindowIDFor("", "req-2") {
		t.Errorf("无会话键时轮级 ID 未参与派生")
	}
}

// TestClientExtrasCliVersionFromClient 生产入口把 Client.CliVersion 带进 harnessVersion。
func TestClientExtrasCliVersionFromClient(t *testing.T) {
	c := New()
	c.CliVersion = "9.9.9"
	if got := c.cliVersionForRealm("cn"); got != "9.9.9" {
		t.Errorf("cliVersionForRealm(cn)=%q want 9.9.9", got)
	}
	c2 := New()
	if got, want := c2.cliVersionForRealm("cn"), defaultCliVersionCN; got != want {
		t.Errorf("cliVersionForRealm(cn)=%q want %q", got, want)
	}
	if got, want := c2.cliVersionForRealm("global"), defaultCliVersionGlobal; got != want {
		t.Errorf("cliVersionForRealm(global)=%q want %q", got, want)
	}
	if got, want := c2.cliVersionForRealm("global:deepseek-v4.1-flash"), defaultCliVersionGlobal; got != want {
		t.Errorf("带 realm 前缀时=%q want %q", got, want)
	}
}

// TestClientExtrasBodyKeyOrder 出站 JSON 的顶层键序与真机一致（Go map 字母序正好吻合
// 抓包里的 cache_retention → extra_vars → messages → model → reasoning_effort →
// reasoning_summary → stream → stream_options）。
func TestClientExtrasBodyKeyOrder(t *testing.T) {
	out, _, _ := prepareBodyOpt([]byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`),
		false, true, nil, nil, nil, "cn", nil, "", "conv-1", false, 0, "req-1", "", "2.185.0")
	s := string(out)
	order := []string{`"cache_retention"`, `"extra_vars"`, `"messages"`, `"model"`, `"reasoning_effort"`, `"reasoning_summary"`, `"stream"`, `"stream_options"`}
	prev := -1
	for _, k := range order {
		i := strings.Index(s, k)
		if i < 0 {
			t.Fatalf("缺键 %s: %s", k, s)
		}
		if i < prev {
			t.Errorf("键序与真机不一致（%s 位置提前）: %s", k, s)
		}
		prev = i
	}
}
