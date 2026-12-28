// linux_platform_test.go 实验性 Linux 客户端平台身份（upstream.client_platform=linux）：
// 形态来自 2026-12-22 Ubuntu 真机抓包（cv-superding/WorkBuddy-Switch2api#18）与
// 官方 Linux 包（workbuddy-linux-x64-deb 5.11.8 / CLI 2.176.0，turing-sdk 只编
// darwin/win32 → 抓包里 X-Device-Token-Error 是 SDK 报错原文、没有 X-Device-Token）。
package upstream

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func TestLinuxClientPlatformCNChat(t *testing.T) {
	c := New()
	c.ClientPlatform = "linux"
	c.SetDeviceTokenConfig("v3:must-not-be-sent", "", true)
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", Domain: "www.codebuddy.cn"}

	req := httptest.NewRequest(http.MethodPost, "https://www.workbuddy.cn/v2/chat/completions", nil)
	c.ChatHeaders(req, a, "", ChatMeta{ConversationID: "conv-1"})

	checks := map[string]string{
		"X-Client-Platform":           "linux",
		"X-Client-Version":            "5.11.8",
		"X-Client-Product":            "WorkBuddy",
		"User-Agent":                  "WorkBuddy/5.11.8 WorkBuddy/5.11.8 CLI/2.176.0",
		"X-IDE-Version":               "5.11.8",
		"X-Device-Token":              "",
		"X-Device-Token-Error":        linuxDeviceTokenError,
		"X-Agent-Core":                "",
		"X-Feature-Module":            "",
		"X-Userinfo":                  "",
		"X-Auth-Method":               "",
		"X-Requested-With":            "XMLHttpRequest",
		"X-CodeBuddy-Request":         "1",
		"X-Stainless-OS":              "Linux",
		"X-Stainless-Package-Version": "6.25.0",
		"X-Stainless-Runtime-Version": clientNodeVer,
		"X-Domain":                    "www.workbuddy.cn",
		"Accept":                      "application/json",
	}
	for h, want := range checks {
		if got := req.Header.Get(h); got != want {
			t.Errorf("%s=%q want %q", h, got, want)
		}
	}
	if linuxDeviceTokenError != "Turing SDK is only supported on desktop macOS and Windows (curre" {
		t.Errorf("Linux SDK 报错原文被改：%q", linuxDeviceTokenError)
	}
	if got := req.Header.Get("acp-connection-id"); !uuidV7Re.MatchString(got) {
		t.Errorf("acp-connection-id=%q 应为 UUIDv7", got)
	}
	if reqID, rootID := req.Header.Get("X-Conversation-Request-ID"), req.Header.Get("X-Root-Request-ID"); reqID == "" || reqID != rootID {
		t.Errorf("X-Conversation-Request-ID=%q X-Root-Request-ID=%q want 相等非空", reqID, rootID)
	}
	wantBag := "buddyId=,buddyName=,codebuddy.session_id=conv-1,codebuddy.conversation_request_id=" + req.Header.Get("X-Conversation-Request-ID")
	if got := req.Header.Get("baggage"); got != wantBag {
		t.Errorf("baggage=%q want %q", got, wantBag)
	}
}

func TestLinuxClientPlatformCNRefresh(t *testing.T) {
	c := New()
	c.ClientPlatform = "linux"
	c.SetDeviceTokenConfig("v3:must-not-be-sent", "", true)
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", Domain: "www.codebuddy.cn"}

	req := httptest.NewRequest(http.MethodPost, "https://www.workbuddy.cn/v2/plugin/auth/token/refresh", nil)
	c.RefreshHeaders(req, a)

	for h, want := range map[string]string{
		"X-Client-Platform":     "linux",
		"X-Client-Version":      "5.11.8",
		"User-Agent":            "WorkBuddy/5.11.8 WorkBuddy/5.11.8 CLI/2.176.0",
		"X-Device-Token":        "",
		"X-Device-Token-Error":  "",
		"X-Requested-With":      "XMLHttpRequest",
		"X-Domain":              "www.workbuddy.cn",
		"X-Auth-Refresh-Source": "plugin",
		"X-Refresh-Token":       "rt",
	} {
		if got := req.Header.Get(h); got != want {
			t.Errorf("%s=%q want %q", h, got, want)
		}
	}
}

// 国际版不受 linux 开关影响（#18 只覆盖国内版）；默认（空平台）仍是 Windows 5.13.2。
func TestLinuxClientPlatformScope(t *testing.T) {
	c := New()
	c.ClientPlatform = "linux"
	gl := &auth.Auth{UID: "u2", AccessToken: "at", RefreshToken: "rt", Domain: "www.workbuddy.ai"}
	req := httptest.NewRequest(http.MethodPost, "https://www.workbuddy.ai/v2/chat/completions", nil)
	c.ChatHeaders(req, gl, "", ChatMeta{ConversationID: "c"})
	if got := req.Header.Get("X-Client-Platform"); got != "windows" {
		t.Errorf("国际版 X-Client-Platform=%q want windows", got)
	}
	if got := req.Header.Get("X-Client-Version"); got != "5.13.4" {
		t.Errorf("国际版 X-Client-Version=%q want 5.13.4", got)
	}
	if got := req.Header.Get("X-Device-Token-Error"); got != "" {
		t.Errorf("国际版不该带 X-Device-Token-Error: %q", got)
	}

	win := New()
	cn := &auth.Auth{UID: "u1", AccessToken: "at", Domain: "www.codebuddy.cn"}
	wreq := httptest.NewRequest(http.MethodPost, "https://www.workbuddy.cn/v2/chat/completions", nil)
	win.ChatHeaders(wreq, cn, "", ChatMeta{ConversationID: "c"})
	if got := wreq.Header.Get("X-Client-Version"); got != "5.13.2" {
		t.Errorf("默认 Windows X-Client-Version=%q want 5.13.2", got)
	}
	if got := wreq.Header.Get("X-Agent-Core"); got != "agent-cli" {
		t.Errorf("默认 Windows X-Agent-Core=%q want agent-cli", got)
	}
	if strings.TrimSpace(wreq.Header.Get("X-Device-Token-Error")) != "" {
		t.Errorf("默认 Windows 不该带 X-Device-Token-Error")
	}
}
