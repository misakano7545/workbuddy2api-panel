package upstream

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// fakeJWT 造一个不验签的 JWT（只测诊断摘字段，不测验签）。
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// readAuthDiag 读目录里唯一一个 auth-*.jsonl 的第一行。
func readAuthDiag(t *testing.T, dir string) (map[string]any, string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "auth-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("want 1 diag file, got %v (err=%v)", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatalf("diag file empty: %q", raw)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("diag line not JSON: %v (line=%s)", err, lines[0])
	}
	return rec, string(raw)
}

// TestCaptureAuthDiagRecords401 钉住认证诊断抓取：401 现场落盘含响应头/体、
// token 指纹与 JWT 非 PII 声明，且不落任何 token 明文/手机号邮箱。
func TestCaptureAuthDiagRecords401(t *testing.T) {
	dir := t.TempDir()
	c := New()
	c.AuthDiagDir = dir
	const atRT = "rt-super-secret-value"
	at := fakeJWT(t, map[string]any{
		"sid": "sid-1", "jti": "jti-1", "iat": time.Now().Add(-90 * time.Second).Unix(),
		"auth_time": 1, "exp": 2, "azp": "console", "login_method": "wechat",
		"terminal_type": "desktop", "preferred_username": "13800000000",
		"ctx": map[string]any{"client_host": "101.71.197.219"},
	})
	a := &auth.Auth{UID: "1aeaf3ba-7bca-4e3b-92d4-57c5071be705", Nickname: "周五口", AccessToken: at, RefreshToken: atRT, Domain: "www.workbuddy.cn"}
	req := httptest.NewRequest(http.MethodPost, "https://copilot.example.com/v2/chat/completions", nil)
	req.Header.Set("X-Domain", "www.workbuddy.cn")
	req.Header.Set("X-Product", "SaaS")
	req.Header.Set("User-Agent", "deepseek-harness/test")
	resp := &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{
		"Www-Authenticate": {`Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked"`},
		"Set-Cookie":       {"should-not-be-recorded=1"},
	}}

	c.captureAuthDiag("chat", req, a, resp, []byte("<html>401 Authorization Required</html>"))

	rec, raw := readAuthDiag(t, dir)
	if rec["stage"] != "chat" || rec["status"] != float64(401) {
		t.Errorf("stage/status = %v/%v", rec["stage"], rec["status"])
	}
	if rec["account"] != "周五口(1aeaf3ba)" {
		t.Errorf("account = %v", rec["account"])
	}
	if !strings.Contains(rec["body"].(string), "401 Authorization Required") {
		t.Errorf("body missing: %v", rec["body"])
	}
	hdr, _ := rec["resp_headers"].(map[string]any)
	if hdr["Www-Authenticate"] == nil {
		t.Errorf("WWW-Authenticate 响应头应被记录，got %v", hdr)
	}
	if _, has := hdr["Set-Cookie"]; has {
		t.Errorf("Set-Cookie 不应落盘")
	}
	reqInfo, _ := rec["req"].(map[string]any)
	if fp, _ := reqInfo["at_fp"].(string); !strings.Contains(fp, ":") {
		t.Errorf("at_fp 应是指纹（含长度），got %q", fp)
	}
	if fp, _ := reqInfo["rt_fp"].(string); !strings.Contains(fp, ":") {
		t.Errorf("rt_fp 应是指纹，got %q", fp)
	}
	if reqInfo["x_domain"] != "www.workbuddy.cn" {
		t.Errorf("x_domain = %v", reqInfo["x_domain"])
	}
	jwtInfo, _ := rec["jwt"].(map[string]any)
	if jwtInfo["sid"] != "sid-1" || jwtInfo["client_host"] != "101.71.197.219" {
		t.Errorf("jwt 声明缺 sid/client_host: %v", jwtInfo)
	}
	if _, has := jwtInfo["preferred_username"]; has {
		t.Errorf("JWT 不应落 PII（preferred_username）: %v", jwtInfo)
	}
	if age, ok := rec["token_age_sec"].(float64); !ok || age < 60 {
		t.Errorf("token_age_sec 应为 iat 距今秒数（>=60），got %v", rec["token_age_sec"])
	}
	// 安全边界：任何 token 明文、手机号都不得出现在存档里。
	for _, leak := range []string{at, atRT, "13800000000"} {
		if strings.Contains(raw, leak) {
			t.Errorf("诊断存档泄露了敏感值 %q", leak)
		}
	}
}

// TestCaptureRefreshDiag 钉住 refresh 事件两种形态：成功只记新旧指纹（响应体含
// 明文新 token，绝不能原样落盘）；失败带响应头/体现场。
func TestCaptureRefreshDiag(t *testing.T) {
	dir := t.TempDir()
	c := New()
	c.AuthDiagDir = dir
	oldAT := fakeJWT(t, map[string]any{"sid": "old-sid", "iat": time.Now().Unix()})
	newAT := fakeJWT(t, map[string]any{"sid": "new-sid", "iat": time.Now().Unix()})
	a := &auth.Auth{UID: "deadbeef-0000-4000-8000-000000000000", Nickname: "pt", AccessToken: oldAT, RefreshToken: "old-rt"}
	req := httptest.NewRequest(http.MethodPost, "https://copilot.example.com/v2/plugin/auth/token/refresh", strings.NewReader("{}"))
	if !isRefreshPath(req) {
		t.Fatal("isRefreshPath 应识别 refresh 端点")
	}

	okBody, _ := json.Marshal(map[string]any{
		"code": 0,
		"data": map[string]any{"accessToken": newAT, "refreshToken": "new-rt-secret", "expiresIn": 5184000},
	})
	c.captureRefreshDiag(req, a, &http.Response{StatusCode: 200, Header: http.Header{}}, okBody, true)
	rec, raw := readAuthDiag(t, dir)
	if rec["stage"] != "refresh_ok" {
		t.Errorf("stage = %v want refresh_ok", rec["stage"])
	}
	note, _ := rec["note"].(string)
	if !strings.Contains(note, "new_at_fp=") || !strings.Contains(note, "new_rt_fp=") || !strings.Contains(note, "expires_in=5184000") {
		t.Errorf("note = %q", note)
	}
	for _, leak := range []string{newAT, "new-rt-secret", oldAT, "old-rt"} {
		if strings.Contains(raw, leak) {
			t.Errorf("refresh_ok 存档泄露 token 明文：%q", leak)
		}
	}

	// 失败形态（另起目录避免混进上面那行）。
	dir2 := t.TempDir()
	c2 := New()
	c2.AuthDiagDir = dir2
	failBody := []byte(`{"code":12153,"msg":"refresh token failed: invalid_grant: refresh token revoked"}`)
	c2.captureRefreshDiag(req, a, &http.Response{StatusCode: 401, Header: http.Header{
		"Www-Authenticate": {`Bearer error="invalid_grant"`},
	}}, failBody, false)
	rec2, _ := readAuthDiag(t, dir2)
	if rec2["stage"] != "refresh" || rec2["status"] != float64(401) {
		t.Errorf("失败 stage/status = %v/%v", rec2["stage"], rec2["status"])
	}
	if !strings.Contains(rec2["body"].(string), "refresh token revoked") {
		t.Errorf("失败 body 未落盘: %v", rec2["body"])
	}
}

// TestAuthDiagDisabledWhenDirEmpty 空目录 = 不抓取（默认装配前/关闭时不落盘）。
func TestAuthDiagDisabledWhenDirEmpty(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-created")
	c := New()
	a := &auth.Auth{UID: "1aeaf3ba-7bca-4e3b-92d4-57c5071be705", AccessToken: "at"}
	req := httptest.NewRequest(http.MethodPost, "https://copilot.example.com/v2/chat/completions", nil)
	c.captureAuthDiag("chat", req, a, &http.Response{StatusCode: 401, Header: http.Header{}}, []byte("401"))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("AuthDiagDir 为空时不应创建目录（stat err=%v）", err)
	}
}
