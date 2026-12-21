package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// issue #419：PreToolUse hook 注入的 developer/system 消息插在 assistant.tool_calls 与
// 首条 tool 结果之间时，repackToolResultBlocks 以前在 len(results)==0 处就 break，插入物
// 留在原位，上游判 11148（tool_mismatch）。现在只有「用户消息」（轮次边界）或下一组
// assistant.tool_calls（新组头）才会提前结束扫描。

func i419Call(id string) map[string]any {
	return map[string]any{"id": id, "type": "function",
		"function": map[string]any{"name": "f", "arguments": "{}"}}
}

func i419Asst(ids ...string) map[string]any {
	tcs := make([]any, 0, len(ids))
	for _, id := range ids {
		tcs = append(tcs, i419Call(id))
	}
	return map[string]any{"role": "assistant", "content": "", "tool_calls": tcs}
}

func i419Sig(msgs []any) string {
	var parts []string
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		role, _ := m["role"].(string)
		if tcs, ok := m["tool_calls"].([]any); ok {
			var ids []string
			for _, tci := range tcs {
				tc, _ := tci.(map[string]any)
				id, _ := tc["id"].(string)
				ids = append(ids, id)
			}
			parts = append(parts, role+".calls("+strings.Join(ids, ",")+")")
			continue
		}
		if role == "tool" {
			id, _ := m["tool_call_id"].(string)
			parts = append(parts, "tool("+id+")")
			continue
		}
		parts = append(parts, role)
	}
	return strings.Join(parts, " | ")
}

func TestRepackToolResultBlocksIssue419(t *testing.T) {
	t.Run("首条结果前的 system 后移到结果之后", func(t *testing.T) {
		in := []any{i419Asst("c00"), map[string]any{"role": "system", "content": "hook"},
			map[string]any{"role": "tool", "tool_call_id": "c00", "content": "r0"}}
		got, changed := repackToolResultBlocks(in)
		if !changed {
			t.Fatal("应重排，changed=false")
		}
		if s := i419Sig(got); s != "assistant.calls(c00) | tool(c00) | system" {
			t.Fatalf("shape = %s", s)
		}
	})

	t.Run("两条结果之间夹 developer/system：全部结果连续、插入物保持原相对顺序", func(t *testing.T) {
		in := []any{i419Asst("c00", "c01"), map[string]any{"role": "developer", "content": "a"},
			map[string]any{"role": "tool", "tool_call_id": "c00", "content": "r0"},
			map[string]any{"role": "system", "content": "b"},
			map[string]any{"role": "tool", "tool_call_id": "c01", "content": "r1"}}
		got, changed := repackToolResultBlocks(in)
		if !changed {
			t.Fatal("应重排，changed=false")
		}
		if s := i419Sig(got); s != "assistant.calls(c00,c01) | tool(c00) | tool(c01) | developer | system" {
			t.Fatalf("shape = %s", s)
		}
	})

	t.Run("确无结果：用户消息边界处停扫，原顺序返回且 changed=false", func(t *testing.T) {
		in := []any{i419Asst("c00"), map[string]any{"role": "system", "content": "hook"},
			map[string]any{"role": "user", "content": "next"}}
		got, changed := repackToolResultBlocks(in)
		if changed {
			t.Fatal("没有 tool 结果不该标记 changed")
		}
		if s := i419Sig(got); s != "assistant.calls(c00) | system | user" {
			t.Fatalf("shape = %s", s)
		}
	})

	t.Run("下一组组头不被吞掉", func(t *testing.T) {
		in := []any{i419Asst("c00"), map[string]any{"role": "system", "content": "hook"},
			i419Asst("c01"), map[string]any{"role": "tool", "tool_call_id": "c01", "content": "r1"}}
		got, changed := repackToolResultBlocks(in)
		if changed {
			t.Fatal("首组无结果、后组本来就连续：不该标记 changed")
		}
		if s := i419Sig(got); s != "assistant.calls(c00) | system | assistant.calls(c01) | tool(c01)" {
			t.Fatalf("shape = %s", s)
		}
	})

	// 走完整出站管线：developer 先被 normalizeRoles 归成 system，再由 repack 后移，
	// cleanup 不把这一对当成孤儿删掉。
	t.Run("出站管线：developer 归一化成 system 后仍被后移", func(t *testing.T) {
		body := `{"model":"m","messages":[
			{"role":"assistant","content":"","tool_calls":[{"id":"c00","type":"function","function":{"name":"f","arguments":"{}"}}]},
			{"role":"developer","content":"hook"},
			{"role":"tool","tool_call_id":"c00","content":"r0"}]}`
		out := PrepareBodyOpt([]byte(body), false)
		var obj struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Fatalf("出站不是合法 body: %v\n%s", err, out)
		}
		if len(obj.Messages) != 3 {
			t.Fatalf("消息条数 = %d，期望 3（一对 tool+1 条 system 都得留）", len(obj.Messages))
		}
		if r, _ := obj.Messages[1]["role"].(string); r != "tool" {
			t.Fatalf("第 2 条应为 tool，得到 %q", r)
		}
		if r, _ := obj.Messages[2]["role"].(string); r != "system" {
			t.Fatalf("第 3 条应为归一化后的 system，得到 %q", r)
		}
	})
}
