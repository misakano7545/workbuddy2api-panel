package loginsite

import (
	"regexp"
	"strings"
	"testing"
)

func TestCodeBuddyLoginProtocol(t *testing.T) {
	s := For(SiteCN)
	if s.Protocol != "codebuddy" || s.Platform != "CLI" || s.UserAgent != ClientUACodeBuddyCLI {
		t.Fatalf("默认 CN 协议档错误: %+v", s)
	}
	ep, _, _, _ := s.Endpoints()
	if !strings.HasSuffix(ep, "/v2/plugin/auth/state?platform=CLI") {
		t.Errorf("state 端点=%q", ep)
	}
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for name, h := range map[string]map[string]string{
		"state":   s.HeadersForState("v3:must-not-be-sent"),
		"token":   s.HeadersForToken(),
		"account": s.HeadersForAccount("AT"),
	} {
		for k, want := range map[string]string{
			"User-Agent":        "CLI/2.191.3 CodeBuddy/2.191.3",
			"X-Client-Version":  "2.191.3",
			"X-Client-Platform": "linux",
			"X-Client-Product":  "CodeBuddy",
			"X-Product":         "SaaS",
		} {
			if got := h[k]; got != want {
				t.Errorf("%s %s=%q want %q", name, k, got, want)
			}
		}
		if !hex32.MatchString(h["X-Request-ID"]) {
			t.Errorf("%s X-Request-ID=%q 非 32 hex", name, h["X-Request-ID"])
		}
		if h["X-Device-Token"] != "" || h["X-Device-Token-Error"] != "" {
			t.Errorf("%s 不应携带设备头", name)
		}
	}
	st := s.HeadersForState("")
	for _, k := range []string{"X-Device-Id", "X-Channel-Device-Id", "X-Device-Name"} {
		if st[k] == "" {
			t.Errorf("state 缺 %s", k)
		}
	}
	tk := s.HeadersForToken()
	for _, k := range []string{"X-No-Authorization", "X-No-User-Id", "X-No-Enterprise-Id", "X-No-Department-Info"} {
		if tk[k] != "true" {
			t.Errorf("token %s=%q", k, tk[k])
		}
	}
	ac := s.HeadersForAccount("AT")
	if ac["X-No-Department-Info"] != "true" || ac["Authorization"] != "Bearer AT" {
		t.Errorf("account 头错误: %v", ac)
	}

	fb := ForCNProtocol("workbuddy")
	if fb.Platform != "workbuddy" || fb.UserAgent != "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0" || fb.HeadersForState("tok")["X-Client-Version"] != "" {
		t.Errorf("workbuddy 回退异常: %+v", fb)
	}
}
