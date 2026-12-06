// client_identity_test.go 钉住 X-Client-Version / X-Client-Platform / X-Client-Product
// 三头的 realm 口径：**两侧都发**，只有 X-Client-Product 段分叉
// （国内 `WorkBuddy` / 国际 `workbuddy-ai`）。
//
// 为什么必须有这条测试：两侧分发包不同（CN 5.11.3 / GL 5.11.7），但**同一个注入器**
// 对两条链路都生效；唯一随 realm 变的是产品段。一旦有人把产品段写死成驼峰，国际链路
// 就会发出官方从不用的 `WorkBuddy`（真机自报 `workbuddy-ai`）。
// 一旦有人把注入挪进 realm 无关的公共路径，国际链路就会多出一层官方没有的指纹，
// 而现有 golden 测试只覆盖 CN，看不出来——所以这里对每个头构造函数各断言一次两侧。
package upstream

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

var clientIdentityHeaders = []string{"X-Client-Version", "X-Client-Platform", "X-Client-Product"}

func cnProbeAuth() *auth.Auth {
	return &auth.Auth{UID: "u-cn", AccessToken: "AT", RefreshToken: "RT", Nickname: "cn"}
}

func globalProbeAuth() *auth.Auth {
	return &auth.Auth{UID: "u-gl", AccessToken: "AT", RefreshToken: "RT", Nickname: "gl",
		Domain: "www.workbuddy.ai"}
}

// builders 覆盖所有会打到首方 endpoint 的头构造函数（含手搓头的那几条路径）。
var builders = []struct {
	name string
	set  func(c *Client, req *http.Request, a *auth.Auth)
}{
	{"CommonHeaders", func(c *Client, req *http.Request, a *auth.Auth) { c.CommonHeaders(req, a) }},
	{"ChatHeaders", func(c *Client, req *http.Request, a *auth.Auth) { c.ChatHeaders(req, a, "", ChatMeta{}) }},
	{"BillingHeaders", func(c *Client, req *http.Request, a *auth.Auth) { c.BillingHeaders(req, a) }},
	{"RefreshHeaders", func(c *Client, req *http.Request, a *auth.Auth) { c.RefreshHeaders(req, a) }},
}

// 客户端从不发 X-Machine-ID / X-Session-ID（5.9.3 真机 40 头逐一比对 + app.asar 反编译
// 双重确认，见 CommonHeaders 注释）：四条出站头族一条都不许带。设备标识在 /v2/report 的
// body 里（desktop.go 的 machineId / sessionId），不是头。
//
// 为什么单独钉这条：ithtelab/workbuddy-manager#514 报的正是「某个域忘了注入」，并建议把
// 注入补进 BillingHeaders。照着补就是给全路径发客户端从不发的头，而现有测试只断言了
// Accept / X-Client-*，没有任何一条能挡住这个「越补越像自造」的方向。
func TestNoAccountStableDeviceHeaders(t *testing.T) {
	c := New()
	for _, b := range builders {
		t.Run(b.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "https://www.workbuddy.cn/v2/report", nil)
			b.set(c, req, cnProbeAuth())
			for _, h := range []string{"X-Machine-ID", "X-Session-ID"} {
				if got := req.Header.Get(h); got != "" {
					t.Errorf("%s 发出了客户端从不发的 %s=%q", b.name, h, got)
				}
			}
		})
	}
}

func TestClientIdentityRealmIsolation(t *testing.T) {
	c := New()
	req := func() *http.Request {
		return httptest.NewRequest("POST", "https://www.workbuddy.cn/v2/report", nil)
	}
	for _, b := range builders {
		t.Run(b.name, func(t *testing.T) {
			cn := req()
			b.set(c, cn, cnProbeAuth())
			for _, h := range clientIdentityHeaders {
				if cn.Header.Get(h) == "" {
					t.Errorf("%s 国内版缺 %s", b.name, h)
				}
			}
			if got := cn.Header.Get("X-Client-Version"); got != "5.11.3" {
				t.Errorf("国内版 X-Client-Version=%q want 5.11.3", got)
			}
			if got := cn.Header.Get("X-Client-Platform"); got != "windows" {
				t.Errorf("国内版 X-Client-Platform=%q want windows", got)
			}
			if got := cn.Header.Get("X-Client-Product"); got != "WorkBuddy" {
				t.Errorf("国内版 X-Client-Product=%q want WorkBuddy", got)
			}

			gl := req()
			b.set(c, gl, globalProbeAuth())
			for _, h := range clientIdentityHeaders {
				if gl.Header.Get(h) == "" {
					t.Errorf("%s 国际版缺 %s", b.name, h)
				}
			}
			if got := gl.Header.Get("X-Client-Version"); got != "5.11.7" {
				t.Errorf("国际版 X-Client-Version=%q want 5.11.7", got)
			}
			if got := gl.Header.Get("X-Client-Platform"); got != "windows" {
				t.Errorf("国际版 X-Client-Platform=%q want windows", got)
			}
			if got := gl.Header.Get("X-Client-Product"); got != "workbuddy-ai" {
				t.Errorf("国际版 X-Client-Product=%q want workbuddy-ai", got)
			}
		})
	}
}

// TestClientIdentityNilAuth 匿名请求（无账号）不注入：没有 realm 就没有版本语义。
func TestClientIdentityNilAuth(t *testing.T) {
	c := New()
	req := httptest.NewRequest("POST", "https://www.workbuddy.cn/v2/report", nil)
	c.CommonHeaders(req, nil)
	for _, h := range clientIdentityHeaders {
		if got := req.Header.Get(h); got != "" {
			t.Errorf("nil 账号不该发 %s，实际=%q", h, got)
		}
	}
}

// TestClientIdentityFollowsOverride 三个头随 config 的 client_version 覆盖一起走，
// 不允许留一个「头里报 5.11.3、UA 里报别的」的错位版本。
func TestClientIdentityFollowsOverride(t *testing.T) {
	c := New()
	c.ClientVersion = "5.9.3"
	req := httptest.NewRequest("POST", "https://www.workbuddy.cn/v2/report", nil)
	c.CommonHeaders(req, cnProbeAuth())
	if got := req.Header.Get("X-Client-Version"); got != "5.9.3" {
		t.Errorf("X-Client-Version=%q want 覆盖值 5.9.3", got)
	}
	if ua := req.Header.Get("User-Agent"); ua != "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.176.0" {
		t.Errorf("UA=%q 与 X-Client-Version 不一致", ua)
	}
}

// TestClientIdentityDesktopReport 手搓头的 /v2/report 也必须带上（真机 7/7）。
func TestClientIdentityDesktopReport(t *testing.T) {
	var cnHdr, glHdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-User-Id") == "u-cn" {
			cnHdr = r.Header.Clone()
		} else {
			glHdr = r.Header.Clone()
		}
		w.Write([]byte(`{"code":0,"msg":"OK","data":{}}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL}
	if err := c.ReportDesktopEvent(cnProbeAuth(), DesktopEvent{"eventCode": "appearance_skin_apply"}); err != nil {
		t.Fatalf("CN report: %v", err)
	}
	if err := c.ReportDesktopEvent(globalProbeAuth(), DesktopEvent{"eventCode": "appearance_skin_apply"}); err != nil {
		t.Fatalf("GL report: %v", err)
	}
	if cnHdr == nil || glHdr == nil {
		t.Fatalf("没捕获到两侧请求 cn=%v gl=%v", cnHdr != nil, glHdr != nil)
	}
	for _, h := range clientIdentityHeaders {
		if cnHdr.Get(h) == "" {
			t.Errorf("CN /v2/report 缺 %s", h)
		}
		if glHdr.Get(h) == "" {
			t.Errorf("GL /v2/report 缺 %s", h)
		}
	}
	if got := glHdr.Get("X-Client-Product"); got != "workbuddy-ai" {
		t.Errorf("GL /v2/report X-Client-Product=%q want workbuddy-ai", got)
	}
}

// TestClientIdentityNotOnMPPaths 小程序口径的请求只带平台段，不带桌面端那三头。
//
// 这些路径（growth 任务 accept / claim）先调 BillingHeaders（CN 号会把
// X-Client-Version/Platform/Product 打上），再覆盖 X-Client-Platform: miniprogram。
// 不撤三头就会发出 `5.11.3 / miniprogram / WorkBuddy`：桌面端不会说 miniprogram，
// 小程序也不会自报 5.11.3 与 WorkBuddy（真机小程序是 2.4.0 / mp-weixin / workbuddy-mp）。
func TestClientIdentityNotOnMPPaths(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		if strings.Contains(r.URL.Path, "/claim") {
			w.Write([]byte(`{"code":0,"msg":"OK","data":{"already_claimed":false,"credit":100,"energy":5}}`))
			return
		}
		w.Write([]byte(`{"code":0,"msg":"OK","data":[{"task_code":"chat_5","current":1,"target":1}]}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL}
	a := cnProbeAuth()
	if err := c.AcceptTasksMP(a, []string{"Sequential_Tasks_1"}); err != nil {
		t.Fatalf("AcceptTasksMP: %v", err)
	}
	if _, _, err := c.ClaimRewardMP(a, "Sequential_Tasks_1"); err != nil {
		t.Fatalf("ClaimRewardMP: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("应发两次上游请求，实际 %d", len(seen))
	}
	for i, h := range seen {
		if got := h.Get("X-Client-Platform"); got != mpPlatform {
			t.Errorf("第 %d 次请求 X-Client-Platform=%q want %q", i+1, got, mpPlatform)
		}
		for _, k := range []string{"X-Client-Version", "X-Client-Product"} {
			if got := h.Get(k); got != "" {
				t.Errorf("第 %d 次请求（小程序口径）不该带 %s，实际=%q", i+1, k, got)
			}
		}
	}
}
