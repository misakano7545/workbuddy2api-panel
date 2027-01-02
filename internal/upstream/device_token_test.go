// device_token_test.go X-Device-Token 注入 + 文件兜底读取单测。
package upstream

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// TestDeviceTokenInjected_WhenSet auth.Auth.DeviceToken 非空时 chat/billing 请求均注入。
func TestDeviceTokenInjected_WhenSet(t *testing.T) {
	a := &auth.Auth{AccessToken: "at", UID: "u1", DeviceToken: "tok-from-auth"}
	// 用 server 端验证而非 RoundTripper 捕获：更贴近真实注入路径。
	for _, tc := range []struct {
		name     string
		apply    func(c *Client, req *http.Request)
		wantPath string
	}{
		{"chat", func(c *Client, req *http.Request) { c.ChatHeaders(req, a, "", ChatMeta{}) }, "/v2/chat/completions"},
		{"billing", func(c *Client, req *http.Request) { c.BillingHeaders(req, a) }, "/v2/report"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get("X-Device-Token")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"code":0}`))
			}))
			defer srv.Close()
			c := &Client{
				HTTP:          srv.Client(),
				ChatHTTP:      srv.Client(),
				ChatBaseCN:    srv.URL,
				BillingBaseCN: srv.URL,
			}
			req, _ := http.NewRequest(http.MethodPost, srv.URL+tc.wantPath, nil)
			tc.apply(c, req)
			resp, err := c.HTTP.Do(req)
			if err != nil {
				t.Fatalf("do: %v", err)
			}
			resp.Body.Close()
			if got != "tok-from-auth" {
				t.Errorf("X-Device-Token = %q want %q", got, "tok-from-auth")
			}
		})
	}
}

// TestDeviceTokenNotInjected_WhenEmpty 所有来源皆空时不注入该头。
func TestDeviceTokenNotInjected_WhenEmpty(t *testing.T) {
	a := &auth.Auth{AccessToken: "at", UID: "u1"} // DeviceToken 空
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Device-Token")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer srv.Close()
	c := &Client{
		HTTP:          srv.Client(),
		ChatHTTP:      srv.Client(),
		ChatBaseCN:    srv.URL,
		BillingBaseCN: srv.URL,
		// DeviceToken / DeviceTokenFile 皆空
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v2/chat/completions", nil)
	c.ChatHeaders(req, a, "", ChatMeta{})
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	resp.Body.Close()
	if got != "" {
		t.Errorf("X-Device-Token = %q want empty (not injected)", got)
	}
}

// TestDeviceTokenFromConfigOrFile_Overrides 优先级：配置了 DeviceTokenFile 时文件优先
// （外部供给器刷新，最新）；未配置/读不到才回落 auth > config（issue #438）。
func TestDeviceTokenFromConfigOrFile_Overrides(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "device_token")
	if err := os.WriteFile(fp, []byte("tok-from-file\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	cases := []struct {
		name    string
		auth    string
		cfg     string
		useFile bool
		want    string
	}{
		{"file_over_auth", "tok-auth", "tok-config", true, "tok-from-file"},
		{"auth_over_config", "tok-auth", "tok-config", false, "tok-auth"},
		{"config_when_auth_empty", "", "tok-config", false, "tok-config"},
		{"file_when_auth_and_config_empty", "", "", true, "tok-from-file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 每个用例用独立缓存：device token 文件缓存 1 分钟，case 间会串扰。
			save := resetDeviceTokenFileCache(fp)
			defer save()
			a := &auth.Auth{AccessToken: "at", UID: "u1", DeviceToken: tc.auth}
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get("X-Device-Token")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"code":0}`))
			}))
			defer srv.Close()
			c := &Client{
				HTTP:          srv.Client(),
				ChatHTTP:      srv.Client(),
				ChatBaseCN:    srv.URL,
				BillingBaseCN: srv.URL,
				DeviceToken:   tc.cfg,
			}
			if tc.useFile {
				c.DeviceTokenFile = fp
			}
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v2/chat/completions", nil)
			c.ChatHeaders(req, a, "", ChatMeta{})
			resp, err := c.HTTP.Do(req)
			if err != nil {
				t.Fatalf("do: %v", err)
			}
			resp.Body.Close()
			if got != tc.want {
				t.Errorf("X-Device-Token = %q want %q", got, tc.want)
			}
		})
	}
}

func TestDeviceTokenMaxLenReset(t *testing.T) {
	oldLimit := DeviceTokenMaxLen
	t.Cleanup(func() { DeviceTokenMaxLen = oldLimit })
	c := &Client{}
	tok := strings.Repeat("x", 5000)
	for _, reset := range []int{0, -1} {
		c.SetDeviceTokenMaxLen(4096)
		if _, err := cleanDeviceToken(tok); err != errDeviceTokenTooLarge {
			t.Fatalf("custom limit: got %v, want token too large", err)
		}
		c.SetDeviceTokenMaxLen(reset)
		if _, err := cleanDeviceToken(tok); err != nil {
			t.Fatalf("reset %d: valid token rejected: %v", reset, err)
		}
		if _, err := cleanDeviceToken(strings.Repeat("x", 65537)); err != errDeviceTokenTooLarge {
			t.Fatalf("reset %d: token over 64 KiB: got %v, want token too large", reset, err)
		}
	}
}

// TestDeviceTokenFileTooLarge 文件超过当前上限时忽略不注入。默认上限已抬到 64KiB（#441），
// 这里经 SetDeviceTokenMaxLen 压回 4096 验证拒绝路径仍生效；默认上限下的真令牌接受见
// TestDeviceTokenFileAcceptsRealV3Length。
func TestDeviceTokenFileTooLarge(t *testing.T) {
	oldLimit := DeviceTokenMaxLen
	defer func() { DeviceTokenMaxLen = oldLimit }()
	dir := t.TempDir()
	fp := filepath.Join(dir, "device_token")
	if err := os.WriteFile(fp, []byte(strings.Repeat("x", 5000)), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	save := resetDeviceTokenFileCache(fp)
	defer save()
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	c := &Client{DeviceTokenFile: fp}
	c.SetDeviceTokenMaxLen(4096)
	if tok := c.resolveDeviceToken(a); tok != "" {
		t.Errorf("resolveDeviceToken() = %q want empty (file too large for 4096 limit)", tok)
	}
}

// TestDeviceTokenFileAcceptsRealV3Length 真机 v3 令牌干净机器约 1.2KB、软件多的机器 22–30KB
// （#441：旧 4096 上限会误拒后者），默认 64KiB 上限下都必须接受；
// 含控制字符/内部换行的内容必须拒绝（防头注入）。
func TestDeviceTokenFileAcceptsRealV3Length(t *testing.T) {
	dir := t.TempDir()
	longTok := "v3:" + strings.Repeat("a", 1246)
	bigTok := "v3:" + strings.Repeat("a", 30000) // ~30KB：软件多的真机令牌量级（#441 回归：旧 4096 会误拒）
	cases := []struct {
		name string
		body string
		want string
	}{
		{"real_length", longTok + "\n", longTok},
		{"real_length_30k", bigTok + "\n", bigTok},
		{"embedded_newline", "v3:abc\ndef", ""},
		{"embedded_space", "v3:abc def", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := filepath.Join(dir, tc.name)
			if err := os.WriteFile(fp, []byte(tc.body), 0o600); err != nil {
				t.Fatalf("write file: %v", err)
			}
			save := resetDeviceTokenFileCache(fp)
			defer save()
			c := &Client{DeviceTokenFile: fp}
			if got := c.resolveDeviceToken(&auth.Auth{AccessToken: "at"}); got != tc.want {
				t.Errorf("resolveDeviceToken() len=%d want len=%d", len(got), len(tc.want))
			}
		})
	}
}

// TestDeviceTokenDirectoryModeStrict 按号目录：<dir>/<uid>.txt 或 <dir>/<uid>；
// 缺号/非法 uid 严格返回空（不回退账号凭证/静态配置）；登录阶段 uid 空查 default.txt。
func TestDeviceTokenDirectoryModeStrict(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "u1.txt"), []byte("v3:tok-u1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "u2"), []byte("v3:tok-u2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "default.txt"), []byte("v3:tok-default\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	save := resetDeviceTokenFileCache("")
	defer save()
	c := &Client{DeviceTokenFile: dir, DeviceToken: "v3:tok-config"}
	cases := []struct {
		name string
		auth *auth.Auth
		want string
	}{
		{"uid_txt", &auth.Auth{UID: "u1", DeviceToken: "v3:tok-auth"}, "v3:tok-u1"},
		{"uid_bare", &auth.Auth{UID: "u2"}, "v3:tok-u2"},
		{"missing_strict", &auth.Auth{UID: "u3", DeviceToken: "v3:tok-auth"}, ""},
		{"bad_uid_strict", &auth.Auth{UID: "../u1", DeviceToken: "v3:tok-auth"}, ""},
		{"unknown_uid_empty", &auth.Auth{}, "v3:tok-default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := c.resolveDeviceToken(tc.auth); got != tc.want {
				t.Errorf("resolveDeviceToken() = %q want %q", got, tc.want)
			}
		})
	}
	if got := c.LoginDeviceToken(); got != "v3:tok-default" {
		t.Errorf("LoginDeviceToken() = %q want v3:tok-default", got)
	}
}

// TestDeviceTokenIntlGate 国际版默认不发（避免多号共用设备令牌被关联），
// upstream.device_token_intl=true 才发；CN 不受影响。
func TestDeviceTokenIntlGate(t *testing.T) {
	global := &auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", DeviceToken: "v3:tok-g"}
	cn := &auth.Auth{UID: "c1", DeviceToken: "v3:tok-c"}
	c := &Client{DeviceToken: "v3:tok-cfg"}
	if got := c.resolveDeviceToken(global); got != "" {
		t.Errorf("global default resolveDeviceToken() = %q want empty", got)
	}
	if got := c.resolveDeviceToken(cn); got != "v3:tok-c" {
		t.Errorf("cn resolveDeviceToken() = %q want v3:tok-c", got)
	}
	c.SetDeviceTokenConfig("v3:tok-cfg", "", true)
	if got := c.resolveDeviceToken(global); got != "v3:tok-g" {
		t.Errorf("global with intl=true resolveDeviceToken() = %q want v3:tok-g", got)
	}
}

// TestPushedDeviceTokenPriorityAndTTL 解析优先级：按号推送 > 文件 > 全局推送 > 账号 > 配置；
// 按号推送生效且无全局推送时，未推送的 uid 不回退静态兜底；TTL 到期自动失效。
func TestPushedDeviceTokenPriorityAndTTL(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "device_token")
	if err := os.WriteFile(fp, []byte("v3:tok-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	save := resetDeviceTokenFileCache(fp)
	defer save()
	c := &Client{DeviceTokenFile: fp, DeviceToken: "v3:tok-cfg"}
	a := &auth.Auth{UID: "u1", DeviceToken: "v3:tok-auth"}

	if _, err := c.SetPushedDeviceToken("", "v3:tok-global", time.Minute); err != nil {
		t.Fatalf("set global: %v", err)
	}
	if _, err := c.SetPushedDeviceToken("u2", "v3:tok-u2", time.Minute); err != nil {
		t.Fatalf("set u2: %v", err)
	}
	if got := c.resolveDeviceToken(a); got != "v3:tok-file" {
		t.Errorf("file should beat global push: got %q", got)
	}
	// 按号推送只命中对应 uid；且有按号推送时其它号在文件缺号情况下不回退静态。
	if _, err := c.SetPushedDeviceToken("u1", "v3:tok-u1", time.Minute); err != nil {
		t.Fatalf("set u1: %v", err)
	}
	if got := c.resolveDeviceToken(a); got != "v3:tok-u1" {
		t.Errorf("per-uid push should win: got %q", got)
	}
	c.DeviceTokenFile = ""
	c.ClearPushedDeviceToken("") // 无全局推送 → 按号推送严格模式
	if got := c.resolveDeviceToken(&auth.Auth{UID: "u3", DeviceToken: "v3:tok-auth"}); got != "" {
		t.Errorf("per-uid-only mode should not fall back to static: got %q", got)
	}
	if got := c.resolveDeviceToken(&auth.Auth{UID: "u2"}); got != "v3:tok-u2" {
		t.Errorf("known per-uid push: got %q", got)
	}
	// 去掉按号推送后回落全局推送。
	if _, err := c.SetPushedDeviceToken("", "v3:tok-global", time.Minute); err != nil {
		t.Fatalf("set global again: %v", err)
	}
	c.ClearPushedDeviceToken("u1")
	c.ClearPushedDeviceToken("u2")
	if got := c.resolveDeviceToken(a); got != "v3:tok-global" {
		t.Errorf("global push should win after per-uid cleared: got %q", got)
	}
	// TTL 到期后回落账号凭证。
	c.ClearPushedDeviceToken("") // 清掉全局推送，验证最终回落到账号凭证
	short := 20 * time.Millisecond
	if _, err := c.SetPushedDeviceToken("u1", "v3:tok-short", short); err != nil {
		t.Fatalf("set short: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if got := c.resolveDeviceToken(a); got != "v3:tok-auth" {
		t.Errorf("expired push should fall back to auth: got %q", got)
	}
}

// TestDeviceTokenStatusMasksAndValidation 状态只回脱敏前缀，不泄露完整令牌；输入校验拒绝非法值。
func TestDeviceTokenStatusMasksAndValidation(t *testing.T) {
	c := &Client{}
	oldLimit := DeviceTokenMaxLen
	defer func() { DeviceTokenMaxLen = oldLimit }()
	c.SetDeviceTokenMaxLen(4096) // 压小上限：让下面校验表里的 5000 x 超长项仍被拒；默认 64KiB 接受见 AcceptsRealV3Length
	longTok := "v3:" + strings.Repeat("a", 1246)
	st, err := c.SetPushedDeviceToken("u1", longTok, time.Hour)
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if !st.Ready || st.Mode != "push_per_account" || st.PushedAccounts != 1 {
		t.Errorf("unexpected status: %+v", st)
	}
	if st.TokenPrefix != "" {
		t.Errorf("per-account-only status should not expose a token prefix: %q", st.TokenPrefix)
	}
	if _, err := c.SetPushedDeviceToken("", longTok, time.Hour); err != nil {
		t.Fatalf("set global: %v", err)
	}
	st = c.DeviceTokenStatus()
	if !strings.HasPrefix(st.TokenPrefix, "v3:") || strings.Contains(st.TokenPrefix, "aaaa") {
		t.Errorf("token prefix not masked: %q", st.TokenPrefix)
	}
	if st.TokenLen != len(longTok) || st.Mode != "push_global" || st.Source != "push" {
		t.Errorf("unexpected status: %+v", st)
	}
	for _, bad := range []string{"", "v3:abc\ndef", "v3:abc def", strings.Repeat("x", 5000)} {
		if _, err := c.SetPushedDeviceToken("", bad, 0); err == nil {
			t.Errorf("SetPushedDeviceToken accepted invalid token (len=%d)", len(bad))
		}
	}
	if _, err := c.SetPushedDeviceToken("bad/uid", "v3:tok", 0); err == nil {
		t.Error("accepted invalid uid")
	}
	if _, err := c.SetPushedDeviceToken("", "v3:tok", 25*time.Hour); err == nil {
		t.Error("accepted ttl > 24h")
	}
	c.ClearAllPushedDeviceTokens()
	if got := c.DeviceTokenStatus(); got.PushedAccounts != 0 || got.Mode != "none" {
		t.Errorf("after clear all: %+v", got)
	}
}

func TestPushedDeviceTokenAutoSource(t *testing.T) {
	c := &Client{}
	if st := c.DeviceTokenStatus(); st.Auto != nil {
		t.Errorf("unconfigured feeder should not expose auto status: %+v", st.Auto)
	}
	if err := c.putPushedDeviceToken("", "v3:auto1234", 15*time.Minute, true); err != nil {
		t.Fatalf("put auto: %v", err)
	}
	st := c.DeviceTokenStatus()
	if !st.Ready || st.Mode != "auto" || st.Source != "auto" {
		t.Errorf("auto global should surface as mode/source=auto: %+v", st)
	}
	if st.Stale {
		t.Error("fresh auto token marked stale")
	}
	// 手动推送会覆盖 auto 标记，状态回到 push。
	if _, err := c.SetPushedDeviceToken("", "v3:manual12", 0); err != nil {
		t.Fatalf("manual put: %v", err)
	}
	if st = c.DeviceTokenStatus(); st.Mode != "push_global" || st.Source != "push" {
		t.Errorf("manual override should clear auto mode: %+v", st)
	}
	// 配了 SDK 目录即出现 auto 块（enabled=true），清空目录后不再 enabled。
	c.ConfigureDeviceTokenFeeder("/opt/turing-sdk", "")
	if a := c.DeviceTokenStatus().Auto; a == nil || !a.Enabled || a.SDKDir != "/opt/turing-sdk" {
		t.Errorf("configured feeder status: %+v", a)
	}
	c.ConfigureDeviceTokenFeeder("", "")
	if a := c.DeviceTokenStatus().Auto; a != nil && a.Enabled {
		t.Errorf("cleared feeder should report enabled=false: %+v", a)
	}
}

// resetDeviceTokenFileCache 清空全局 device token 文件缓存并返回恢复函数。
// 文件缓存 5 秒 TTL，测试间需清空避免串扰。
func resetDeviceTokenFileCache(path string) (restore func()) {
	invalidateDeviceTokenFileCache()
	var once sync.Once
	return func() {
		once.Do(func() { invalidateDeviceTokenFileCache() })
	}
}
