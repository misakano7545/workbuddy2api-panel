// realmroute.go 裸名域偏好（issue #320）：客户端发不带前缀的模型名时，按
// models.bare_realm 决定实际出站域。默认（空 / cn）零变化；显式 cn: / global:
// 前缀与别名目标永远不被改写。
//
// 为什么目录是硬前提：选号链路的 realm 过滤（PickExcludingForRealm）只保证
// 「挑到的号在这个域且健康」，不保证该域真的有这个模型——两域目录并不同
// （cn: hunyuan-image-alpha 这类媒体模型 global 就没有）。裸名若取全池，一旦
// 落到没有该模型的域，上游回的是请求级 4xx（11102/11158），按既有口径不换号、
// 直接失败——比「固定走 cn」糟糕得多。所以每个域都要先过「目录里有这个模型」
// 这一关，目录未知（未探测/探测失败）的域不参与选择，宁可退回 cn 现状。
//
// 同一个文件名放着两类「模型名前缀 → 路由去向」的判定：上面的裸名域偏好
// （models.bare_realm），以及文件后半段的旁路前缀反代（config.forward）——
// 后者把 "<prefix>:" 前缀的整请求转交给旁路服务，不经过本网关的池子。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// bareRealmChoice 裸名域偏好的纯判定（可测）。cnIDs / glNames 传 nil 表示该域
// 目录未知（不参与选择）；capCN / capGL 是该域对 bare 的可接号数
// （Pool.CapacityForModel 的口径：健康 + 规则放行 + 未触积分线，不含在途占用）。
//
// 返回值只会是 "cn" 或 "global"：
//   - pref "global"：global 目录已知、确有该模型且有健康号 → global，否则 cn；
//   - pref "auto"：两域目录都已知时，可接号数多者胜、平手回 cn；
//   - 其余（"" / "cn" / 未知值）：cn（现状）。
func bareRealmChoice(pref, bare string, cnIDs, glNames []string, capCN, capGL int) string {
	cn, gl := capCN, capGL
	if len(cnIDs) == 0 || !slices.Contains(cnIDs, bare) {
		cn = 0 // 目录未知或明确没有：这个域不能接裸名
	}
	if len(glNames) == 0 || !slices.Contains(glNames, bare) {
		gl = 0
	}
	// cn 号还在但 CN 目录拉不到（未探测/失败）：auto 档的比较失去意义，退回 cn 现状
	// 比赌另一域有没有这个模型安全（纯 global 部署没有 cn 号，不受影响）。
	// 这条闸只对 auto 成立：global 档压根不查 CN 目录（cnIDs 恒为 nil），套上去会让
	// 「有 cn 号 + 选了 global」的部署永远落 cn（#320 真号实测踩到）。
	if pref == "auto" && len(cnIDs) == 0 && capCN > 0 {
		gl = 0
	}
	switch pref {
	case "global":
		if gl > 0 {
			return "global"
		}
	case "auto":
		if gl > cn {
			return "global"
		}
	}
	return "cn"
}

// bareRealmRoute 裸名请求的实际出站域。从 livecfg 快照读偏好档；关掉 global
// 逃生门（features.global_enabled）时偏好无从谈起，直接回 cn。
func (h *Handler) bareRealmRoute(bare string) string {
	pref := strings.ToLower(strings.TrimSpace(h.loadLive().BareRealm))
	if pref != "global" && pref != "auto" {
		return "cn"
	}
	if !h.cfg.GlobalEnabled {
		return "cn"
	}
	capCN, _ := h.cfg.Pool.CapacityForModel(bare, "cn")
	capGL, _ := h.cfg.Pool.CapacityForModel(bare, "global")
	var cnIDs []string
	if pref == "auto" {
		// CN 目录 10min TTL；冷缓存时这次调用会打一次上游（FetchModels）。
		// 只在 auto 档需要（global 档以 global 目录为准、cn 是兜底）。
		for _, mi := range h.fetchDynamicModels() {
			cnIDs = append(cnIDs, mi.ID)
		}
	}
	// global 目录优先读只读快照（零成本）；缓存为空才补一次探测——探测走
	// fetchGlobalModels，内部会 Pick 一次 global 号（有 lastUsed 副作用），
	// 每小时最多发生一次，不能每个裸名请求都走。
	glNames := h.cfg.Upstream.GlobalModelsSnapshot()
	if len(glNames) == 0 {
		glNames, _ = h.fetchGlobalModels()
	}
	return bareRealmChoice(pref, bare, cnIDs, glNames, capCN, capGL)
}

// ── 旁路前缀反代（config.forward）────────────────────────────────────────────
//
// trae2api / doubao2api / chat2api / loomy2api 这类旁路服务都是 OpenAI 兼容端点，
// 但各自绑定不同上游、账号池互不相通，代码级合并等于重写；故采用「独立进程 +
// 网关按模型前缀转发」的合并方式：model 带 "<prefix>:" 的 /v1/chat/completions
// 请求整体转交给 config.forward 里对应的服务实例，其余路径零改动。
//
// 与既有 cn:/global: realm 前缀体系同构：<prefix>: 不进本网关的选号/冷却/记账
// 管线（各服务自带账号池与治理），积分按 0 记。只有 /v1/chat/completions 转发：
// /v1/messages、/v1/responses 是各自的入站编码，回程要按 Anthropic / Responses
// 形状写回，透传 OpenAI 响应会直接写坏客户端的解析（与上游同一取舍）。
//
// 前缀表来自 config.forward（键 = 前缀名，小写字母/数字/连字符，不得为
// cn/global），启动时装配，改动需重启；/v1/models 会把各实例的模型以
// "<prefix>:" 前缀并入。

// ForwardTarget 一个旁路反代服务的描述（config.forward 的值）。
type ForwardTarget struct {
	// BaseURL 服务实例地址，形如 "http://127.0.0.1:7867"（尾斜杠可有可无）。
	BaseURL string
	// APIKey 服务的 API key；空 = 不带 Authorization（服务未设 key 时）。
	APIKey string
	// PathPrefix URL 路径密钥前缀（chat2api 的 API_PREFIX 模式）：非空时出站路径
	// 变为 "/<path_prefix>/v1/..."。普通 Bearer 服务留空。
	PathPrefix string
}

// forwardHTTP 旁路通道出站客户端。
//
// 不设 Client.Timeout：SSE 流式对话会被整体超时硬掐断，生命周期交给请求 ctx。
// Proxy 显式置 nil：旁路服务通常在同一台机器 / 同一个 docker 网络里，进程环境
// 里的 HTTP(S)_PROXY 会把服务名绕去公网出口（Go 只豁免回环，不豁免服务名）。
// 连接池单独一份，不与上游 client 共享（那套按凭证隔离连接、走代理池）。
var forwardHTTP = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	},
}

// joinForwardPath 拼 BaseURL + [PathPrefix] + path。
func joinForwardPath(t *ForwardTarget, path string) string {
	base := strings.TrimRight(t.BaseURL, "/")
	if t.PathPrefix != "" {
		base += "/" + strings.Trim(t.PathPrefix, "/")
	}
	return base + path
}

// forwardModelName 解析 "<prefix>:<bare>"；前缀在转发表中时返回四元组。
// 取第一个 ":"，前段与转发表键精确匹配（大小写敏感，与 cn:/global: 同风格）。
func (h *Handler) forwardModelName(model string) (prefix string, t *ForwardTarget, bare string, ok bool) {
	if len(h.cfg.Forwards) == 0 {
		return "", nil, model, false
	}
	idx := strings.IndexByte(model, ':')
	if idx <= 0 || idx == len(model)-1 {
		return "", nil, model, false
	}
	prefix, bare = model[:idx], model[idx+1:]
	if tgt, hit := h.cfg.Forwards[prefix]; hit && tgt != nil {
		return prefix, tgt, bare, true
	}
	return "", nil, model, false
}

// forwardPrefixes 返回转发表键的稳定排序（/v1/models 合并顺序可复现）。
func (h *Handler) forwardPrefixes() []string {
	if len(h.cfg.Forwards) == 0 {
		return nil
	}
	out := make([]string, 0, len(h.cfg.Forwards))
	for k := range h.cfg.Forwards {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// forwardModelVisible 报告 "<prefix>:<bare>" 是否被 models.allowed / models.hidden
// 允许对外暴露。查找键走 "cn:"+id：livecfg 把裸名条目同时登记为 cn:/global: 两个键，
// 因此运维写 "trae:glm-5.2" 就能隐藏/放行一个旁路模型。
//
// 只藏裸名 "glm-5.2" 不影响 "trae:glm-5.2"：那是本网关池里的同名模型，两个命名
// 空间互不冒充（旁路服务有自己的账号与配额，藏一个不该连坐另一个）。
func (h *Handler) forwardModelVisible(prefix, bare string) bool {
	id := prefix + ":" + bare
	return h.allowedModel("cn", id) && !h.hiddenModel("cn", id)
}

// forwardChat 把 OpenAI chat/completions 请求体转发给旁路服务，响应全量透传
// （含 SSE 流式：按块 flush）。model 字段重写为剥掉前缀的裸名——前缀是网关侧
// 路由协议，旁路服务只认裸名。返回写出的 HTTP 状态码（供请求日志记 status）。
func (h *Handler) forwardChat(w http.ResponseWriter, r *http.Request, body []byte, t *ForwardTarget, bareModel string) int {
	if t == nil || t.BaseURL == "" {
		writeOpenAIError(w, http.StatusNotImplemented, "forward_disabled",
			"forward target has no base_url (check config.forward)")
		return http.StatusNotImplemented
	}

	// 重写 body.model 为裸名；其余字段（messages/stream/tools/temperature…）逐字保留。
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "body is not valid JSON: "+err.Error())
		return http.StatusBadRequest
	}
	payload["model"] = bareModel
	out, err := json.Marshal(payload)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "re-encode body: "+err.Error())
		return http.StatusBadRequest
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		joinForwardPath(t, "/v1/chat/completions"), bytes.NewReader(out))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "forward_request", "build request: "+err.Error())
		return http.StatusBadGateway
	}
	req.Header.Set("Content-Type", "application/json")
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if t.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.APIKey)
	}

	resp, err := forwardHTTP.Do(req)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "forward_unreachable",
			"service at "+t.BaseURL+" unreachable: "+err.Error())
		return http.StatusBadGateway
	}
	defer resp.Body.Close()

	// 响应透传：状态码 + 头原样回写；SSE 按块 flush 保证流式语义。
	for k, vs := range resp.Header {
		if strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Connection") {
			continue // 长度由透传过程自然决定；连接语义由本网关接管
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	status := resp.StatusCode
	w.WriteHeader(status)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return status // 客户端断开：defer cancel 即断上游
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return status // io.EOF 正常结束；其余错误（上游中断）同样终止透传
		}
	}
}

// forwardModelsCache 每个前缀的模型列表短缓存：/v1/models 每次都打旁路服务会
// 拖慢响应；30s TTL 足够面板/客户端轮询用，实例重启也能很快收敛。
type forwardModelsCache struct {
	mu    sync.Mutex
	until map[string]time.Time
	ids   map[string][]string
	err   map[string]bool
}

var fwdCache forwardModelsCache

// forwardModelIDs 拉取某前缀旁路服务的 /v1/models，返回**裸 id**（已加 30s 缓存）。
// 失败返回 nil（调用方静默跳过：实例没起/没配时主列表照常出，只少该段）。
func (h *Handler) forwardModelIDs(ctx context.Context, prefix string) []string {
	t := h.cfg.Forwards[prefix]
	if t == nil || t.BaseURL == "" {
		return nil
	}
	fwdCache.mu.Lock()
	if fwdCache.until == nil {
		fwdCache.until = map[string]time.Time{}
		fwdCache.ids = map[string][]string{}
		fwdCache.err = map[string]bool{}
	}
	if now := time.Now(); now.Before(fwdCache.until[prefix]) {
		ids, hadErr := fwdCache.ids[prefix], fwdCache.err[prefix]
		fwdCache.mu.Unlock()
		if hadErr {
			return nil
		}
		return ids
	}
	fwdCache.mu.Unlock()

	ids, err := fetchForwardModels(ctx, t)
	fwdCache.mu.Lock()
	fwdCache.until[prefix] = time.Now().Add(30 * time.Second)
	if err != nil {
		fwdCache.ids[prefix], fwdCache.err[prefix] = nil, true
	} else {
		fwdCache.ids[prefix], fwdCache.err[prefix] = ids, false
	}
	fwdCache.mu.Unlock()
	if err != nil {
		return nil
	}
	return ids
}

// fetchForwardModels GET <base>/v1/models 取 data[].id。10s 上限：模型列表不是
// 热路径，但也不能让一个挂死的实例把 /v1/models 拖到客户端超时。
func fetchForwardModels(ctx context.Context, t *ForwardTarget) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, joinForwardPath(t, "/v1/models"), nil)
	if err != nil {
		return nil, err
	}
	if t.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.APIKey)
	}
	resp, err := forwardHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, io.EOF // 非 200 一律按不可用处理，不区分细节（模型列表不需要）
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}
