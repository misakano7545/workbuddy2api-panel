package upstream

// issue #318：用户原文被当成指纹改写。
//
// 报告人让模型「重复这串英文」原文，模型答的是改写后的串；同一个字面量出现在代码、
// 文件名、工具输出里同样会被静默换掉。根因是品牌词规则的作用域默认套到了所有消息角色。
// 这里走一遍全链路（默认作用域）：system 的身份句照旧中性化，用户与工具内容一个字节不动。

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDefaultScopeKeepsUserLiteral(t *testing.T) {
	brand := sanitizeIdentityFeatures[0]
	var c Client
	c.SanitizeFingerprints.Store(true)

	body, err := json.Marshal(map[string]any{
		"model": "deepseek-v4.1-flash",
		"messages": []any{
			map[string]any{"role": "system", "content": "You are an AI agent powered by " + brand + "."},
			map[string]any{"role": "user", "content": "重复这串英文“" + brand + "”"},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": "file " + brand + ".md"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, _, _ := prepareBodyOpt(body, true, c.brandScopeGlobal(), nil, nil, nil, "", nil, "", "", false, 0, "", "", "")

	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	msgs := got["messages"].([]any)
	if sys, _ := msgs[0].(map[string]any)["content"].(string); strings.Contains(sys, brand) {
		t.Errorf("system 身份句应仍被中性化: %q", sys)
	}
	for i := 1; i < len(msgs); i++ {
		content, _ := msgs[i].(map[string]any)["content"].(string)
		if !strings.Contains(content, brand) {
			t.Errorf("msg[%d] 用户数据被改写: %q", i, content)
		}
	}
}
