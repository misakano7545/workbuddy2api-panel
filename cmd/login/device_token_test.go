package main

import (
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/loginsite"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestLoginTokenHeadersDeviceToken auth/token 头：CN 带令牌；国际版默认不带，WB2A_DEVICE_TOKEN_INTL=true 才带。
func TestLoginTokenHeadersDeviceToken(t *testing.T) {
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", "v3:tok-cn")
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN_FILE", "")
	t.Setenv("WB2A_DEVICE_TOKEN_INTL", "")
	cn := loginsite.For(loginsite.SiteCN)
	if got := loginTokenHeaders(cn)["X-Device-Token"]; got != "v3:tok-cn" {
		t.Errorf("cn token header = %q want v3:tok-cn", got)
	}
	intl := loginsite.For(loginsite.SiteIntl)
	if got := loginTokenHeaders(intl)["X-Device-Token"]; got != "" {
		t.Errorf("intl token header = %q want empty", got)
	}
	t.Setenv("WB2A_DEVICE_TOKEN_INTL", "true")
	if got := loginTokenHeaders(intl)["X-Device-Token"]; got != "v3:tok-cn" {
		t.Errorf("intl token header (intl=true) = %q want v3:tok-cn", got)
	}
	// #441：上限已可配（默认 64KiB）；按当前上限构造超长令牌，验证拒绝路径仍生效。
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", "v3:"+strings.Repeat("a", upstream.DeviceTokenMaxLen))
	if got := loginTokenHeaders(cn)["X-Device-Token"]; got != "" {
		t.Errorf("oversized token should be ignored, got len=%d", len(got))
	}
}
