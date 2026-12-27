package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/loginsite"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestDeviceTokenPushAPI 面板推送 API：Bearer 鉴权、全局/按号推送、脱敏状态、清除、刷新。
func TestDeviceTokenPushAPI(t *testing.T) {
	up := &upstream.Client{}
	p := New(Config{Upstream: up, Pool: pool.New(""), APIKey: "test-key"})
	tok := "v3:" + strings.Repeat("a", 1246)

	do := func(method, path, body string, auth bool) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth {
			req.Header.Set("Authorization", "Bearer test-key")
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	if code, _ := do(http.MethodGet, "/panel/api/device_token", "", false); code != http.StatusUnauthorized {
		t.Fatalf("no auth: code=%d want 401", code)
	}
	if code, _ := do(http.MethodPut, "/panel/api/device_token", `{"token":"`+tok+`"}`, true); code != http.StatusOK {
		t.Fatalf("put global: code=%d", code)
	}
	code, st := do(http.MethodGet, "/panel/api/device_token", "", true)
	if code != http.StatusOK || st["mode"] != "push_global" || st["ready"] != true {
		t.Fatalf("get status: code=%d st=%v", code, st)
	}
	if st["token_prefix"] != "v3:a…" || st["token_len"] != float64(len(tok)) {
		t.Errorf("masked status wrong: %v", st)
	}
	if _, leaked := st["token"]; leaked {
		t.Errorf("status leaked full token field: %v", st)
	}

	// 按号推送 + 非法输入校验。
	if code, st := do(http.MethodPut, "/panel/api/accounts/u1/device_token", `{"token":"v3:tok-u1","ttl_seconds":600}`, true); code != http.StatusOK || st["pushed_accounts"] != float64(1) {
		t.Fatalf("put account: code=%d st=%v", code, st)
	}
	if code, _ := do(http.MethodPut, "/panel/api/accounts/u1/device_token", `{"token":"v3:a\ndef"}`, true); code != http.StatusBadRequest {
		t.Errorf("control char token: code=%d want 400", code)
	}
	if code, _ := do(http.MethodPut, "/panel/api/device_token", `{"token":"v3:tok","ttl_seconds":90000}`, true); code != http.StatusBadRequest {
		t.Errorf("ttl too large: code=%d want 400", code)
	}
	if code, _ := do(http.MethodPut, "/panel/api/device_token", strings.Repeat("x", 20<<10), true); code != http.StatusBadRequest {
		t.Errorf("malformed (non-JSON) body: code=%d want 400", code)
	}
	if code, _ := do(http.MethodPost, "/panel/api/device_token/refresh", "", true); code != http.StatusOK {
		t.Errorf("refresh: code=%d", code)
	}
	if code, _ := do(http.MethodDelete, "/panel/api/accounts/u1/device_token", "", true); code != http.StatusOK {
		t.Errorf("delete account push: code=%d", code)
	}
	if _, st := do(http.MethodDelete, "/panel/api/device_token?all=1", "", true); st["pushed_accounts"] != float64(0) {
		t.Errorf("delete all: st=%v", st)
	}
}

// TestDeviceTokenPushLargeToken issue #441：真令牌尺寸（实测 22–30KB）的推送体必须能
// 通过 HTTP body 上限——旧版 deviceTokenBodyMax 硬编码 16 KiB，会在令牌长度校验之前
// 直接 400（issue 标题所述"16 KiB 推送 body 上限"）。body 上限现跟随
// DeviceTokenMaxLen（默认 64KiB）动态取值 + 信封余量。
func TestDeviceTokenPushLargeToken(t *testing.T) {
	up := &upstream.Client{}
	p := New(Config{Upstream: up, Pool: pool.New(""), APIKey: "test-key"})
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-key")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// 30KB 真长度令牌（v3: 前缀 + 可见 ASCII）：全局与按号推送都应接受。
	tok := "v3:" + strings.Repeat("a", 30000)
	body := `{"token":"` + tok + `"}`
	if code, st := do(http.MethodPut, "/panel/api/device_token", body); code != http.StatusOK {
		t.Fatalf("push 30KB global: code=%d st=%v", code, st)
	}
	if code, st := do(http.MethodPut, "/panel/api/accounts/u-big/device_token", body); code != http.StatusOK {
		t.Fatalf("push 30KB per-account: code=%d st=%v", code, st)
	}
	if _, st := do(http.MethodGet, "/panel/api/device_token", ""); st["token_len"] != float64(len(tok)) {
		t.Errorf("status token_len=%v want %d", st["token_len"], len(tok))
	}

	// 超出 body 上限（令牌上限 64KiB + 信封余量）的推送体：拒绝。
	tokHuge := "v3:" + strings.Repeat("a", 80000)
	if code, st := do(http.MethodPut, "/panel/api/device_token", `{"token":"`+tokHuge+`"}`); code != http.StatusBadRequest {
		t.Errorf("push 80KB token: code=%d want 400 st=%v", code, st)
	}

	if _, st := do(http.MethodDelete, "/panel/api/device_token?all=1", ""); st["pushed_accounts"] != float64(0) {
		t.Errorf("cleanup: st=%v", st)
	}
}

// TestDeviceTokenForSiteIntlGate 国际版登录站点默认不带设备令牌，intl=true 才带；CN 始终带。
func TestDeviceTokenForSiteIntlGate(t *testing.T) {
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", "")
	up := &upstream.Client{}
	up.SetDeviceTokenConfig("v3:cfg", "", false)
	p := New(Config{Upstream: up})
	intl := siteResolver(loginsite.SiteIntl)
	cn := siteResolver(loginsite.SiteCN)
	if got := p.deviceTokenFor(intl); got != "" {
		t.Errorf("intl default deviceTokenFor() = %q want empty", got)
	}
	if got := p.deviceTokenFor(cn); got != "v3:cfg" {
		t.Errorf("cn deviceTokenFor() = %q want v3:cfg", got)
	}
	up.SetDeviceTokenConfig("v3:cfg", "", true)
	if got := p.deviceTokenFor(intl); got != "v3:cfg" {
		t.Errorf("intl with intl=true deviceTokenFor() = %q want v3:cfg", got)
	}
}
