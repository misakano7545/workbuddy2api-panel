// official_fixture_test.go 官方客户端抓包夹具对拍（审计用，默认跳过）。
//
// 跑法：WB2A_PARITY=1 go test ./internal/upstream -run TestOfficialParity -v
//
// 夹具 testdata/official_*_head.txt 是 **WorkBuddy 官方桌面端真机抓包**的
// 原始请求头原文（保序、保大小写、已脱敏）。本测试做三件事：
//
//  1. 用生产代码构造同路径请求，经裸 TCP 抓真实出站字节；
//  2. 从字节里解析头名（Go 的 http.Header 拿不到原始大小写，必须看 wire）；
//  3. 与夹具逐名比对：集合 / 大小写 / 静态值，输出差异表。
//
// 它不做断言门禁——差异本身就是审计结论，由人决定改不改。
// 默认跳过，不污染常规 CI。
package upstream

import (
	"bufio"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// officialCase 一张夹具对应的生产代码调用方式。
type officialCase struct {
	fixture string // testdata/official_xxx_head.txt
	path    string // 对照的请求路径（夹具第一行里的）
	chat    bool   // 走 chatHTTP（SSE 那条）而不是 HTTP
	gl      bool   // true = 用国际版账号（realm 分叉：品牌 slug / X-Private-Data / 域名）
	build   func(c *Client, a *auth.Auth, base string) *http.Request
}

// dynamicHeader 值每次不同、不能逐一比对（只比存在性与形态）。
var dynamicHeader = map[string]bool{
	"x-request-id": true, "x-conversation-message-id": true,
	"x-conversation-request-id": true, "x-root-request-id": true,
	"x-conversation-id": true, "acp-connection-id": true,
	"traceparent": true, "b3": true, "x-b3-traceid": true,
	"x-b3-parentspanid": true, "x-b3-spanid": true, "x-trace-id": true,
	"baggage": true, "authorization": true, "x-user-id": true,
	"content-length": true, "host": true,
	"content-encoding": true, "cookie": true, "x-device-token": true,
	// x-userinfo = base64({"uin": <uid>, ...})，值随账号 uid 变（与 x-user-id 同类）。
	"x-userinfo": true,
	// x-refresh-token 值随账号的 refresh token 变（夹具里是 <REDACTED-REFRESH-TOKEN>）。
	"x-refresh-token": true,
	// x-domain 从上游 base 推出来，测试里 base 是 127.0.0.1 抓包监听，
	// 生产环境才等于真实域；这条差异是脚手架造成的，不算产品缺陷。
	"x-domain": true,
}

// transportHeader 传输层头，不进内容比对。
//
// connection 不在此列：它的值由 path 决定（keep-alive / close），是官方固定发送的
// 字段而非传输层动态产物，必须参与比对，否则「官方必发、我们从没发过」这类回归
// 永远不会被门禁抓到。
var transportHeader = map[string]bool{
	"host": true, "content-length": true,
	"accept-encoding": true, "content-encoding": true,
}

// versionedHeader 版本段由配置驱动（client_version / cli_version，随分发包走）的头：
// 只比形态，版本号抹成 <v> 再比。夹具是某一版真机原文，不能为了跟版去改它；按号码
// 硬比，每次跟版都得动门禁，等于自己给自己放水。抹掉号码后，UA 少一段、品牌变了、
// x-ide-version 消失照样会红。
//
// x-client-version 同属这一族（值就是 clientVersion(a)，可被 upstream.client_version
// 覆盖）；它的**具体值**由 client_identity 测试逐字钉住，这里只抹号不改覆盖。
//
// 只放开这三个头：x-stainless-package-version / x-stainless-runtime-version 这类不随
// 配置走的版本号必须仍逐字钉住，所以不能对所有头一律抹版本号。
var versionedHeader = map[string]bool{"user-agent": true, "x-ide-version": true, "x-client-version": true}

// verPat 三段式版本号（5.9.3 / 2.165.0）。
var verPat = regexp.MustCompile(`\d+\.\d+\.\d+`)

// parityValue 对拍用的规范值：key 为小写头名。
func parityValue(key, v string) string {
	if versionedHeader[key] {
		return verPat.ReplaceAllString(v, "<v>")
	}
	return v
}

func loadFixture(t *testing.T, name string) (order []string, values map[string]string) {
	t.Helper()
	fp := filepath.Join("testdata", name)
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("读夹具失败 %s: %v", fp, err)
	}
	values = map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	first := true
	for sc.Scan() {
		ln := strings.TrimRight(sc.Text(), "\r")
		if ln == "" {
			continue
		}
		if first {
			first = false
			continue // 请求行
		}
		i := strings.Index(ln, ":")
		if i <= 0 {
			continue
		}
		k := ln[:i]
		v := strings.TrimSpace(ln[i+1:])
		order = append(order, k)
		values[k] = v
	}
	return
}

// parseRawHeaderNames 从原始请求字节里取头名（保大小写、保顺序）。
func parseRawHeaderNames(raw string) (order []string, values map[string]string) {
	values = map[string]string{}
	for _, ln := range strings.Split(raw, "\r\n") {
		i := strings.Index(ln, ":")
		if i <= 0 {
			continue
		}
		k := ln[:i]
		if strings.HasPrefix(strings.ToUpper(ln), "HTTP/") {
			continue
		}
		order = append(order, k)
		values[k] = strings.TrimSpace(ln[i+1:])
	}
	return
}

// lookupVal 大小写不敏感地取值（wire 上的大小写随发送方，不能假定）。
func lookupVal(values map[string]string, key string) string {
	for k, v := range values {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// TestParityValueScope 门禁只对配置驱动的版本段放宽：UA / x-ide-version 换版本号
// 仍算一致，形态变了照样不一致；其余头里的版本号（SDK 包版本、Node 运行时版本）逐字比。
func TestParityValueScope(t *testing.T) {
	cases := []struct {
		key, official, ours string
		same                bool
	}{
		{"user-agent", "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0", "WorkBuddy/5.12.3 WorkBuddy/5.12.3 CLI/2.181.0", true},
		{"user-agent", "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0", "WorkBuddy/5.12.3 CLI/2.181.0", false},
		{"user-agent", "WorkBuddy/5.9.4 workbuddy-ai/5.9.4 CLI/2.165.0", "WorkBuddy/5.9.4 WorkBuddy/5.9.4 CLI/2.165.0", false},
		{"x-ide-version", "5.9.3", "5.12.3", true},
		{"x-stainless-package-version", "6.25.0", "6.26.0", false},
		{"x-stainless-runtime-version", "v22.21.1", "v22.22.0", false},
	}
	for _, tc := range cases {
		if got := parityValue(tc.key, tc.official) == parityValue(tc.key, tc.ours); got != tc.same {
			t.Errorf("%s: %q vs %q 判一致=%v want %v", tc.key, tc.official, tc.ours, got, tc.same)
		}
	}
}

// TestOfficialParity 逐路径对拍官方真机头与本项目出站头。
//
// 两种模式：
//
//	WB2A_PARITY=report  只打印差异表，不判失败（审计用）
//	WB2A_PARITY=1       打印 + **断言差异为零**（CI 门禁用）
//
// 默认跳过，不污染常规 go test。
func TestOfficialParity(t *testing.T) {
	mode := os.Getenv("WB2A_PARITY")
	if mode == "" {
		t.Skip("set WB2A_PARITY=1 (gate) 或 WB2A_PARITY=report (audit) to run")
	}
	strict := mode != "report"

	cn := &auth.Auth{UID: "uid-fixture", AccessToken: "AT", RefreshToken: "RT",
		Nickname: "fixture", Domain: "www.workbuddy.cn", DeviceToken: "v3:dev-fixture"}
	// 国际版账号：同一套生产代码，realm 由 domain 决定（X-Client-Product=workbuddy-ai、
	// X-Private-Data=true、X-Domain=www.workbuddy.ai）。
	glAuth := &auth.Auth{UID: "uid-fixture", AccessToken: "AT", RefreshToken: "RT",
		Nickname: "fixture", Domain: "www.workbuddy.ai", DeviceToken: "v3:dev-fixture"}
	meta := ChatMeta{
		ConversationID:        "f7c6c392-e016-43bb-beca-ab918b436668",
		ConversationRequestID: "01a194ad31c27d81804ee9915cf954fb",
		CacheKeyID:            "sess-fixture",
	}

	cases := []officialCase{
		{
			fixture: "official_chat_head.txt", path: "/v2/chat/completions", chat: true,
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				req, _ := http.NewRequest(http.MethodPost, base+"/v2/chat/completions",
					strings.NewReader(`{"model":"x","messages":[]}`))
				c.ChatHeaders(req, a, "", meta)
				return req
			},
		},
		{
			// 国际版 5.13.4 真机 chat（2026-12-25 抓包）：头集合与顺序同国内 5.13.2，
			// 只分叉版本段 / X-Client-Product=workbuddy-ai / X-Private-Data=true / 域名。
			fixture: "official_gl_chat_head.txt", path: "/v2/chat/completions", chat: true, gl: true,
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				req, _ := http.NewRequest(http.MethodPost, base+"/v2/chat/completions",
					strings.NewReader(`{"model":"x","messages":[]}`))
				c.ChatHeaders(req, a, "", meta)
				return req
			},
		},
		{
			fixture: "official_chat_busy_head.txt", path: "/v2/chat/busy",
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				// 真走生产函数 ModelBusy：手工拼头会漏掉它注入的身份头，
				// 那是脚手架缺陷、会被误读成产品漏发。这里用 ChatBaseCN 把
				// 上游指到抓包监听上，由 ModelBusy 自己构造请求。
				c.ChatBaseCN = base
				_, _ = c.ModelBusy(a, []string{"hy3"})
				return nil // ModelBusy 已经发过请求
			},
		},
		{
			// 国际版 5.13.4 真机 /v2/chat/busy（2026-12-25 抓包）：UA 走 RPC 族
			// （workbuddy-ai/…），头集合同 CN 5.13.2。
			fixture: "official_gl_chat_busy_head.txt", path: "/v2/chat/busy", gl: true,
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				c.ChatBaseGlobal = base
				_, _ = c.ModelBusy(a, []string{"hy3"})
				return nil
			},
		},
		{
			fixture: "official_report_cn_head.txt", path: "/v2/report",
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				c.ChatBaseCN = base
				_ = c.ReportDesktopEvent(a, DesktopEvent{"eventCode": "fixture"})
				return nil
			},
		},
		{
			// 国际版 5.13.4 真机 /v2/report（2026-12-25 抓包）：RPC 族 UA（slug 首段），
			// 带 X-Device-Token 与 X-Client-*。
			fixture: "official_gl_report_head.txt", path: "/v2/report", gl: true,
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				c.ChatBaseGlobal = base
				_ = c.ReportDesktopEvent(a, DesktopEvent{"eventCode": "fixture"})
				return nil
			},
		},
		{
			fixture: "official_refresh_cn_head.txt", path: "/v2/plugin/auth/token/refresh",
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				req, _ := http.NewRequest(http.MethodPost, base+"/v2/plugin/auth/token/refresh",
					strings.NewReader(`{}`))
				c.RefreshHeaders(req, a)
				if resp, err := c.do(req, a, false); err == nil {
					resp.Body.Close()
				}
				return nil
			},
		},
		{
			// 国际版 5.13.4 真机 /v2/plugin/auth/token/refresh（2026-12-25 抓包）。
			fixture: "official_gl_refresh_head.txt", path: "/v2/plugin/auth/token/refresh", gl: true,
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				req, _ := http.NewRequest(http.MethodPost, base+"/v2/plugin/auth/token/refresh",
					strings.NewReader(`{}`))
				c.RefreshHeaders(req, a)
				if resp, err := c.do(req, a, false); err == nil {
					resp.Body.Close()
				}
				return nil
			},
		},
		{
			fixture: "official_v3config_head.txt", path: "/v3/config",
			build: func(c *Client, a *auth.Auth, base string) *http.Request {
				// 走生产函数而不是手拼头：fetchV3ConfigModelMap 会注入 X-Client-* 等
				// 身份头，手拼的脚手架看不到这些，夹具与产线就会悄悄分叉
				// （2026-11-18 抓包确认官方 /v3/config 3/3 条都带 X-Client-*）。
				c.ChatBaseCN = base
				_, _, _ = c.fetchV3ConfigModelMap(a, "")
				return nil // 生产函数已经发过请求
			},
		},
	}

	for _, tc := range cases {
		t.Run(strings.TrimSuffix(strings.TrimPrefix(tc.fixture, "official_"), "_head.txt"), func(t *testing.T) {
			offOrder, offVals := loadFixture(t, tc.fixture)

			a := cn
			if tc.gl {
				a = glAuth
			}

			var raw string
			c := probeClient()
			if tc.gl {
				// 官方国际版桌面端抓包也带 X-Device-Token（夹具里 3 张 GL 头都有）；
				// 本仓默认只给 CN 发（device_token_intl=false，防多号共用设备令牌被关联），
				// 对齐官方字节时显式打开该开关。
				c.DeviceTokenIntl = true
			}
			raw = rawCaptured(t, false, func(base string) {
				req := tc.build(c, a, base)
				if req == nil {
					return // build 自己发了请求（如 ModelBusy）
				}
				// 必须经 do()：它是唯一出站口，头名拼写纠正（normalizeHeaderSpelling）
				// 就在里面。直接 c.HTTP.Do() 会绕过它，看到的不是生产真实字节。
				if tc.chat {
					c.ChatBaseCN = base
				}
				resp, err := c.do(req, a, tc.chat)
				if err != nil {
					return
				}
				resp.Body.Close()
			})
			if i := strings.Index(raw, "\r\n\r\n"); i >= 0 {
				raw = raw[:i]
			}
			gotOrder, gotVals := parseRawHeaderNames(raw)
			if len(gotOrder) == 0 {
				t.Fatalf("未抓到出站请求字节（raw=%q）", raw[:min(len(raw), 120)])
			}

			// 1) 集合差异（小写归并，跳过传输层头）
			offSet, gotSet := map[string]string{}, map[string]string{}
			for _, k := range offOrder {
				if !transportHeader[strings.ToLower(k)] {
					offSet[strings.ToLower(k)] = k
				}
			}
			for _, k := range gotOrder {
				if !transportHeader[strings.ToLower(k)] {
					gotSet[strings.ToLower(k)] = k
				}
			}
			var missing, extra []string
			for k, orig := range offSet {
				if _, ok := gotSet[k]; !ok {
					missing = append(missing, orig)
				}
			}
			for k, orig := range gotSet {
				if _, ok := offSet[k]; !ok {
					extra = append(extra, orig)
				}
			}

			// 2) 大小写差异
			var caseDiff []string
			for k, orig := range offSet {
				if g, ok := gotSet[k]; ok && g != orig {
					caseDiff = append(caseDiff, orig+"  ←项目 "+g)
				}
			}

			// 3) 静态值差异
			var valDiff []string
			for k, orig := range offSet {
				if dynamicHeader[k] {
					continue
				}
				g, ok := gotSet[k]
				if !ok {
					continue
				}
				if parityValue(k, offVals[orig]) != parityValue(k, gotVals[g]) {
					valDiff = append(valDiff, k+": 官方="+strconv.Quote(offVals[orig])+" 项目="+strconv.Quote(gotVals[g]))
				}
			}

			t.Logf("\n===== %s =====", tc.fixture)
			t.Logf("官方 %d 头 / 项目 %d 头（不含传输层）", len(offSet), len(gotSet))
			if len(missing) > 0 {
				t.Logf("【漏发】%v", missing)
			}
			if len(extra) > 0 {
				t.Logf("【多发】%v", extra)
			}
			if len(caseDiff) > 0 {
				t.Logf("【大小写不同 %d 项】", len(caseDiff))
				for _, d := range caseDiff {
					t.Logf("   %s", d)
				}
			}
			if len(valDiff) > 0 {
				t.Logf("【值不同】")
				for _, d := range valDiff {
					t.Logf("   %s", d)
				}
			}
			total := len(missing) + len(extra) + len(caseDiff) + len(valDiff)
			if total == 0 {
				t.Logf("完全一致")
			}

			// Accept-Encoding 单独判定：它是可指纹化的头，但有两个已知边界——
			//   1. chat 链路有意保留 Go 自动 gzip（SSE 流解压风险，见 ChatHeaders）；
			//   2. 真机某些路径（chat/busy、v3/config）没有这个头，而 Go 一定会补
			//      gzip，除非全局 DisableCompression——那会把所有链路的透明解压关掉。
			// 所以只对「真机有值」的路径做相等断言，chat 允许降级成 gzip。
			offAE := lookupVal(offVals, "Accept-Encoding")
			gotAE := lookupVal(gotVals, "Accept-Encoding")
			t.Logf("Accept-Encoding: 官方=%q 项目=%q", offAE, gotAE)

			if strict {
				if total > 0 {
					t.Errorf("%s：与官方真机存在 %d 处差异（漏发%d/多发%d/大小写%d/值%d）",
						tc.fixture, total, len(missing), len(extra), len(caseDiff), len(valDiff))
				}
				if offAE != "" {
					wantAE := offAE
					if tc.chat {
						// 已知残留：chat 交回 net/http 自动 gzip。
						wantAE = "gzip"
					}
					if gotAE != wantAE {
						t.Errorf("%s：Accept-Encoding=%q want %q", tc.fixture, gotAE, wantAE)
					}
				}
			}
		})
	}
}
