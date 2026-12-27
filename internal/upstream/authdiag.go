// authdiag.go 认证诊断自动抓取：401 / session_dead / refresh 现场自动落盘。
//
// 背景：2026-12-27 刚重登的号（汪 / pt）在 20 分钟内齐刷刷被上游吊销
// （12153 invalid_grant: refresh token revoked），但 401 响应体只有 openresty
// 的 HTML，真正能区分「网关瞬时拦截 / token 被吊销 / 别的客户端踢了 session」的
// 信息（WWW-Authenticate 响应头、当时用的是哪条 token、会话声明里的 client_host）
// 每次都得人工复现才拿得到。这里把这些现场自动存成 JSONL：
//
//	<AuthDiagDir>/auth-YYYYMMDD.jsonl（保留 7 天，单文件封顶 4 MiB）
//
// 覆盖事件：
//   - chat / json：上游返回 401 或归类为 session_dead 的响应
//   - refresh：refresh 端点失败（HTTP 4xx 或业务 code!=0）
//   - refresh_ok：refresh 成功（记新旧 token 指纹，追「我们自己有没有轮换过 RT」）
//
// 安全边界：**不写 token 明文**（只写 sha256 前 8 hex + 长度的指纹，可与日志/存档做
// 相等性比对）；JWT 只摘非 PII 声明（sid/jti/iat/exp/client_host/login_method 等，
// 不写 preferred_username/email）；响应体截断 4 KiB；响应头去掉 Set-Cookie。
// 不写请求体（含用户提示词）。写盘失败只记日志，绝不影响请求。
package upstream

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
)

const (
	authDiagRetention = 7 * 24 * time.Hour
	authDiagBodyMax   = 4096
	authDiagHdrValMax = 512
	authDiagFileMax   = int64(4 << 20)
)

var authDiagMu sync.Mutex

// authDiagRecord 一条认证诊断记录。字段尽量平铺方便 grep/jq。
type authDiagRecord struct {
	Time        string              `json:"time"`
	Stage       string              `json:"stage"` // chat / json / refresh / refresh_ok
	Method      string              `json:"method,omitempty"`
	URL         string              `json:"url,omitempty"` // scheme://host/path（去 query）
	Account     string              `json:"account,omitempty"`
	UID8        string              `json:"uid8,omitempty"`
	Realm       string              `json:"realm,omitempty"`
	Status      int                 `json:"status,omitempty"`
	TokenAgeSec *int64              `json:"token_age_sec,omitempty"` // 当前 AT 的 iat 距今秒数
	Req         authDiagReqInfo     `json:"req"`
	JWT         map[string]any      `json:"jwt,omitempty"`
	RespHeaders map[string][]string `json:"resp_headers,omitempty"`
	Body        string              `json:"body,omitempty"`
	Note        string              `json:"note,omitempty"`
}

type authDiagReqInfo struct {
	ATFingerprint string `json:"at_fp,omitempty"`
	RTFingerprint string `json:"rt_fp,omitempty"`
	HasDeviceTok  bool   `json:"has_device_token,omitempty"`
	XDomain       string `json:"x_domain,omitempty"`
	XProduct      string `json:"x_product,omitempty"`
	UserAgent     string `json:"user_agent,omitempty"`
}

// captureAuthDiag 落一条 chat/json 401 现场（resp/body 来自上游响应）。
func (c *Client) captureAuthDiag(stage string, req *http.Request, a *auth.Auth, resp *http.Response, body []byte) {
	if c.AuthDiagDir == "" || req == nil {
		return
	}
	rec := c.authDiagBase(stage, req, a, resp)
	if resp != nil {
		rec.RespHeaders = authDiagHeaders(resp.Header)
	}
	rec.Body = truncate(string(body), authDiagBodyMax)
	authDiagAppend(c.AuthDiagDir, rec)
}

// captureRefreshDiag 落一条 refresh 结果：成功只记新旧 token 指纹（响应体里是
// 明文新 token，绝不能原样落盘），失败才带响应体/响应头现场。
func (c *Client) captureRefreshDiag(req *http.Request, a *auth.Auth, resp *http.Response, raw []byte, ok bool) {
	if c.AuthDiagDir == "" || req == nil {
		return
	}
	if ok {
		rec := c.authDiagBase("refresh_ok", req, a, resp)
		var env apiEnvelope
		if json.Unmarshal(raw, &env) == nil {
			var tok struct {
				AccessToken  string `json:"accessToken"`
				RefreshToken string `json:"refreshToken"`
				ExpiresIn    int64  `json:"expiresIn"`
			}
			if json.Unmarshal(env.Data, &tok) == nil {
				rec.Note = "new_at_fp=" + authDiagTokFP(tok.AccessToken) +
					" new_rt_fp=" + authDiagTokFP(tok.RefreshToken) +
					" expires_in=" + strconv.FormatInt(tok.ExpiresIn, 10)
			}
		}
		authDiagAppend(c.AuthDiagDir, rec)
		return
	}
	rec := c.authDiagBase("refresh", req, a, resp)
	if resp != nil {
		rec.RespHeaders = authDiagHeaders(resp.Header)
	}
	rec.Body = truncate(string(raw), authDiagBodyMax)
	authDiagAppend(c.AuthDiagDir, rec)
}

// authDiagBase 组装与响应无关的公共字段（时间 / 账号 / 请求指纹 / JWT 声明摘要）。
func (c *Client) authDiagBase(stage string, req *http.Request, a *auth.Auth, resp *http.Response) authDiagRecord {
	rec := authDiagRecord{Time: time.Now().Format(time.RFC3339Nano), Stage: stage}
	if req != nil {
		rec.Method = req.Method
		if req.URL != nil {
			rec.URL = req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
		}
	}
	if resp != nil {
		rec.Status = resp.StatusCode
	}
	if a != nil {
		rec.Account = logfmt.Label(a.UID, a.Nickname)
		if len(a.UID) >= 8 {
			rec.UID8 = a.UID[:8]
		}
		rec.Realm = a.Realm()
		// 读 token 快照走锁：与 refresh/SaveAtomic 并发读时保持一致。
		a.Lock()
		at, rt, dev := a.AccessToken, a.RefreshToken, a.DeviceToken
		a.Unlock()
		rec.Req.ATFingerprint = authDiagTokFP(at)
		rec.Req.RTFingerprint = authDiagTokFP(rt)
		rec.Req.HasDeviceTok = strings.TrimSpace(dev) != ""
		rec.JWT = authDiagJWT(at)
		if iat, ok := authDiagNum(rec.JWT["iat"]); ok && iat > 0 {
			age := time.Now().Unix() - int64(iat)
			rec.TokenAgeSec = &age
		}
	}
	if req != nil {
		rec.Req.XDomain = req.Header.Get("X-Domain")
		rec.Req.XProduct = req.Header.Get("X-Product")
		rec.Req.UserAgent = req.Header.Get("User-Agent")
	}
	return rec
}

// authDiagTokFP token 指纹：sha256 前 8 hex + 原文长度。可比较（两次是不是同一个
// token）、不可逆，落盘不会泄露凭据。
func authDiagTokFP(tok string) string {
	if tok == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:4]) + ":" + strconv.Itoa(len(tok))
}

// authDiagJWT 从 access token 里摘非 PII 声明（token 可能是 API key，不是 JWT → nil）。
func authDiagJWT(tok string) map[string]any {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return nil
	}
	body, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var all map[string]any
	if json.Unmarshal(body, &all) != nil {
		return nil
	}
	out := map[string]any{}
	for _, k := range []string{"sid", "jti", "iat", "auth_time", "exp", "azp",
		"sub_type", "terminal_type", "login_method", "token_source", "app_type"} {
		if v, ok := all[k]; ok {
			out[k] = v
		}
	}
	if ctx, ok := all["ctx"].(map[string]any); ok {
		if ch, ok := ctx["client_host"]; ok {
			out["client_host"] = ch
		}
	}
	return out
}

func authDiagNum(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// authDiagHeaders 复制响应头（去掉 Set-Cookie，单个值截断）。
func authDiagHeaders(h http.Header) map[string][]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string][]string, len(h))
	for k, vs := range h {
		if strings.EqualFold(k, "Set-Cookie") {
			continue
		}
		cp := make([]string, 0, len(vs))
		for _, v := range vs {
			cp = append(cp, truncate(v, authDiagHdrValMax))
		}
		out[k] = cp
	}
	return out
}

// authDiagAppend 追加一行到按天滚动的 JSONL，并顺手清理超过保留期的旧文件。
func authDiagAppend(dir string, rec authDiagRecord) {
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')
	now := time.Now()
	authDiagMu.Lock()
	defer authDiagMu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("WARN: [authdiag] mkdir %s: %v", dir, err)
		return
	}
	path := filepath.Join(dir, "auth-"+now.Format("20060102")+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("WARN: [authdiag] open %s: %v", path, err)
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() >= authDiagFileMax {
		return
	}
	if _, err := f.Write(line); err != nil {
		log.Printf("WARN: [authdiag] write %s: %v", path, err)
		return
	}
	authDiagPrune(dir, now)
}

// authDiagPrune 删除超过 authDiagRetention 的 auth-*.jsonl。
func authDiagPrune(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := now.Add(-authDiagRetention)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "auth-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// isRefreshPath 判断请求是否打到 refresh 端点（诊断事件按阶段分流用）。
func isRefreshPath(req *http.Request) bool {
	return req != nil && req.URL != nil && strings.HasSuffix(req.URL.Path, "/auth/token/refresh")
}
