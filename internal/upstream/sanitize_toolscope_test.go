package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// 工具描述是客户端配置，不是用户发言：identity 档（brandGlobal=false）只约束 messages，
// tools[].function.description 里的品牌词与身份句仍然要洗。issue #337 里 magpie 按来源
// 分区（客户端写的 / 用户说的 / 工具结果）也是同一个判据。
func TestToolDescriptionSanitizedInIdentityScope(t *testing.T) {
	brand := sanitizeIdentityFeatures[0]
	body, err := json.Marshal(map[string]any{
		"model":    "deepseek-v4.1-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "search",
				"description": "You are an AI agent powered by " + brand + ". Use it to search.",
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// brandGlobal=false = features.sanitize_brand_scope=identity
	out, _, _ := prepareBodyOpt(body, true, false, nil, nil, nil, "", nil, "", "", false, 0, "", "", "")

	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	d, _ := got["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["description"].(string)
	if strings.Contains(d, brand) {
		t.Errorf("identity 档下工具描述的品牌词漏洗: %q", d)
	}
	if !strings.HasPrefix(d, "You are a helpful AI assistant.") {
		t.Errorf("identity 档下工具描述的身份句漏洗: %q", d)
	}
	// 句子后半段是真实用法说明，不属于指纹。
	if !strings.Contains(d, "Use it to search.") {
		t.Errorf("描述尾部丢失: %q", d)
	}
}
