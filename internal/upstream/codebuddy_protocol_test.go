package upstream

import (
	"net/http"
	"regexp"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func TestCodeBuddyDefaultCNProtocolHeaders(t *testing.T) {
	a := &auth.Auth{UID: "u-cn", AccessToken: "at", RefreshToken: "rt"}
	c := &Client{CNProtocol: "codebuddy", DeviceToken: "v3:must-not-be-sent"}
	meta := ChatMeta{ConversationID: "c1", ConversationRequestID: "0123456789abcdef0123456789abcdef"}

	req, _ := http.NewRequest("POST", "https://copilot.tencent.com/v2/chat/completions", nil)
	c.ChatHeaders(req, a, "", meta)
	want := map[string]string{
		"User-Agent":                  "CLI/2.191.3 CodeBuddy/2.191.3",
		"X-Client-Version":            "2.191.3",
		"X-Client-Platform":           "linux",
		"X-Client-Product":            "CodeBuddy",
		"X-Agent-Core":                "agent-cli",
		"X-Feature-Module":            "cli_local",
		"X-Root-Request-ID":           meta.ConversationRequestID,
		"X-IDE-Name":                  "CLI",
		"X-IDE-Type":                  "CLI",
		"X-IDE-Version":               "2.191.3",
		"X-Agent-Runtime":             "other",
		"X-Private-Data":              "false",
		"X-Stainless-OS":              "Linux",
		"X-Stainless-Arch":            "x64",
		"X-Stainless-Runtime-Version": "v24.21.0",
	}
	for k, v := range want {
		if got := req.Header.Get(k); got != v {
			t.Errorf("chat %s=%q want %q", k, got, v)
		}
	}
	for _, k := range []string{"X-Device-Token", "X-Device-Token-Error"} {
		if got := req.Header.Get(k); got != "" {
			t.Errorf("chat 不应携带 %s=%q", k, got)
		}
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(req.Header.Get("X-Root-Request-ID")) {
		t.Errorf("X-Root-Request-ID 非 32 hex: %q", req.Header.Get("X-Root-Request-ID"))
	}

	ref, _ := http.NewRequest("POST", "https://copilot.tencent.com/v2/plugin/auth/token/refresh", nil)
	c.RefreshHeaders(ref, a)
	for _, kv := range [][2]string{
		{"User-Agent", "CLI/2.191.3 CodeBuddy/2.191.3"},
		{"X-Client-Version", "2.191.3"},
		{"X-Client-Platform", "linux"},
		{"X-Client-Product", "CodeBuddy"},
		{"X-Product", "SaaS"},
	} {
		if got := ref.Header.Get(kv[0]); got != kv[1] {
			t.Errorf("refresh %s=%q want %q", kv[0], got, kv[1])
		}
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(ref.Header.Get("X-Request-ID")) {
		t.Errorf("refresh X-Request-ID 非 32 hex: %q", ref.Header.Get("X-Request-ID"))
	}
	for _, k := range []string{"X-Device-Token", "X-Device-Token-Error"} {
		if got := ref.Header.Get(k); got != "" {
			t.Errorf("refresh 不应携带 %s=%q", k, got)
		}
	}

	workbuddy := &Client{ClientPlatform: "workbuddy"}
	back, _ := http.NewRequest("POST", "https://copilot.tencent.com/v2/chat/completions", nil)
	workbuddy.ChatHeaders(back, a, "", meta)
	if got := back.Header.Get("User-Agent"); got != "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0" {
		t.Errorf("workbuddy 回退 UA=%q", got)
	}
	if got := back.Header.Get("X-Agent-Runtime"); got != "local-agent" {
		t.Errorf("workbuddy 回退 X-Agent-Runtime=%q", got)
	}
}

// TestCodeBuddyCustomModelDropsPrivateData 文档 §4.2：custom 模型仍删除 X-Private-Data。
// 个人号、企业号、以及 body.model 直接传 custom 模型时都应删掉该头；普通模型不受影响。
func TestCodeBuddyCustomModelDropsPrivateData(t *testing.T) {
	c := &Client{CNProtocol: "codebuddy"}
	meta := ChatMeta{ConversationID: "c1", ConversationRequestID: "0123456789abcdef0123456789abcdef"}
	cases := []struct {
		name   string
		auth   *auth.Auth
		meta   ChatMeta
		body   string
		absent bool
	}{
		{"normal personal", &auth.Auth{UID: "u1"}, meta, `{"model":"glm-5.2"}`, false},
		{"normal enterprise", &auth.Auth{UID: "u2", EnterpriseID: "ent"}, meta, `{"model":"glm-5.2"}`, false},
		{"custom via meta", &auth.Auth{UID: "u1"}, ChatMeta{Model: "cn:custom-m", ConversationID: "c1", ConversationRequestID: meta.ConversationRequestID}, `{"model":"glm-5.2"}`, true},
		{"custom via body", &auth.Auth{UID: "u1"}, meta, `{"model":"custom-m"}`, true},
		{"custom enterprise via body", &auth.Auth{UID: "u2", EnterpriseID: "ent"}, meta, `{"model":"cn:custom-m"}`, true},
		{"workbuddy fallback keeps header", &auth.Auth{UID: "u1"}, meta, `{"model":"cn:custom-m"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := c
			if tc.name == "workbuddy fallback keeps header" {
				cli = &Client{ClientPlatform: "workbuddy"}
			}
			req, _ := http.NewRequest("POST", "https://copilot.tencent.com/v2/chat/completions", nil)
			cli.ChatHeaders(req, tc.auth, "", tc.meta, []byte(tc.body))
			got := req.Header.Get("X-Private-Data")
			if tc.absent && got != "" {
				t.Errorf("custom 模型不应携带 X-Private-Data=%q", got)
			}
			if !tc.absent && got != "false" && tc.auth.EnterpriseID == "" {
				t.Errorf("普通个人号 X-Private-Data=%q want false", got)
			}
			if !tc.absent && tc.auth.EnterpriseID != "" && got != "true" {
				t.Errorf("普通企业号 X-Private-Data=%q want true", got)
			}
		})
	}
}

func TestIsCustomModel(t *testing.T) {
	for _, model := range []string{"custom", "custom-m", "cn:custom-m", "global:CUSTOM-M", "custom/foo", "my-custom"} {
		if !isCustomModel(model) {
			t.Errorf("isCustomModel(%q)=false want true", model)
		}
	}
	for _, model := range []string{"", "glm-5.2", "deepseek-v4-flash", "cn:glm-5.2", "customary"} {
		if isCustomModel(model) {
			t.Errorf("isCustomModel(%q)=true want false", model)
		}
	}
}
