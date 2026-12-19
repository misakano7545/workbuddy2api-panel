package orderedjson

import (
	"encoding/json"
	"testing"
)

// TestMarshalKeepsSourceKeyOrder 钉住核心契约：对象键序跟随 src 的插入序，
// 而不是 Go map 的字典序（官方 5.13.1 抓包：顶层 model/messages/temperature/…）。
func TestMarshalKeepsSourceKeyOrder(t *testing.T) {
	src := []byte(`{"model":"m","messages":[],"temperature":1,"max_tokens":50,"stream":true}`)
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		t.Fatal(err)
	}
	got := string(Marshal(src, obj))
	want := `{"model":"m","messages":[],"temperature":1,"max_tokens":50,"stream":true}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestMarshalAppendsNewKeysCanonically src 里没有的新键追加在末尾，并按 canonical
// 顺序排列（stream 在 stream_options 之前、thinking 在 prompt_cache_key 之前）。
func TestMarshalAppendsNewKeysCanonically(t *testing.T) {
	src := []byte(`{"model":"m","messages":[]}`)
	obj := map[string]any{
		"model":            "m",
		"messages":         []any{},
		"prompt_cache_key": "k",
		"thinking":         map[string]any{"type": "enabled"},
		"stream_options":   map[string]any{"include_usage": true},
		"stream":           true,
	}
	got := string(Marshal(src, obj))
	want := `{"model":"m","messages":[],"stream":true,"stream_options":{"include_usage":true},"thinking":{"type":"enabled"},"prompt_cache_key":"k"}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestMarshalDoesNotEscapeHTML 对齐 Node JSON.stringify：< > & 原样输出。
func TestMarshalDoesNotEscapeHTML(t *testing.T) {
	src := []byte(`{"content":"a<b>&c"}`)
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		t.Fatal(err)
	}
	got := string(Marshal(src, obj))
	if got != `{"content":"a<b>&c"}` {
		t.Fatalf("HTML escaped: %s", got)
	}
	// 值本身是 6 个字符的反斜杠+u003c（用户真实内容）：编码后反斜杠必须仍是转义形式
	// （\\u003c），不得被误当成 HTML 转义还原成 <。
	lit := map[string]any{"content": "\\" + "u003c"}
	if g := string(Marshal([]byte(`{"content":"x"}`), lit)); g != `{"content":"\\u003c"}` {
		t.Fatalf("literal backslash-u mangled: %s", g)
	}

}

// TestMarshalNewObjectUsesCanonicalMessageOrder 无 src 顺序信息的新对象：消息对象
// （带 role）按官方消息键序输出（role 在前），其余对象按字典序。
func TestMarshalNewObjectUsesCanonicalMessageOrder(t *testing.T) {
	obj := map[string]any{
		"content":               "hi",
		"role":                  "user",
		"agent":                 "cli",
		"conversationRequestId": "r1",
	}
	got := string(Marshal(nil, obj))
	want := `{"role":"user","content":"hi","agent":"cli","conversationRequestId":"r1"}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestMarshalArrayAlignmentAfterRewrite 数组长度/顺序变化（裁剪历史、补 system、
// tool 配对重排）后仍按签名找回对应元素的原键序。
func TestMarshalArrayAlignmentAfterRewrite(t *testing.T) {
	src := []byte(`{"messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"}]}`)
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		t.Fatal(err)
	}
	// 前面插入一条 system，末尾再补一条 user：assistant 的 content 仍在 role 之后。
	obj["messages"] = []any{
		map[string]any{"role": "system", "content": "s"},
		map[string]any{"role": "user", "content": "u1"},
		map[string]any{"role": "assistant", "content": "a1"},
		map[string]any{"role": "user", "content": "u2"},
	}
	got := string(Marshal(src, obj))
	want := `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestMarshalFallsBackToSortedOnBadSrc src 不是合法 JSON 时退化为字典序，不 panic。
func TestMarshalFallsBackToSortedOnBadSrc(t *testing.T) {
	obj := map[string]any{"b": 1, "a": 2}
	if got := string(Marshal([]byte("not json"), obj)); got != `{"a":2,"b":1}` {
		t.Fatalf("bad src fallback: %s", got)
	}
	if got := string(Marshal(nil, obj)); got != `{"a":2,"b":1}` {
		t.Fatalf("nil src fallback: %s", got)
	}
}

// TestMarshalScalarsAndNested 标量/嵌套值与原语义一致（数字格式、布尔、null、转义）。
func TestMarshalScalarsAndNested(t *testing.T) {
	src := []byte(`{"n":1.5,"b":false,"z":null,"s":"a\"b\\c\n","arr":[1,"x",true]}`)
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		t.Fatal(err)
	}
	got := string(Marshal(src, obj))
	want := `{"n":1.5,"b":false,"z":null,"s":"a\"b\\c\n","arr":[1,"x",true]}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestMarshalRawMessageObject kimi_tools 路径的 map[string]json.RawMessage 也要保序。
func TestMarshalRawMessageObject(t *testing.T) {
	src := []byte(`{"model":"kimi","tools":[]}`)
	raw := map[string]json.RawMessage{
		"model": json.RawMessage(`"kimi"`),
		"tools": json.RawMessage(`[{"type":"function"}]`),
		"extra": json.RawMessage(`1`),
	}
	got := string(Marshal(src, raw))
	want := `{"model":"kimi","tools":[{"type":"function"}],"extra":1}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
