package upstream

import (
	"encoding/json"
	"testing"
)

// hint 层此前完全没有测试（这正是 supportsImages 丢 ok 的 bug 能活下来的原因）。
// 这里守住两条：能力断言只在目录**显式声明**时才给，以及各 Kind 的中性回落。

func TestGatewayHintModelParamInvalidImageTriState(t *testing.T) {
	const msg = `{"code":11133,"msg":"the request parameters were rejected by the model provider"}`
	const neutral = "request parameters were rejected by the model provider; check message format and model capabilities"
	const imageRejected = "request parameters were rejected by the model provider; if the image is an svg, rasterise it to png first (png/jpeg/gif/webp/bmp/tiff are accepted)"

	// 目录声明了 false（显式）：才敢断言「不支持图片」。
	got := GatewayHint(ErrModelParamInvalid, msg, HintContext{
		Model: "glm-x", HasImage: true, ModelInCatalog: true,
		ModelSupportsImagesKnown: true, ModelSupportsImages: false,
	})
	if got != "model glm-x does not support images; pick one with supports_images=true from /v1/models" {
		t.Errorf("显式 false 应给出换模型指向，got=%q", got)
	}

	// 目录**没声明**该能力（缺键）：无从判断 → 不得断言不支持，只给格式指向。
	got = GatewayHint(ErrModelParamInvalid, msg, HintContext{
		Model: "auto-chat", HasImage: true, ModelInCatalog: true,
		ModelSupportsImagesKnown: false, ModelSupportsImages: false,
	})
	if got != imageRejected {
		t.Errorf("缺声明时不得编造能力事实，只给图片格式指向，got=%q", got)
	}

	// 声明支持图片、但请求确实带图且参数被拒 → 同样给格式指向（svg 与合法图片
	// 回的是同一个 11133，实测记录见 hint.go）。
	got = GatewayHint(ErrModelParamInvalid, msg, HintContext{
		Model: "glm-x", HasImage: true, ModelInCatalog: true,
		ModelSupportsImagesKnown: true, ModelSupportsImages: true,
	})
	if got != imageRejected {
		t.Errorf("带图被拒应指向图片格式，got=%q", got)
	}

	// 未带图的 11133：中性（可能是任意参数问题，不点名图片）。
	if got = GatewayHint(ErrModelParamInvalid, msg, HintContext{Model: "glm-x", ModelInCatalog: true}); got != neutral {
		t.Errorf("未带图应中性，got=%q", got)
	}
}

func TestGatewayHintKindsAndFallback(t *testing.T) {
	if got := GatewayHint(ErrNone, "", HintContext{}); got != "" {
		t.Errorf("未覆盖形态应返回空串（不带字段），got=%q", got)
	}
	if got := GatewayHint(ErrPromptTooLong, "too long", HintContext{}); got == "" {
		t.Error("ErrPromptTooLong 应给 hint")
	}
	// 11135 先于 Kind 表判定（上游业务码优先）。
	if got := GatewayHint(ErrClient, `{"code":11135,"msg":"invalid_image_data"}`, HintContext{}); got == "" {
		t.Error("11135 形态应给 hint（业务码先于 Kind 表）")
	}
}

// TestParseGlobalModelLooseSupportsImagesTriState 两个解析入口都必须把「缺键」与
// 「显式 false」分开——否则 /v1/models 与 11133 的 hint 都无法区分「不支持」与「未知」。
func TestParseGlobalModelLooseSupportsImagesTriState(t *testing.T) {
	for _, tc := range []struct {
		name               string
		raw                string
		wantVal, wantKnown bool
	}{
		{"显式 true", `{"id":"m","supportsImages":true}`, true, true},
		{"显式 false", `{"id":"m","supportsImages":false}`, false, true},
		{"缺键", `{"id":"m"}`, false, false},
	} {
		var obj map[string]any
		if err := json.Unmarshal([]byte(tc.raw), &obj); err != nil {
			t.Fatal(err)
		}
		mi, ok := parseGlobalModelLoose(obj)
		if !ok {
			t.Fatalf("%s: 解析失败", tc.name)
		}
		if mi.SupportsImages != tc.wantVal || mi.SupportsImagesSet != tc.wantKnown {
			t.Errorf("%s: SupportsImages=%v(set=%v) want %v(set=%v)",
				tc.name, mi.SupportsImages, mi.SupportsImagesSet, tc.wantVal, tc.wantKnown)
		}
	}
}

// TestDynModelEntrySupportsImagesTriState CN 目录走 typed 解析（dynModelEntry），
// 缺键同样必须与显式 false 分开。
func TestDynModelEntrySupportsImagesTriState(t *testing.T) {
	for _, tc := range []struct {
		name               string
		raw                string
		wantVal, wantKnown bool
	}{
		{"显式 true", `{"id":"m","supportsImages":true}`, true, true},
		{"显式 false", `{"id":"m","supportsImages":false}`, false, true},
		{"缺键", `{"id":"m"}`, false, false},
	} {
		var e dynModelEntry
		if err := json.Unmarshal([]byte(tc.raw), &e); err != nil {
			t.Fatal(err)
		}
		mi := e.modelInfo()
		if mi.SupportsImages != tc.wantVal || mi.SupportsImagesSet != tc.wantKnown {
			t.Errorf("%s: SupportsImages=%v(set=%v) want %v(set=%v)",
				tc.name, mi.SupportsImages, mi.SupportsImagesSet, tc.wantVal, tc.wantKnown)
		}
	}
}

// NoHealthyAccountHintForModel 只在「确认另一域能服务」时才改写文案；参数缺失一律
// 退回固定文案，不对能力做任何断言。
func TestNoHealthyAccountHintForModel(t *testing.T) {
	want := `model "glm-5.3" is only available in the global realm; retry with "global:glm-5.3"`
	if got := NoHealthyAccountHintForModel("glm-5.3", "global"); got != want {
		t.Errorf("got %q want %q", got, want)
	}
	for _, c := range []struct{ bare, other string }{
		{"glm-5.3", ""},
		{"", "global"},
	} {
		if got := NoHealthyAccountHintForModel(c.bare, c.other); got != noHealthyHint {
			t.Errorf("NoHealthyAccountHintForModel(%q,%q) = %q, want fallback", c.bare, c.other, got)
		}
	}
}

// TestIsAdvisoryBlock 11-128 / 11128「请求被拦截，请重新发送」的判定必须窄：
// 只认这两个 code 与建议重发文案，其它请求级 400 不命中（否则会把普通参数错误
// 也重发两遍、并误报「换号无用」）。
func TestIsAdvisoryBlock(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"code":"11-128","msg":"request illegal","displayMsg":{"zh":"请求被拦截，请重新发送"}}`, true},
		{`{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`, true},
		{`{"error":{"message":"Request blocked. Please send it again."}}`, true},
		{`{"code":11001,"msg":"请求参数错误"}`, false},
		// 11-128 也被内容审核复用：不带建议重发文案的不得重发（本仓既有
		// content_blocked 用例就是 `{"code":11-128,"msg":"blocked by security policy"}`）。
		{`{"code":11-128,"msg":"blocked by security policy"}`, false},
		{`{"code":11140,"msg":"request illegal"}`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := IsAdvisoryBlock(c.body); got != c.want {
			t.Errorf("IsAdvisoryBlock(%q)=%v want %v", c.body, got, c.want)
		}
	}
	// GatewayHint 接到 advisory 形态时要明确「换号无用」，而不是回中性 Kind 文案。
	if got := GatewayHint(ErrAccountFault, cases[0].body, HintContext{}); got != "upstream's channel check rejected this request (11-128) even after automatic resends; retry the turn — switching accounts will not help" {
		t.Errorf("advisory hint = %q", got)
	}
}
