package upstream

import (
	"net/http"
	"strings"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// officialConnectionValue 给出该 path 上官方客户端实际发送的 Connection 值。
//
// 2026-10-30 双版本真机抓包（CN 5.9.3 / GL 5.9.4）：官方在每条 RPC 上都显式
// 写了 Connection —— 除 /v3/config 是 close 外，其余全是 keep-alive。
// HTTP/1.1 默认即复用，Go 因此从不发送这一行，但头集合少了它就是少一个字段；
// 风控按白名单查头时，"缺一个官方必发的头"和"多一个官方不发的头"一样显眼。
//
// 没抓到过的 path 返回空串，保持 Go 默认行为，不臆造。
func officialConnectionValue(path string) string {
	switch path {
	case "/v3/config":
		return "close"
	// 2026-12-25 双版本真机抓包（CN 5.13.2 / GL 5.13.4）补齐的 RPC 族：
	// 凡 HTTP/1.1 发出的请求（node fetch / axios）都显式写 Connection: keep-alive，
	// 只有 /v3/config 是 close；HTTP/2 的那些（/v1/metrics、playbook 等）没有这一行。
	case "/v2/chat/completions", "/v2/chat/busy", "/v2/report",
		"/v2/plugin/auth/token/refresh",
		"/billing/meter/get-user-resource-summary",
		"/billing/meter/get-user-resource-paid-packages",
		"/billing/meter/get-user-resource-free-packages",
		"/v2/billing/meter/checkin-activity-status",
		"/portal/operation-platform/market/expert/list":
		return "keep-alive"
	}
	// 会话列表走同一条 node fetch 通道，抓包里 72+7+6+5+4+3+3 条全是 keep-alive。
	if strings.HasPrefix(path, "/console/as/conversations/") {
		return "keep-alive"
	}
	return ""
}

// applyConnectionHeader 把官方那个显式的 Connection 头补回去。
//
// close 不能写进 Header：net/http 的 transferWriter 会按 req.Close 自己写一行
// Connection: close，手写会重复成两行。keep-alive 相反 —— Go 认为它是默认值所以
// 从不发出，必须手写才会出现在线上字节里。
func applyConnectionHeader(req *http.Request) {
	switch officialConnectionValue(req.URL.Path) {
	case "close":
		req.Close = true
	case "keep-alive":
		req.Header.Set("Connection", "keep-alive")
	}
}

// do is the single account-aware HTTP exit, including nonstandard header families.
//
// 头名拼写在这里统一纠正（headcase.go），Connection 在这里补发（官方必发，
// Go 默认不发）。所有 13 个出站点都收敛到本函数，挂一次即覆盖全部出站。
func (c *Client) do(req *http.Request, a *auth.Auth, chat bool) (*http.Response, error) {
	// 账号级出站节拍：所有账号感知出站都收敛到本函数，挂这里即全覆盖。
	// a == nil 的公共请求（无账号身份的目录/探测）不节流。
	if a != nil && c.BeforeDispatch != nil {
		c.BeforeDispatch(req.Context(), a.UID)
	}
	req = normalizeHeaderSpelling(req)
	applyConnectionHeader(req)
	client := c.HTTP
	if chat {
		client = c.chatHTTP()
	}
	// 按凭据换 Transport：同出口的两个账号绝不共用一条 TCP/TLS（理由见
	// connpool.go 顶部）。a == nil 或功能关闭时 clientFor 原样返回。
	client = c.clientFor(client, a)
	if c.ProxyPool == nil || a == nil {
		return client.Do(req)
	}
	// 代理池也要按凭据分池：同一节点上两个账号共用一条 TCP 同样是身份泄漏。
	return c.ProxyPool.Do(client, req, a.UID, a.Realm(), credKey(a))
}
