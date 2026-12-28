// modelbusy.go 上游「模型繁忙度」观测（官方桌面端 POST /v2/chat/busy）。
//
// 逆向来源：syan-anan/wb-syan 的 internal/upstream/modelbusy.go（其文件头注明形状来自
// xiaofan6ya/workbuddy2api 的 admin/model_busy.py）；线上实测（2026-10-16，CN）：
//
//	POST {chatBase}/v2/chat/busy        ← 与 /v2/chat/completions 同 base，路径必须带 /v2
//	请求: {"models": ["glm-5.3-flash", "deepseek-v4-pro"]}   ← 单次上限 50 个（超出分批）
//	响应: {"code":0,"data":[{"model":"glm-5.3-flash","busy_level":"idle"}, ...]}
//
// busy_level ∈ idle | normal | busy | congested | unavailable（实测还会出 unknown）。实测发现该结果**单次请求可降级**：同一批模型重查三次分别得 idle/unknown/idle，
// n=21 的一次得 9 idle + 1 congested + 10 unknown —— unknown 是服务端当次无数据（不是模型不合法），故
// 不得把 unknown 当成「不可用」展示，也不能据此改选号。这是**观测数据**，不是
// 路由依据：真正决定选号的是 pool 的冷却/熔断状态，本文件不参与任何选号决策，只给面板看（当次取不到就不填）
// ——它恰好解释了 chat 侧偶发的 429 / 6021 queue.full（同一上游容量现象的事前面）。
package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
)

const (
	modelBusyPath = "/v2/chat/busy"
	// modelBusyBatch 单批模型数上限。上游硬限制，超限整批被拒，故必须分批。
	modelBusyBatch = 50
)

// ModelBusy 查一批模型的繁忙度，返回 model → busy_level（上游未返回的模型不在 map 里）。
// 只读、无副作用；失败原样返回错误（调用方不填即可，不得据此改变选号）。
func (c *Client) ModelBusy(a *auth.Auth, models []string) (map[string]string, error) {
	out := map[string]string{}
	// 国际版没有这条端点：2026-10-29 5.9.3 真机抓包（www.workbuddy.ai）10 次 POST /v2/chat/busy
	// 全部 404，同一 token 直连复验也是 404 {"error_msg":"404 Route Not Found"}，而国内版同路径 200。
	// 官方客户端自己也在打这条不存在的路径（说明是服务端没部署，不是我们路径写错）。
	//
	// 一旦探到 404 就记住，本进程后续调用直接返回空表：繁忙度是**纯观测**数据（见文件头），
	// 拿到 404 既不值得每轮刷新重试一次、也不该让上层把「观测失败」记成错误（面板会把
	// busy 失败并进目录错误列表，进而拒绝写目录缓存）。
	//
	// 自愈口子：上游若补上该端点，重启进程即重新探测（不做持久化），不需要改代码。
	if c.globalOn(a) && c.modelBusyUnsupported.Load() {
		return out, nil
	}
	for i := 0; i < len(models); i += modelBusyBatch {
		end := i + modelBusyBatch
		if end > len(models) {
			end = len(models)
		}
		raw, err := json.Marshal(map[string]any{"models": models[i:end]})
		if err != nil {
			return out, err
		}
		req, err := http.NewRequest(http.MethodPost, c.chatBase(a)+modelBusyPath, bytes.NewReader(raw))
		if err != nil {
			return out, err
		}
		// 头族按真机 /v2/chat/busy 逐头对齐——**不是** chat 那套重头族：
		//
		//	Accept: application/json, text/plain, */*
		//	Content-Type: application/json
		//	User-Agent: <RPC 族>   CN  WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0
		//	                      GL  workbuddy-ai/5.9.4 workbuddy-ai/5.9.4 CLI/2.165.0
		//	X-Request-ID / X-Product: SaaS / Authorization / X-User-Id / X-Domain
		//
		// 真机这条路径**不发** X-Conversation-* / acp-connection-id / baggage / b3 /
		// x-stainless-* / x-codebuddy-request，也没有 X-Requested-With。旧实现直接复用
		// ChatHeaders，等于给一个官方轻请求套上 20 多个它从不发的头。
		//
		// UA 取 rpcUAFor（首段即品牌 slug），不是 userAgent（chat 的 SDK 形态）：
		// 2026-10-30 国际版 5.9.4 真机 /v2/chat/busy = `workbuddy-ai/5.9.4 workbuddy-ai/
		// 5.9.4 CLI/2.165.0`，而同一会话的 /v2/chat/completions 首段是驼峰 WorkBuddy。
		// CN 下两者同值（品牌段本来就是驼峰），故只有 GL 会分叉。
		req.Header.Set("Accept", "application/json, text/plain, */*")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", c.rpcUAFor(a))
		req.Header.Set("X-Request-ID", session.NewTraceID()) // 真机为纯随机 32 hex（无时间前缀）
		req.Header.Set("X-Product", "SaaS")
		if at := a.AccessTokenValue(); at != "" {
			req.Header.Set("Authorization", "Bearer "+at)
		}
		if a.UID != "" {
			req.Header.Set("X-User-Id", a.UID)
		}
		req.Header.Set("X-Domain", c.chatHost(a))
		// X-Client-*：真机 /v2/chat/busy 10/10 条都带（issue #257 抓包），
		// 按 realm 隔离注入。
		c.injectClientIdentityHeaders(req, a)
		c.injectDeviceToken(req, a)
		data, err := c.doJSON(req, a)
		if err != nil {
			var ue *Error
			if c.globalOn(a) && errors.As(err, &ue) && ue.Kind == ErrNotFound {
				c.modelBusyUnsupported.Store(true)
				log.Printf("model busy: global realm 无 /v2/chat/busy（404），本进程后续跳过繁忙度探测")
				return out, nil
			}
			return out, err
		}
		var rows []struct {
			Model string `json:"model"`
			Level string `json:"busy_level"`
		}
		if err := json.Unmarshal(data, &rows); err != nil {
			return out, err
		}
		for _, r := range rows {
			if r.Model != "" && r.Level != "" {
				out[r.Model] = r.Level
			}
		}
	}
	return out, nil
}
