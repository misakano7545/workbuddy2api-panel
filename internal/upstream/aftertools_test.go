package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

func atRolesOf(t *testing.T, raw []byte) []string {
	t.Helper()
	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("body 不是 JSON: %v", err)
	}
	out := make([]string, 0, len(obj.Messages))
	for _, m := range obj.Messages {
		r, _ := m["role"].(string)
		out = append(out, r)
	}
	return out
}

// TestReplyAfterToolsInsertsBetweenToolAndTrailingUser 锁定 11153 修复形态：
// 在「工具结果 + 尾部 user」之间插一条空 assistant，其余消息逐字不动。
func TestReplyAfterToolsInsertsBetweenToolAndTrailingUser(t *testing.T) {
	in := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"tool","tool_call_id":"c1","content":"ok"},{"role":"user","content":"continue"}]}`)
	out, ok := ReplyAfterTools(in)
	if !ok {
		t.Fatal("期望命中修复")
	}
	got := roleList(atRolesOf(t, out))
	want := "user,tool,assistant,user"
	if got != want {
		t.Fatalf("roles=%s want %s", got, want)
	}
	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Messages[2]["role"] != "assistant" || obj.Messages[2]["content"] != "" {
		t.Fatalf("插入的消息应为空 assistant: %#v", obj.Messages[2])
	}
	if obj.Messages[3]["content"] != "continue" {
		t.Fatalf("尾部 user 被改动: %#v", obj.Messages[3])
	}
}

// TestReplyAfterToolsLeavesOtherShapes 只认「工具结果后直接跟 user」；其他结束形态原样不动。
func TestReplyAfterToolsLeavesOtherShapes(t *testing.T) {
	cases := map[string]string{
		"end-with-assistant": `{"messages":[{"role":"tool","content":"ok"},{"role":"assistant","content":"x"}]}`,
		"end-with-tool":      `{"messages":[{"role":"user","content":"hi"},{"role":"tool","content":"ok"}]}`,
		"all-user":           `{"messages":[{"role":"user","content":"hi"}]}`,
		"not-json":           `not json`,
		"no-messages":        `{"model":"m"}`,
	}
	for name, body := range cases {
		if out, ok := ReplyAfterTools([]byte(body)); ok {
			t.Errorf("%s: 不应命中修复，got %s", name, out)
		}
	}
}

// TestIsAfterToolsRefusedAndClassify 11153 两种表述都识别；分类归请求级参数错误
// （不落 ErrClient 让全池轮转）。
func TestIsAfterToolsRefusedAndClassify(t *testing.T) {
	bodies := []string{
		`{"code":11153,"msg":"the conversation must end with a user message"}`,
		`{"code":11153}`,
		`{"error":{"message":"input must end with a user message"}}`,
	}
	for _, b := range bodies {
		if !IsAfterToolsRefused(b) {
			t.Errorf("应识别 11153: %s", b)
		}
		if k := Classify(400, b); k != ErrBadParams {
			t.Errorf("Classify(%s)=%v want ErrBadParams", b, k)
		}
	}
	if IsAfterToolsRefused(`{"code":11148,"msg":"tool results do not match"}`) {
		t.Error("11148 不应被认成 11153")
	}
	if IsAfterToolsRefused(`{"code":111530,"msg":"totally unrelated"}`) {
		t.Error("111530 这类更长数字不应误命中")
	}
	if IsAfterToolsRefused(`plain text ok`) {
		t.Error("无关文本不应命中")
	}
}

// TestAfterToolsMemory 记住的模型先修好；未记住的原样返回；Reset 后清空。
func TestAfterToolsMemory(t *testing.T) {
	ResetAfterToolsMemory()
	defer ResetAfterToolsMemory()
	in := []byte(`{"messages":[{"role":"tool","content":"ok"},{"role":"user","content":"go"}]}`)
	if got := ReplyAfterToolsIfKnown("m-unremembered", in); string(got) != string(in) {
		t.Fatalf("未记住模型不应改写: %s", got)
	}
	RememberAfterTools(" m-remembered ")
	if !AfterToolsRemembered("m-remembered") {
		t.Fatal("Remember 未生效")
	}
	got := ReplyAfterToolsIfKnown("m-remembered", in)
	if roles := roleList(atRolesOf(t, got)); roles != "tool,assistant,user" {
		t.Fatalf("记住后应插入空 assistant: %s", roles)
	}
	// 已修好的形态再走一遍必须幂等，不再插第二条。
	again := ReplyAfterToolsIfKnown("m-remembered", got)
	if string(again) != string(got) {
		t.Fatalf("重复应用应幂等: %s", again)
	}
	ResetAfterToolsMemory()
	if AfterToolsRemembered("m-remembered") {
		t.Fatal("Reset 未清空")
	}
}

func roleList(roles []string) string { return strings.Join(roles, ",") }
