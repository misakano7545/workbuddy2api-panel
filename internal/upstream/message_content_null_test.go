// message_content_null_test.go messages[].content 的 null/缺失/[] 归一化。
//
// 生态同型缺陷（TraeWorkAssistant#299 实测矩阵）：上游只认 content:""，
// JSON null、缺 content 字段、空数组 [] 一律 400 code=4001 param is invalid，
// 且换号重试无效——报错看着像「模型坏了」。本仓此前只在 sanitize 里净化文本，
// 不修结构，原样透传必 400。
package upstream

import (
	"encoding/json"
	"testing"
)

func TestNormalizeMessageContent(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // 归一后 content 的 JSON 写法
	}{
		{"content:null → 空串", `{"role":"assistant","content":null}`, `""`},
		{"缺 content 字段 → 空串", `{"role":"assistant"}`, `""`},
		{"content:[] → 空串", `{"role":"assistant","content":[]}`, `""`},
		{"content:null + 非空 tool_calls → 空串", `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"Read","arguments":"{}"}}]}`, `""`},
		{"system 消息同样归一", `{"role":"system","content":null}`, `""`},
		{"user 消息同样归一", `{"role":"user","content":[]}`, `""`},
		{"content:\"\" 原样", `{"role":"assistant","content":""}`, `""`},
		{"字符串 content 原样", `{"role":"user","content":"hi"}`, `"hi"`},
		{"多模态 parts 原样", `{"role":"user","content":[{"type":"text","text":"hi"}]}`, `[{"text":"hi","type":"text"}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// sanitize=false：归一与脱敏开关解耦（同 normalizeRoles 口径）。
			body := `{"model":"deepseek-v4.1-flash","messages":[` + tc.body + `]}`
			out := PrepareBodyOptWithEfforts([]byte(body), false, nil)
			var obj map[string]any
			if err := json.Unmarshal(out, &obj); err != nil {
				t.Fatalf("unmarshal: %v (out=%s)", err, out)
			}
			msgs, _ := obj["messages"].([]any)
			if len(msgs) != 1 {
				t.Fatalf("消息数变了：%d (out=%s)", len(msgs), out)
			}
			msg, _ := msgs[0].(map[string]any)
			got, err := json.Marshal(msg["content"])
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("content = %s, want %s", got, tc.want)
			}
		})
	}

	// messages 缺失 / 空数组 / 非对象元素：不 panic、不做多余改写。
	for _, body := range []string{`{"model":"m"}`, `{"model":"m","messages":[]}`, `{"model":"m","messages":["str",42]}`} {
		out := PrepareBodyOptWithEfforts([]byte(body), false, nil)
		var obj map[string]any
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Errorf("body=%s: unmarshal: %v (out=%s)", body, err, out)
		}
	}
}

// TestNormalizeMessageContentUnit 直接打归一函数：非对象消息跳过、其余字段不动。
func TestNormalizeMessageContentUnit(t *testing.T) {
	obj := map[string]any{"messages": []any{
		"not-a-map",
		map[string]any{"role": "user", "content": nil, "name": "alice"},
		map[string]any{"role": "assistant", "content": []any{}},
		map[string]any{"role": "user", "content": "keep"},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": nil},
	}}
	normalizeMessageContent(obj)
	msgs := obj["messages"].([]any)
	if c, _ := msgs[1].(map[string]any)["content"].(string); c != "" {
		t.Errorf("nil content = %q, want 空串", c)
	}
	if n, _ := msgs[1].(map[string]any)["name"].(string); n != "alice" {
		t.Errorf("name 字段被改：%q", n)
	}
	if c, _ := msgs[2].(map[string]any)["content"].(string); c != "" {
		t.Errorf("空数组 content = %v, want 空串", msgs[2].(map[string]any)["content"])
	}
	if c, _ := msgs[3].(map[string]any)["content"].(string); c != "keep" {
		t.Errorf("keep content = %q", c)
	}
	if c, _ := msgs[4].(map[string]any)["content"].(string); c != "" {
		t.Errorf("tool nil content = %q, want 空串", c)
	}
}
