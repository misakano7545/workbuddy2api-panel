package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/loginsite"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/proxypool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestLoginSendsAndStoresDeviceToken issue #438：在 workbuddy 桌面回退档配置了
// 设备令牌（环境变量或 upstream.device_token_file）时，登录三端点都要带
// X-Device-Token，且新号落盘带 device_token，避免「从签发那一刻就是无设备 session」。
// codebuddy 默认协议档（Linux CLI）按协议规范不发送该头。
func TestLoginSendsAndStoresDeviceToken(t *testing.T) {
	origProtocol := cnProtocolDefault
	SetCNProtocolDefault("workbuddy")
	defer SetCNProtocolDefault(origProtocol)
	for _, tc := range []struct {
		name     string
		envTok   string
		fileTok  string
		wantSend string
	}{
		{"env", "v3:env-token", "", "v3:env-token"},
		{"upstream_file", "", "v3:file-token", "v3:file-token"},
		{"upstream_file_real_v3_length", "", "v3:" + strings.Repeat("a", 1246), "v3:" + strings.Repeat("a", 1246)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", tc.envTok)
			t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN_FILE", "")

			var mu sync.Mutex
			got := map[string]string{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got[r.URL.Path] = r.Header.Get("X-Device-Token")
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				base := "http://" + r.Host
				switch {
				case strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/state"):
					fmt.Fprintf(w, `{"code":0,"msg":"OK","data":{"state":"st-dev","authUrl":"%s/login?state=st-dev"}}`, base)
				case strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token"):
					fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"accessToken":"at-1","refreshToken":"rt-1","expiresIn":3600}}`)
				case strings.HasSuffix(r.URL.Path, "/v2/plugin/login/account"):
					fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"uid":"uid-dev-1","nickname":"dev"}}`)
				default:
					fmt.Fprint(w, `{"code":50000,"msg":"unsupported in test"}`)
				}
			}))
			t.Cleanup(srv.Close)
			withTestSite(t, srv.URL, loginsite.SiteCN)

			m, err := proxypool.New(filepath.Join(t.TempDir(), "proxy-pool.json"), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.Close)
			origLoginHTTP := loginHTTP
			loginHTTP = &http.Client{Timeout: 5 * time.Second}
			t.Cleanup(func() { loginHTTP = origLoginHTTP })

			up := &upstream.Client{
				HTTP:          &http.Client{Timeout: 5 * time.Second},
				ChatBaseCN:    srv.URL,
				BillingBaseCN: srv.URL,
				WebBaseCN:     srv.URL,
			}
			if tc.fileTok != "" {
				fp := filepath.Join(t.TempDir(), "device_token")
				if err := os.WriteFile(fp, []byte(tc.fileTok+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				up.DeviceTokenFile = fp
			}
			authDir := filepath.Join(t.TempDir(), "auths")
			p := New(Config{Pool: pool.New(""), ProxyPool: m, Upstream: up, AuthDir: authDir})

			rec := httptest.NewRecorder()
			p.loginStart(rec, httptest.NewRequest("POST", "/panel/api/login/start", strings.NewReader(`{"site":"cn"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("login/start code=%d body=%s", rec.Code, rec.Body)
			}
			rec = httptest.NewRecorder()
			p.loginPoll(rec, httptest.NewRequest("GET", "/panel/api/login/poll?state=st-dev", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("login/poll code=%d body=%s", rec.Code, rec.Body)
			}
			var done map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &done)
			if done["done"] != true {
				t.Fatalf("登录未完成: %s", rec.Body)
			}

			for path, tok := range got {
				// 登录三端点里 state/token 必须带；account 未要求（保留观测不强制）。
				if strings.HasSuffix(path, "/v2/plugin/auth/state") || strings.HasSuffix(path, "/v2/plugin/auth/token") {
					if tok != tc.wantSend {
						t.Errorf("%s X-Device-Token = %q want %q", path, tok, tc.wantSend)
					}
				}
			}
			if len(got) < 3 {
				t.Errorf("应至少看到 state/token/account 三个端点，实际 %v", got)
			}
			raw, err := os.ReadFile(filepath.Join(authDir, "workbuddy-uid-dev-1.json"))
			if err != nil {
				t.Fatalf("读取落盘 auth: %v", err)
			}
			if !strings.Contains(string(raw), tc.wantSend) {
				t.Errorf("落盘 auth 未保存 device_token: %s", raw)
			}
		})
	}
}
