// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/httpauth"
	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/prompt"
	"github.com/misakano7545/workbuddy2api-panel/internal/proxypool"
	"github.com/misakano7545/workbuddy2api-panel/internal/ratelimit"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
	"github.com/misakano7545/workbuddy2api-panel/internal/usage"
)

// modelLimitDegradeHops 是本地配额降级最多连降几级。
//
// 三级足够覆盖「A 配额用尽 → B 也用尽 → C 还有余量」这种常见形态，又不至于让一次
// 请求连改三次模型把请求体里的顶层 model 改得面目全非。链上真正的模型由策略链决定
// （人工链 > pool.model_fallback > 自动链），这里只限制「一路降到底」的深度。
const modelLimitDegradeHops = 3

// Config handler 依赖。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	APIKey    string // 空 = 不鉴权（静态值；与 Live 同时给出时 Live 优先）
	MaxRotate int    // 单请求最多换号次数，默认 3
	// Session 会话粘性路由器（可选；nil = 关闭粘性，纯 Pick 轮换）。
	Session *session.Router
	// StickyCount 返回当前粘性会话绑定数（供 /status）；nil 时报告 0。
	StickyCount func() int
	// StickyMaxMessages 消息条数超过该值的请求不参与粘性绑定（0 = 不限，默认）。
	// 见 session.TooLongForStick：超长 body 在长连接上更易断连，钉死同号会让重试
	// 重演失败。默认关闭——开启后这类对话每轮 miss 前缀缓存。
	StickyMaxMessages int
	// RedisMode 观测字段（"upstash" / "noop"），供 /status 透出。
	RedisMode    string
	SoftCooldown time.Duration // 429/限流文案软冷却基数，默认 600s（连续触发指数退避，封顶 soft_rate_max）
	RefreshSkew  time.Duration // token 提前刷新窗口，默认 10m

	// ModelFallback 模型降级路由表（pool.model_fallback）：key = 请求模型（裸名或带域
	// 前缀均可），value = 6004 限流时改用的等价模型。空/nil = 不降级（老行为）。
	// 只对 6004 模型级限流生效；降级不写持久状态，冷却到期自动回原模型。
	ModelFallback func() map[string]string

	// ModelLimits 模型限流映射 tracker（可选；nil = 未启用，全部判定与降级链跳过，
	// 老行为逐字节不变）。与面板注入的是同一个实例：本地强制用的策略就是面板上
	// 那份，否则会出现「面板显示超额、请求照样放行」。
	ModelLimits *ratelimit.Tracker

	// Panel 管理面板 handler（可选；nil = 不挂载）。挂载在 PanelPath 前缀下（缺省
	// /panel/），面板自带 Bearer 鉴权（同一 api_key）与内嵌静态资源，主路由只做转发。
	Panel http.Handler
	// PanelPath 面板对外访问路径（config panel.path，如 "/secret-x"）。空 / 非法值
	// 回落 "/panel"；只影响外层挂载与豁免判定，面板内部路由恒为 /panel/*。
	PanelPath string

	// Live 运行期可变配置（面板在线改 api_key / soft_rate / 脱敏开关时立即生效）。
	// nil 时回退静态字段（测试与裸用场景）。
	Live *livecfg.Holder

	// PromptMode "custom"（网关用自有提示词替换 system）/ "passthrough"（透传）。
	PromptMode string
	// PromptText custom 模式下注入的系统提示词文本（来自 config.PromptText）。
	PromptText string

	// GlobalEnabled global realm 路由开关（config global.enabled，缺省 true）。
	// handler 侧第三道闸（与 main 注入 auth 开关、upstream.GlobalEnabled 呼应）：
	// false（显式逃生门）时即便 auth realm=global 也不提供 global: 模型名
	// （modelList 不列 global 名单）。
	GlobalEnabled bool

	// ModelsHidden 模型黑名单原始条目（config models.hidden；Live 为 nil 的
	// 裸用/测试路径经 loadLive() 归一化后使用）。
	ModelsHidden []string

	// ModelsAllowed 模型白名单原始条目（config models.allowed，issue #68；
	// Live 为 nil 的裸用/测试路径经 loadLive() 归一化后使用）。
	ModelsAllowed []string

	// ModelsAliases 模型映射原始条目（config models.aliases，"客户端名=真实名"；
	// issue #30；Live 为 nil 的裸用/测试路径经 loadLive() 归一化后使用）。
	ModelsAliases []string

	// ModelsRoutes 模型路由原始条目（config models.routes；Live 为 nil 的裸用/
	// 测试路径经 loadLive() 直接使用）。切片与配置共享，只读。
	ModelsRoutes []livecfg.ModelRoute

	// IPBlacklist 入站 IP 黑名单原始条目（config security.ip_blacklist，issue #244；
	// Live 为 nil 的裸用/测试路径经 loadLive() 归一化后使用）。
	IPBlacklist []string

	// Usage 逐请求用量记录器（可选；nil = 不记录）。
	Usage *usage.Recorder

	// AdminEnabled 为 true 才注册 POST /admin/tasks/{name}/run。缺省关闭。
	AdminEnabled bool
	// MetricsEnabled 为 true 才注册 GET /metrics。缺省关闭。
	MetricsEnabled bool
	// Tasks 手动补跑。nil 时开了 admin 也回 503。
	Tasks TaskRunner
	// Audit 非 nil 时 /admin 操作追加 JSONL。
	Audit *AuditLog
	// BudgetLimit <=0 不拦。按 CST 日累计观测到的 credit。
	BudgetLimit float64
	// BurstCreditLimit <=0 不拦：5 分钟窗口内累计 credit 达此值即拒（issue #229）。
	BurstCreditLimit float64
	// CacheLowRate <=0 不拦：连续 5 轮命中率低于此百分比即冷却 60s（issue #229）。
	CacheLowRate float64
	// RequestLog 请求指标与脱敏 JSONL 归档（可选；nil = 不记录）。
	RequestLog *reqlog.Recorder

	// HeadKeepalive 等上游首帧期间的 SSE 注释帧间隔（server.head_keepalive）。
	// 0 = 关闭（回到「首帧否决窗口内零字节」的旧行为）。见 headkeepalive.go。
	HeadKeepalive time.Duration

	// PseudoStream 伪流式开关（server.pseudo_stream）。见 chatCompletions 流式分支。
	PseudoStream bool

	// BusyRetry 6020/6021 渠道排队时，先在网关内按上游 retry_after 等一轮再试一次
	// （features.busy_retry，默认开）。见 chatCompletions 的 ErrUpstreamBusy 分支。
	BusyRetry bool

	// BusyWaitMax 单次排队等待上限（features.busy_wait_seconds，默认 60s）。
	// <=0 = 不等，直接把排队交给客户端按 Retry-After 退避。
	BusyWaitMax time.Duration

	// RecordClientInfo 是否在请求日志里记录调用来源（客户端 IP / User-Agent）。
	// 来自 logging.request_client_info（缺省 true）；关闭时 reqlog 事件的来源字段
	// 保持为空，归档与面板都不出现来源信息。
	RecordClientInfo bool

	// RecordContext 是否把会话上下文（system + messages）记入请求事件。
	// 来自 logging.request_archive_context（缺省 false）：提示词是用户数据，
	// 默认不落盘。热生效，经 livecfg 快照。
	RecordContext bool

	// TTSEnabled / ASREnabled 官方语音端点的静态回退（features.tts_enabled / asr_enabled）。
	TTSEnabled bool
	ASREnabled bool
	// EmbeddingsEnabled 实验特性 /v1/embeddings 开关的静态回退（features.embeddings_enabled）。
	// Live 非 nil 时以热快照为准；裸用/单测路径用本字段。
	EmbeddingsEnabled bool

	// WatermarkStripEnabled 实验特性「水印裁切」开关的静态回退
	// （features.watermark_strip_enabled，默认关闭）。同上：Live 非 nil 时以热快照为准。
	WatermarkStripEnabled bool

	// ThreeDEnabled 混元 3D 生成开关的静态回退（features.three_d_enabled，默认关闭）。
	// 同上：Live 非 nil 时以热快照为准。
	ThreeDEnabled bool

	// MaxPayloadBytes 入站请求体安全上限（字节，server.max_payload_bytes，默认 64MiB）。
	// 只挡「大到能把进程读死」的上传，不做大请求预拦截（见 bodylimit.go）。启动时读取。
	MaxPayloadBytes int64
	// Shape 大请求体图片整形（去重/限量/按预算丢最旧，见 shape.go）。
	// 零值 = 关闭；启动时从 WB2A_SHAPE_* 读取（默认不设 = 完全维持现状）。
	Shape ShapeOptions
	// RestrictionHold 11140 风控连坐的全池暂停时长（upstream.restriction_hold_seconds，
	// 默认 1800s；0 = 只保留「命中即停手」）。见 restrict.go。启动时读取。
	RestrictionHold time.Duration
}

// loadLive 返回当前运行期快照；Live 为 nil 时用静态字段合成。
func (h *Handler) loadLive() livecfg.Snapshot {
	if h.cfg.Live != nil {
		return h.cfg.Live.Load()
	}
	// 白名单静态回退（issue #68）：裸用/单测路径不依赖 Live，与 Hidden 对称。
	allowed, enabled := livecfg.NormalizeAllowedModels(h.cfg.ModelsAllowed)
	return livecfg.Snapshot{
		APIKey:                h.cfg.APIKey,
		SoftCooldown:          h.cfg.SoftCooldown,
		EmbeddingsEnabled:     h.cfg.EmbeddingsEnabled,
		TTSEnabled:            h.cfg.TTSEnabled,
		ASREnabled:            h.cfg.ASREnabled,
		WatermarkStripEnabled: h.cfg.WatermarkStripEnabled,
		ThreeDEnabled:         h.cfg.ThreeDEnabled,
		RecordClientInfo:      h.cfg.RecordClientInfo,
		RecordContext:         h.cfg.RecordContext,
		HiddenModels:          livecfg.NormalizeHiddenModels(h.cfg.ModelsHidden),
		AllowedModels:         allowed,
		AllowlistEnabled:      enabled,
		ModelAliases:          livecfg.NormalizeModelAliases(h.cfg.ModelsAliases),
		ModelRoutes:           h.cfg.ModelsRoutes,
		IPBlacklist:           livecfg.NormalizeIPBlacklist(h.cfg.IPBlacklist),
	}
}

// ipBlocked 报告入站请求是否命中 security.ip_blacklist（issue #244）。
func (h *Handler) ipBlocked(r *http.Request) bool {
	return h.loadLive().IPBlacklist.Blocks(requestClientIP(r))
}

// modelAlias 查 aliases 映射（issue #30）：客户端名（剥 realm 前缀后的裸名，
// 大小写不敏感）命中映射 → 返回真实模型名（原样，可再带 realm 前缀跨域指向）；
// 未命中 → ("", false)。查找键与 livecfg.NormalizeModelAliases 的归一化口径配对：
// realm+":"+小写裸名。
func (h *Handler) modelAlias(realm, bare string) (string, bool) {
	if bare == "" {
		return "", false
	}
	aliases := h.loadLive().ModelAliases
	key := strings.ToLower(realm) + ":" + strings.ToLower(bare)
	if target, ok := aliases[key]; ok {
		return target, true
	}
	// 精确键没中再看通配键（`claude-*` 这类）。map 无序，命中多个时按模式更长优先、
	// 同长取字典序，保证 `cn:claude-*` 稳定压过 `*`。
	bestKey, bestTarget := "", ""
	for pattern, target := range aliases {
		if target == "" || !strings.ContainsAny(pattern, "*?") || !wildcardMatch(pattern, key) {
			continue
		}
		if bestKey == "" || len(pattern) > len(bestKey) ||
			(len(pattern) == len(bestKey) && pattern < bestKey) {
			bestKey, bestTarget = pattern, target
		}
	}
	return bestTarget, bestKey != ""
}

// wildcardMatch 大小写不敏感通配：`*` 任意串（含空）、`?` 单字节。
// 双指针 + 单回溯点，零分配；模型名是 ASCII，够用。
func wildcardMatch(pattern, s string) bool {
	p, t := strings.ToLower(pattern), strings.ToLower(s)
	pi, ti, star, mark := 0, 0, -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			pi, ti = pi+1, ti+1
		case pi < len(p) && p[pi] == '*':
			star, pi, mark = pi, pi+1, ti
		case star != -1:
			pi, mark = star+1, mark+1
			ti = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// softCooldown 返回当前生效的软冷却基数（热改优先，<=0 回退默认）。
func (h *Handler) softCooldown() time.Duration {
	if d := h.loadLive().SoftCooldown; d > 0 {
		return d
	}
	if h.cfg.SoftCooldown > 0 {
		return h.cfg.SoftCooldown
	}
	return 600 * time.Second
}

// sessionTTL 返回当前会话粘性的有效期；粘性关闭时返回 0（归因按「无粘性」处理）。
func (h *Handler) sessionTTL() time.Duration {
	if h.cfg.Session == nil {
		return 0
	}
	return h.cfg.Session.TTL()
}

// notFoundCooldown 上游 404 的固定短冷却时长。
// 与 SoftCooldown 分流的原因：404 是上游**偶发**路径缺失，不是"本账号在限流"，
// 若共用 soft_rate（600s 起 + 指数升级），一次偶发 404 会把好账号罚 10 分钟并逐次加倍。
// 故固定 60s 防雪崩即可，不随 soft_rate 配置、也不参与软退避指数。
const notFoundCooldown = 60 * time.Second

// gatewayUnauthorizedReason 网关 401（无效 token）达阈禁用时写入 state.json 的 reason。
// 与 12153 分开写：面板的「禁用原因」是运维第一手线索——看到 12153 会去查 refresh
// 链路，而网关 401 是 token 被边缘直接判无效，只能重新登录。
const gatewayUnauthorizedReason = "401 invalid token (re-login required)"

// ServiceName 网关身份标识。经 /healthz 响应体 service 字段与 X-Service 头同时透出：
// 宿主（如 workbuddy-switch 托管网关子进程）探测同端口的旧服务/其他服务时，对方即使
// 返回 2xx 也不带本标识，宿主据此可识别"假成功"。
const ServiceName = "workbuddy2api"

// Handler 主路由。
type Handler struct {
	cfg    Config
	mux    *http.ServeMux
	rescue rescueMemory
	// wafIP WAF IP 级拦截状态机（fail-fast，wafip.go）：短窗多号 WAF 403 →
	// 激活期轮转遇 WAF 403 直接终止（不放大请求量）。进程内状态、重启清零。
	wafIP wafIPGate
	// gw401 并发网关 401 合并（gateway401.go）：同账号并发在途请求同时吃 401 时
	// 只做一次 refresh 求证、只计一次 session dead（issue #438）。进程内状态。
	gw401 gateway401Gate
	// restrict 11140 风控连坐保护（restrict.go）：同一域、同一窗口内多个账号被限制就暂停该域派发。
	restrict    restrictionGate
	taskMu      sync.Mutex
	taskRunning map[string]bool
	// videos 视频任务台账：上游任务只对提交它的账号可见，查询必须回到同一账号；
	// 进程内（重启清空，查询时有界探测自愈），见 videos.go 文件头。
	videoLedger *videoTaskStore
	// videoProbe 台账里没有的任务的探测状态（负缓存 / 全局限速 / 暂停），见 videos_probe.go。
	videoProbe taskProber
	// threeDLedger / threeDProbe 3D 任务台账与探测状态，语义同视频（见 three_d.go / probe.go）。
	threeDLedger *threeDTaskStore
	threeDProbe  taskProber
	budget       *dailyBudget
	// respStore Responses 有状态档案（store=true / previous_response_id / 子资源
	// GET,DELETE,cancel,input_items）。进程内 TTL 表，重启即丢、不跨副本，语义见
	// responses.go 末尾 responses_store 段落。
	respStore *responsesStore
	// panelBase 面板对外路径前缀（无尾斜杠，cfg.Panel 为 nil 时为空）：外层挂载、
	// 跨站写闸与 IP 黑名单豁免都按它判。面板内部路由仍是 /panel/*。
	panelBase string
}

// SessionRouter 暴露会话粘性路由器给 main 的配置热应用路径（nil = 未启用粘性）。
func (h *Handler) SessionRouter() *session.Router {
	if h == nil {
		return nil
	}
	return h.cfg.Session
}

// NewHandler 构建 handler。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 600 * time.Second // 软限流基数（连续触发按指数退避放大）
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 10 * time.Minute
	}
	if cfg.PromptMode == "" {
		cfg.PromptMode = "custom" // 缺省 custom：网关自有提示词
	}
	h := &Handler{
		cfg:          cfg,
		mux:          http.NewServeMux(),
		taskRunning:  map[string]bool{},
		videoLedger:  newVideoTaskStore(),
		videoProbe:   newTaskProber(videoProbeConfig),
		threeDLedger: newThreeDTaskStore(),
		threeDProbe:  newTaskProber(threeDProbeConfig),
		budget:       newDailyBudget(cfg.BudgetLimit),
		respStore:    newResponsesStore(),
	}
	h.budget.setGuards(cfg.BurstCreditLimit, cfg.CacheLowRate)
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("POST /v1/responses", h.withAuth(h.responses))
	// Codex 客户端在 supports_websockets/prefer_websockets 时先探 GET /v1/responses 升级 WS。
	// 本网关不做连接内 previous_response_id 复用，回 426 让它立刻粘性回落 HTTPS。
	h.mux.HandleFunc("GET /v1/responses", h.withAuth(h.responsesWebsocketUnsupported))
	// Responses 子资源：只有显式 store=true（或带 previous_response_id 续链）的请求
	// 才有档案，其余一律 404（见 responses.go 的 responses_store 段落）。
	h.mux.HandleFunc("GET /v1/responses/{response_id}", h.withAuth(h.responsesGet))
	h.mux.HandleFunc("DELETE /v1/responses/{response_id}", h.withAuth(h.responsesDelete))
	h.mux.HandleFunc("POST /v1/responses/{response_id}/cancel", h.withAuth(h.responsesCancel))
	h.mux.HandleFunc("GET /v1/responses/{response_id}/input_items", h.withAuth(h.responsesInputItems))
	h.mux.HandleFunc("POST /v1/images/generations", h.withAuth(func(w http.ResponseWriter, r *http.Request) { h.images(w, r, false) }))
	h.mux.HandleFunc("POST /v1/images/edits", h.withAuth(func(w http.ResponseWriter, r *http.Request) { h.images(w, r, true) }))
	// 视频生成：上游 /v2/videos/* 是异步任务，网关拆成「提交 / 查任务」两个入口
	// （同步等待由 wait / timeout_seconds 控制），见 videos.go 文件头。
	// POST /v1/videos 与 GET /v1/videos/{id}/content 是 OpenAI Videos 资源的标准路径，
	// 与下面三条自解释路径共用同一份实现（OpenAI 那套已于 2026-09-24 关停，形状仍在 SDK 里）。
	h.mux.HandleFunc("POST /v1/videos", h.withAuth(h.videos))
	h.mux.HandleFunc("POST /v1/videos/generations", h.withAuth(h.videos))
	h.mux.HandleFunc("POST /v1/videos/tasks", h.withAuth(h.videoTasks))
	h.mux.HandleFunc("GET /v1/videos/{task_id}/content", h.withAuth(h.videoContent))
	h.mux.HandleFunc("GET /v1/videos/{task_id}", h.withAuth(h.videoTask))
	h.mux.HandleFunc("POST /v1/3d/generations", h.withAuth(h.threeDGenerations))
	h.mux.HandleFunc("POST /v1/3d/tasks", h.withAuth(h.threeDTasks))
	h.mux.HandleFunc("GET /v1/3d/{job_id}", h.withAuth(h.threeDTasks))
	// MCP（Streamable HTTP 子集，JSON-RPC 2.0）：把本网关的媒体能力做成工具面，见 mcp.go。
	h.mux.HandleFunc("POST /mcp", h.withAuth(h.mcpPost))
	h.mux.HandleFunc("GET /mcp", h.mcpMethodNotAllowed)
	// 实验特性：OpenAI 兼容嵌入（features.embeddings_enabled，默认关闭；关着时回 403）。
	h.mux.HandleFunc("POST /v1/embeddings", h.withAuth(h.embeddings))
	// 实验特性：水印裁切（features.watermark_strip_enabled，默认关闭；关着时回 403）。
	h.mux.HandleFunc("POST /v1/images/strip-watermark", h.withAuth(h.watermarkStrip))
	// 实验特性：官方语音端点（features.tts_enabled / asr_enabled，默认关闭；关着时回 403）。
	// 协议来自官方桌面端包的静态反查（见 upstream/speech.go 文件头），已用真号跑通 TTS→ASR。
	h.mux.HandleFunc("POST /v1/audio/speech", h.withAuth(h.speech))
	h.mux.HandleFunc("POST /v1/audio/transcriptions", h.withAuth(h.transcriptions))
	h.mux.HandleFunc("POST /v1/messages", h.withAnthropicAuth(h.messages))
	h.mux.HandleFunc("POST /messages", h.withAnthropicAuth(h.messages))
	// Claude Code 上下文将满时会调官方计数端点，上游没有对应接口，这里本地估算
	// （见 messages.go:countTokens）。缺这个端点客户端直接报错。
	h.mux.HandleFunc("POST /v1/messages/count_tokens", h.withAnthropicAuth(h.countTokens))
	h.mux.HandleFunc("POST /messages/count_tokens", h.withAnthropicAuth(h.countTokens))
	// 官方 agenttool 联网检索/抓页的网关透传（非对话端点，与 images 同套取号/失败处置）。
	h.mux.HandleFunc("POST /v1/search", h.withAuth(h.search))
	// DeepSeek Fetch API 形状（DSH 的 web-deepseek-api 把 /search 与 /fetch 指向同一 base）。
	h.mux.HandleFunc("POST /v1/fetch", h.withAuth(h.fetch))
	// DeepSeek 官方形状的别名：官方文档的端点是 {base}/v1/tools/search 与
	// {base}/v1/tools/fetch，与上面两条同一份实现（形状差异见 search.go 的兼容层）。
	// 别名不是「风格冗余」：dsh-free-search 的 deepseekToolsEndpoint() 会把用户填的
	// .../v1 强制改写成 .../v1/tools/search，用户无法靠配置绕开；照官方文档填 base
	// 的客户端同样只会打这个路径。缺了它，这些调用方只能靠「粘贴完整端点」绕。
	h.mux.HandleFunc("POST /v1/tools/search", h.withAuth(h.search))
	h.mux.HandleFunc("POST /v1/tools/fetch", h.withAuth(h.fetch))
	// POST /v2/chat/busy：官方客户端的「模型忙」预检（国区上游 200、国际版上游 404，
	// 见 busy.go 文件头）。本地按池台账算，不打上游。
	h.mux.HandleFunc("POST /v2/chat/busy", h.withAuth(h.chatBusy))
	// /v1/models 是双协议共用端点：Anthropic 官方 SDK 用 x-api-key，
	// OpenAI 系客户端用 Bearer，两种携带方式都必须放行（见 withDualAuth）。
	h.mux.HandleFunc("GET /v1/models", h.withDualAuth(h.models))
	// Codex 原生模型目录（issue #406）：{"models":[...]}，供 Codex 桌面端的 model_catalog_url 拉取。
	h.mux.HandleFunc("GET /codex/models", h.withAuth(h.codexModels))
	h.mux.HandleFunc("GET /v1/capacity", h.withAuth(h.capacity))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	// 认证债务 / 代理池健康是两条独立的告警维度：用 HTTP 状态码给 Kuma 这类探活直接用，
	// 不必依赖 JSON path 查询（不同版本面板的 JSON 断言支持不一致）。
	h.mux.HandleFunc("GET /healthz/auth", h.healthzAuth)
	h.mux.HandleFunc("GET /healthz/proxy", h.healthzProxy)
	if cfg.Panel != nil {
		base, perr := NormalizePanelPath(cfg.PanelPath)
		if perr != nil {
			base = "/panel" // 配置层已校验；测试/裸用传了非法值就回落缺省
		}
		h.panelBase = base
		// 自定义路径时面板看到的仍是 /panel/*（内部路由与白名单按它写死）。
		h.mux.Handle(base+"/", panelAt(base, cfg.Panel))
	}
	if cfg.AdminEnabled {
		h.mux.HandleFunc("POST /admin/tasks/{name}/run",
			h.withAuth(h.audit("task.run", auditPathValue("name"), h.adminTaskRun)))
	}
	if cfg.MetricsEnabled {
		h.mux.HandleFunc("GET /metrics", h.withAuth(h.promMetrics))
	}
	return h
}

// isChatEntry 需要挂 requestTrace 的入站路径（/v1/responses 与 /v1/messages（含 /messages
// 别名）经 r.Clone 转进 chatCompletions 内核，与直连的 /v1/chat/completions 共用同一套
// 行日志/归档/来源采集/X-Request-Id——一视同仁，别再按单路径放行（Codex 走
// /v1/responses，曾因此整类请求无来源、不入归档）。
//
// 进表的标准是「**任何被代理到上游的 POST**」，不是「会不会扣积分」：出图/出视频/3D
// 按上游回执扣积分，不进台账等于面板拿不到这笔钱（issue #249）；检索/抓取/嵌入不扣
// 积分，但同样是一次真实的出网调用，不进台账就成了「出问题面板零痕迹」的盲区
// （issue #275：8 天 22573 条归档里 /v1/search 与 /v1/fetch 一条都没有，免费检索
// 的调用量、失败率、耗时、来源 IP/UA 全部不可见）。这两类只是 credit 记 0，不影响
// 任何记账口径。DeepSeek 形状的别名（/v1/tools/search、/v1/tools/fetch）打的是同一
// 份实现，同样在表内——漏掉它们等于给同一能力留一个「查不到」的后门。
//
// GET 的查询路径（/v1/videos/{id}、/content）刻意不在表里：ServeHTTP 只对 POST 挂
// trace，轮询不扣费，进归档只会把一次生成摊成 N 条 0 积分记录。
func isChatEntry(path string) bool {
	switch path {
	case "/v1/chat/completions", "/v1/responses", "/v1/messages", "/messages",
		"/v1/images/generations", "/v1/images/edits",
		"/v1/videos", "/v1/videos/generations", "/v1/videos/tasks",
		"/v1/3d/generations", "/v1/3d/tasks",
		"/v1/search", "/v1/fetch", "/v1/tools/search", "/v1/tools/fetch", "/v1/embeddings",
		"/v1/audio/speech", "/v1/audio/transcriptions":
		return true
	}
	return false
}

// reservedPanelRoots 面板 path 不能占用的既有顶层路由首段（占了会被既有路由遮蔽
// 或反过来遮它）。对照 NewHandler 里注册的全部顶层 pattern。
var reservedPanelRoots = map[string]bool{
	"v1": true, "v2": true, "admin": true, "healthz": true, "metrics": true,
	"status": true, "mcp": true, "messages": true, "codex": true,
}

// NormalizePanelPath 归一化 panel.path：空 = "/panel"；否则必须以 / 开头、去掉尾
// 斜杠、每段只允许 [A-Za-z0-9_-]，且首段不能撞既有顶层路由。配置层与挂载点同一口径。
func NormalizePanelPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "/panel", nil
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "", fmt.Errorf("panel.path: %q 不能是根路径", raw)
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("panel.path: %q 必须以 / 开头", raw)
	}
	segs := strings.Split(p[1:], "/")
	for _, seg := range segs {
		if seg == "" || strings.IndexFunc(seg, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		}) >= 0 {
			return "", fmt.Errorf("panel.path: %q 片段 %q 非法（只允许字母、数字、_、-）", raw, seg)
		}
	}
	if reservedPanelRoots[strings.ToLower(segs[0])] {
		return "", fmt.Errorf("panel.path: %q 与既有路由 /%s 冲突", raw, segs[0])
	}
	return p, nil
}

// panelAt 把面板的外部路径前缀改写成内部的 /panel 前缀：面板 mux、免鉴权白名单
// 与鉴权都按 /panel 写死，这里一次前缀替换就够了，内部一处不用动。
func panelAt(base string, panel http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, base+"/") {
			r = r.Clone(r.Context())
			r.URL.Path = "/panel" + r.URL.Path[len(base):]
			r.URL.RawPath = ""
		}
		panel.ServeHTTP(w, r)
	})
}

// isPanelPath 面板路径（挂在哪就是哪）与内部 /panel/ 一样豁免跨站写闸与 IP 黑名单。
// 未挂面板时沿用缺省前缀口径（既有测试与裸用场景）。
func (h *Handler) isPanelPath(p string) bool {
	base := h.panelBase
	if base == "" {
		base = "/panel"
	}
	return strings.HasPrefix(p, base+"/")
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 本地页面跨域（applyCORS，见文件末尾）：CORS 头必须在任何 WriteHeader 之前落，401/403 与
	// 流式响应也要让浏览器读得到真实错误。面板 / admin 是管理面、与网关同源，
	// 刻意不回 CORS——放开等于让同机任意网页借管理员密钥读面板数据、改配置。
	// 预检不带凭据，直接 204；非本地来源不写头，照常落到下面的路由（浏览器读不到响应）。
	if p := r.URL.Path; !h.isPanelPath(p) && !strings.HasPrefix(p, "/admin/") {
		if origin := r.Header.Get("Origin"); origin != "" && applyCORS(w.Header(), origin, strings.TrimSpace(h.loadLive().APIKey) != "") {
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
	}
	// 入站 IP 黑名单（issue #244）：整站第一道闸，先于鉴权与请求日志——被拦的扫描
	// 流量不选号、不写日志（要的就是不再刷屏，记下来正是要被清掉的那种噪音）。
	// /healthz 与面板（无论挂在哪）豁免：坏规则不能让探活失败触发重启，也不能把运维自己关在
	// 门外（面板是唯一的在线恢复入口）。
	if p := r.URL.Path; p != "/healthz" && !strings.HasPrefix(p, "/healthz/") && !h.isPanelPath(p) && h.ipBlocked(r) {
		writeOpenAIError(w, http.StatusForbidden, "ip_blocked", "client IP is blocked by gateway policy")
		return
	}
	if h.cfg.RequestLog != nil && r.Method == http.MethodPost && isChatEntry(r.URL.Path) {
		trace := &requestTrace{id: reqlog.NewRequestID(), start: time.Now(), path: r.URL.Path}
		if h.loadLive().RecordClientInfo {
			trace.captureClientInfo(r)
		}
		r = r.WithContext(context.WithValue(r.Context(), requestTraceKey{}, trace))
		obs := &responseObserver{ResponseWriter: w}
		w.Header().Set("X-Request-Id", trace.id)
		h.cfg.RequestLog.Begin()
		defer func() {
			status := obs.status
			if status == 0 {
				status = http.StatusOK
			}
			h.cfg.RequestLog.Record(trace.event(status))
		}()
		h.mux.ServeHTTP(obs, r)
		return
	}
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !httpauth.VerifyBearer(r, h.loadLive().APIKey) {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
			return
		}
		next(w, r)
	}
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	total, healthy, _, _, _ := h.cfg.Pool.CountsDetailed()
	// 用 ServableNow 判定：healthy>0 但全占满在途时 chat 会 503，探活必须同口径，
	// 否则负载均衡器会把流量持续打进无法受理的实例。
	status := http.StatusOK
	if !h.cfg.Pool.ServableNow() {
		status = http.StatusServiceUnavailable
	}
	// realm_servable 域可服务维度：不改判活语义（存在性探活保持不变），
	// 只新增 CN/global 各自可达性供双域部署运维观察（任一域不可用单独告警）。
	realmServable := map[string]bool{
		"cn":     h.cfg.Pool.ServableForRealm("cn"),
		"global": h.cfg.Pool.ServableForRealm("global"),
	}
	auth := h.cfg.Pool.AuthSummary()
	proxyTotal, proxyHealthy, proxyProbed, proxyConfigured := h.proxyPoolHealth()
	// 恒无鉴权（负载均衡/编排探活只需 2xx/503 语义），身份靠 service 字段 + X-Service 头双保险。
	w.Header().Set("X-Service", ServiceName)
	body := map[string]any{
		"healthy":        healthy,
		"total":          total,
		"service":        ServiceName,
		"realm_servable": realmServable,
		// 认证债务：把「重登能救 / 封禁救不了 / RT 已死正在倒计时」拆开，监控与面板同源。
		"reauth_required":    auth.ReauthRequired,
		"restricted":         auth.Restricted,
		"renew_dead":         auth.RenewDead,
		"access_expiring_7d": auth.AccessExpiring7d,
		"access_expiring_3d": auth.AccessExpiring3d,
		"session_dead":       auth.SessionDead,
		// 额度分层观测：0 分号本来就被 credit_floor 跳过，透出来才知道「为什么没选它」。
		"zero_credit":     auth.ZeroCredit,
		"low_credit":      auth.LowCredit,
		"credit_floor":    auth.CreditFloor,
		"reserve_credits": auth.ReserveCredits,
	}
	if proxyConfigured {
		body["proxy_total"] = proxyTotal
		body["proxy_healthy"] = proxyHealthy
		body["proxy_probed"] = proxyProbed
	}
	writeJSON(w, status, body)
}

// proxyPoolHealth 统计启用中的代理节点与其中健康数；未配置代理池时 configured=false。
// probed 用于区分「还没探测」与「探测失败」：启动后第一轮探测要几十秒，
// 这段窗口不能当成节点全死。
func (h *Handler) proxyPoolHealth() (total, healthy, probed int, configured bool) {
	if h.cfg.Upstream == nil || h.cfg.Upstream.ProxyPool == nil {
		return 0, 0, 0, false
	}
	snap := h.cfg.Upstream.ProxyPool.Snapshot()
	for _, p := range snap.Proxies {
		if !p.Enabled {
			continue
		}
		total++
		if p.Status != "pending" {
			probed++
		}
		if p.Status == "healthy" {
			healthy++
		}
	}
	return total, healthy, probed, true
}

// healthzAuth 认证债务专用探活：0 重登债务且 0 封禁才 200。
//
// 刻意不把 renew_dead 计入失败：那些号现在还能用，只是到期会断；把它变成 7×24 红灯
// 会让真正的「已死待重登」告警被淹掉。倒计时由 /healthz 的字段与 5 分钟审计负责。
func (h *Handler) healthzAuth(w http.ResponseWriter, r *http.Request) {
	auth := h.cfg.Pool.AuthSummary()
	status := http.StatusOK
	if auth.ReauthRequired > 0 || auth.Restricted > 0 {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("X-Service", ServiceName)
	writeJSON(w, status, map[string]any{
		"reauth_required":    auth.ReauthRequired,
		"restricted":         auth.Restricted,
		"renew_dead":         auth.RenewDead,
		"access_expiring_7d": auth.AccessExpiring7d,
		"access_expiring_3d": auth.AccessExpiring3d,
		"session_dead":       auth.SessionDead,
	})
}

// healthzProxy 代理池专用探活：启用节点健康率 <80% 即 503。
//
// 单节点抖动不该触发告警（65 个节点里死 1 个是常态），但死到 20% 就说明订阅/落地
// 线路出了系统性问题。未配置代理池视为不适用，返回 200 且 configured=false。
func (h *Handler) healthzProxy(w http.ResponseWriter, r *http.Request) {
	total, healthy, probed, configured := h.proxyPoolHealth()
	status := http.StatusOK
	warming := configured && total > 0 && probed*100 < total*80
	if configured && total > 0 && !warming && healthy*100 < total*80 {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("X-Service", ServiceName)
	writeJSON(w, status, map[string]any{
		"configured": configured,
		"total":      total,
		"healthy":    healthy,
		"probed":     probed,
		"warming_up": warming,
	})
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	total, healthy, cooling, disabled, inFlightFull := h.cfg.Pool.CountsDetailed()
	sticky := 0
	if h.cfg.StickyCount != nil {
		sticky = h.cfg.StickyCount()
	}
	redisMode := h.cfg.RedisMode
	if redisMode == "" {
		redisMode = "noop"
	}
	// cost_explore 探索台账（issue #136 §5 可观测性）：累计探索事件数 + 各
	// (域, 模型) 的最近探索时刻（键 "realm|model"）。与 accounts[].model_costs
	// 行对照即可读出「探索→毕业」全链路（单一事实来源，不做双表示）。零回归只增键。
	exploreEvents, exploreLast := h.cfg.Pool.CostExploreStatus()
	budgetUsed, budgetLimit, budgetRejected, budgetLastReject := h.budget.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":       h.cfg.Pool.List(),
		"total":          total,
		"healthy":        healthy,
		"cooling":        cooling,
		"disabled":       disabled,
		"in_flight_full": inFlightFull,
		// realm_totals 按域分组的计数汇总（双 realm 并存时运维一眼看到各域可用性）：
		// 只新增字段，既有 total/healthy/cooling/disabled/in_flight_full 汇总键不变（零回归）。
		"realm_totals": map[string]map[string]int{
			"cn":     countsMapFrom(h.cfg.Pool.CountsDetailedForRealm("cn")),
			"global": countsMapFrom(h.cfg.Pool.CountsDetailedForRealm("global")),
		},
		"sticky_sessions": sticky,
		// weights 可选：?weights=1&model=<裸名> 时透出各健康候选的理论权重拆解。
		//
		// 为什么放在 /status 而不单开端点：权重是账号的派生态，紧挨着账号列表看最省
		// 一次往返；且它依赖 reqModel（成本分层/延迟都按模型分档），与账号同表
		// 才能保证「看到的就是这次选号的基准」。
		//
		// 默认不返回：权重对绝大多数调用方无用，且每次要遍历全池复算。
		"weights": func() any {
			if r.URL.Query().Get("weights") == "" {
				return nil
			}
			return h.cfg.Pool.WeightSnapshot(strings.TrimSpace(r.URL.Query().Get("model")))
		}(),
		// credits 顶层积分汇总：把「可用量」直接摊到接口根部，外部集成（如面板/费用
		// 插件）不必自己遍历 accounts 再求和 —— 那种做法每个消费方都要重复实现，
		// 且极易漏掉「禁用号的 credits 已是 0、credits_raw 是快照」的语义差别。
		//
		// available = 健康/冷却/暂停号的可用积分（禁用号已是 0）；
		// snapshot  = 含禁用号快照的总量（= 把死钱也算进去的旧口径，仅供诊断对照）；
		// quota     = 可用号的总额度。三者分开写，避免读者猜。
		"credits": func() map[string]any {
			available, snapshot, quota, byRealm := h.creditsSummary("")
			// today_used 今日（本地自然日 00:00 起）实测扣费积分合计，来自
			// usage.Recorder 的逐请求 usage.credit（与 /panel/api/usage 同口径）。
			// 与余额趋势表的「今日消耗*」不同：后者靠 30 分钟采样净变化估算，只是
			// 下界；这里是上游末帧 usage.credit 的实测累计（未观测到 credit 的请求不计）。
			todayUsed, todayByRealm := h.todayCreditsUsed()
			return map[string]any{
				"available":           available,
				"snapshot":            snapshot,
				"quota":               quota,
				"by_realm":            byRealm,
				"today_used":          todayUsed,
				"today_used_by_realm": todayByRealm,
			}
		}(),
		"redis_mode": redisMode,
		// shape 大请求体图片整形的累计计数（默认关闭；关闭时全 0）。只增键。
		"shape": ShapeStats(),
		// model_locks 当前有未过期模型级限流的 (域, 模型) 全清单（移植上游 PR #120）：
		// accounts 回答「哪些号不能用」，本键回答「哪些模型不能用、锁了几个号、还要锁多久」。
		// 与 ModelBlocked（请求失败时的单模型判定）互补；无锁时为 null。只增键，零回归。
		"model_locks": h.cfg.Pool.ModelLockView(),
		// credit_floor 生效的积分保底值（0 = 关闭）。与 accounts[].credits +
		// model_costs 对照即可判定「某号为何对某模型不出票」。零值也显式写出
		// （运维口径：缺失会让人误以为没记录）。
		"credit_floor": h.cfg.Pool.CreditFloor(),
		// cost_explore 事件与 per-model 时间戳（时间值由 encoding/json 写 RFC3339）。
		"cost_explore": map[string]any{
			"events_total": exploreEvents,
			"per_model":    exploreLast,
		},
		"daily_budget": map[string]any{
			"used":        budgetUsed,
			"limit":       budgetLimit,
			"rejected":    budgetRejected,
			"last_reject": budgetLastReject,
			"day":         cstDay(time.Now()),
		},
	})
}

func (h *Handler) capacity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.TrimSpace(h.loadLive().APIKey) == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "API key is required")
		return
	}
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	if model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}

	realm, bareModel := resolveModel(model)
	if target, ok := h.modelAlias(realm, bareModel); ok && target != "" {
		realm, bareModel = resolveModel(target)
	}
	modelAvailable, poolAvailable := h.cfg.Pool.CapacityForModel(bareModel, realm)
	if h.hiddenModel(realm, bareModel) {
		modelAvailable = 0
	}
	// models.allowed 白名单（issue #68）：与 hidden 的归零对称——白名单启用且模型
	// 不在白名单，这里也必须报零容量。信息面不成为绕过口：客户端按 /v1/capacity
	// 选模型时，调不通的模型不该显示「有号可用」。
	if !h.allowedModel(realm, bareModel) {
		modelAvailable = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"model":                    model,
		"model_available_accounts": modelAvailable,
		"available_accounts":       poolAvailable,
	})
}

// countsMapFrom 把 CountsDetailed 五元组打包成 /status 的域分组建模。
func countsMapFrom(total, healthy, cooling, disabled, inFlightFull int) map[string]int {
	return map[string]int{
		"total":          total,
		"healthy":        healthy,
		"cooling":        cooling,
		"disabled":       disabled,
		"in_flight_full": inFlightFull,
	}
}

// creditsSummary 汇总池内积分（available / snapshot / quota）与按域分桶。
// 与 /status 的 credits 块同一份口径；realm 为空 = 全部，cn/global = 只统计该域。
// MCP 预检工具复用同一实现，避免两处求和漂移。
func (h *Handler) creditsSummary(realm string) (available, snapshot, quota int64, byRealm map[string]map[string]int64) {
	byRealm = map[string]map[string]int64{}
	for _, st := range h.cfg.Pool.List() {
		r := st.Realm
		if r == "" {
			r = "cn"
		}
		if realm != "" && r != realm {
			continue
		}
		available += st.Credits
		snapshot += st.CreditsRaw
		if st.CreditsTotal > 0 {
			quota += st.CreditsTotal
		}
		agg := byRealm[r]
		if agg == nil {
			agg = map[string]int64{}
			byRealm[r] = agg
		}
		agg["available"] += st.Credits
		agg["snapshot"] += st.CreditsRaw
		agg["quota"] += st.CreditsTotal
	}
	return
}

// todayCreditsUsed 今日（本地自然日 00:00 起）实测扣费积分合计及分域值。
// 数据源：usage.Recorder 的逐请求 usage.credit 累计（与 /panel/api/usage 同口径）。
// 与余额趋势表的「今日消耗*」不同：后者靠 30 分钟采样净变化估算，只 是下界；
// 这里是上游末帧 usage.credit 的实测累计（未 观测到 credit 的请求不计）。
func (h *Handler) todayCreditsUsed() (float64, map[string]float64) {
	byRealm := map[string]float64{}
	if h.cfg.Usage == nil {
		return 0, byRealm
	}
	now := time.Now()
	y, m, d := now.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	snap := h.cfg.Usage.SnapshotWindow(usage.Window{From: start, To: now}, nil, nil)
	for _, row := range snap.ByRealm {
		byRealm[row.Key] = row.Credits
	}
	return snap.Totals.Credits, byRealm
}

// dynamicModelsCache 动态模型缓存。
var dynamicModelsCache struct {
	sync.RWMutex
	ids      []upstream.ModelInfo
	fetched  time.Time // 最近一次成功拉取时间
	lastFail time.Time // 最近一次拉取失败时间（负缓存）
}

const (
	// dynamicModelsTTL 模型目录缓存时长。曾是 1h；缩到 10min 对齐「面板实时、
	// API 缓存」的漂移痛点（PR #38 报告）：目录新增模型时面板立即可见，公开
	// /v1/models 最多滞后一个 TTL。再短就不值得——每次失效都是 2 次上游探测。
	dynamicModelsTTL        = 10 * time.Minute
	modelsFetchFailCooldown = 5 * time.Minute
)

// models 返回模型列表：纯动态（缓存 10min），失败/无号返回空列表（无静态兜底——
// 拉不出目录即意味着上游不可用，假名单只会让客户端选到 11102 的模型）。
//
// 同一个端点两种协议共用（withDualAuth）：带 anthropic-version / ?beta 的请求走
// Anthropic 形状（见 listing.go 的 anthropicModelList），其余照旧 object:list。
func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	entries := h.modelList()
	if wantsAnthropicModelShape(r) {
		writeJSON(w, http.StatusOK, anthropicModelList(entries, h.loadLive().ModelAliases))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   entries,
	})
}

// fmtCreditsPrefix 从上游 credits 原文提取倍率并格式化为 "[x0.05 credit]"。
// 上游格式不统一："x0.05 credits" / "x0.29" / "x0.00 credits" 等，
// 统一提取 x数字 部分，去 "credits" 后缀。
func fmtCreditsPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "credits")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return "[" + s + " credit]"
}

// applyModelInfoFields 把上游模型对象全字段（ModelInfo）按「空值省略」写出规则
// 合入 /v1/models 条目：name/description/credits/tags/vendor/能力旗标/
// max_allowed_size/reasoning_effort/reasoning_summary。CN 动态分支与 global
// 探测命中分支共用（两域模型对象同构），保证输出字段集一致。
// 不覆盖 id/object/created/owned_by 及调用方先前写好的基础字段；上游未下发的
// 字段（零值）整体省略——不编造。
func applyModelInfoFields(entry map[string]any, mi upstream.ModelInfo) map[string]any {
	if mi.Name != "" {
		entry["name"] = mi.Name
	}
	if mi.Description != "" {
		// 积分倍率前缀：从 "x0.05 credits" / "x0.29" 等格式提取纯数字，
		// 统一为 "[x0.05 credit]" 前缀拼入 description，方便下游面板直接展示。
		if mi.Credits != "" {
			entry["description"] = fmtCreditsPrefix(mi.Credits) + " " + mi.Description
		} else {
			entry["description"] = mi.Description // descriptionZh 中文描述
		}
	}
	if mi.Credits != "" {
		entry["credits"] = mi.Credits // 积分倍率原文（如 "x0.05"），仅展示
	}
	if len(mi.Tags) > 0 {
		entry["tags"] = mi.Tags
	}
	// 付费层级（issue #235）：官方 badge 原文，如 global「Pro Only」/ CN「订阅优先」。
	// 只标注不过滤——层级是账号级属性，列表是全池共享的。
	if mi.Tier != "" {
		entry["tier"] = mi.Tier
	}
	if mi.Vendor != "" {
		entry["vendor"] = mi.Vendor
	}
	if mi.IsDefault {
		entry["is_default"] = true
	}
	// 限时优惠（上游 modelPromotions）：credits 是**牌价**，promo_* 是当前生效折扣。
	// 这两个字段原先只在 /panel/api/models 里透出，OpenAI 兼容端点看不到——而第三方
	// 启动器/客户端恰恰只读 /v1/models 来判断「这个模型现在是不是免费」（issue #203）。
	// 口径与面板一致：PromoFactor 为 nil 表示上游没给可计算的折扣（例如「错峰使用」
	// 只有标签没有系数），此时不写 promo_factor，但仍写标签。
	if mi.PromoFactor != nil {
		entry["promo_factor"] = *mi.PromoFactor
		entry["promo_credits"] = mi.PromoCredits
	}
	if mi.PromoLabel != "" {
		entry["promo_label"] = mi.PromoLabel
	}
	if mi.SupportsImages {
		entry["supports_images"] = true // 多模态能力透出
	}
	if mi.SupportsReasoning {
		entry["supports_reasoning"] = true
		if mi.CanDisableThinking {
			entry["can_disable_thinking"] = true
		}
	}
	if mi.SupportsToolCall {
		entry["supports_tool_call"] = true
	}
	if mi.OnlyReasoning {
		entry["only_reasoning"] = true
	}
	if mi.MaxAllowedSize > 0 {
		entry["max_allowed_size"] = mi.MaxAllowedSize
	}
	if mi.ReasoningEffort != "" {
		entry["reasoning_effort"] = mi.ReasoningEffort
	}
	if mi.ReasoningSummary != "" {
		entry["reasoning_summary"] = mi.ReasoningSummary
	}
	// context_window 上游 5.9.3 的上下文档位可选项（contextWindow.defaultLength /
	// supportedLengths）。与 max_allowed_size / max_input_tokens 是不同口径：后两者是
	// 当前生效上限，这里列的是客户端**可切换**的档位（如 gpt-6-astra 400000/1000000）。
	// 上游没声明（两域多数模型都没有）就整体省略——不输出空数组冒充"不支持长上下文"。
	if len(mi.ContextWindowSupported) > 0 {
		cw := map[string]any{"supported": mi.ContextWindowSupported}
		if mi.ContextWindowDefault > 0 {
			cw["default"] = mi.ContextWindowDefault
		}
		entry["context_window"] = cw
	}
	return entry
}

// hiddenModel 报告 (realm, 裸模型名) 是否被 config models.hidden 隐藏。
//
// 黑名单语义是「这个模型对本网关不存在」：列表不列、点名调用直接拒绝。四个生效点
// （cn 对话列表 / global 对话列表 / 出图单列 / chat 与出图入口）共用本判据，避免
// 各写一份 map 查表而漏掉某一处——漏一处就等于黑名单可被绕过。
func (h *Handler) hiddenModel(realm, bare string) bool {
	if bare == "" {
		return false
	}
	_, hide := h.loadLive().HiddenModels[realm+":"+bare]
	return hide
}

// allowedModel 报告 (realm, 裸模型名) 是否被 config models.allowed 白名单放行（issue #68）。
//
// 白名单语义是「不在白名单 = 对本网关不存在」：未启用（空配置/全空条目）恒为
// true（默认放行全部，向后兼容）；启用时非白名单条目一律 false。四个生效点
// （cn 对话列表 / global 对话列表 / 出图单列 / chat 与出图入口点名）全部只经由
// 本谓词——与 hiddenModel 同一单点收敛教训：漏一处判据就等于白名单可被绕过。
func (h *Handler) allowedModel(realm, bare string) bool {
	snap := h.loadLive()
	if !snap.AllowlistEnabled {
		return true
	}
	if bare == "" {
		return false
	}
	_, ok := snap.AllowedModels[realm+":"+bare]
	return ok
}

// modelList 模型列表：CN 模型输出统一加 "cn:" 前缀（gateway 路由协议，与 resolveModel
// 对称）；global.enabled=true 时追加 global: 前缀的国际版名单。
// 纯动态：动态拉取失败/无号 → 该域空列表，无静态兜底。
func (h *Handler) modelList() []map[string]any {
	out := make([]map[string]any, 0)
	for _, mi := range h.fetchDynamicModels() {
		// 白名单过滤（issue #68）：启用时不在白名单的模型不进 cn 对话列表。
		if !h.allowedModel("cn", mi.ID) {
			continue
		}
		if h.hiddenModel("cn", mi.ID) {
			continue
		}
		if h.cfg.Upstream != nil && h.cfg.Upstream.ModelGone("cn", mi.ID) {
			continue
		}
		entry := map[string]any{
			"id":       "cn:" + mi.ID,
			"object":   "model",
			"created":  1753600000,
			"owned_by": "workbuddy",
		}
		// context_length / max_output_tokens 四级查找（upstream.model_catalog）：
		// 上游动态值（maxInputTokens/maxOutputTokens）权威 → 静态种子表 →
		// model.json 本地缓存 → models.dev 按需拉取（异步不阻塞本次响应，拉到后
		// 写 model.json 供下次命中）→ 1M 兜底 / max_output_tokens 省略。
		// 上游零值不再透出假 131072（误导 Codex/ZCode 等按 context_length 提前
		// 截断、白白丢上下文）。
		entry["context_length"] = upstream.ContextWindowListingV4(mi.ID, mi.ContextWindow, h.cfg.Upstream.HTTP)
		if mo, ok := upstream.MaxOutputTokensListingV4(mi.ID, mi.MaxTokens, h.cfg.Upstream.HTTP); ok {
			entry["max_output_tokens"] = mo
		}
		// 上游模型对象全字段透出（name/描述/标签/倍率/能力旗标等，空值省略）。
		entry = applyModelInfoFields(entry, mi)
		// effort 能力透出——远端 supportedEfforts 权威，缺失落到 CN 静态兜底表
		// （客户端可发现档位，不再盲传）。无档位 → 省略字段。
		// 固定档模型（上游只报 default_effort、没有 supportedEfforts，如
		// mimo-v2.6-pro）：把该默认档当唯一支持档声明出去，客户端看到「只有这一档」
		// 而不是空列表——面板侧同一口径（单档下拉）。
		efforts, def := upstream.EffortListing("cn", mi.ID, mi.Efforts, mi.DefaultEffort)
		if efforts == nil && mi.SupportsReasoning && mi.DefaultEffort != "" {
			efforts, def = []string{mi.DefaultEffort}, mi.DefaultEffort
		}
		if efforts != nil {
			entry["reasoning_supported_efforts"] = efforts
			if def != "" {
				entry["reasoning_default_effort"] = def
			}
			h.declareReasoning(entry, "cn", mi.ID, efforts)
		}
		// models.dev 形状的能力声明（modalities/limit/tool_call/reasoning/
		// reasoning_options）：纯追加，原有字段一个不动；给只认 models.dev 词表的
		// 下游（magpie 等）一份读得懂的声明。同源派生见 applyModelsDevShape 注释。
		applyModelsDevShape(entry, mi, efforts, false)
		out = append(out, entry)
	}
	// global 模型名单：仅 GlobalEnabled=true 时列出（逃生门）。
	// 名单 = 纯动态探测结果（fetchGlobalModels，失败/无号 → 空）。
	if h.cfg.GlobalEnabled {
		// global 域 effort 能力三级查找：探测下发桶（权威）→ 静态兜底表 → 省略。
		// 先 fetchGlobalModels（内部探测并落 effort 桶），再按 id 取快照。
		globalIDs, globalAccount := h.fetchGlobalModels()
		// 探测对象形态的全字段条目（与 fetchGlobalModels 共享同一次探测缓存）：
		// 命中 id 才透出富字段；窄表/失败 → nil，按裸 ID 条目输出（不编造字段）。
		// globalAccount 为 nil（无 global 号）时返回 nil，跳过富字段映射。
		globalInfos := map[string]upstream.ModelInfo{}
		for _, mi := range h.cfg.Upstream.FetchGlobalModelInfos(globalAccount) {
			globalInfos[mi.ID] = mi
		}
		globalEfforts, globalDefaults := h.cfg.Upstream.GlobalEffortSnapshot()
		for _, id := range globalIDs {
			// 白名单过滤（issue #68）：global 列表与 cn 同判据。
			if !h.allowedModel("global", id) {
				continue
			}
			if h.hiddenModel("global", id) {
				continue
			}
			if h.cfg.Upstream != nil && h.cfg.Upstream.ModelGone("global", id) {
				continue
			}
			entry := map[string]any{
				"id":       "global:" + id,
				"object":   "model",
				"created":  1753600000,
				"owned_by": "workbuddy",
			}
			// context_length / max_output_tokens 四级查找（与 CN 动态分支同口径）。
			var remoteCtx, remoteOut int64
			var info upstream.ModelInfo
			hasInfo := false
			if mi, ok := globalInfos[id]; ok {
				info, hasInfo = mi, true
				entry = applyModelInfoFields(entry, mi)
				remoteCtx, remoteOut = mi.ContextWindow, mi.MaxTokens
			}
			entry["context_length"] = upstream.ContextWindowListingV4(id, remoteCtx, h.cfg.Upstream.HTTP)
			if mo, ok := upstream.MaxOutputTokensListingV4(id, remoteOut, h.cfg.Upstream.HTTP); ok {
				entry["max_output_tokens"] = mo
			}
			// 固定档模型与 CN 分支同口径：只报默认档、没有档位表时，把该默认档
			// 当唯一支持档声明（否则 global 列表上这类模型看起来「没有思考能力」）。
			efforts, def := upstream.EffortListing("global", id, globalEfforts[id], globalDefaults[id])
			if efforts == nil && hasInfo && info.SupportsReasoning && info.DefaultEffort != "" {
				efforts, def = []string{info.DefaultEffort}, info.DefaultEffort
			}
			if efforts != nil {
				entry["reasoning_supported_efforts"] = efforts
				if def != "" {
					entry["reasoning_default_effort"] = def
				}
				h.declareReasoning(entry, "global", id, efforts)
			}
			// models.dev 形状与 CN 分支同口径；hasInfo=false 时连能力字段都没有，
			// 不追加（按裸 ID 输出，不编造）。
			if hasInfo {
				applyModelsDevShape(entry, info, efforts, false)
			}
			out = append(out, entry)
		}
	}
	// 出图模型（目录里被 tag 剔掉的 text-to-image / image-to-image）：对话列表照旧不含它们，
	// 这里以 image_generation=true 单列——客户端据此发现可用的出图模型名，不会误发对话。
	out = append(out, h.generationModelEntries()...)
	// 付费变体（ModelRateLimitCap.paidId）：官方客户端把付费档并进免费那一行，
	// 所以它不在客户端菜单里；但网关用户可以显式点名它、按积分续跑（#310），
	// 不列出来客户端就发现不了。与出图条目同形态：纯附加字段，不改既有条目。
	// 若付费变体本身也出现在主目录中（如 cn:hy4flash），跳过重复条目。
	seenIDs := make(map[string]bool, len(out))
	for _, e := range out {
		if id, _ := e["id"].(string); id != "" {
			seenIDs[id] = true
		}
	}
	for _, e := range h.paidVariantEntries() {
		id, _ := e["id"].(string)
		if id != "" && seenIDs[id] {
			continue
		}
		if id != "" {
			seenIDs[id] = true
		}
		out = append(out, e)
	}
	disambiguatePromoNames(out)
	// 精确路由名透出（对齐上游 #20）：match 不含通配、规则确实会命中、且目标条目在
	// 本次可见列表里时，克隆目标条目、以 match 为 id 列出并附 routed_to。客户端只
	// 认 /v1/models 来发现模型名，配了路由却不列等于「配了没人知道」。通配规则不列
	// （`glm-*` 这种字符串点不了名）；目标不可见时也不列，免得给出一个点了必 400 的名字。
	out = h.routedModelEntries(out)
	return out
}

// disambiguatePromoNames 给「同域内与兄弟模型重名」的优惠条目补上标签：
// 上游 hy4-flash-free 与 hy4-flash 都叫「Hy4 flash」，而一个 0 分、一个 x0.03——
// 只认 name 的客户端里这两行长一样，选了免费那行的可能实际发出付费 id（issue #286）。
// 名字唯一的条目不碰（多数优惠模型如 glm-5.2 夜间折扣没有同名兄弟）；跨域同名也不碰，
// id 前缀本来就不同。
func disambiguatePromoNames(list []map[string]any) {
	key := func(e map[string]any) string {
		id, _ := e["id"].(string)
		realm, name := id, ""
		if i := strings.IndexByte(id, ':'); i >= 0 {
			realm = id[:i]
		}
		name, _ = e["name"].(string)
		return realm + "|" + name
	}
	count := map[string]int{}
	for _, e := range list {
		count[key(e)]++
	}
	for _, e := range list {
		name, _ := e["name"].(string)
		label, _ := e["promo_label"].(string)
		if name == "" || label == "" || count[key(e)] < 2 {
			continue
		}
		e["name"] = name + "（" + label + "）"
		count[key(e)]-- // 同名同标签的兄弟只改一条，够区分即可
	}
}

// generationModelEntries /v1/models 里的出图模型条目（来自最近一次目录解析的旁路留存，
// 零额外上游请求；尚未探测过该域时为空）。字段只给确定值：不编 context/output。
func (h *Handler) generationModelEntries() []map[string]any {
	if h.cfg.Upstream == nil {
		return nil
	}
	realms := []string{"cn"}
	if h.cfg.GlobalEnabled {
		realms = append(realms, "global")
	}
	var out []map[string]any
	for _, realm := range realms {
		for _, mi := range h.cfg.Upstream.GenerationModels(realm) {
			// 图片与视频都单列（视频走 /v1/videos/generations）：客户端据此发现可用模型名，
			// 不会误发对话请求。其它 kind（对话模型）照旧不在这里出现。
			kind := mi.GenerationKind
			if kind != "image" && kind != "video" {
				continue
			}
			// 黑名单同样管出图单列：列表里留着它等于告诉客户端「这个能用」。
			if h.hiddenModel(realm, mi.ID) {
				continue
			}
			// 白名单同样管出图单列（issue #68）：白名单外的出图模型不该被发现。
			if !h.allowedModel(realm, mi.ID) {
				continue
			}
			entry := map[string]any{
				"id":       realm + ":" + mi.ID,
				"object":   "model",
				"created":  1753600000,
				"owned_by": "workbuddy",
			}
			if kind == "video" {
				entry["video_generation"] = true
			} else {
				entry["image_generation"] = true
			}
			entry = applyModelInfoFields(entry, mi)
			// 媒体模型没有上下文/输出（limit 自然省略）。modalities.output 按 kind 写：
			// 图片 ["image"]、视频 ["video"]（共用函数只管看图/出图，视频这里覆盖一次）。
			applyModelsDevShape(entry, mi, nil, kind == "image")
			if kind == "video" {
				if mod, ok := entry["modalities"].(map[string]any); ok {
					mod["output"] = []string{"video"}
				}
			}
			out = append(out, entry)
		}
	}
	return out
}

// paidVariantEntries /v1/models 里的付费变体条目（来自目录解析时旁路留存的
// ModelRateLimitCap.lines，零额外上游请求；尚未探测过该域时为空）。
//
// 官方客户端把它并进 freeId 那一行、撞免费额度后自己切过去，所以这些 id 不在
// 菜单里（clientpick.allows 照旧滤掉，不进 auto/preset 候选链）；但网关用户
// 点名就能调，只能靠试才发现得不偿失（#310）。名字加「（付费）」后缀：它与
// 免费档同名时，客户端下拉里两行长得一样，选错就悄悄按积分计费。
func (h *Handler) paidVariantEntries() []map[string]any {
	if h.cfg.Upstream == nil {
		return nil
	}
	realms := []string{"cn"}
	if h.cfg.GlobalEnabled {
		realms = append(realms, "global")
	}
	var out []map[string]any
	for _, realm := range realms {
		for _, mi := range h.cfg.Upstream.PaidVariantModels(realm) {
			if h.hiddenModel(realm, mi.ID) || !h.allowedModel(realm, mi.ID) {
				continue
			}
			entry := map[string]any{
				"id":              realm + ":" + mi.ID,
				"object":          "model",
				"created":         1753600000,
				"owned_by":        "workbuddy",
				"paid_variant_of": realm + ":" + mi.PaidVariantOf,
			}
			entry = applyModelInfoFields(entry, mi)
			if mi.Name != "" {
				entry["name"] = mi.Name + "（付费）"
			}
			out = append(out, entry)
		}
	}
	return out
}

// fetchGlobalModels 返回 global 模型名单（纯动态探测结果）及被探测账号。
// 缓存/失败回落/多号顺延封在 upstream.FetchGlobalModelsAny（内部 1h + 5min 负缓存，
// 首号失败顺延下一个号，最多 upstream.CatalogProbeAccounts 个）。
// 本方法只负责"何时探测"：池中无 global 账号 → 空名单 + nil 账号（零上游调用）。
// 返回的 acct 供调用方在同一账号上取富 ModelInfo（FetchGlobalModelInfos 与
// FetchGlobalModels 共享缓存，不会触发第二次上游探测）。
// GlobalEnabled=false 时 modelList 已不进入本分支（逃生门在调用方 gate）。
func (h *Handler) fetchGlobalModels() ([]string, *auth.Auth) {
	accts := h.cfg.Pool.RealmAuths("global", upstream.CatalogProbeAccounts)
	if len(accts) == 0 {
		return nil, nil
	}
	names, used := h.cfg.Upstream.FetchGlobalModelsAny(accts)
	return names, used
}

// fetchDynamicModels 从可用 CN 账号拉模型列表（含 contextWindow/maxTokens），
// 缓存 10min。首号探测失败顺延下一个号（最多 upstream.CatalogProbeAccounts 个），
// 全失败才进负缓存。
// 选号与 /panel/api/models 完全同口径（AvailableUIDsForRealm("cn") 顺延 + AuthByUID），
// 而非 Pool.Pick()：Pick 无 realm 过滤，混合池里可能选中 global 号去打 CN 端点，
// 表现为偶发失败/面板与 /v1/models 两套目录（PR #38 报告并给出的选号修复）。
// 缓存 + 5min 负缓存按既有语义**保留**（#38 原案整体删除缓存被拒）：公开端点逐请求
// 实时拉取 = 每次 2 个上游探测，客户端周期性刷新模型列表会持续打上游；上游故障时
// 无冷却窗口，客户端重试即放大请求量——负缓存正是为此设计（见 handler_test 吸收
// 上游 9832283 的注释）；且 cachedModelsSnapshot（gateway_hint 判定）依赖缓存写入。
func (h *Handler) fetchDynamicModels() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
		out := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return out
	}
	// 失败负缓存：冷却期内不再请求上游。
	if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
		stale := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return stale
	}
	dynamicModelsCache.RUnlock()

	accts := h.cfg.Pool.RealmAuths("cn", upstream.CatalogProbeAccounts)
	if len(accts) == 0 {
		return nil
	}
	infos, _, err := h.cfg.Upstream.FetchModelsFirstOK(accts)
	if err != nil || len(infos) == 0 {
		// 拉取失败只进负缓存（5min lastFail），不 NoteError：NoteError 喂的是 chat
		// 熔断器，models 端点偶发 5xx 跨界惩罚 chat 通道健康的账号；
		// models 拉取失败 ≠ 账号 chat 不可用。
		// 只在真正打上游失败时记一行（负缓存期内前面已直接 return，不会刷屏）：
		// 此前这里静默，CN 域不可达时 /v1/models 只剩 global 模型却毫无线索。
		if err == nil {
			err = fmt.Errorf("models api returned empty list")
		}
		log.Printf("WARN: [server] /v1/models: CN 模型目录拉取失败（%s 内不再重试，先沿用上次成功快照）: %v",
			modelsFetchFailCooldown, err)
		dynamicModelsCache.Lock()
		dynamicModelsCache.lastFail = time.Now()
		stale := dynamicModelsCache.ids
		dynamicModelsCache.Unlock()
		// 失败回退：TTL 已过也先沿用上次成功快照——直接返回空会让 /v1/models 的
		// cn: 段整段消失（客户端缓存随之清空），等下一次拉取成功才回来。
		return stale
	}
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = infos
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{} // 成功则清空负缓存
	dynamicModelsCache.Unlock()
	return infos
}

// cachedModelsSnapshot 只读模型目录缓存（TTL 内快照）；缓存冷/空 → nil。
// 不发起任何上游调用（hint 判定用：错误路径加一次 FetchModels 网络调用既拖慢
// 错误响应、又污染上游调用语义）。
func cachedModelsSnapshot() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	if len(dynamicModelsCache.ids) == 0 || time.Since(dynamicModelsCache.fetched) >= dynamicModelsTTL {
		return nil
	}
	return dynamicModelsCache.ids
}

// admitBudget 过积分闸，拒绝时已写出错误响应并返回 false。chatCompletions 与「出图先于
// 对话」的 Responses 入口共用，两处的拒绝形状必须一致。
func (h *Handler) admitBudget(w http.ResponseWriter) bool {
	ok, why := h.budget.admit()
	if ok {
		return true
	}
	used, limit, _, _ := h.budget.snapshot()
	code, msg := "daily_budget_exceeded", fmt.Sprintf(
		"daily credit budget exhausted (used %.2f of %.2f, resets at 00:00 CST)", used, limit)
	if why != "" {
		// 快速闸的拒因自带可读说明，别和「当日用光」混成一句话
		code, msg = "credit_guard_tripped", why
	}
	writeOpenAIError(w, http.StatusTooManyRequests, code, msg)
	return false
}

// budgetAdmittedKey 上游入口（/v1/responses 的托管出图）已经过了积分闸：同一请求后面的对话环节不再判。
// 否则出图入账后累计越过上限，对话一步就会被拒——图扣了钱却交不出去。代价是最多超支一次对话。
type budgetAdmittedKey struct{}

// 模型降级后的「实际模型」按**线协议原值**记：to 就是 applyFallback 写进出站 body 的
// 那个字符串（带不带域前缀都以它为准）。不要在这里自造 realm 前缀——请求侧的 st.model 取
// 客户端/别名解析后的原值（通常是裸名），单边补前缀会让流水行与面板变成
// 「deepseek-v4.1-flash->cn:deepseek-v4-flash」这种两端对不上的写法；域前缀在模型目录、
// 模型锁、请求记录里本来就另有各存的字段，不属于 model_eff 的职责。

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	if admitted, _ := r.Context().Value(budgetAdmittedKey{}).(bool); !admitted && !h.admitBudget(w) {
		return
	}
	// 客户端 IP 提取（按请求传递到 ChatStream，不透传时 upstream 侧忽略）；
	// 消除早年共享字段方案的并发交叉污染（issue：ClientIP 竞态）。
	clientIP := upstream.ExtractClientIP(r)
	// 请求体安全上限（server.max_payload_bytes）：超限回 413，其余读错误 400。
	// 不做「大请求预拦截」——紧上限曾因多图长会话被移除，见 bodylimit.go 文件头。
	body, berr := h.readBody(w, r)
	if berr != nil {
		h.writeBodyError(w, berr, false)
		return
	}
	// 入站必须是 JSON。上游对畸形体只回「invalid character 'P' looking for beginning of
	// value」+ code 11101——从这句话看不出是谁把 body 发坏的，而网关此前会原样转发
	// （2026-11-27 真机实测：body 以 "POST " 开头也照转）。这里提前拦住，并把开头片段
	// 回给客户端：报的人一眼就能看到自己的客户端到底发了什么，不用等服务端抓包。
	if trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))); !json.Valid(trimmed) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("request body is not valid JSON; it starts with %q", logfmt.Truncate(string(trimmed), 48)))
		return
	}
	// 大请求体图片整形（默认关闭，见 shape.go）：客户端每轮重发全部 base64 图时，
	// 去重/限量/按字节预算丢最旧的图，避免这段会话每轮都撞上游请求体上限。
	// 图丢光仍超预算才回 413——那是真该由人开新会话，网关不再硬塞。
	if h.cfg.Shape.enabled() {
		shaped, sres := shapeChatBody(body, h.cfg.Shape)
		if sres.changed() {
			log.Printf("INFO: [server] shaped body: %d -> %d bytes, images %d -> %d (deduped=%d dropped=%d evicted=%d)",
				sres.BytesBefore, sres.BytesAfter, sres.ImagesBefore, sres.ImagesAfter,
				sres.Deduped, sres.Dropped, sres.Evicted)
		}
		if sres.OverBudget {
			writeOpenAIErrorHint(w, http.StatusRequestEntityTooLarge, "payload_too_large",
				fmt.Sprintf("request body is %d bytes even after dropping every image; the shaping budget is %d bytes (WB2A_SHAPE_MAX_BYTES) — start a new conversation or send fewer/smaller images", sres.BytesAfter, h.cfg.Shape.MaxBytes),
				"history accumulates on the client and is resent every turn; a new conversation resets it, and raising WB2A_SHAPE_MAX_BYTES widens the budget")
			return
		}
		body = shaped
	}
	var peek struct {
		Stream bool   `json:"stream"`
		Model  string `json:"model"`
	}
	_ = json.Unmarshal(body, &peek)
	if strings.TrimSpace(peek.Model) == "" {
		// OpenAI-compatible clients sometimes omit model when only one model is
		// configured. Fall back to the upstream "auto" router instead of sending
		// an empty model id and turning a harmless omission into 400
		// model_unavailable. Requests that name a model are untouched.
		peek.Model = "auto"
		var obj map[string]any
		if json.Unmarshal(body, &obj) == nil {
			obj["model"] = "auto"
			if nb, merr := json.Marshal(obj); merr == nil {
				body = nb
			}
		}
	}
	// 会话上下文（面板「请求事件日志」展开看）：/messages 与 /responses 都先转成
	// chat 体再进来，所以这一处就覆盖三条入站协议。开关关时为零值 nil，不落盘。
	if h.loadLive().RecordContext {
		if tr := requestTraceFrom(r); tr != nil {
			tr.context = archiveContext(body)
		}
	}

	// 工具名名单：上游在没有 tools 的请求里会把工具调用吐成原生标记文本（见
	// upstream/dsml.go），修复层用它做严格判定。名单来自「本请求声明的 tools」与
	// 「会话历史里出现过的工具名」两个来源——实测 tools 声明会在中转环节丢失，
	// 只认前者会让修复层在最需要它的场景下失效。
	// 在提示词/模型名改写之前取（那些改写不动 tools / messages[].tool_calls 子树）。
	declaredTools := toolNamesIfPresent(body)

	// realm 前缀解析（D6）：model 名可能带 "[realm:]" 前缀。剥出 realm + bareModel，
	// bareModel 用于选号/粘性/出站 body 重写（前缀是网关侧路由协议，上游只认裸名）。
	// 裸名 → ("cn", 原串)，CN 现状零回归。
	realm, bareModel := resolveModel(peek.Model)
	// bareFromClient 客户端原发名不带前缀：裸名域偏好（models.bare_realm，issue #320）
	// 只对这类请求生效——客户端明确点名 cn:/global: 的不改写（点名就是意图）。
	bareFromClient := bareModel == peek.Model

	// models.aliases 映射（issue #30）：客户端名命中映射 → 出站/选号/effort 全部
	// 改用目标名，realm 也按目标重解析（别名值可带前缀跨域指向）。
	// 放在 hidden 检查**之前**：被映射到的目标仍受黑名单约束，别名不能绕过隐藏。
	// 出站 body 同步重写顶层 model（prepareBody 的 normalizeModelName 只剥前缀，
	// 不认识别名——名字必须在这里就换掉）。未命中 → body 一个字节不动（现状零回归）。
	// modelEcho 非空 = 本请求走了映射，响应侧（SSE 帧 / 聚合体）把 model 覆写回
	// 客户端原发名——严格校验「响应 model == 请求 model」的客户端不会当场报错。
	// routeModel = 选号/粘性/账本使用的模型名（映射后为真实名，可带 realm 前缀）。
	modelEcho := ""
	routeModel := peek.Model
	// models.routes 模型路由（对齐上游 #20）：把客户端发的裸模型名按规则改到指定
	// 域/模型。只吃裸名请求——客户端写了 cn:/global: 前缀就是点名，路由不介入
	// （与 bare_realm 同一条不变量）；空 model 回落出的 "auto" 也不接管，否则没写
	// model 的客户端会被规则改到别的模型上。
	//
	// 放在 aliases 之前、命中后整段跳过别名：两套映射同时生效时「先改名还是先改道」
	// 在 map 无序 + 通配下无法自解释，运维看到的规则和实际出站会对不上。
	// 改写后 realm/bareModel/routeModel 一起更新——选号、粘性键、账本、出站 body
	// 全部走新名字；白/黑名单检查在下方，检查对象也是新名字（绕过不了）。
	routed := false
	if bareFromClient && bareModel != "auto" {
		if target, ok := h.routeModelTarget(bareModel); ok && target != "" {
			var obj map[string]any
			if json.Unmarshal(body, &obj) == nil {
				if cur, isStr := obj["model"].(string); isStr && cur == peek.Model {
					obj["model"] = target
					if nb, merr := json.Marshal(obj); merr == nil {
						body = nb
						realm, bareModel = resolveModel(target)
						routeModel = target
						routed = true
						log.Printf("INFO: [server] model route applied: %s -> %s", peek.Model, target)
					}
				}
			}
		}
	}
	if !routed {
		if aliasTarget, aliased := h.modelAlias(realm, bareModel); aliased && aliasTarget != "" {
			var obj map[string]any
			if json.Unmarshal(body, &obj) == nil {
				if cur, isStr := obj["model"].(string); isStr && cur == peek.Model {
					obj["model"] = aliasTarget
					if nb, merr := json.Marshal(obj); merr == nil {
						body = nb
						realm, bareModel = resolveModel(aliasTarget)
						modelEcho = peek.Model
						routeModel = aliasTarget
						log.Printf("INFO: [server] model alias applied: %s -> %s", peek.Model, aliasTarget)
					}
				}
			}
		}
	}
	// 模型降级（pool.model_fallback）：curModel 是**本轮实际使用**的模型，初值 = 客户端
	// 请求的 bareModel；某账号在本轮模型上被 6004 模型级限流、且配置了等价模型时，
	// 本账号换用等价模型重试（curModel 改指向等价模型），随后重置回 bareModel。
	//
	// ⚠️ 为什么必须与 bareModel 分开：降级后二者指向**不同模型**，而它们要喂给不同用途 ——
	//   - **实际用途**（选号 / 出站 body 重写 / 用量与成本记账 / 提示语）→ curModel
	//   - **冷却记账**（applyErrorPolicy 的 6004 分支）→ 也是 curModel：6004 是**本次**
	//     出站的那个模型撞墙的，记到它名下才对；记 bareModel 会在多级降级时把「已经
	//     放弃的模型」反复记一遍、把真正被限流的等价模型当成健康（下一条请求立刻再撞
	//     一次 6004，限流页也把额度记在错模型上）。降级目标本身没被上游拒绝前不会被
	//     冷却——applyErrorPolicy 只在**收到错误之后**才调用。
	curModel := bareModel
	// 裸名域偏好（issue #320）：客户端发的是裸名、别名/路由也没接管时，按
	// models.bare_realm 重选域。默认档（空/cn）bareRealmRoute 原样返回 cn，行为零变化；
	// 选出 global 时 realm 与粘性键都要跟上（见下方 stickyModel），出站 body 剥前缀后
	// 上游只认裸名，不受影响。别名接管的目标自带域指向，偏好不再介入。
	if bareFromClient && modelEcho == "" && !routed {
		realm = h.bareRealmRoute(bareModel)
	}
	// 当前路由域：平时等于请求域 realm；跨域借调账号 6004 降级到账号域模型（如
	// cn 请求借调 global 号 → deepseek-v4.1-flash-sg）后临时改成账号域，后续选号/
	// realm 校验都按它过滤，避免拿 global 的 -sg 去选 cn 账号（cn 上游没这个模型）。
	// 回原模型 / 请求结束即复位（见 setOutboundModel(bareModel) 调用点）。
	routeRealm := realm
	// 当前选中账号的域（空 = 尚未选号或选号失败）。fallbackTo 用它判定是否借调、
	// 改查账号域前缀键；每轮选号前清零，选中后写入 acct.Realm()。
	activeAcctRealm := ""
	// poolQuotaPair：deepseek-v4.1-flash → deepseek-v4-flash 这一对额外要求「本域账号
	// 全部处于该模型的 6004 冷却中」才降级（issue #306）。v4.1 的免费窗口是按账号 24h
	// 各算各的，一个号用完不等于全池用完——只为它降级会把别的号还留着的额度作废。
	// 只认这一对、不推广：其它链的 6004 立刻降级是既有文档行为，动它等于改所有部署的路由。
	poolQuotaPair := func(to string) bool {
		// 跨域借调不套本域全冷却门控（借调号 6004 应立即在账号域切付费线，见 6004 分支）；
		// 且该对只属于 cn 同域语义：global 的付费变体是 -sg，不是 v4-flash。
		if realm != "cn" || (activeAcctRealm != "" && activeAcctRealm != realm) {
			return false
		}
		return curModel == "deepseek-v4.1-flash" && to == "deepseek-v4-flash"
	}
	// fallbackTried 按账号记录本请求**已试过的降级目标**，防 A→B→A 循环。
	// 不能全局一张表：A 在 M 上 6004 后把 T1/T2 都试过，B 在 M 上再 6004 时
	// 如果共用这张表，B 会跳过全部备用模型。key 为空串表示“还没选中账号”的
	// 预检查/无号 fallback 路径。
	fallbackTried := map[string]map[string]bool{}
	fallbackTriedFor := func(uid string) map[string]bool {
		m := fallbackTried[uid]
		if m == nil {
			m = map[string]bool{}
			fallbackTried[uid] = m
		}
		return m
	}
	// activeFallbackTried 指向“当前正在尝试的账号”的去重表：选中账号后切到该
	// 账号的表；还没选号（本地预检查）或暂时选不到号时沿用上一张表。这样既不会
	// 让 A 试过的备用模型挡住 B，也不会在 6004 多级降级里 A→B→A 打转。
	activeFallbackTried := fallbackTriedFor("")
	// fallbackTo 返回**原请求模型** bareModel 的等价模型（未配置 / 已试过 / 自指 → 空）。
	// 链必须锚在 bareModel，而不是 curModel：多级降级后 curModel 已经是链上的目标，
	// 再拿它查链会查不到（目标模型通常没有自己的链），于是“先换模型”走完一级就原地
	// 打转。原模型 M 的链是整轮唯一的降级路线；activeFallbackTried 负责防环。
	fallbackTo := func() string {
		// on_hit=hold 的语义是“全满直接 429，不使用备用模型”。这份策略必须同时约束
		// 上游 6004 的链，否则面板把备用模型置灰、后端却仍会偷偷改道，形成隐藏行为。
		if tr := h.cfg.ModelLimits; tr != nil {
			if row, ok := tr.RowOf(realm, bareModel); ok && row.OnHit == ratelimit.OnHitHold {
				return ""
			}
		}
		tried := activeFallbackTried
		// 当前模型也算“已经走过”：B 第一次在 m2 上 6004 时，B 的去重表是空的，
		// 链的第一项正好是 m2；只有把 m2 放进查询用的临时表，NextChainTarget
		// 才会继续返回 m3，而不是被 to == curModel 判空后误以为链已走完。
		chainTried := tried
		if !chainTried[curModel] {
			chainTried = make(map[string]bool, len(tried)+1)
			for k := range tried {
				chainTried[k] = true
			}
			chainTried[curModel] = true
		}
		// 一、模型限流映射的策略链优先：它是运维在面板上对「这个模型额度用尽后该去哪」的
		// 显式声明，比全局 model_fallback 表更精确（可带域前缀、可写倍率备注）。
		// 白/黑名单过滤不因来源而放松 —— 链上指到禁用模型就当该环不成立，继续走老表，
		// 而不是把用户硬送到一个不许用的模型上。
		// 借调账号（当前选中账号域 != 请求域）：降级链与目标校验都按账号域口径，
		// 同域 / 无账号（预检查、选不到号）保持请求域不变。
		acctRealm := activeAcctRealm
		effRealm := realm
		if acctRealm != "" && acctRealm != realm {
			effRealm = acctRealm
		}
		if tr := h.cfg.ModelLimits; tr != nil {
			if to := tr.NextChainTarget(effRealm, bareModel, chainTried); to != "" && to != curModel &&
				h.allowedModel(effRealm, to) && !h.hiddenModel(effRealm, to) {
				return to
			}
		}
		// 二、退回 pool.model_fallback 表（老机制，语义不变）。
		if h.cfg.ModelFallback == nil {
			return ""
		}
		m := h.cfg.ModelFallback()
		if m == nil {
			return ""
		}
		// 键查找：同域 / 无账号沿用旧顺序（请求域前缀键 → 裸名键）；跨域借调只认
		// 账号域前缀键，刻意不回落裸名键（裸名键是请求域语义，cn 配的
		// deepseek-v4-flash 在 global 上游不存在——宁可不降级，也不能把错模型发到
		// 别域上游）。查找细节见 fallbackLookup（纯函数，便于单测）。
		// 配置端原样透传不做归一化（与 models.aliases 不同），带前缀的键必须由查找端
		// 解析（2026-10-25 实案：config.json 写 {"global:deepseek-v4.1-flash": "..."}）。
		// 老表是逐级映射（M→T1→T2），从**当前出站模型**查才能走完多级；
		// 策略链则锚在 bareModel（见上）。两者语义不同，不能共用一个 key。
		to, _ := fallbackLookup(m, realm, acctRealm, curModel)
		if to == "" || to == curModel || tried[to] || !h.allowedModel(effRealm, to) || h.hiddenModel(effRealm, to) {
			return ""
		}
		return to
	}
	// setOutboundModel 只切本轮模型并重写出站 body，不记「已试过」。
	// 先换模型走到链尾时要回到原模型再换号；那一步不是一次 fallback，不能写
	// fallbackTried（否则原模型会被当成已试过的目标）。
	setOutboundModel := func(to string) bool {
		if to == "" || to == curModel {
			return false
		}
		curModel = to
		// 出站 body 重写：上游必须收到等价模型名。与上方 models.aliases 同一手法
		// （解析 → 改顶层 model → 重序列化），保持单一路径、避免两套改写逻辑漂移。
		// 解析失败时不动 body —— 那说明请求体本就不是合法 JSON，后续会按原样失败。
		var obj map[string]any
		if json.Unmarshal(body, &obj) == nil {
			obj["model"] = to
			if nb, merr := json.Marshal(obj); merr == nil {
				body = nb
			}
		}
		return true
	}
	// applyFallback 把本轮模型切到等价模型，并记下「这个账号已经试过这个目标」。
	// 只改 curModel —— bareModel 保持原模型（日志里的「原模型 -> 等价模型」、提示语、
	// 路由显示都用它）；记账与冷却都跟着 curModel，见上。
	applyFallback := func(to string) bool {
		if to == "" {
			return false
		}
		activeFallbackTried[to] = true
		// 这里不打日志：三个调用点的措辞不一样（6004 冷却、无号可接、本地配额降级），
		// 各自打自己的那行，免得这里写死一种原因把别的场景说错。
		return setOutboundModel(to)
	}
	modelRate := ""
	if h.cfg.Upstream != nil {
		modelRate = h.cfg.Upstream.ModelRate(realm, bareModel)
	}

	// 请求级统计：出口即打一行表格日志（任何路径都会走到）。
	// routeModel：映射请求显示真实路由名（别名 INFO 行已记录 客户端名 -> 真实名，
	// 两行合看即全链路；流水行与账本/上游口径一致，运维排查不用做心算翻译）。
	st := newChatStat(time.Now(), routeModel, peek.Stream, h.budget)
	// 等上游首帧期间向客户端补 SSE 注释帧（见 upstream/headkeepalive.go）：大上下文 TTFB
	// 可达 3~6 秒，而 StreamHint 首帧否决窗口内一个字节都不写，客户端会把它当
	// 「连接僵死」自行放弃（线上实测四次零内容中断全落在 3.46~4.09s）。
	// 心跳只在本账号上游已回 200 之后由 StreamHint 写（不能在选号之前起：一写就提交了
	// 200，之后的 429/503/400 与 Retry-After、X-Wb-Account 全部失效）。这里只套一层
	// 提交记录：心跳提交 200 后若首帧否决、换号又全部失败，末端错误由 writeOpenAIError*
	// 的「已提交」分支降级成协议内 error 帧。
	if h.cfg.HeadKeepalive > 0 && peek.Stream {
		w = &sseCommitWriter{ResponseWriter: w}
	}
	if tr := requestTraceFrom(r); tr != nil {
		tr.stat = st
		// 来源在 ServeHTTP 入口采集（此时才知道开关与请求头），此处转交给统计对象，
		// 让 stdout 流水行与归档事件共用同一份来源值，两处不会漂移。
		st.clientIP, st.userAgent = tr.clientIP, tr.userAgent
		// request_id 也要同步：此前只有 images 路径设过，chat 行因此永远缺
		// `rid= | out= | try= | credit= ` 这一段 —— 上游末帧 usage.credit（本次真实
		// 扣费）与付费/免费判断在流水里完全看不到，只能翻归档对 rid。
		st.requestID = tr.id
	}
	defer st.done()

	// models.allowed 白名单（issue #68）：别名映射之后、黑名单检查之前——
	// 别名解析出的真实目标同样受检，不能绕过白名单（与 hidden 同一条不变量）。
	// 白名单外一律 400 拒绝，不打上游、不占选号；文案不区分「不存在」与
	// 「未在白名单」，避免枚举探测。
	if !h.allowedModel(realm, bareModel) {
		writeOpenAIErrorHint(w, http.StatusBadRequest, "model_unavailable",
			"model is not in the gateway allowlist, try another model", "")
		st.status = http.StatusBadRequest
		st.outcome = reqlog.OutcomeHTTPError
		return
	}

	// models.hidden 黑名单：点名调用直接拒绝，不打上游、不占选号。
	// 与 /v1/models 的列表过滤对称（只藏列表不够，知道名字仍可硬调）。
	if h.hiddenModel(realm, bareModel) {
		writeOpenAIErrorHint(w, http.StatusBadRequest, "model_unavailable",
			"model is hidden by gateway configuration, try another model", "")
		st.status = http.StatusBadRequest
		st.outcome = reqlog.OutcomeHTTPError
		return
	}

	// 11140 风控连坐暂停（restrict.go）：本域同一窗口里已经有多个账号被上游判「异常行为」，
	// 说明这轮扫荡是冲设备/出口来的。此时再拿账号去试只会扩大损失，直接快速失败。
	if d := h.restrict.remaining(realm); d > 0 {
		secs := int(d.Seconds() + 0.999)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeOpenAIErrorHint(w, http.StatusServiceUnavailable, "account_restricted_hold",
			fmt.Sprintf("upstream restricted several accounts recently (403 / code 11140); dispatch paused for %ds to avoid further bans — do not rotate accounts or retry in a loop", secs),
			"wait for the restriction hold to expire or appeal to WorkBuddy; rotating accounts during a restriction wave gets more of them banned")
		st.status = http.StatusServiceUnavailable
		st.outcome = reqlog.OutcomeHTTPError
		return
	}

	// 模型限流映射的本地强制（model limits）：在选号之前按 (域, 模型) 的配额判一次，该拦就拦、
	// 该降就降。为什么不等到撞上游再靠 6004 兜底：本地已经知道超额时还发出去，白烧一次
	// 上游调用，还可能把账号推进冷却，反而更慢更贵。
	// tracker 为 nil（未装配）时整段跳过 —— 未启用该功能时行为逐字节不变。
	if tr := h.cfg.ModelLimits; tr != nil {
		if d := tr.Decide(realm, curModel); d.Action != "" {
			if row, ok := tr.RowOf(realm, curModel); ok {
				source := ratelimit.LimitSourceLocalHold
				switch d.Kind {
				case "tokens":
					source = ratelimit.LimitSourceLocalQuota
				case "pool_credit":
					source = ratelimit.LimitSourcePoolCredit
				}
				resetAt, _ := time.Parse(time.RFC3339, row.QuotaResetAt)
				tr.RecordLimitEvent(ratelimit.LimitEvent{
					At: time.Now(), Realm: realm, Model: curModel, Source: source,
					Scope:  ratelimit.LimitEventScopePool,
					Tokens: row.Pool.UsedTokens, Credits: row.Pool.UsedCredits,
					Requests: row.Usage.Requests, ResetAt: resetAt, Reason: d.Reason,
				})
			}
			switch d.Action {
			case ratelimit.ActionHold:
				msg := fmt.Sprintf("model %s hit its token/credit quota on realm %s", curModel, realm)
				if d.Reason != "" {
					msg = fmt.Sprintf("model %s hit its token/credit quota on realm %s: %s", curModel, realm, d.Reason)
				}
				// Retry-After：给客户端一个「最早什么时候有额度滚出窗口」的提示（近似值，
				// 口径见 internal/ratelimit/README.md）。不给重试时刻的 429 会让客户端按指数退避
				// 空转，不如直接告诉它窗口什么时候翻篇。
				if d.RetryAfterSec > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSec))
				}
				writeOpenAIErrorHint(w, http.StatusTooManyRequests, "model_limit_hold", msg,
					"this is a local quota policy, not an upstream rate limit: retrying the same model keeps failing until the window rolls over; pick another model or ask the operator to raise the quota")
				st.status = http.StatusTooManyRequests
				st.outcome = reqlog.OutcomeHTTPError
				return
			case ratelimit.ActionDegrade:
				// 降级目标仍要过白/黑名单：策略链是运维建议，禁用的是运维决定，后者更硬。
				//
				// 允许再降一级：配额是**按模型各算的**，目标模型自己也可能已经吃紧。
				// 不复查就往下走，等于「明知道目标也会超额还照样发出去」，本地限流就成了
				// 摆设。每换一次模型都重新判一次，最多降 modelLimitDegradeHops 级；
				// fallbackTried 保证不会在 A→B→A 之间打转。此处还没选中账号，用空 UID
				// 的预检查去重表。
				//
				// 这里**不**套 6004 的「全池额度冷却」门控：这条链是运维在面板上写下的
				// 显式意图（本地配额吃紧就换模型），跟上游有没有 6004 无关；套上去会让
				// 「本地配额超了但还没人撞过 6004」的部署彻底不降级，等于把这条链关掉。
				for hop := 0; hop < modelLimitDegradeHops; hop++ {
					if d.Target == "" || activeFallbackTried[d.Target] ||
						!h.allowedModel(realm, d.Target) || h.hiddenModel(realm, d.Target) {
						break
					}
					log.Printf("model limit degrade: %s -> %s (realm %s): %s", curModel, d.Target, realm, d.Reason)
					applyFallback(d.Target)
					// 记下本轮实际用的模型：请求日志/归档要看到降级后的模型，
					// 否则日志里会写着原模型，排查时对不上。
					st.modelEff = curModel
					d = tr.Decide(realm, curModel)
					if d.Action != ratelimit.ActionDegrade {
						break
					}
				}
			}
		}
	}

	tried := map[string]map[string]bool{}
	triedFor := func(model string) map[string]bool {
		m := tried[model]
		if m == nil {
			m = map[string]bool{}
			tried[model] = m
		}
		return m
	}
	var lastErr error
	// modelBlock 记录本次是否因「模型级冷却」而选不到号（下方 acct==nil 分支填充）。
	// 默认零值 Blocked=false = 按既有的"没有可用账号"口径报错。
	var modelBlock pool.ModelBlockStatus
	// noPick 选号失败的成因拆解（issue #276）：15 个号有余额却只看到 no_healthy_account
	// 时，得能从响应本身看出是谁挡的（保留积分/保底/在途/冷却/已试过）。
	var noPick pool.NoPick
	// noPickFailed 本请求是否在选号处失败过。日志等错误码定稿后再打：规则全量拒绝
	// 走的是 400 model_not_allowed，不是 503（issue #304）。
	noPickFailed := false
	// busyWaited 本次请求是否已经为「模型繁忙」等过一轮（issue #46，见 acct==nil 分支）。
	busyWaited := false
	// queueWaited 本次请求是否已经为 6020/6021 渠道排队等过一轮（见 ErrUpstreamBusy 分支）。
	queueWaited := false
	// slotWaited 本次请求是否已经为「号都在途占满」等过一轮名额（issue #117）。
	slotWaited := false
	// paramInvalidRetried 本次请求是否已为 11133（模型供应商拒绝参数）同号重试过一次。
	// 11133 的既定口径是请求级 fail-fast（同 body 换号也拒），但线上实测它也会偶发：
	// 2026-12-18 postlook-client 会话 13:46:17 被 11133 拒，19s 后下一轮（236K 前缀与
	// 3 张图完全相同）就成功了，且上游拒前已烧 7.4s（不像参数校验的秒拒）。故给一次
	// 同号重试（保住账号级前缀缓存，不换号不罚号、不占 MaxRotate 槽位），仍 11133
	// 才按原样 400 透传。
	paramInvalidRetried := false
	// afterToolsApplied 本次请求是否已做过 11153 修复（工具结果与尾部 user 之间
	// 插空 assistant，见 upstream/aftertools.go）。只做一次：形态修过仍被拒就是
	// 同一形态的确定性拒绝，重复插只会改坏历史。
	afterToolsApplied := false
	// paramInvalidRetryUID 非空 = 下一轮要钉死用这个账号重试（11133 偶发重试：同号才能
	// 保住账号级前缀缓存，换号就是几十万 token 的全量 miss）。
	paramInvalidRetryUID := ""

	// 会话粘性：从请求体提取会话键并解析绑定号（找不到/无效则 stickyUID 为空，走普通轮换）。
	// ExtractKey 与粘性开关解耦（issue #35 侧）：关闭粘性时会话头族的聚合主键仍按
	// 会话级（RequestIDForKey(sessKey)），不悄悄退化成轮级——提取本身与粘性无关。
	sessKey := session.ExtractKeyWithHeader(body, r.Header.Get(session.SessionHeader))
	// 缓存槽会话段：sessKey 优先；sessKey 为空（典型是只发 user_id 的客户端，见
	// session.ExtractKey 的 anti-monopoly 闸）时用内容派生键——否则这些客户端的
	// prompt_cache_key 退化成每账号一个常量槽，同账号上多段对话互相覆盖前缀缓存
	// （issue #5：glm-5.3 大上下文周期性命中率掉到 0.2%）。
	cacheKeyID := sessKey
	if cacheKeyID == "" {
		cacheKeyID = session.DeriveCacheKey(body)
	}
	// 账号粘性也认这个派生键：上游前缀缓存按账号隔离（cache_key 里掺 uid），
	// 账号一换就是全量 miss。只发 user_id 的客户端（ExtractKey 的 anti-monopoly
	// 闸返回空）此前每轮都被轮换到新号——实测同一份 3.6k body 连发两次，落两个
	// 不同账号、miss 3634/3634；带 conversation_id 或什么都不带时第二轮命中
	// 3456/3634（95%）。派生键是 system+首条 user 的内容哈希，天然是**对话级**
	// 而非用户级：同一用户的并行对话首条 user 不同 → 键不同 → 照旧分散，原契约
	// 想避免的「一个 user 全钉在同一号」不会发生；相对的是每条 8k 前缀从 0.02
	// credit 涨到 0.34（cache_key.go 实测，17×）。
	bindKey := sessKey
	if bindKey == "" {
		bindKey = cacheKeyID
	}
	// 超长请求不参与粘性绑定：超长 body 在长连接上更易断连，钉死同号会让重试重演
	// 失败（session.TooLongForStick 的注释里有取舍说明）。默认关闭（0 = 不限）。
	// 注意只跳过「粘性」，sessKey/bindKey 本身照常算出——请求头族的聚合键与
	// prompt_cache_key 仍需要会话身份。
	stickAllowed := !session.TooLongForStick(body, h.cfg.StickyMaxMessages)
	// stickyModel 粘性分配用的模型名：裸名域偏好选出 global 时必须带上前缀——
	// 粘性闭包（realmAwareAvailableForModel）按模型名前缀分池，裸名会被解析成 cn
	// 而从 CN 集合里分配，和实际出站域不符，每个请求都会「解绑 → 重绑」空转。
	stickyModel := routeModel
	if realm == "global" && stickyModel == bareModel {
		stickyModel = "global:" + bareModel
	}
	stickyUID := ""
	// 省积分模式（session_sticky.saving_mode）：一号一会话独占 + 单值绑定。
	savingMode := h.cfg.Session != nil && h.cfg.Session.SavingEnabled()
	savingExclude := map[string]bool{}
	savingDeadline := time.Time{}
	if savingMode {
		savingDeadline = time.Now().Add(time.Duration(h.cfg.Session.SavingWaitSeconds()) * time.Second)
	}
	savingKeyTag := sessionKeyPrefix(bindKey)
	stickyBusy := false
	stickyModelFor := func(m string) string {
		if realm == "global" && !strings.Contains(m, ":") {
			return "global:" + m
		}
		return m
	}
	savingFloor := func() int64 {
		if h.cfg.Session == nil {
			return 0
		}
		return h.cfg.Session.SavingCreditFloor()
	}
	savingBusyReply := func() {
		occupied, earliest := 0, time.Duration(0)
		if h.cfg.Session != nil {
			occupied, earliest = h.cfg.Session.BusyInfo()
		}
		total := 0
		if h.cfg.Pool != nil {
			t, _, _, disabled, _, _ := h.cfg.Pool.CountsDetailedWithPaused()
			total = t - disabled
			if total < 0 {
				total = 0
			}
		}
		freeIn := ""
		if earliest > 0 {
			freeIn = "（最早约 " + savingDurationText(earliest) + " 后空闲）"
		}
		msg := fmt.Sprintf("省积分模式：%d/%d 个账号都在服务其它会话%s。可稍后重试，或在顶栏关闭省积分模式", occupied, total, freeIn)
		hint := fmt.Sprintf("saving mode: %d/%d accounts are serving other sessions; retry later or turn off saving mode in the panel top bar", occupied, total)
		retry := 30
		if earliest > 0 {
			secs := int((earliest + time.Second - 1) / time.Second)
			if secs < 1 {
				secs = 1
			}
			retry = secs
			if retry > 30 {
				retry = 30
			}
			if retry < 5 {
				retry = 5
			}
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		log.Printf("saving_busy: session=%s model=%s occupied=%d/%d earliest_free=%s", savingKeyTag, curModel, occupied, total, earliest.Round(time.Second))
		writeOpenAIErrorHint(w, http.StatusTooManyRequests, "saving_busy", msg, hint)
		st.status = http.StatusTooManyRequests
		st.outcome = reqlog.OutcomeHTTPError
	}
	// savingHardReason 判定硬不可用（结构性，需换号）：积分耗尽 / 免费额度标记 /
	// disabled / paused / 登录态失效 / realm 不符。返回空串 = 非硬不可用。
	savingHardReason := func(uid, model string) string {
		if !savingMode || uid == "" || h.cfg.Pool == nil {
			return ""
		}
		if h.cfg.Pool.SavingExhausted(uid, savingFloor()) {
			return "credit_exhausted"
		}
		if _, marked := h.cfg.Pool.FreeQuotaMarked(uid, model, time.Now()); marked {
			return "free_quota_marked"
		}
		stA, ok := h.cfg.Pool.Status(uid)
		if !ok {
			return "account_missing"
		}
		if stA.Disabled {
			return "disabled"
		}
		if stA.Paused {
			return "paused"
		}
		switch stA.AuthState {
		case "session_dead", "reauth", "restricted":
			return "auth_" + stA.AuthState
		}
		if routeRealm != "" && stA.Realm != "" && stA.Realm != routeRealm {
			return "realm_mismatch"
		}
		return ""
	}
	savingTemporaryStatus := func(stA pool.Status, model string) bool {
		if stA.Disabled || stA.Paused {
			return false
		}
		if stA.Cooling && stA.CoolKind == "soft_rate" {
			return true
		}
		if stA.InFlightMax > 0 && stA.InFlight >= stA.InFlightMax {
			return true
		}
		// 模型级 429/14003 软冷却（RateLimitedModels 台账）：临时不可用；免费额度用尽
		// 标记是硬不可用（前面 savingHardReason 已拦），不在这里当临时。
		for _, rl := range stA.RateLimitedModels {
			if rl.Model == model && !strings.HasPrefix(rl.Reason, "免费额度用尽") {
				return true
			}
		}
		return false
	}
	// waitSavingSticky 临时不可用（429 软冷却 / 在途占满）时等待原粘性号恢复；
	// 总等待受 savingDeadline（saving_wait_seconds）约束，硬不可用/超时立即返回 nil。
	waitSavingSticky := func(uid, model string) *auth.Auth {
		for {
			if a := h.cfg.Pool.PickByUIDForModel(uid, model); a != nil {
				return a
			}
			if r.Context().Err() != nil {
				return nil
			}
			if savingHardReason(uid, model) != "" {
				return nil
			}
			stA, ok := h.cfg.Pool.Status(uid)
			if !ok || !savingTemporaryStatus(stA, model) {
				return nil
			}
			if !time.Now().Before(savingDeadline) {
				return nil
			}
			d := 50 * time.Millisecond
			if rem := time.Until(savingDeadline); rem < d {
				d = rem
			}
			timer := time.NewTimer(d)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	}
	resolveSavingSticky := func(sm string) (ok bool, busy bool) {
		if h.cfg.Session == nil || bindKey == "" {
			return false, false
		}
		uid, ok, busy := h.cfg.Session.ResolveForModelCtxExcluding(r.Context(), bindKey, sm, savingExclude)
		if ok {
			stickyUID = uid
			return true, false
		}
		stickyUID = ""
		return false, busy
	}
	// reassignHardSticky 对当前 stickyUID 做硬不可用检查：命中则记日志、解绑并
	// 用排除集重新分配到空闲号；循环直到拿到非硬不可用号或 busy/无号。
	reassignHardSticky := func() bool {
		if !savingMode || stickyUID == "" || h.cfg.Session == nil || bindKey == "" {
			return false
		}
		for {
			reason := savingHardReason(stickyUID, curModel)
			if reason == "" {
				return false
			}
			uid := stickyUID
			log.Printf("saving: rebind exhausted sticky uid=%s session=%s reason=%s", uid, savingKeyTag, reason)
			savingExclude[uid] = true
			h.cfg.Session.Unbind(bindKey)
			stickyUID = ""
			ok, busy := resolveSavingSticky(stickyModelFor(curModel))
			if busy {
				return true
			}
			if !ok {
				return false
			}
		}
	}
	// 到期积分优先清仓（硬路由，窗口含今日及未来 N-1 天）：
	//   - bypass=true 且存在硬路由候选：所有请求（含已绑定会话）都绕过粘性；
	//   - bypass=false 且存在硬路由候选：只有**没有绑定记录的新会话**绕过粘性，
	//     旧会话继续走原绑定号（保护前缀缓存）；
	//   - 无硬路由候选：粘性正常解析/生效。
	// 请求成功仍照常 Bind（粘性跟随最终成功号）。
	hasExpiringFirst := h.cfg.Pool.HasExpiringFirstCandidate(curModel, realm)
	bypassExpiringSticky := hasExpiringFirst && h.cfg.Pool.ExpiringFirstBypassSticky()
	if stickAllowed && h.cfg.Session != nil && bindKey != "" && !bypassExpiringSticky {
		// 按模型解析：绑定号在**当前模型**被 6004 限额时视为不可用 → 重新分配，
		// 而不是钉在限额号上反复失败（"限额后换不动号"的正解）。
		// 用 routeModel 而非 peek.Model（issue #30）：映射后必须按真实模型的
		// 可用性口径判绑定，别名名不在任何账本里。
		// bypass=false + 硬路由存在：没有 binding 的新会话不在这里分配，留给 pickCost
		// 第一层硬路由选锁定的目标；已有 binding 的旧会话照常解析/保留粘性。
		if !hasExpiringFirst || h.cfg.Session.HasBindingForModel(bindKey, stickyModel) {
			if savingMode {
				ok, busy := resolveSavingSticky(stickyModel)
				if busy {
					savingBusyReply()
					return
				}
				_ = ok
			} else if uid, ok := h.cfg.Session.ResolveForModel(bindKey, stickyModel); ok {
				stickyUID = uid
			}
		}
	}
	// 降级换模型后按新模型重解析粘性（issue #407）：全池原模型 6004 时上面的
	// ResolveForModel 可用集合为空 → stickyUID 空，降级模型上每轮加权随机选号
	// （报告实测：同一会话降级后 423 个请求切号 278 次）。降级真正改掉 curModel
	// 的两个入口（tryPoolQuotaFallback / 无号降级分支）按新模型重解析：绑定号对
	// 降级模型仍可用 → 原地保号；不可用 → 重新分配并重绑，与「一开始就请求
	// 降级模型」的粘性语义一致。model-first 同账号重试路径刻意不调：那里的既定
	// 语义是 sticky 保持、不重绑。
	resolveSticky := func() {
		if !stickAllowed || h.cfg.Session == nil || bindKey == "" {
			return
		}
		stickyUID = ""
		stickyBusy = false
		// 降级换模型后按新模型判断硬路由候选：bypass=true 且有候选时仍走硬路由；
		// bypass=false 时只有没有 binding 的新会话留给硬路由，旧会话照常解析粘性（#407）。
		hasExpiring := h.cfg.Pool.HasExpiringFirstCandidate(curModel, realm)
		if hasExpiring && h.cfg.Pool.ExpiringFirstBypassSticky() {
			return
		}
		sm := stickyModelFor(curModel)
		if hasExpiring && !h.cfg.Session.HasBindingForModel(bindKey, sm) {
			return
		}
		if savingMode {
			_, busy := resolveSavingSticky(sm)
			stickyBusy = busy
			return
		}
		if uid, ok := h.cfg.Session.ResolveForModel(bindKey, sm); ok {
			stickyUID = uid
		}
	}
	// savingStickyEligible 当前模型/请求是否应按 saving 独占粘性选号（硬路由绕过等情形除外）。
	savingStickyEligible := func(model string) bool {
		if !savingMode || !stickAllowed || h.cfg.Session == nil || bindKey == "" || routeRealm != realm {
			return false
		}
		hasExpiring := h.cfg.Pool.HasExpiringFirstCandidate(model, realm)
		if hasExpiring && h.cfg.Pool.ExpiringFirstBypassSticky() {
			return false
		}
		if hasExpiring && !h.cfg.Session.HasBindingForModel(bindKey, stickyModelFor(model)) {
			return false
		}
		return true
	}
	// savingEnsureSticky 每轮选号前调用：saving 模式下保证 stickyUID 存在且非硬不可用
	// （空则按独占语义 ResolveForModelCtx 分配空闲号；硬不可用则解绑重分配）。
	savingEnsureSticky := func() bool {
		if !savingStickyEligible(curModel) {
			return false
		}
		if stickyUID == "" {
			ok, busy := resolveSavingSticky(stickyModelFor(curModel))
			if busy {
				return true
			}
			if !ok {
				return false
			}
		}
		return reassignHardSticky()
	}
	// 轮级聚合键：按 body 里最后一条 user 消息派生（同轮内所有上游调用同键，
	// 换 user 消息换键）。#170 起带会话键的客户端也统一走轮级（对齐官方桌面 CLI
	// 的 X-Conversation-Request-ID 轮级语义——TraceStartHook 每次 USER_PROMPT_SUBMIT
	// 清空重生成），故不再限 sessKey=="" 才计算；sessKey 由下方派生处以复合键方式
	// 入键（防不同会话同轮文本互撞）。
	// 必须在下方 prompt.Rewrite 之前取——改写会动 messages 内容，之后取会让键漂移。
	turnKey := session.TurnKey(body)

	// gateway_hint 判定所需的请求形态（image_url part）：在改写前取（与 turnKey
	// 同理）。11133「模型不支持图片」指向的前提。
	reqHasImage := imagePartIfPresent(body)

	// 在途租约：成功选中即占名额；函数出口（含成功 return 与 panic）统一释放。
	var heldUID string
	defer func() {
		if heldUID != "" {
			h.cfg.Pool.Release(heldUID)
		}
	}()
	releaseHeld := func() {
		if heldUID != "" {
			h.cfg.Pool.Release(heldUID)
			heldUID = ""
		}
	}
	// demoteSticky 把当前粘性号「降级」而不是删除：号只是此刻不可用（软冷却 /
	// 在途占满 / 该模型 6004 限额 / realm 不符），冷却结束后它仍握着这段会话的上游
	// 前缀缓存。直接 Unbind 会让下一轮哈希到一个从没见过这段前缀的号，整段 miss；
	// Demote 只把它后移，等它恢复就能原地复用缓存（session.Demote）。
	// 本请求内把 stickyUID 清空，避免本次轮转再撞同一个号。
	// 幂等：stickyUID 已空则空操作；不会误解绑其他轮的绑定。
	// unbindSticky 彻底解绑（结构性不可用：本地日配额到线 / 账号已不在池中）。
	unbindSticky := func() {
		if stickyUID != "" {
			h.cfg.Session.Unbind(bindKey)
			stickyUID = ""
		}
	}
	demoteSticky := func() {
		if stickyUID != "" {
			h.cfg.Session.Demote(bindKey, stickyUID)
			stickyUID = ""
		}
	}
	// fail 在轮转失败分支统一：释放租约 + 若失败号正是粘性号则按模式处置。
	// 省积分模式：硬不可用（耗尽/免费额度/禁用等）立即解绑换号；临时不可用
	// （429 软冷却/在途占满）且 saving_on_cooldown=wait 时保留绑定，下一轮选号
	// 等待重试原号（超时或 switch 策略才解绑换号）。非 saving 模式保持 Demote。
	fail := func(uid string) {
		releaseHeld()
		if stickyUID != "" && uid == stickyUID {
			if savingMode {
				if reason := savingHardReason(uid, curModel); reason != "" {
					savingExclude[uid] = true
					log.Printf("saving: unbind hard-failed sticky uid=%s session=%s reason=%s", uid, savingKeyTag, reason)
					demoteSticky()
				} else if h.cfg.Session == nil || h.cfg.Session.SavingOnCooldown() != "wait" {
					demoteSticky()
				}
				// on_cooldown=wait 且临时不可用：保留 stickyUID 绑定，等下一轮选号等待。
			} else {
				demoteSticky()
			}
		}
	}
	// failKeepBinding 供**请求级错误**（内容拦截 / prompt 超长 / 图片无效 / 参数错）使用：
	// 只释放租约，**不解绑会话**。
	//
	// 这些错误与账号无关（同一个 body 换任何号都会撞），账号仍然健康、它的前缀缓存也
	// 还热着；一旦解绑，下一轮就会被分配到另一个号上，十万~几十万 token 的前缀从头
	// 重算——用户看到的就是「报错一次之后缓存就一直不生效」，而且报错越密集（例如
	// 上游 content_blocked 成片出现时）越会连环换号，每一跳都是全量 miss。
	failKeepBinding := func(uid string) {
		releaseHeld()
	}
	// ttfb 首 token 等待（仅流式有观测；非流式传 0 = 无观测，速率不扣减）。
	// 显式入参而不是读 st.ttfb：后者在流式分支里是**调用之后**才赋值的，
	// 靠顺序传递会让将来重排代码时静默把速率算回旧的错口径（吸收上游 8b18ab8）。
	recordAttempt := func(uid string, delta pool.TokenUsageDelta, credit float64, hasCredit bool, started time.Time, ttfb time.Duration) {
		// 请求指标（PR #71）：每次尝试累加 retry 次数与 token 口径。
		st.attempts++
		if delta.HasPromptTokens {
			st.promptTokens = delta.PromptTokens
		}
		if delta.HasCompletionTokens {
			st.completionTokens = delta.CompletionTokens
		}
		if delta.HasTotalTokens {
			st.totalTokens = delta.TotalTokens
		} else if delta.HasPromptTokens || delta.HasCompletionTokens {
			st.totalTokens = st.promptTokens + st.completionTokens
		}
		// 归属口径 = **本轮实际出站的模型**（curModel），不是请求的原模型：
		// 6004 降级 / 本地限流降级会把本轮换成等价模型，而上游按「账号 × 模型」发配额，
		// 记到原模型上会让原模型虚高（限流页出现 941.9M / 600M 这类超额）、兜底模型虚低。
		delta.Model = attemptModel(curModel, bareModel, peek.Model)
		latency := time.Since(started)
		latencyMs := latency.Milliseconds()
		if latencyMs < 1 {
			latencyMs = 1
		}
		delta.HasLatencyMs = true
		delta.LatencyMs = latencyMs
		// 首帧等待（TTFT）：只有流式有观测（ttfb<=0 时不算样本，非流式无首帧）。
		// 与 tokensPerSecond 同一个 ttfb；>=1ms 避免观测到 0 被当成无样本。
		if ttfb > 0 {
			delta.HasTTFB = true
			delta.TTFBMs = ttfb.Milliseconds()
			if delta.TTFBMs < 1 {
				delta.TTFBMs = 1
			}
		}

		// HasCompletionTokens 是「本次有没有 token 观测」的独立判断，与速率怎么算
		// 无关，所以留在调用点；速率本身的边界（TTFB 缺失/超界）收在 tokensPerSecond。
		if delta.HasCompletionTokens {
			if tps, ok := tokensPerSecond(delta.CompletionTokens,
				time.Duration(latencyMs)*time.Millisecond, ttfb); ok {
				delta.HasTokensPerSecond = true
				delta.TokensPerSecond = tps
			}
		}
		h.cfg.Pool.RecordTokenUsage(uid, delta)
		// 延迟感知路由（20261127）：把流式首字节耗时喂给账号级 EWMA，供选号降权慢号。
		// ttfb<=0 时 NoteLatency 内部直接返回 —— 非流式天然没有首帧观测，
		// 其"TTFB"是全部生成耗时，量纲不同不能混进同一信号。
		h.cfg.Pool.NoteLatency(uid, ttfb.Milliseconds())

		if hasCredit && credit > 0 && h.cfg.Pool != nil {
			h.cfg.Pool.NoteCreditSpent(uid, credit)
		}
		// 用量时序记录。ok 以「上游是否给了 usage」判定：空 delta 意味着这次尝试
		// 没拿到任何 token 统计（传输错误 / >=400 / 解析失败），计为失败尝试。
		// 失败也计入请求数——否则重试放大在「用量」视图里看不见。
		if h.cfg.Usage != nil {
			realm := "cn"
			if a, ok := h.cfg.Pool.Status(uid); ok && a.Realm != "" {
				realm = a.Realm
			}
			// 倍率维度同样跟着本轮模型走：降级后实际模型倍率不同，沿用请求原模型的倍率
			// 会让 /panel/api/usage 的按倍率聚合与成本视图对不上真实出站模型。
			rate := modelRate
			if h.cfg.Upstream != nil && delta.Model != bareModel {
				rate = h.cfg.Upstream.ModelRate(realm, delta.Model)
			}
			h.cfg.Usage.Add(time.Now(), realm, uid, delta.Model, usage.Delta{
				PromptTokens:     delta.PromptTokens,
				HasPromptTokens:  delta.HasPromptTokens,
				CompletionTokens: delta.CompletionTokens,
				HasCompletion:    delta.HasCompletionTokens,
				TotalTokens:      delta.TotalTokens,
				HasTotal:         delta.HasTotalTokens,
				Credit:           credit,
				HasCredit:        hasCredit,
				ModelRate:        rate,
				LatencyMs:        delta.LatencyMs,
				HasLatency:       delta.HasLatencyMs,
				TokensPerSecond:  delta.TokensPerSecond,
				HasTPS:           delta.HasTokensPerSecond,
				TTFBMs:           delta.TTFBMs,
				HasTTFB:          delta.HasTTFB,
				CacheHitTokens:   delta.CacheHitTokens,
				CacheMissTokens:  delta.CacheMissTokens,
				HasCache:         delta.HasCacheTokens,
			}, delta.HasTotalTokens || delta.HasCompletionTokens || delta.HasPromptTokens)
		}
	}

	// 记忆 key 要整段解码 body，只在真用得上时才算：表空（绝大多数请求从没撞过墙）
	// 就免掉这次全量解析。key 必须落在改写前的原文上（改写后哈希对不上查表值）。
	origBody, rescueModel := body, curModel
	rescueKeyValue := ""
	rescueKeyOf := func() string {
		if rescueKeyValue == "" {
			rescueKeyValue = rescueKey(origBody, realm, rescueModel, h.cfg.PromptMode, h.cfg.PromptText)
		}
		return rescueKeyValue
	}
	var rescueSteps []int
	rescueStage, rescueAttempts := 0, 0
	rescueRemembered, rescueInvalidated := false, false
	if h.cfg.PromptMode == "custom" && h.cfg.PromptText != "" {
		body = prompt.Rewrite(body, h.cfg.PromptText)
	} else if h.cfg.PromptMode == "append" && h.cfg.PromptText != "" {
		body = prompt.Append(body, h.cfg.PromptText)
	}
	body = prompt.EnsureSystemFirst(body, h.cfg.PromptText)
	if !h.rescue.empty() {
		for _, step := range h.rescue.lookup(rescueKeyOf(), time.Now()) {
			if transformed, ok := applyRescueStep(body, step); ok {
				body = transformed
				rescueSteps = append(rescueSteps, step)
				rescueStage = step
			}
		}
	}
	if len(rescueSteps) > 0 {
		rescueAttempts = 1
		rescueRemembered = true
		log.Printf("content rescue: replaying confirmed stage=%d", rescueStage)
	}
	learnRescue := func() {
		if !rescueInvalidated && curModel == rescueModel && len(rescueSteps) > 0 {
			h.rescue.remember(rescueKeyOf(), rescueSteps, time.Now())
		}
	}
	rescueBlocked := func() bool {
		if rescueRemembered {
			h.rescue.forget(rescueKeyOf())
			rescueInvalidated = true
		}
		if rescueKeyOf() == "" || rescueAttempts >= 3 {
			return false
		}
		for rescueStage < 3 {
			rescueStage++
			if transformed, ok := applyRescueStep(body, rescueStage); ok {
				body = transformed
				rescueSteps = append(rescueSteps, rescueStage)
				rescueAttempts++
				log.Printf("content rescue: retry stage=%d attempt=%d", rescueStage, rescueAttempts)
				return true
			}
		}
		return false
	}

	// outbound model 名由 upstream.prepareBody 在同一次 JSON 解析里剥成裸名
	// （realm 前缀是网关侧路由协议，上游不认前缀）。这里不再提前做整段
	// parse+marshal，body 保留客户端原始模型名供日志/续写帧使用。

	// 会话头族（issue #35）：后台按 X-Conversation-Request-ID（对话轮级）聚合请求，
	// 官方客户端一次 user send 内所有 tool call/重试/换号复用同一个 ID。此处**轮转
	// 循环外**生成一次，循环内每次出站原样复用 → 换号/重试/降级全部同 ID，后台不再
	// 碎片化（此前网关一个都不发，上游按 HTTP 请求逐条记账，同一对话几十上百个
	// RequestID）。
	//   - conversationID：body 提取（透传客户端原值，缺省空串——不伪造）；
	//   - conversationRequestID：入站 X-Conversation-Request-ID 透传优先，否则按
	//     粘性 key 进程内稳定生成；粘性 key 也空时走轮级兜底（TurnKey/TurnRequestID），
	//     无 user 消息时退化成本请求级随机——轮转内捕获一次即共享；
	//   - messageID 在 ChatHeaders 内每条消息生成（消息级独立，无需外部可见）。
	// conversationID：body 提取（透传客户端原值，缺省空串——不伪造）；
	// CacheKeyID：网关派生的粘性会话键，仅用于 prompt_cache_key 的会话段（无
	// conversation_id 的客户端也能各占一个前缀缓存槽，不再全账号共用一个）。
	chatMeta := upstream.ChatMeta{
		ConversationID: session.ResolveConversationID(body),
		CacheKeyID:     cacheKeyID,
	}
	// 对话级积分归集（面板「一次对话花了多少」）：按「客户端声明 > 网关推测」
	// 的优先级选一个键。三个变量此时都已在作用域内（sessKey、cacheKeyID 都在
	// 轮转循环外算过——重试/换号/降级共享同一个键）。
	// sessKey 可能是客户端显式声明的会话键，也可能是 ExtractKey 的内容派生键；
	// 后者是网关推测，来源必须分开标，否则面板会把「同一句开场白」并出来的账
	// 当成客户端亲口说的一个对话。
	switch {
	case chatMeta.ConversationID != "":
		st.convKey, st.convSource = chatMeta.ConversationID, reqlog.ConversationSourceID
	case sessKey != "":
		st.convKey = sessKey
		st.convSource = reqlog.ConversationSourceKey
		if session.IsDerivedKey(sessKey) {
			st.convSource = reqlog.ConversationSourceDerived
		}
	case cacheKeyID != "":
		// 走到这里说明 sessKey 为空，cacheKeyID 来自 DeriveCacheKey（不设 user_id 闸）。
		st.convKey, st.convSource = cacheKeyID, reqlog.ConversationSourceDerived
	}
	if v := r.Header.Get("X-Conversation-Request-ID"); v != "" {
		chatMeta.ConversationRequestID = v
	} else if turnKey != "" && sessKey != "" {
		// 轮级复合键：sessKey 入键防跨会话同轮文本互撞（#170 统一轮级）。
		chatMeta.ConversationRequestID = session.TurnRequestID(sessKey + ":" + turnKey)
	} else if turnKey != "" {
		// 无会话键客户端：纯轮级键（既有兜底语义不变，存量会话键值零漂移）。
		chatMeta.ConversationRequestID = session.TurnRequestID(turnKey)
	} else if sessKey != "" {
		// 残留空态兜底（无 user 消息/无可签名内容）：会话级聚合，好于请求级随机。
		chatMeta.ConversationRequestID = session.RequestIDForKey(sessKey)
	} else {
		// 无会话键也无轮级键：请求级随机（轮转内捕获一次即共享）。
		chatMeta.ConversationRequestID = session.TurnRequestID("")
	}
	chatMeta.TraceID = r.Header.Get("X-Trace-ID")
	// X-Root-Request-ID：真机语义是「会话根请求 ID」（整会话复用），不是轮级聚合主键。
	// 网关的会话级稳定值就是 sessKey 派生的 ID —— 有粘性会话键时用它当根，
	// 否则留空（injectConversationHeaders 回落轮级值，头不丢）。
	if sessKey != "" {
		chatMeta.RootRequestID = session.RequestIDForKey("root:" + sessKey)
	}

	accountTries := 0
	accountBudgetSpent := false
	tryPoolQuotaFallback := func(to string) bool {
		if !poolQuotaPair(to) || !modelBlockAllQuota(h.cfg.Pool.ModelBlockedForRealm(curModel, realm)) {
			return false
		}
		log.Printf("model fallback: %s -> %s (all accounts model quota limited, realm=%s)", curModel, to, realm)
		applyFallback(to)
		st.modelEff = to
		routeRealm = realm
		clear(tried)
		resolveSticky()
		return true
	}
	for i := 0; i < h.cfg.MaxRotate; i++ {
		// 本轮选号前清空账号域，选中后（见下方 acct != nil）再写入；选不到号时
		// fallbackTo 必须按「无账号」口径走请求域 prefix→bare。
		activeAcctRealm = ""
		if stickyBusy {
			savingBusyReply()
			return
		}
		// 6004 处理顺序锚在原请求模型，不跟着降级后的 curModel 变：链上的目标模型
		// 通常没有自己的顺序配置，跟着 curModel 查会退回默认 account_first，把已经
		// 进入“先换模型”的请求半路改成“先换号”。整轮只认原模型 M 的策略。
		limitOrder := ratelimit.OrderAccountFirst
		var quotaExcluded map[string]bool
		// 先换号的换号预算：0 配置语义 = 当前模型可路由账号数，不额外封顶。
		// 未装配限流 tracker 时退回旧的 MaxRotate 预算。
		accountBudget := h.cfg.MaxRotate
		if tr := h.cfg.ModelLimits; tr != nil {
			// LimitOrder 仍锚在请求域 + 原模型 M（整轮策略不随降级变）；按当前模型的
			// 配额/可路由账号数跟着 routeRealm（借调降级后是账号域）。
			limitOrder = tr.LimitOrder(realm, bareModel)
			quotaExcluded = tr.ExcludedAccounts(routeRealm, curModel)
			if n := tr.RoutableAccounts(routeRealm, curModel); n > 0 {
				accountBudget = n
			}
		}
		if accountBudget <= 0 {
			accountBudget = 1
		}
		if savingMode && !accountBudgetSpent {
			if savingEnsureSticky() {
				savingBusyReply()
				return
			}
		}
		// 选号：粘性号优先（PickByUIDForModel 已校验该模型可用性 + 在途未满），否则普通轮换。
		// 先换号预算用完时 accountBudgetSpent=true：下一轮不再选新号，只走
		// acct==nil 的 fallback/429 出口。这保证「最后一个号 6004」也能进入备用模型，
		// 不会因为 for i < MaxRotate 的条件先退出循环。
		var acct *auth.Auth
		if paramInvalidRetryUID != "" {
			// 11133 偶发重试：钉死同号（不走 sticky / tried 路径）。该号若已不可用
			// （冷却 / 在途占满 / 模型限额）→ PickByUIDForModel 返回 nil，下面照常回落常规选号。
			acct = h.cfg.Pool.PickByUIDForModel(paramInvalidRetryUID, curModel)
			paramInvalidRetryUID = ""
			if acct != nil && routeRealm != "" && acct.Realm() != routeRealm {
				acct = nil
			}
		} else if !accountBudgetSpent && stickyUID != "" && routeRealm == realm {
			// 跨域借调降级后 routeRealm 切到账号域时跳过粘性解析：粘性键属于请求域语义，
			// 此时拿 cn 粘性号去做 realm 校验会误 demote 它、破坏下一次请求的暖号绑定。
			// 本请求内跳过即可，回原模型 / 下一请求自然恢复。
			// 本地配额是选号前判据：粘性号到线也必须让路，不能因为「粘性」绕过。
			// ★这里用 Unbind 而不是 Demote：配额是按天（到 reset 才恢复）的结构性不可用，
			// 到 reset 时前缀缓存早已过期，「保留暖号」收益接近零，却会长期占掉
			// HistoryDepth 的一个槽位（codex review）。Demote 只留给 429 软冷却 / 在途
			// 占满 / 6004 模型限额这类短时状态。
			if quotaExcluded[stickyUID] {
				if savingMode {
					savingExclude[stickyUID] = true
				}
				unbindSticky()
			} else {
				acct = h.cfg.Pool.PickByUIDForModel(stickyUID, curModel)
				if acct == nil && savingMode && h.cfg.Session != nil && h.cfg.Session.SavingOnCooldown() == "wait" {
					// 临时不可用（429 软冷却 / 在途占满）：先等待重试原粘性号（受 savingDeadline 约束）。
					acct = waitSavingSticky(stickyUID, curModel)
				}
			}
			if !accountBudgetSpent && (acct == nil || (routeRealm != "" && acct.Realm() != routeRealm)) {
				if savingMode {
					// 硬不可用或等待超时/switch：解绑并让下一轮按独占语义重新分配空闲号
					// （不能落回普通 pick，否则会忽略一号一会话独占）。
					if stickyUID != "" {
						if savingHardReason(stickyUID, curModel) != "" {
							savingExclude[stickyUID] = true
						}
					}
					demoteSticky()
					acct = nil
					i--
					continue
				}
				// 粘性号在当前模型不可用（冷却/占满/该模型被 6004 限额）或 realm 不符 → 解绑，
				// 本次回落普通轮换。
				demoteSticky()
				acct = nil
			}
		}
		if acct == nil && !accountBudgetSpent && !savingStickyEligible(curModel) {
			// 模型感知 + realm 感知选号：模型非空时启用 6004 模型级冷却豁免
			// （healthyForModel），realm 谓词过滤跨域账号。
			//
			// 本地配额到线的账号在**选号前**排除：不先选中再 429，因此不消耗
			// MaxRotate/换号预算；全满时 pick 返回 nil，走 fallback/429。
			pickSkip := triedFor(curModel)
			if len(quotaExcluded) > 0 {
				pickSkip = make(map[string]bool, len(pickSkip)+len(quotaExcluded))
				for uid := range triedFor(curModel) {
					pickSkip[uid] = true
				}
				for uid := range quotaExcluded {
					pickSkip[uid] = true
				}
			}
			// 选号域跟着 routeRealm：借调降级到账号域模型后只挑账号域账号（-sg 是
			// global 专属，拿它去选 cn 账号必错）。
			acct = h.cfg.Pool.PickExcludingForRealm(pickSkip, curModel, routeRealm)
		}
		if acct != nil {
			// 去重表跟着当前账号走：A 试过的降级目标不能挡住 B；同一账号内
			// A→B→A 仍会被这张表拦住。
			activeFallbackTried = fallbackTriedFor(acct.UID)
			// 账号域供 fallbackTo 判定借调（acct.Realm() != realm 时降级查账号域前缀键）。
			activeAcctRealm = acct.Realm()
		}
		if acct == nil {
			// 借调降级链走完（账号域的 -sg 也失败/无号可接）：回到原请求模型 + 请求域，
			// 继续按原语义挑请求域账号；不留在账号域模型上把请求拖成 503。
			if routeRealm != realm && curModel != bareModel {
				from := curModel
				if setOutboundModel(bareModel) {
					routeRealm = realm
					st.modelEff = bareModel
					log.Printf("model fallback: %s -> %s (borrowed chain exhausted, back to request realm %s)", from, bareModel, realm)
					accountTries = 0
					accountBudgetSpent = false
					i--
					continue
				}
			}
			// ⭐ 模型降级兜底（20261021 补的真实缺口）：全池该模型都处于 6004 冷却时，
			// PickExcludingForRealm 直接返回 nil —— 若只在上游返回 6004 后降级，这里会
			// **先报 503、根本走不到降级**，恰好在最需要降级的场景（全池被限流）失效。
			// 故在「选不到号」时也尝试换模型：锁定等值模型后重新进入下一轮选号。
			if to := fallbackTo(); tryPoolQuotaFallback(to) {
				i--
				continue
			} else if to != "" && !poolQuotaPair(to) {
				log.Printf("model fallback: %s -> %s (no account for model, 6004 blocked)", curModel, to)
				if applyFallback(to) {
					st.modelEff = to
					routeRealm = realm
					resolveSticky()
					// 新模型有自己的一张 tried 表；原模型上试过的账号不会带过去。
					accountTries = 0
					accountBudgetSpent = false
					i-- // fallback 不消耗 MaxRotate：下一轮要能真正选到新模型
					continue
				}
			}
			// “先换模型”走到链尾仍选不到号：回到原请求模型 M，换下一个账号继续。
			// 不能在这里直接按链尾模型的本地配额报 429 —— A 在 M 上 6004 只说明
			// A 的 M 额度满了，B 的 M 额度大概率还在，停在低配模型上会白浪费 B 的
			// 主力模型额度。M 的 tried 表保留，链尾模型上试过的号不会污染 M。
			if limitOrder == ratelimit.OrderModelFirst && curModel != bareModel {
				if setOutboundModel(bareModel) {
					log.Printf("model-first chain exhausted: %s -> %s, continue account rotation", curModel, bareModel)
					st.modelEff = bareModel
					routeRealm = realm
					// M 自己的 tried 表仍保留：M 上已 6004 的号不会重试；
					// 链尾模型上试过的号也不会污染 M。
					accountTries = 0
					accountBudgetSpent = false
					i-- // fallback 不消耗 MaxRotate：下一轮要能真正选到新模型
					continue
				}
			}
			// 本地 token 配额全满且没有备用链：429，不落到下面的 503
			// no_healthy_account（那是「账号不可用」，客户端会按服务端故障重试）。
			if tr := h.cfg.ModelLimits; tr != nil && tr.LocalQuotaExhausted(realm, curModel) {
				row, _ := tr.RowOf(realm, curModel)
				resetAt, _ := time.Parse(time.RFC3339, row.QuotaResetAt)
				tr.RecordLimitEvent(ratelimit.LimitEvent{
					At: time.Now(), Realm: realm, Model: curModel, Source: ratelimit.LimitSourceLocalQuota,
					Scope:  ratelimit.LimitEventScopePool,
					Tokens: row.Pool.UsedTokens, Credits: row.Pool.UsedCredits,
					Requests: row.Usage.Requests, ResetAt: resetAt,
					Reason: "all accounts reached the local token quota",
				})
				if row.RetryAfterSec > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(row.RetryAfterSec))
				}
				msg := fmt.Sprintf("all accounts reached the local token quota for model %s on realm %s", curModel, realm)
				writeOpenAIErrorHint(w, http.StatusTooManyRequests, "local_quota_exhausted", msg,
					"this is a local quota policy, not an upstream failure: retry after the window rolls over, raise the quota, or configure a fallback chain")
				st.status = http.StatusTooManyRequests
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// on_hit=hold 表示“没有备用模型，全满直接 429”。上面的 token 本地配额只覆盖
			// 一种全满；全部账号被 6004/其他上游限流挡住时也要给 429，而不是 503。
			if tr := h.cfg.ModelLimits; tr != nil {
				if row, ok := tr.RowOf(realm, curModel); ok && row.OnHit == ratelimit.OnHitHold {
					blk := h.cfg.Pool.ModelBlockedForRealm(curModel, realm)
					if row.LimitState == "locked" || blk.Blocked {
						retry := row.RetryAfterSec
						if retry <= 0 && !blk.Until.IsZero() {
							if sec := int(time.Until(blk.Until).Seconds()); sec > 0 {
								retry = sec
							}
						}
						if retry > 0 {
							w.Header().Set("Retry-After", strconv.Itoa(retry))
						}
						msg := fmt.Sprintf("all accounts are unavailable for model %s on realm %s", curModel, realm)
						writeOpenAIErrorHint(w, http.StatusTooManyRequests, "all_accounts_unavailable", msg,
							"all accounts are locally exhausted or cooling down; retry after the earliest recovery, raise quotas, or choose a fallback model")
						st.status = http.StatusTooManyRequests
						st.outcome = reqlog.OutcomeHTTPError
						return
					}
				}
			}
			// issue #46：全池该模型只是被 14003「模型繁忙」的短冷却挡住时，先等它的
			// 最早解封（上限 busyWaitCap）再试，而不是把几秒的抖动直接变成客户端
			// 可见的断流。实测上游繁忙是间歇的（同一分钟内既有 14003 也有成功），
			// 而三个号的冷却叠在一起会把间歇放大成整段黑障。
			// 只等一次、不占在途名额；超过上限（冷却已被连续命中拉长）仍按 503 报。
			if !busyWaited {
				if blk := h.cfg.Pool.ModelBlockedForRealm(curModel, realm); blk.Blocked {
					if d := busyWaitFor(blk, time.Now(), busyWaitCap); d > 0 {
						w := waitPast(d)
						log.Printf("busy-wait: model=%s realm=%q %d account(s) busy, waiting %s then retry once (issue #46)", bareModel, realm, blk.Count, w.Round(time.Millisecond))
						if !sleepCtx(r.Context(), w) {
							break // 客户端已断连：不必再等
						}
						busyWaited = true
						modelBlock = blk
						i-- // 等待不算一次换号：槽位留给真正的尝试
						continue
					}
				}
			}
			// issue #117：全池该模型没号，但原因不是冷却而是**在途占满**时，等一个
			// 名额再试一次。此前直接 503「all accounts are temporarily unavailable」，
			// 而真实情况是并发把剩下的号打满了 max_in_flight：两号池里一号撞 6004 锁
			// 模型后只剩 3 个名额，第 4 个并发请求必然 503，其实几十毫秒后就有名额。
			// 只等一次、不占在途名额；上限 busyWaitCap（与 14003 同一预算）。
			// 放在 14003 busy-wait 之后：那是有解封时刻的确定性等待，优先级更高。
			if !slotWaited && h.cfg.Pool.SlotWaitForRealm(curModel, realm) {
				slotWaited = true
				log.Printf("slot-wait: model=%s realm=%q all healthy accounts at in-flight cap, waiting up to %s then retry once (issue #117)",
					bareModel, realm, busyWaitCap)
				if !waitForSlot(r.Context(), h.cfg.Pool, curModel, realm) {
					break // 客户端已断连：不必再等
				}
				i-- // 等待不算一次换号：槽位留给真正的尝试
				continue
			}
			st.status = http.StatusServiceUnavailable
			// 记下"是不是模型级阻塞"。选号返回 nil 有两种完全不同的成因：
			//   (a) 池子真的没有可用号（账号级冷却/在途占满/积分保底）；
			//   (b) 号都在，但每个号都对这个模型处于模型级冷却（11102/11158/6004）。
			// 两者此前都报 no_healthy_account，导致「模型不可用」被读成「号全挂了」。
			// 在这里取一次快照，供下方错误构造区分；按 realm 统计，否则另一域的
			// 健康号会把「本域全被模型级冷却挡住」掩盖成还有号可服务。
			modelBlock = h.cfg.Pool.ModelBlockedForRealm(curModel, realm)
			noPick = h.cfg.Pool.NoPickForRealm(curModel, realm, triedFor(curModel))
			noPickFailed = true
			break
		}
		// saving 模式每轮出站前硬不可用检查：积分耗尽 / 免费额度标记 / 禁用 / realm
		// 不符等结构性不可用 → 记日志、解绑（若为粘性号）、排除该号并换号。
		if savingMode && acct != nil {
			if reason := savingHardReason(acct.UID, curModel); reason != "" {
				log.Printf("saving: skip hard-unavailable account uid=%s session=%s reason=%s", acct.UID, savingKeyTag, reason)
				savingExclude[acct.UID] = true
				triedFor(curModel)[acct.UID] = true
				if stickyUID == acct.UID && h.cfg.Session != nil {
					h.cfg.Session.Unbind(bindKey)
					stickyUID = ""
				}
				i--
				continue
			}
		}
		// 免费额度用尽标记消费（少打一次免费请求）：选中账号若在当前模型带未过期
		// 标记，且账号域配置了 realm 前缀付费 fallback，则本次直接改走付费线。
		// 同一账号、不占 MaxRotate；付费目标也要健康可选，否则把该号记入 tried
		// （原模型与付费模型两边）避免反复选中，然后按既有轮换/fallback 出口继续。
		if h.cfg.Pool != nil && h.cfg.ModelFallback != nil {
			if _, marked := h.cfg.Pool.FreeQuotaMarked(acct.UID, curModel, time.Now()); marked {
				fb := h.cfg.ModelFallback()
				if to, ok := markedPaidTarget(fb, realm, acct.Realm(), curModel, marked,
					func(rm, m string) bool { return h.allowedModel(rm, m) && !h.hiddenModel(rm, m) }); ok {
					if h.cfg.Pool.PickByUIDForModel(acct.UID, to) != nil {
						from := curModel
						// 原模型对本号也算已尝试：若付费线随后也失败并回原模型，
						// 不要再让本号重新撞一次免费线标记。
						triedFor(from)[acct.UID] = true
						applyFallback(to)
						st.modelEff = to
						routeRealm = acct.Realm()
						log.Printf("model fallback: %s -> %s (free quota mark, uid=%s)", from, to, acct.UID)
					} else {
						// 付费线对该号不可用（自身冷却等）：跳过本号，不让它继续
						// 在原模型上被反复选中（标记是 AuditOnly，不会拦截选号）。
						triedFor(curModel)[acct.UID] = true
						triedFor(to)[acct.UID] = true
						if stickyUID != "" && acct.UID == stickyUID {
							demoteSticky()
						}
						i-- // 换号不消耗 MaxRotate
						continue
					}
				}
			}
		}
		st.uid = acct.UID
		// 同步昵称：请求流水行只写 uid8 时无法直观看是哪一号，昵称随本次选号带入日志行。
		st.nick = acct.Nickname
		st.realm = acct.Realm()
		triedFor(curModel)[acct.UID] = true

		// 占用在途名额：Pick 已跳过满额账号，此处 CAS 兜底并发抢名额的竞态。
		if !h.cfg.Pool.Acquire(acct.UID) {
			// 若被抢的正是粘性号，立即解绑并回落普通轮换，避免下一轮仍撞同一个
			// 满载粘性号再浪费一次 PickByUID 往返（语义与 fail()/PickByUID-nil 的解绑一致）。
			if stickyUID != "" && acct.UID == stickyUID {
				demoteSticky()
			}
			if !rotateBackoff(i, r.Context()) {
				// 客户端已断连：换号重试无意义，终止轮转走末端错误透传。
				break
			}
			continue // 最后一个名额被并发抢走 → 换号
		}
		heldUID = acct.UID

		// token 临近过期 → 先 refresh（失败冷却换号）
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			if err := h.cfg.Upstream.RefreshTokenIfNeeded(acct, h.cfg.RefreshSkew); err != nil {
				var ue *upstream.Error
				// refresh token 失效 ≠ 账号不可用：AT 尚未过期时本请求仍会成功
				// （issue #83 生产实测：refresh 恒 12153 的号 chat 仍 200）。
				// 这种号不罚、也不换号——直接拿现有 AT 发这一次请求。
				// SessionDeadFails>0 例外：chat 侧已真打过 401，JWT 的 exp 不代表可用
				// （#296 实测被提前 15 天拉黑），继续宣称「仍有效」只会让面板撒谎。
				usable := upstream.SessionDeadButUsable(acct)
				if st, ok := h.cfg.Pool.Status(acct.UID); ok && st.SessionDeadFails > 0 {
					usable = false
				}
				if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead && usable {
					kind := upstream.RefreshDeadKind(ue)
					h.cfg.Pool.MarkRenewDead(acct.UID, kind)
					log.Printf("INFO: [server] 账号 %s refresh token 已失效（%s）但 access token 仍有效，用现有 token 继续",
						logfmt.Label(acct.UID, acct.Nickname), kind)
				} else {
					lastErr = err
					if proxypool.IsError(err) {
						break
					}
					if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
						h.cfg.Pool.Disable(acct.UID, "refresh session dead")
					} else {
						h.cfg.Pool.NoteError(acct.UID)
					}
					fail(acct.UID)
					if !rotateBackoff(i, r.Context()) {
						break // ctx 取消：终止轮转（refresh 失败换号退避）
					}
					continue
				}
			} else if err := acct.SaveAtomicRetry(); err != nil {
				// 刷新成功但落盘失败：下次启动会用旧 token，必须暴露
				log.Printf("ERR: [server] chat refresh acct=%s: save auth failed: %v", logfmt.Label(acct.UID, acct.Nickname), err)
			}
		}

		// 客户端 IP 按请求传递（PassthroughIP 开启时注入；消除共享字段竞态）。
		attemptStarted := time.Now()
		var hopTiming upstream.ChatTiming
		// 按模型的首字节策略（upstream.model_header_timeout_seconds）需要当前模型名。
		chatMeta.Model = curModel
		// 11153 记忆：该模型拒过「工具结果后直接跟 user」的历史 → 出站前先补空
		// assistant（aftertools.go），不必每条都先吃一次 400 再重试。
		body = upstream.ReplyAfterToolsIfKnown(bareModel, body)
		rc, status, respBody, terr := h.cfg.Upstream.ChatStreamContext(r.Context(), acct, body, clientIP, chatMeta, &hopTiming)
		// 11-128 / 11128「请求被拦截，请重新发送」：上游渠道校验的**建议重发**暂停，
		// 不是对报文本身的判决。同一账号、同一 body 重发最多 advisoryResendMax 次
		// （400ms、800ms 退避）；其它 4xx 一次都不重试。
		//
		// 为什么必须在这里（而不是靠上面的轮转）：11-128 是请求/渠道级信号，换号只会
		// 让下一个健康号撞同一堵墙。此前它落 ErrAccountFault → CooldownSoftRate 600s，
		// 等于把健康号踢出池子却没有真正重试过一次。
		// 为什么用同账号：上游判定不在账号；同号重发才能保住前缀缓存（同号 97–99%
		// vs 换号 0–12%），也与上游「同一 credential 重发」的实现一致。
		resendAborted := false
		for resend := 0; resend < advisoryResendMax && isAdvisoryResponse(status, respBody); resend++ {
			// 每次被拦都是一次真实上游尝试：st.attempts / 用量视图里的重试放大要可见。
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			delay := advisoryResendBase * time.Duration(resend+1)
			log.Printf("WARN: [server] chat acct=%s model=%s: upstream advisory block (11-128), resend %d/%d in %s",
				logfmt.Label(acct.UID, acct.Nickname), bareModel, resend+1, advisoryResendMax, delay)
			if !sleepCtx(r.Context(), delay) {
				resendAborted = true // 客户端已断连：别再拿这份 11-128 去罚号
				break
			}
			attemptStarted = time.Now()
			rc, status, respBody, terr = h.cfg.Upstream.ChatStreamContext(r.Context(), acct, body, clientIP, chatMeta, &hopTiming)
		}
		st.prep, st.do = hopTiming.Prep, hopTiming.Do
		st.effort = hopTiming.Effort
		st.effortReq = hopTiming.RequestedEffort
		// 分类信封一次成型：upstream 已在错误路径返回 *upstream.Error（Kind +
		// Retry-After 头解析）。传输层错误（非 *Error）走抖动换号分支；防御分支
		// （terr 为 nil 但 status>=400，如 ErrNone 兜底）回落本地 Classify，双保险。
		var uerr *upstream.Error
		if errors.As(terr, &uerr) {
			status = uerr.Status
		}
		if resendAborted {
			st.outcome = reqlog.OutcomeInterrupted
			failKeepBinding(acct.UID)
			break
		}
		if uerr == nil && terr != nil {
			// 网络层抖动：只换号，不喂熔断计数（传输层错误对连续失败连坐熔断过于严苛）。
			// 连败兜底（issue #114）：喂连败计数——连不上上游是「不知道原因的失败」，
			// 连败 N 次临时出池，单次/偶发不罚（NoteFailures 内部达阈才动作）。
			// 上游 client 已打 transport error 日志。
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			st.status = http.StatusServiceUnavailable
			lastErr = terr
			if proxypool.IsError(terr) {
				break
			}
			// 客户端已断连（人走了）例外：传输错误是断连的**结果**，不是这个号的
			// 错——喂连败会把每次断连都记到当时被选中的号上，几次之后整池逐个被
			// 降权、且边降边被后续重试刷新，表现为「账号永远解不了封」；换号也只是
			// 白打上游。真传输抖动（ctx 未取消）照旧计罚。
			if r.Context().Err() != nil {
				st.outcome = reqlog.OutcomeInterrupted
				fail(acct.UID)
				break
			}
			// 出口级归因（egress.go）：走到这里的传输层失败**只可能**是直连路径
			// （经代理的失败是 proxypool.Error，上面已终止轮转），而直连出口由本域
			// 全部账号共用。拨号/TLS 失败发生在上游看到这个号之前，不携带「这个号
			// 坏了」的任何证据；记到账号头上时，一次链路抖动会顺着轮转逐个给被选中
			// 的号记连败——hub 现场实测 4 小时 196 次 URLError 陆续降权 13 个号，
			// 而链路只断了几秒。改记出口，退避降到秒级。
			streak := h.cfg.Pool.NoteEgressFailure(egressKey(acct), time.Now())
			fail(acct.UID)
			if streak >= egressGiveUpStreak {
				// 链路连续失败：换号只是把同样的等待与失败重复一遍（换不到别的
				// 链路），快速失败让客户端按自己的节奏重试。
				break
			}
			if !sleepCtx(r.Context(), egressBackoff(streak, egressBackoffBase)) {
				break // ctx 取消：终止轮转（传输层错误换路退避）
			}
			continue
		}
		if status >= 400 {
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			st.status = status
			var kind upstream.ErrKind
			if uerr != nil {
				kind = uerr.Kind
			} else {
				kind = upstream.Classify(status, string(respBody))
				uerr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody)}
			}
			// 11-128 / 11128「请求被拦截，请重新发送」：上面的重发预算已用完仍是拦截。
			// 它是请求/渠道级反滥用暂停，不是账号故障——不冷却、不换号、不喂连败，
			// 直接把上游原文回 400（客户端能看到「请重新发送」并自行决定是否重试该轮）。
			// 与 11115 / 11148 / 11101 同一哲学：同一 body 换任何账号都是同一堵墙。
			if status == http.StatusBadRequest && upstream.IsAdvisoryBlock(string(respBody)) {
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "upstream blocked the request (channel verification, 11-128)"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "channel_verification_blocked", msg,
					h.hintOf(upstream.ErrAccountFault, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 11153「the conversation must end with a user message」：个别模型拒绝
			// 「工具结果后直接跟用户消息」的历史。请求形态问题、与账号无关（换号必然
			// 再撞）：在工具结果与尾部 user 之间补一条空 assistant 后重试一次，不罚号、
			// 不占轮转预算；后续同模型请求由上面的记忆直修，不再先吃一次 400。
			if !afterToolsApplied && upstream.IsAfterToolsRefused(string(respBody)) {
				if fixed, ok := upstream.ReplyAfterTools(body); ok {
					body = fixed
					afterToolsApplied = true
					upstream.RememberAfterTools(bareModel)
					delete(triedFor(curModel), acct.UID)
					failKeepBinding(acct.UID)
					log.Printf("WARN: [server] 11153 acct=%s model=%s: inserted empty assistant between tool result and user message, retry once",
						logfmt.Label(acct.UID, acct.Nickname), bareModel)
					i--
					continue
				}
			}
			// ⭐ 模型降级（pool.model_fallback）：**仅 6004 模型级限流**触发。
			//
			// 语义：等价模型（如 deepseek-v4.1-flash → deepseek-v4-flash）是同一底层
			// 能力，只是计价不同；贵/便宜的那个被限流时改用另一个继续服务，而不是让
			// 客户端等冷却结束。**同账号**换模型（不换号）——换模型比换号代价小。
			//
			// ⚠️ 为什么只认 6004：11102（该后端无此模型）换模型也救不了（等价模型可能
			// 同样没有）；11101/普通 429/5xx 是账号级或瞬时问题，换模型无意义。
			//
			// ⚠️ 冷却必须记在**本轮实际出站的模型**（curModel）名下——见下方
			// applyErrorPolicy 调用处。它才是刚被 6004 拒掉的那个模型；记成 bareModel 会
			// 在多级降级里把「已经放弃的模型」反复记一遍，而真正撞墙的等价模型仍被当成
			// 健康：下一条同类请求会在同一个模型上再撞一次，限流页的推算式额度也会把
			// 已用错记到别的模型上。反过来也不必担心冷却了「还没试过的降级目标」——
			// applyErrorPolicy 只在收到错误之后才调用。
			if kind == upstream.ErrSoftRate && upstream.IsModelRateLimit(string(respBody)) {
				from := curModel
				// 先按本轮模型罚账号/记冷却。两种策略都要做：A 在 M 上 6004，
				// 至少 M 对 A 进入冷却；后续无论换号还是换模型都不能再选回 A@M。
				h.applyErrorPolicy(acct.UID, kind, string(respBody), curModel, uerr)
				// 把这次 6004 的上游重置时刻记进本地限流 tracker：本地 24h 账本
				// 与上游冷却窗口不一定同长，短冷却结束后旧账本会把已恢复的号继续
				// 挡住。记录后 Build 会从 resetAt 重新起算该 (账号, 模型) 的用量。
				if tr := h.cfg.ModelLimits; tr != nil {
					resetAt := time.Time{}
					if at, ok := upstream.ParseRateReset(string(respBody)); ok {
						resetAt = at
					} else if uerr != nil && uerr.RetryAfter > 0 {
						resetAt = time.Now().Add(uerr.RetryAfter)
					} else if st, ok := h.cfg.Pool.Status(acct.UID); ok {
						for _, rl := range st.RateLimitedModels {
							if !strings.EqualFold(rl.Model, curModel) {
								continue
							}
							resetAt = rl.ResetAt
							if resetAt.IsZero() {
								resetAt = rl.Until
							}
							break
						}
					}
					if !resetAt.IsZero() {
						tr.RecordQuotaReset(realm, acct.UID, curModel, resetAt)
					}
					snap := tr.UsageSnapshot(realm, acct.UID, curModel)
					tr.RecordLimitEvent(ratelimit.LimitEvent{
						At: time.Now(), Realm: realm, UID: acct.UID, Model: curModel,
						Source: ratelimit.LimitSourceUpstream6004, Scope: ratelimit.LimitEventScopeAccount,
						Tokens: snap.Tokens, Credits: snap.Credits,
						CreditSamples: snap.CreditSamples, Requests: snap.Requests,
						UpstreamCode: 6004, ResetAt: resetAt, Reason: string(respBody),
					})
				}
				lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}

				// 跨域借调账号（账号域 != 请求域）：6004 时立刻在同一账号切到账号域的
				// 付费变体（如 cn 请求借调 global 号：免费 deepseek-v4.1-flash →
				// deepseek-v4.1-flash-sg），不先 fail 去换本域账号（本域账号在别域
				// 上游发不了这个模型），也不套 poolQuotaPair（它只服务 cn 同域全冷却）。
				// 手法对齐下方 model_first 同账号重试：不消耗 MaxRotate、不 fail 账号，
				// 新模型有自己的 tried 表；routeRealm 跟着切到账号域，后续选号仍锁定
				// 借调域（否则会拿 -sg 去选 cn 账号）。
				if activeAcctRealm != "" && activeAcctRealm != realm {
					if to := fallbackTo(); to != "" {
						if applyFallback(to) {
							st.modelEff = to
							routeRealm = activeAcctRealm
							delete(triedFor(curModel), acct.UID)
							releaseHeld()
							log.Printf("model fallback: %s -> %s (6004 model rate limit, borrowed realm %s, uid=%s)", from, to, activeAcctRealm, acct.UID)
							i-- // 同一账号换模型不消耗 MaxRotate
							continue
						}
					}
				}

				if limitOrder == ratelimit.OrderModelFirst {
					// 先换模型：同账号沿链换 T1/T2。v4.1→v4 这一对要先等全池
					// 6004 冷却（poolQuotaPair），否则别的号还有免费窗口时不能
					// 把整个请求提前改到付费模型。
					if to := fallbackTo(); to != "" {
						if !poolQuotaPair(to) {
							if applyFallback(to) {
								st.modelEff = to
								// 同账号重试：把该账号从 tried 移除（降级是「换模型」不是
								// 「换号」），并让 sticky 保持（本请求内不重绑）。
								delete(triedFor(curModel), acct.UID)
								releaseHeld()
								log.Printf("model fallback: %s -> %s (6004 model rate limit, model-first, uid=%s)", from, to, acct.UID)
								i-- // 同一账号换模型不消耗 MaxRotate
								continue
							}
						} else {
							fail(acct.UID)
							if tryPoolQuotaFallback(to) {
								i--
								continue
							}
						}
					}
					// 链走完 / 无链 / 特殊对未全冷却：回到原请求模型 M，换下一个账号继续试。
					// 不把原模型写进 fallbackTried——它不是本次的降级目标。
					fail(acct.UID)
					if setOutboundModel(bareModel) {
						st.modelEff = bareModel
						log.Printf("model fallback: %s -> %s (chain exhausted, retry original model on next account, uid=%s)", from, bareModel, acct.UID)
					}
					i-- // 回原模型换号不消耗 MaxRotate
					continue
				}

				// 先换号（默认）：保持模型，把 A 记入 tried 后直接下一轮。
				fail(acct.UID)
				// v4.1→v4 特殊对：只有全池都进入 6004 冷却时才允许换模型；
				// 否则继续换号，把其他号还没用完的免费窗口吃干净。
				if to := fallbackTo(); to != "" && tryPoolQuotaFallback(to) {
					i--
					continue
				}
				accountTries++
				log.Printf("model rate limit: %s (6004, account-first, uid=%s, account_try=%d/%d)", from, acct.UID, accountTries, accountBudget)
				if accountTries >= accountBudget {
					// 预算用完也必须再进一轮：让 acct==nil 的 fallback/429 分支
					// 有机会执行。否则最后一个号 6004 会直接退出 for 循环，备用模型
					// 永远走不到。accountBudgetSpent 会阻止下一轮再选新号。
					accountBudgetSpent = true
				}
				i-- // 换号不消耗 MaxRotate：大池子要能用完所有账号；预算用尽时留给 fallback 出口
				continue
			}
			// Rescue has its own three-attempt budget; account/model failures
			// still consume MaxRotate. Total outer calls are bounded by MaxRotate+3.
			if kind == upstream.ErrContentBlocked && rescueBlocked() {
				delete(triedFor(curModel), acct.UID)
				releaseHeld()
				i--
				continue
			}
			if kind == upstream.ErrContentBlocked {
				// 内容命中网关内容防火墙：立即回客户端，**不轮转**——换任何账号都会撞同一
				// 审核，轮转纯属浪费时间。不罚账号（ErrContentBlocked 分支无冷却/熔断/NoteError）。
				// error-passthrough：message 装上游 body 原文（code/msg/requestId 原样），
				// 不再改写成网关固定文案——客户端必须看到真实错误才能排查。
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					// 空 body 兜底：无上游原文可透传，保留可读分类文案（不编造原文）。
					msg = "content blocked by upstream content firewall"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "content_blocked", msg,
					h.hintOf(upstream.ErrContentBlocked, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 11115「prompt is too long」：立即透传上游原文回客户端，**不罚号不轮转**
			// ——上下文超限是请求的问题（同一 body 换任何号都超限，白扔健康号配额；
			// 与 WAF IP fail-fast 同哲学：确定与账号无关的错误直接终止轮转）。
			// applyErrorPolicy ErrPromptTooLong 分支零动作，fail 只释放租约。
			// message 装上游 body 原文（含真实 token 数与上限值——上游原文是最有价值
			// 的错误信息，客户端必须看到，禁止固定词覆盖）。
			if kind == upstream.ErrPromptTooLong {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				writeOpenAIErrorHint(w, http.StatusBadRequest, "prompt_too_long", promptTooLongMessage(string(respBody)),
					h.hintOf(upstream.ErrPromptTooLong, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 图片格式/数据无效：立即透传上游原文回客户端，不罚号不轮转。
			// 同一 body 换账号仍是同样的解析结果，轮转只会放大无效请求。
			if kind == upstream.ErrImageInvalid {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "image request was rejected by upstream"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "image_invalid", msg,
					h.hintOf(upstream.ErrImageInvalid, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 6020「queue.waiting.title」/6021「queue.full.title」渠道级排队/容量满载：
			// **不罚号**（保留 1e70717/b0797d7 的核心修正——上游容量信号与账号无关，
			// 按 ErrSoftRate 罚号会与全冷却兜底互相喂成整池停摆，2026-10-15 实案），
			// 但恢复**请求内轮转**，终态映射见末端 ErrUpstreamBusy 分支（429 + Retry-After）。
			//
			// 为什么轮转回来了：排队可用性是**间歇的**——2026-10-28 生产实案（多号池，
			// kimi-k3.1-pro）同一分钟内既有 6021 也有成功（16:38 两号连续 6021 后 33s
			// 内同模型即恢复），一次性 fail-fast 把几秒的抖动直接交给客户端。队列按
			// client_user_type 全局共享（实测 position 2502→2648，9s 涨 146），换号
			// 通常只是多一次撞墙、无法绕过排队本身——所以这里轮转的价值不在「绕过」，
			// 而在间歇空窗不再逐请求致命；代价是 MaxRotate 次上游调用，客户端按
			// Retry-After 重试的节奏下有界。
			//
			// 为什么终态回 429 而不是 503：上游对这两个形态本身回的就是 429（6020 还
			// 带 data.retry_after=40），网关改写成 503 等于把「稍后再试」翻译成「服务
			// 不可用」——WorkBuddy CLI 对 429 按 Retry-After 自动重试（官方排队语义），
			// 对 503 直接中断任务（2026-10-28 实案：任务在两次 503 后死亡）。透传上游
			// 原状态，让下游用自己的重试策略消化排队。
			if kind == upstream.ErrUpstreamBusy {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				// 只释放租约，**不解绑会话粘性**：这是上游容量信号（账号无过错），换号会
				// 丢掉账号级前缀缓存（issue #188：同号命中 97–99%、换号 0–12%）。保留绑定 →
				// 客户端按 Retry-After 重试时仍回同一个号，缓存不重建；真换了号成功，
				// 下方成功分支会用 Bind 覆盖旧绑定，粘性照样跟随。
				releaseHeld()
				lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}
				// 6020 带 data.retry_after（实测 40s、position 2502）时不再换号：上游已给出
				// 「N 秒后重试」的通道级口径，在这几毫秒内换号必然撞同一堵墙，只是把同一份
				// 排队请求多发几次（issue #125；embeddings 链路早已同口径 fail-fast）。
				// 6021（队列满、无 retry_after）保留轮转：那是间歇空窗，换号有机会碰上。
				if uerr.RetryAfter > 0 {
					// 排队本身是时间问题，不是账号问题：上游明说「N 秒后再来」。此前直接把
					// 排队甩给客户端，等于让用户立刻看到失败——ZCode 这类客户端只按 HTTP
					// 状态码/业务码判 retryable，不认识网关自造的 upstream_busy，整轮对话
					// 当场死掉。这里按上游口径先等一轮再试一次：只等一次、不换号、不罚号。
					// 等待期间不补注释帧：重试的状态还不知道，提前提交 200 会让再次排队时的
					// 429 + Retry-After 变成「200 + error 帧」（首帧心跳只在上游回 200 之后起，
					// 见 upstream/headkeepalive.go）。代价是这段等待对客户端是静默的。
					// 等到还是排队就走末端 429 + Retry-After，交给客户端自己的退避策略。
					if h.cfg.BusyRetry && !queueWaited && h.cfg.BusyWaitMax > 0 {
						d := uerr.RetryAfter
						if d > h.cfg.BusyWaitMax {
							d = h.cfg.BusyWaitMax
						}
						log.Printf("queue-wait: model=%s realm=%q upstream 6020 queued (retry_after=%s), waiting %s then retry once",
							bareModel, realm, uerr.RetryAfter.Round(time.Millisecond), d.Round(time.Millisecond))
						if !sleepCtx(r.Context(), d) {
							break // 客户端已断连：不必再等
						}
						queueWaited = true
						delete(triedFor(curModel), acct.UID) // 排队不是账号过错：等完允许再试同一个号
						i--                                  // 等待不算一次换号：槽位留给真正的尝试
						continue
					}
					break
				}
				if !rotateBackoff(i, r.Context()) {
					break // ctx 取消：终止轮转（排队满载换号退避）
				}
				continue
			}
			// 11148「tool calls and tool results do not match」：请求内容级配对断裂。
			// 上游明示「直接重试无效，请新建任务」——同一 body 换任何账号都撞同一处，
			// 轮转只会把整池健康号逐个白打一遍（此前还按 ErrClient 喂连败降权），
			// 客户端等完全池后拿到 503「账号不可用」，与账号健康毫无关系。
			// fail-fast 400 透传上游原文 + hint 指向「开新会话」，不罚号不轮转。
			// shortcut: 未做「剥离工具历史后自愈重试一次」，Codex 坏会话仍需用户新建会话；
			// 补自愈时在 fail() 前重写 body 再走一次同账号尝试即可。
			if kind == upstream.ErrToolMismatch {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				// 同样是请求级错误（工具调用与结果配不上，换任何号都一样）：只释放租约，
				// 不解绑会话，避免客户端重试时被丢到一个缓存全冷的号上。
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "upstream rejected the request: tool calls and tool results do not match"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "tool_call_mismatch", msg,
					h.hintOf(upstream.ErrToolMismatch, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 请求级参数拒绝（11101 请求体解析失败 / 11133 模型供应商拒绝参数 / 11151 空 text 段 /
			// 11102 模型 id 不存在）：与 11115 / 图片无效同一哲学——同一 body 换任何账号都是同样的
			// 拒绝，轮转只会放大无效请求（每号一次上游调用 + rotateBackoff 占用在途名额）。更要紧的
			// 是：继续轮转后末端会落到「其余保持 503」，把确定失败的请求伪装成
			// "账号不可用、稍后再试"，客户端于是对必然失败的请求无限重试。立即透传
			// 上游原文回 400。（11101 吸收上游 fd5c5a6；11133 见 payload.go 实测
			// 「全号轮转同样被拒」；11151 的空段本该在出站前就补掉，走到这里是兜底；
			// 11102 见 issue #280：模型 id 不存在时三个号 4.1s 一字不差）
			if kind == upstream.ErrBadParams || kind == upstream.ErrModelParamInvalid || kind == upstream.ErrEmptyContent || kind == upstream.ErrModelMissing {
				// 11133 偶发：同号重试一次（见 paramInvalidRetried 注释）。
				if kind == upstream.ErrModelParamInvalid && upstream.IsModelParamInvalid(string(respBody)) && !paramInvalidRetried {
					paramInvalidRetried = true
					log.Printf("retry: model=%s acct=%s upstream 11133 model_param_invalid（疑似偶发），%s 后同号重试一次",
						bareModel, acct.UID, paramInvalidRetryWait)
					if !sleepCtx(r.Context(), paramInvalidRetryWait) {
						break // 客户端已断连：不必再试
					}
					failKeepBinding(acct.UID)
					paramInvalidRetryUID = acct.UID // 下一轮钉死同号（保住前缀缓存）
					i--                             // 重试不消耗 MaxRotate 槽位
					continue
				}
				code, fallback := "bad_params", "chat request body was rejected by upstream"
				switch kind {
				case upstream.ErrModelParamInvalid:
					code, fallback = "model_param_invalid", "request parameters were rejected by the upstream model provider"
				case upstream.ErrEmptyContent:
					code, fallback = "empty_content", "a message in the request history has empty content"
				case upstream.ErrModelMissing:
					code, fallback = "model_unavailable", "upstream does not have this model id"
				}
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				fail(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = fallback
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, code, msg,
					h.hintOf(kind, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// lastErr 携带完整 body（uerr.Msg 在 upstream 侧截断 200 字符，透传语义
			// 要求原文全量）+ Kind/RetryAfter（末端映射与冷却时长共用）。
			lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}
			// 同上：模型级冷却/窗口登记按本轮实际出站的模型，避免降级后把错误记到原模型。
			h.applyErrorPolicy(acct.UID, kind, string(respBody), curModel, uerr)
			if kind == upstream.ErrSoftRate {
				source := ratelimit.LimitSourceUpstream429
				code := 429
				if upstream.IsModelRateLimit(string(respBody)) {
					source, code = ratelimit.LimitSourceUpstream6004, 6004
				}
				resetAt, _ := upstream.ParseRateReset(string(respBody))
				if resetAt.IsZero() && uerr.RetryAfter > 0 {
					resetAt = time.Now().Add(uerr.RetryAfter)
				}
				h.recordUpstreamLimitEvent(realm, acct.UID, curModel, source, code, string(respBody), resetAt)
			}
			fail(acct.UID)
			if kind == upstream.ErrSoftRate && upstream.IsModelRateLimit(string(respBody)) &&
				!upstream.IsModelBusy(string(respBody)) && curModel == "deepseek-v4.1-flash" && tryPoolQuotaFallback(fallbackTo()) {
				i--
				continue
			}
			// 11140 风控连坐（restrict.go）：上游判的是设备/出口而不是单个账号，换号等于
			// 把下一个号也送进去 → 就地停手，并把这次限制喂给所属域的暂停判定。
			if h.noteRestriction(acct, kind, string(respBody)) {
				break
			}
			// WAF IP 级 fail-fast（优先于 rotateBackoff 退避——IP 级拦截时退避无意义）：
			// 该次 WAF 403 喂入 IP 级状态机，若激活（短窗多号命中，IP 被拦而非账号）
			// 则立即终止轮转——继续换号只会把请求放大 MaxRotate 倍打同一出口 IP，
			// 加重风控。账号级软冷却已在上方 applyErrorPolicy 照常记账。
			if kind == upstream.ErrWafBlock && h.wafIP.noteWaf(acct.UID) {
				break
			}
			if !rotateBackoff(i, r.Context()) {
				break // ctx 取消：终止轮转（分类错误换号退避）
			}
			continue
		}
		h.cfg.Pool.NoteSuccess(acct.UID)
		// 成功才带头。uid 是十六进制，昵称可能非 ASCII，不入头。
		w.Header().Set("X-Wb-Account", acct.UID)
		// 11102 负缓存清命：该账号该模型实测成功，立即解除避让（不必等 TTL 到期）。
		// BlockModelClear 按 "11102" reason 前缀识别，只清 11102 条目、不碰 6004 独立冷却。
		h.cfg.Pool.BlockModelClear(acct.UID, curModel)
		// 粘性跟随最终成功号：本轮成功的账号成为该会话的粘性绑定（覆盖旧绑定）。
		// 若 sticky 号失败、轮换到别的号成功，这里把会话重绑到新号，多轮对话下一跳不再随机抽。
		// 到期硬路由绕过粘性解析期间也照常记录（不影响硬路由选号；窗口桶烧完后粘性可
		// 直接接回最近成功的暖号，且面板「粘性会话」计数反映真实绑定）。
		if stickAllowed && bindKey != "" && h.cfg.Session != nil {
			// 按模型绑定：entry 记录本会话最近成功的模型，过期判定用该模型的粘性 TTL。
			h.cfg.Session.BindForModel(bindKey, acct.UID, stickyModelFor(curModel))
		}
		if peek.Stream && !h.cfg.PseudoStream {
			// 流式：透传结束后立即关闭上游 body，避免 defer 在轮转场景下堆积 fd。
			st.status = http.StatusOK
			// 截断自动续写（见 continue.go）：上游 finish_reason=length 且为纯文本/推理
			// 段时，同账号同模型补发「已输出内容+续写指令」，多段拼成一条客户端可见流。
			// 显式限额 / 工具参数截断 / 续写请求失败 → 自动降级为今天的截断终态。
			// 本轮生效档位对应的输出预算下限：续写/救援段从原始 body 重建，靠它把
			// max_tokens 补回可用值（与出站抬额度同一口径、按目录封顶，见 upstream.OutputBudgetFloor）。
			cont := newContinueReaderWithFloor(r.Context(), h.cfg.Upstream, acct, body, clientIP, chatMeta, rc,
				h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), curModel, hopTiming.Effort))
			live := h.loadLive()
			cont.narrationOff = live.NarrationOff
			cont.toolOnlyOff = live.ToolOnlyOff
			defer cont.Close()
			stats := newChatStatsReaderSince(cont, st.start)
			// gateway_hint（SSE）：成功状态 200 已开流，中途 error 帧透传时附加
			// hint 字段（hintFn 惰性求值——正常流零开销，只有真撞到 error 帧才
			// 组装请求上下文做判定）。
			// 标记修复：上游在没有 tools 的请求里会把工具调用吐成原生标记文本，
			// 这里在透传前还原成 delta.tool_calls（见 upstream/dsml.go）。
			// 第二个参数 true = 名单为空时启用弱判定——tools 声明在链路上丢失是
			// 实测最常见的泄漏成因，只做严格判定等于对主场景不设防。
			repair := upstream.NewMarkupRepair(declaredTools, true)
			sErr := upstream.StreamHint(w, stats, upstream.FrameHintFunc(func() upstream.HintContext {
				return h.hintContext(bareModel, reqHasImage)
			}), upstream.WithMarkupRepair(repair), upstream.WithModelEcho(modelEcho),
				// 客户端已断开时上游只是被动跟随，别把断流记成上游故障（日志归因）。
				upstream.WithClientGoneFn(func() bool { return r.Context().Err() != nil }),
				upstream.WithHeadKeepalive(h.cfg.HeadKeepalive))
			// 首帧否决（见 upstream.HeadVetoError）：网关一个字节都没写出，这次尝试对
			// 客户端完全无痕——按错误类型处置账号后换号，而不是把「HTTP 200 + error 帧」
			// 透给客户端（SSE 发过字节就改不了状态码，此前只能这么兜底）。
			var hv *upstream.HeadVetoError
			if errors.As(sErr, &hv) {
				// 客户端一个字节没收到，但续写层在首帧之前可能已经跑完过一段（零输出的首段
				// 触发了救援重发、救援段才吐出 error 帧）：那一段已经计费，照实记账。
				bd, bc, _, bhc := billedDelta(cont.billedUsage())
				recordAttempt(acct.UID, bd, bc, bhc, attemptStarted, 0)
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeStreamError
				// 上游 body 是活的（200 长流），随轮转立即关闭，不留给函数末尾的 defer 堆 fd。
				rc.Close()
				frameKind := upstream.ErrNone
				if hv.Payload != "" {
					frameKind = upstream.FrameKind(hv.Payload)
				}
				if frameKind == upstream.ErrContentBlocked {
					h.rescue.forget(rescueKeyOf())
					rescueInvalidated = true
				}
				if _, requestLevel := requestErrorCodes[frameKind]; requestLevel {
					// 请求级错误与账号无关：只释放租约、不解绑会话，同 HTTP 路径的 11115 / 图片无效 / 11148。
					failKeepBinding(acct.UID)
				} else {
					fail(acct.UID)
				}
				if hv.Payload == "" {
					// 零有效帧：上游缺陷，不是账号的问题（不罚号），但换号值得一试。
					lastErr = sErr
					log.Printf("WARN: [server] stream acct=%s model=%s: empty upstream stream (no byte written, rotating)", logfmt.Label(acct.UID, acct.Nickname), bareModel)
				} else {
					// 帧内错误没有独立 HTTP 状态：末端映射只看 Kind，Status 仅作信封占位。
					kind := frameKind
					// 与 HTTP ≥400 路径同口径：模型级冷却按本轮实际出站的模型（帧内 6004
					// 出现在降级重试上时，撞墙的是等价模型，不是请求原模型）。
					h.applyErrorPolicy(acct.UID, kind, hv.Payload, curModel, nil)
					if kind == upstream.ErrSoftRate {
						source := ratelimit.LimitSourceUpstream429
						code := 429
						if upstream.IsModelRateLimit(hv.Payload) {
							source, code = ratelimit.LimitSourceUpstream6004, 6004
						}
						resetAt, _ := upstream.ParseRateReset(hv.Payload)
						h.recordUpstreamLimitEvent(realm, acct.UID, curModel, source, code, hv.Payload, resetAt)
					}
					if kind == upstream.ErrSoftRate && upstream.IsModelRateLimit(hv.Payload) &&
						!upstream.IsModelBusy(hv.Payload) && curModel == "deepseek-v4.1-flash" && tryPoolQuotaFallback(fallbackTo()) {
						i--
						continue
					}
					// 请求本身的错误（内容拦截 / 超长 / 参数 / 工具定义……）以「200 + 首帧 error 帧」
					// 出现时与 HTTP ≥400 路径同口径：同一 body 换任何账号都是同一个拒绝，立即回 400
					// 并透传 error 帧原文。否则轮转额度烧完后落到末端 503 no_healthy_account，
					// 客户端把必然失败的请求当可重试反复重发。客户端一个字节都没收到，状态码还能改。
					if code, ok := requestErrorCodes[kind]; ok {
						log.Printf("WARN: [server] stream acct=%s model=%s: request-level error frame before first byte kind=%s payload=%s (not rotating)",
							logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(hv.Payload, 200))
						writeOpenAIErrorHint(w, http.StatusBadRequest, code, hv.Payload,
							h.hintOf(kind, hv.Payload, bareModel, reqHasImage, nil))
						st.status = http.StatusBadRequest
						st.outcome = reqlog.OutcomeHTTPError
						return
					}
					lastErr = &upstream.Error{Kind: kind, Msg: hv.Payload}
					log.Printf("WARN: [server] stream acct=%s model=%s: upstream error frame before first byte kind=%s payload=%s (rotating)",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(hv.Payload, 200))
					// 11140 风控限制与 HTTP 路径同口径：就地停手，不把下一个号也送进去。
					if h.noteRestriction(acct, kind, hv.Payload) {
						break
					}
				}
				if !rotateBackoff(i, r.Context()) {
					break // ctx 取消：终止轮转（首帧否决换号退避）
				}
				continue
			}
			// 末帧 usage 缺失 + 见过工具调用分片 = 上游把流剪在 usage 之前结束，客户端拿到的
			// 参数可能半截（客户端侧报「action arrived cut off partway through」就是它）。
			// 状态码仍是 200（客户端可见语义不动），但记账不能再记 success，否则这块
			// 发生率在面板里永远是 0。
			_, hasUsage := stats.Tokens()
			incompleteTools := stats.IncompleteToolCalls()
			switch {
			case upstream.IsEmptyStreamError(sErr):
				// 上游 200 但空流（0 有效帧）：只有「注释/心跳行已先写出、响应头已提交」
				// 的残留形态能走到这里（首帧否决已把零字节形态换号了）。StreamHint 已写
				// error 帧 + [DONE] 兜底（只能 200），但这是上游缺陷不是成功——日志/
				// 状态收敛到 502 观测，与非流式 Aggregate 空流→502 upstream_parse
				// 同语义（此前 `_ =` 吞错把失败流记成 200，运维看到假成功）。
				// 只认 IsEmptyStreamError：客户端断连的写失败不误标（人已走，
				// 502 观测没有意义）。
				st.status = http.StatusBadGateway
				st.outcome = reqlog.OutcomeStreamError
				log.Printf("WARN: [server] stream acct=%s model=%s: empty upstream stream (200+0 frames)", logfmt.Label(acct.UID, acct.Nickname), bareModel)
			case sErr != nil:
				if r.Context().Err() != nil {
					st.outcome = reqlog.OutcomeInterrupted
				} else {
					// Client is still here, so the upstream/egress broke the
					// stream. Record it as a 502 observation instead of
					// "interrupted"; do not penalize the account because a
					// mid-stream break cannot be attributed reliably and one
					// flaky link would otherwise degrade the whole pool.
					st.status = http.StatusBadGateway
					st.outcome = reqlog.OutcomeStreamError
					log.Printf("WARN: [server] stream acct=%s model=%s: upstream stream broke after 200: %v",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, sErr)
				}
			case stats.SawErrorFrame():
				st.outcome = reqlog.OutcomeStreamError
				// 已产出内容的流里出现错误帧：换号已不可能（字节已经发给客户端），
				// 但账号该罚的还得罚——此前这里只改 outcome，同一个额度错误在流式
				// 路径上永远不进冷却，下一个请求继续撞同一堵墙（非流式与首帧否决
				// 两条路径都会 applyErrorPolicy）。请求级错误与账号无关，不罚。
				if payload := stats.ErrorFramePayload(); payload != "" {
					kind := upstream.FrameKind(payload)
					if _, requestLevel := requestErrorCodes[kind]; kind != upstream.ErrNone && !requestLevel {
						h.applyErrorPolicy(acct.UID, kind, payload, curModel, nil)
						if kind == upstream.ErrSoftRate {
							source := ratelimit.LimitSourceUpstream429
							code := 429
							if upstream.IsModelRateLimit(payload) {
								source, code = ratelimit.LimitSourceUpstream6004, 6004
							}
							resetAt, _ := upstream.ParseRateReset(payload)
							h.recordUpstreamLimitEvent(realm, acct.UID, curModel, source, code, payload, resetAt)
						}
						log.Printf("WARN: [server] stream acct=%s model=%s: upstream error frame after output kind=%s payload=%s (cooled, not rotating)",
							logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(payload, 200))
					}
				}
			case abnormalFinishReason(stats.FinishReason()):
				// An explicit terminal abort is not a normal end or an SSE error frame.
				// hub 423c771ce：error / network_error 同样是「没跑完」，落到 default
				// 会被记成 success。Preserve the committed HTTP 200 and forwarded SSE;
				// only classify the log.
				st.finishReason = stats.FinishReason()
				if r.Context().Err() != nil {
					st.outcome = reqlog.OutcomeInterrupted
				} else {
					st.outcome = reqlog.OutcomeStreamError
				}
			case stats.SawToolCalls() && !hasUsage && usageRequested(body):
				st.outcome = reqlog.OutcomeInterrupted
				log.Printf("WARN: [server] stream acct=%s model=%s: 工具调用流在末帧 usage 前结束（finish=%q，客户端拿到的参数可能半截）",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, stats.FinishReason())
			case len(incompleteTools) > 0:
				// 与上一条同类，但末帧 usage 齐全（或客户端没要 usage）：只看参数本身。
				// 上游把 tool_call 参数剪在半截，客户端拿着解析不了的 JSON 只能弃跑
				// 这一回合（Hermes 侧报「只有思考没有正文」）。字节与状态码不动，只记账。
				st.outcome = reqlog.OutcomeInterrupted
				log.Printf("WARN: [server] stream acct=%s model=%s: 工具调用参数不完整（finish=%q 调用=%s，客户端拿到的 JSON 解析不了，回合未执行）",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, stats.FinishReason(), strings.Join(incompleteTools, ","))
			default:
				st.outcome = reqlog.OutcomeSuccess
			}
			if sErr == nil && !stats.SawErrorFrame() {
				learnRescue()
			}
			credit, hasCredit := stats.Credit()
			total, hasTotal := stats.TotalTokens()
			// 计费字段合法性闸门（流式与聚合共用口径，见 validUsageCost）：只在
			// credit 显式存在且有限非负、total 为正整数时计入成本账本/用量账；
			// 缺字段/NaN/负值不再被当成「免费」或脏数据污染台账（上游 PR #104）。
			hasCredit = validUsageCost(credit, hasCredit, total, hasTotal)
			bill := stats.Usage()
			// 记账取续写层的各段纯求和（见 continueReader.billed）：续写、盲重试、各类救援每段
			// 都是一次计费的上游调用，客户端可见的合计 usage 只留末段 prompt；客户端中途断开时
			// 那条合计帧根本没发出来，已结束各段的用量也不能丢。
			if u := cont.billedUsage(); u != nil {
				bill, credit, total, hasCredit = billedDelta(u)
			}
			recordAttempt(acct.UID, bill, credit, hasCredit, attemptStarted, stats.TTFB())
			// 上游把「该模型 24h 窗口已用百分比」放在末帧 usage.quota 里（#305）：
			// 达到配置阈值就让 pool 提前停车，不必先撞一次 6004。
			if _, pct, resetAt, ok := stats.Quota(); ok {
				h.cfg.Pool.NoteModelQuota(acct.UID, curModel, pct, resetAt)
			}
			if n, ok := stats.Thinking(); ok {
				st.think = n
			}
			if n := repair.Converted(); n > 0 {
				// 修复命中：上游本来会把工具调用吐成正文标记，这里已还原成 tool_calls。
				// 一行日志便于运维确认「这次不再空转」并统计发生率。
				log.Printf("INFO: [server] stream acct=%s model=%s: repaired %d native tool call(s) from assistant text (tool names known=%d)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, n, len(declaredTools))
			} else if m := repair.Seen(); m > 0 {
				// 识别到标记却没还原：判定没过（工具名不合规 / 块内夹带正文 / 参数畸形）。
				// 单独一行，排障时能一眼区分「没识别到」与「识别到但拒绝」。
				log.Printf("WARN: [server] stream acct=%s model=%s: saw %d native tool call block(s) but repaired none (tool names known=%d)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, m, len(declaredTools))
			} else if n := repair.Orphan(); n > 0 {
				// 正文里有 invoke 头却没有外层 calls 包裹：DeepSeek 系在长上下文下会漏写包裹，
				// 本仓库的修复器以包裹为锚，这种形态一律透出成正文（客户端不会执行）。
				// 只报不转：发生率没量到之前，加转换分支是纯风险。见到这条就说明该修了。
				log.Printf("WARN: [server] stream acct=%s model=%s: 透出 %d 处缺 calls 包裹的 invoke 块（工具调用漏成正文）",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, n)
			} else if n := repair.Residue(); n > 0 {
				// 包裹头连 invoke 头一起丢了，正文里只剩闭标签：修复层已把这些行剪掉，
				// 客户端不会看到乱码（issue #346）。见到这条说明上游漏得更彻底。
				log.Printf("WARN: [server] stream acct=%s model=%s: 剪掉 %d 行无开标签的 DSML 闭标签残片",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, n)
			}
			// issue #44：声明了 tools 却拿到 finish_reason=stop 且全流零 tool_calls ——
			// 上游把这个形态当正常收尾，客户端据此认为回合完成、工具一次没跑，用户
			// 只能手动催一句。此前网关侧完全无痕（这是定位困难的主因），这里只记日志
			// 并非把流改成错误：模型「判断不需要工具、直接回答」是合法行为，强行改写成
			// 错误会让这类正常回合反复重试、每次都真实计费。
			//
			// 级别是 INFO 不是 WARN：这是合法收尾，不是故障。记 WARN 会进「错误汇总」
			// 的兜底桶（其他（未归类）），把正常回合当成错误看待。
			st.toolsDeclared = len(declaredTools)
			if stats.SawToolCalls() {
				st.toolCalls = 1
			}
			if len(declaredTools) > 0 && !stats.SawToolCalls() && stats.FinishReason() == "stop" {
				// 带上用量：tok≈think 时正文几乎是空的（模型想完就收，客户端看到「说到一半」），
				// tok 远大于 think 才是真的答完了。没有这两个数，事后无法区分这两类收尾。
				ct, hasCT := stats.Tokens()
				th, hasTh := stats.Thinking()
				log.Printf("INFO: [server] stream acct=%s model=%s: finish_reason=stop with zero tool_calls despite %d declared tool(s) (tok=%d think=%d hasTok=%v hasThink=%v 本轮无工具调用，正常收尾)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, len(declaredTools), ct, th, hasCT, hasTh)
			}
			// 正文截断留痕：finish_reason=length 表示上游在输出额度处切断了这一轮。
			// 此前 reqlog 不记 finish_reason、日志也没有任何 length 行，「回答写到一半
			// 就停了」在运维侧完全不可见（只能靠猜）。这里落一行可计数的 WARN（进
			// 错误汇总），带用量与「客户端是否自带限额」——一眼分清「客户端额度太小」
			// 与「思考吃光同一份额度」（后者是 cn:deepseek 系的真实高频成因）。
			if stats.FinishReason() == "length" && !stats.SawToolCalls() {
				ct, hasCT := stats.Tokens()
				th, hasTh := stats.Thinking()
				log.Printf("WARN: [server] stream acct=%s model=%s: finish_reason=length 正文截断（tok=%d think=%d hasTok=%v hasThink=%v 客户端限额=%v）——输出额度用尽，上游在此处切断",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, ct, th, hasCT, hasTh, bodyHasOutputLimit(body))
			}
			st.ttfb = stats.TTFB()
			// usage 缺失时保留 chatStat.toks 的 -1 哨兵（观测缺失 → 显示 "-"），
			// 不写入零值——否则「没观测到 usage」被伪造成「测得 0 token」，
			// 与非流式走 completionTokens 返回 -1 的口径不一致。
			if toks, hasUsage := stats.Tokens(); hasUsage {
				st.toks = toks
			}
			st.cacheHit, st.cacheMiss, st.hasCache = stats.Cache()
			if bill.HasCacheTokens {
				// 与 st.promptTokens（recordAttempt 按记账口径填的各段 prompt 之和）同口径，
				// 否则缓存告警会拿「各段 prompt 之和」去比「末段 miss」。
				st.cacheHit, st.cacheMiss, st.hasCache = int(bill.CacheHitTokens), int(bill.CacheMissTokens), true
			}
			// WARN 信号（issue #92 同步）：曾命中过的模型本次大前缀整段未命中 →
			// 记一条可行动告警（上游前缀缓存重算，费用数倍放大）。
			// 本次成功尝试实际服务的模型（降级后 != bareModel）：缓存告警与实测单价都必须
			// 记在它名下，否则兜底模型的单价记到原模型上，选号会按错的单价挑号。
			served := attemptModel(curModel, bareModel, peek.Model)
			if st.hasCache {
				cacheMissWarn.noteCacheTokens(served, st.promptTokens, int64(st.cacheHit), int64(st.cacheMiss),
					acct.UID, logfmt.Label(acct.UID, acct.Nickname), bindKey, h.sessionTTL())
			}
			// 成本账本：末帧 usage 带 credit 与 token 总数时记录实测单价，
			// 供下次选号把免费/便宜的号排在前面。
			if hasCredit {
				st.credit, st.hasCredit = credit, true
				h.cfg.Pool.NoteModelCost(acct.UID, served, credit, total)
			}
			rc.Close()
			return
		}
		// 伪流式：先聚合、成功后再合成 SSE。断流/空完成发生在客户端零内容阶段，
		// 因此可以按账号轮转换号；聚合期间只写 SSE 注释帧保活。
		var pseudoResp map[string]any
		if peek.Stream {
			st.status = http.StatusOK
			cont := newContinueReaderWithFloor(r.Context(), h.cfg.Upstream, acct, body, clientIP, chatMeta, rc,
				h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), curModel, hopTiming.Effort))
			live := h.loadLive()
			cont.narrationOff = live.NarrationOff
			cont.toolOnlyOff = live.ToolOnlyOff
			cont.pseudo = true
			stats := newChatStatsReaderSince(cont, st.start)
			stopKeepalive := upstream.PseudoKeepalive(w, h.cfg.HeadKeepalive)
			var aerr error
			pseudoResp, aerr = upstream.Aggregate(stats)
			stopKeepalive()
			// 显式 Close，不 defer：伪流式失败会 continue 下一轮，defer 会把每个失败段的
			// fd 堆到函数返回才释放（现有流式分支能 defer 是因为它只尝试一次就 return）。
			cont.Close()
			if aerr != nil {
				recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeStreamError
				lastErr = aerr
				fail(acct.UID)
				if r.Context().Err() != nil {
					st.status = 499
					st.outcome = reqlog.OutcomeInterrupted
					break
				}
				log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 聚合失败（客户端零内容）换号: %s",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, logfmt.Truncate(aerr.Error(), 200))
				if !rotateBackoff(i, r.Context()) {
					break
				}
				continue
			}
			if upstream.EmptyCompletion(pseudoResp) {
				recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeStreamError
				lastErr = errors.New("empty upstream completion")
				fail(acct.UID)
				log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 空完成（零正文/零工具）换号",
					logfmt.Label(acct.UID, acct.Nickname), bareModel)
				if !rotateBackoff(i, r.Context()) {
					break
				}
				continue
			}
			// 聚合期间 stats 看到的 usage.quota / thinking 与流式路径同口径。
			if _, pct, resetAt, ok := stats.Quota(); ok {
				h.cfg.Pool.NoteModelQuota(acct.UID, curModel, pct, resetAt)
			}
			if n, ok := stats.Thinking(); ok {
				st.think = n
			}
			st.ttfb = stats.TTFB()
		}
		resp := pseudoResp
		if !peek.Stream {
			var aerr error
			resp, aerr = upstream.Aggregate(rc)
			rc.Close()
			if aerr != nil {
				// A rejected/invalid aggregate is not proof that the cached shape works.
				h.rescue.forget(rescueKeyOf())
				recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				// 调用方先走了（前置 CDN 回源超时、AsyncOpenAI 类客户端 timeout、用户点停止）：
				// 上游当时还在正常输出，网关也没出错。此前一律记 502 upstream_parse，把别人掐断
				// 报成上游故障——线上一天 11 次，全部恰好 total=15.0s、tok=-、do=1~3s（上游头已回、
				// 正文还在流），src 全是 43.174/43.175 的 EdgeOne 回源节点。
				// 实测（2026-10-29）：EdgeOne 回源默认 15s 超时，直连与非 EdgeOne 入口同请求 39.4s / 16.8s 均 200。
				// 499 = nginx 的 client closed request，与真 5xx 一眼可分；不写响应体（连接已关）。
				// 文案保留错误原文（含 "context canceled"），错误汇总按「客户端中断/info」归类。
				if cerr := r.Context().Err(); cerr != nil {
					log.Printf("WARN: [server] sync acct=%s model=%s: 调用方断开（%v），上游输出已丢弃（CDN 回源超时常见于 EdgeOne 默认 15s）",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, cerr)
					st.status = 499
					st.outcome = reqlog.OutcomeInterrupted
					return
				}
				// 流内业务/额度错误帧（HTTP 200 内嵌，见 upstream.StreamFrameError）：
				// 聚合体没有任何正文/推理/工具调用，客户端一个字节都没收到，这次尝试
				// 对客户端无痕——按首帧否决同口径处置账号并换号，而不是把 200 空成功
				// 写回去（修复前额度错误被静默吞掉，账号不罚也不换）。
				var fe *upstream.StreamFrameError
				if errors.As(aerr, &fe) {
					kind := fe.Kind()
					st.status = http.StatusServiceUnavailable
					st.outcome = reqlog.OutcomeStreamError
					if kind == upstream.ErrContentBlocked {
						h.rescue.forget(rescueKeyOf())
						rescueInvalidated = true
					}
					if _, requestLevel := requestErrorCodes[kind]; requestLevel {
						// 请求级错误与账号无关：只释放租约、不解绑会话，
						// 与 HTTP ≥400 / 首帧否决路径同口径。
						failKeepBinding(acct.UID)
					} else {
						fail(acct.UID)
					}
					if code, ok := requestErrorCodes[kind]; ok {
						log.Printf("WARN: [server] sync acct=%s model=%s: request-level error frame kind=%s payload=%s (not rotating)",
							logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
						writeOpenAIErrorHint(w, http.StatusBadRequest, code, fe.Payload,
							h.hintOf(kind, fe.Payload, bareModel, reqHasImage, nil))
						st.status = http.StatusBadRequest
						st.outcome = reqlog.OutcomeHTTPError
						return
					}
					// 与 HTTP ≥400 路径同口径：模型级冷却按本轮实际出站的模型记账。
					h.applyErrorPolicy(acct.UID, kind, fe.Payload, curModel, nil)
					if kind == upstream.ErrSoftRate {
						source := ratelimit.LimitSourceUpstream429
						code := 429
						if upstream.IsModelRateLimit(fe.Payload) {
							source, code = ratelimit.LimitSourceUpstream6004, 6004
						}
						resetAt, _ := upstream.ParseRateReset(fe.Payload)
						h.recordUpstreamLimitEvent(realm, acct.UID, curModel, source, code, fe.Payload, resetAt)
					}
					if kind == upstream.ErrSoftRate && upstream.IsModelRateLimit(fe.Payload) &&
						!upstream.IsModelBusy(fe.Payload) && curModel == "deepseek-v4.1-flash" && tryPoolQuotaFallback(fallbackTo()) {
						i--
						continue
					}
					lastErr = &upstream.Error{Kind: kind, Msg: fe.Payload}
					log.Printf("WARN: [server] sync acct=%s model=%s: upstream error frame kind=%s payload=%s (rotating)",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
					// 11140 风控限制与 HTTP / 首帧否决路径同口径：就地停手，
					// 不把下一个号也送进去。
					if h.noteRestriction(acct, kind, fe.Payload) {
						break
					}
					if !rotateBackoff(i, r.Context()) {
						break // ctx 取消：终止轮转（流内错误帧换号退避）
					}
					continue
				}
				// 上游流解析失败：客户端还没看到任何输出，回 502 并告知原因。
				// 与流式空流那条 WARN 对称——此前这条只写响应不落日志，运维侧只能看到
				// 一行 sync 502，无从判断是上游空体还是别的（同一失败在流式路径有 WARN）。
				log.Printf("WARN: [server] sync acct=%s model=%s: upstream parse failed: %v", logfmt.Label(acct.UID, acct.Nickname), bareModel, aerr)
				writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", aerr.Error())
				st.status = http.StatusBadGateway
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
		}
		// 空截断救援（见 starved.go）：额度被思考吃光、正文零字节。非流式这一侧
		// 没有 continueReader，救援在这里做——同预算关思考重发一次、重新聚合。
		// billUsage 救援重发成功时两次调用 usage 的纯求和（记账口径，与流式 continueReader.billed
		// 同理）：被丢弃的首个聚合体也是一次计费的上游调用。nil = 只有一次调用，按 resp 记。
		var billUsage map[string]any
		if aggregateStarved(resp) && bodyHasOutputLimit(body) {
			if rb, ok := starvedRetryBodyWithFloor(body, h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), curModel, hopTiming.Effort)); ok {
				if rc2, st2, _, e2 := h.cfg.Upstream.ChatStreamContext(r.Context(), acct, rb, clientIP, chatMeta, nil); e2 == nil && st2 < 400 && rc2 != nil {
					if resp2, e3 := upstream.Aggregate(rc2); e3 == nil {
						rc2.Close()
						// 客户端只收到救援这次的内容，看到的 usage 也只是这次的；记账两次相加。
						u1, _ := resp["usage"].(map[string]any)
						u2, _ := resp2["usage"].(map[string]any)
						if u1 != nil || u2 != nil {
							billUsage = sumUsage(sumUsage(nil, u1), u2)
						}
						resp = resp2
						log.Printf("INFO: [starved] non-stream acct=%s model=%s: 预算被思考吃光（正文 0B）→ 同额度关思考重发成功",
							logfmt.Label(acct.UID, acct.Nickname), bareModel)
					} else {
						rc2.Close()
						log.Printf("WARN: [starved] non-stream acct=%s model=%s: 重发聚合失败: %v",
							logfmt.Label(acct.UID, acct.Nickname), bareModel, e3)
					}
				} else {
					if rc2 != nil {
						rc2.Close()
					}
					log.Printf("WARN: [starved] non-stream acct=%s model=%s: 关思考重发失败（status=%d err=%v）→ 保留原截断响应",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, st2, e2)
				}
			}
		}
		// 非流式路径不会经过 continueReader。浏览器完成控制标记如果被当成
		// 普通正文返回，Codex 会把回合直接判完成；这里做同样的单次续写保护。
		if marker := browserCompleteAggregateText(resp); marker != "" {
			declared, toolTurn := bodyToolShape(body)
			if declared || toolTurn {
				if rb, ok := browserCompleteRetryBody(body, resp,
					h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), curModel, hopTiming.Effort)); ok {
					if rc2, st2, _, e2 := h.cfg.Upstream.ChatStreamContext(r.Context(), acct, rb, clientIP, chatMeta, nil); e2 == nil && st2 < 400 && rc2 != nil {
						if resp2, e3 := upstream.Aggregate(rc2); e3 == nil {
							rc2.Close()
							u1, _ := resp["usage"].(map[string]any)
							u2, _ := resp2["usage"].(map[string]any)
							if u1 != nil || u2 != nil {
								billUsage = sumUsage(sumUsage(nil, u1), u2)
							}
							resp = resp2
							log.Printf("INFO: [browser-complete] non-stream acct=%s model=%s: 检测到独立浏览器完成控制标记 → 续写一次真正任务",
								logfmt.Label(acct.UID, acct.Nickname), bareModel)
						} else {
							rc2.Close()
							log.Printf("WARN: [browser-complete] non-stream acct=%s model=%s: 续写聚合失败: %v",
								logfmt.Label(acct.UID, acct.Nickname), bareModel, e3)
						}
					} else if rc2 != nil {
						rc2.Close()
						log.Printf("WARN: [browser-complete] non-stream acct=%s model=%s: 续写请求失败（status=%d err=%v）→ 保留原始响应",
							logfmt.Label(acct.UID, acct.Nickname), bareModel, st2, e2)
					}
				}
			}
		}
		// 标记修复（非流式）：把正文里的原生工具调用标记还原成 message.tool_calls。
		// 只在「没有结构化 tool_calls」且「finish_reason 为 stop」时生效（见 dsml.go）；
		// 名单为空时走弱判定（tools 声明在中转环节丢失是常态）。
		mrepair := upstream.RepairAggregatedResponse(resp, declaredTools, true)
		if n := mrepair.Converted(); n > 0 {
			log.Printf("INFO: [server] non-stream model=%s: repaired %d native tool call(s) from assistant text (tool names known=%d)",
				bareModel, n, len(declaredTools))
		} else if m := mrepair.Seen(); m > 0 {
			log.Printf("WARN: [server] non-stream model=%s: saw %d native tool call block(s) but repaired none (tool names known=%d)",
				bareModel, m, len(declaredTools))
		}
		// issue #44 观测（非流式）：与流式同口径记下声明数与实际调用数。
		st.toolsDeclared = len(declaredTools)
		st.toolCalls = toolCallCount(resp)
		ud := usageDeltaFromResponse(resp)
		credit, total, hasCredit := usageCreditTotal(resp)
		if billUsage != nil {
			ud, credit, total, hasCredit = billedDelta(billUsage)
		}
		recordAttempt(acct.UID, ud, credit, hasCredit, attemptStarted, 0)
		// 模型名回显（issue #30，与流式 WithModelEcho 同语义）：聚合体的 model
		// 覆写回客户端原发名，严格校验客户端不当场报错。
		if modelEcho != "" {
			resp["model"] = modelEcho
		}
		learnRescue()
		if peek.Stream {
			if serr := upstream.SynthesizeStream(w, resp, upstream.WithModelEcho(modelEcho)); serr != nil {
				// 写失败基本是客户端已断开（CDN 回源超时/用户停止）；与流式路径同口径记 499。
				log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 合成 SSE 写出失败: %v",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, serr)
				st.status = 499
				st.outcome = reqlog.OutcomeInterrupted
				return
			}
		} else {
			writeJSON(w, http.StatusOK, resp)
		}
		st.status = http.StatusOK
		st.outcome = reqlog.OutcomeSuccess
		// 非流式（含伪流式聚合）同样要认异常终态：上游在聚合体里用 abort/error 收尾，
		// 此前这里无条件记 success（面板查不到失败请求，issue #432）。
		st.finishReason = responseFinishReason(resp)
		if abnormalFinishReason(st.finishReason) {
			if r.Context().Err() != nil {
				st.outcome = reqlog.OutcomeInterrupted
			} else {
				st.outcome = reqlog.OutcomeStreamError
			}
		}
		st.toks = completionTokens(resp)
		if ud.HasCacheTokens {
			st.cacheHit, st.cacheMiss, st.hasCache = int(ud.CacheHitTokens), int(ud.CacheMissTokens), true
		}
		// WARN 信号（issue #92 同步）：与流式路径同口径（st.promptTokens 已由
		// recordAttempt 按本次观测填入）。
		served := attemptModel(curModel, bareModel, peek.Model)
		if st.hasCache {
			cacheMissWarn.noteCacheTokens(served, st.promptTokens, int64(st.cacheHit), int64(st.cacheMiss),
				acct.UID, logfmt.Label(acct.UID, acct.Nickname), bindKey, h.sessionTTL())
		}
		// 成本账本（非流式）：从聚合响应的 usage 取 credit 与 token 总数。
		if hasCredit {
			st.credit, st.hasCredit = credit, true
			h.cfg.Pool.NoteModelCost(acct.UID, served, credit, total)
		}
		return
	}
	// 末端错误透传（error-passthrough）：上游返回的错误原样透传，不再规范化成固定文案。
	// 上游返回（*upstream.Error）→ error.message 装**上游 body 原文**（code/msg/
	// requestId 原样保留）。HTTP 状态码按 OpenAI 兼容口径映射类别：ErrSoftRate → 429
	// （限流语义、客户端应等待重试），其余保持 503。本地调度类错误（无可用账号/
	// 传输层抖动/非上游返回的 lastErr）→ 保留自有文案 no_healthy_account（本地错误
	// 没有上游原文可透传，不编造）。
	status := http.StatusServiceUnavailable
	code := "no_healthy_account"
	msg := "all accounts are temporarily unavailable, please retry later"
	// quota：积分耗尽专用形态（429 + type/code 同为 insufficient_quota，OpenAI
	// 自己的 quota 错误口径；客户端据此不重试）。
	quota := false
	// quotaCode 非 0 时用「上游业务码」形态回 429（code 透出上游的 6004/6000，
	// message 装上游原文）：客户端本来就按业务码判能不能重试，包成 insufficient_quota
	// 字符串反而让各家各猜一套（见 modelBlockAllQuota 分支）。
	quotaCode := 0
	// gateway_hint（末端透传）：上游错误按 Kind + 原文 + 请求形态判定；本地调度类
	// 错误（无上游原文）走 noHealthyHint —— 裸名落错域时改写成带前缀的指引。
	hint := h.noHealthyHint(routeModel, realm, bareModel)
	// upstreamMsgPassed 记录 error.message 是否已被上游原文占据：模型级阻塞分支
	// 据此决定要不要覆盖 msg（上游原文优先，含 requestId）。
	upstreamMsgPassed := false
	// retryAfterSec 非 0 时写 Retry-After 头：只有「全池该模型只是忙/被限流」
	// 这种可重试形态才有意义（见下方 modelBlock 分支）。
	retryAfterSec := 0
	var ue *upstream.Error
	if errors.As(lastErr, &ue) {
		hint = h.hintOf(ue.Kind, ue.Msg, bareModel, reqHasImage, ue)
		switch ue.Kind {
		case upstream.ErrSoftRate:
			status = http.StatusTooManyRequests
			code = "rate_limit_exceeded"
			msg = "rate limited: all accounts are cooling down, please wait a moment and try again"
		case upstream.ErrUpstreamBusy:
			// 6020/6021 渠道级排队/容量满载：轮转已耗尽（本请求每个号都撞同一堵墙）。
			// 回 429 + Retry-After（上游 data.retry_after，缺省 5s，封顶 maxRetryAfterSec）
			// 而不是 503：上游对这两个形态本身回 429（6020 带 retry_after=40），透传
			// 原状态让下游按 OpenAI 限流语义重试——WorkBuddy CLI 对 429 自动睡后重发
			//（官方排队语义），对 503 直接中断任务（2026-10-28 生产实案）。上游原文
			//（requestId / queue_position）仍在 message 原样透传，供客户端日志定位。
			status = http.StatusTooManyRequests
			code = "upstream_busy"
			msg = "upstream queue is full; retry after a short wait"
			if upstream.IsProviderOverloaded(ue.Msg) {
				// 11134 不是排队：本地兜底文案（上游原文为空时才用得上）照实说供应商过载。
				msg = "upstream model provider is temporarily overloaded; retry after a short wait or switch to another model"
			}
			if ue.RetryAfter > 0 {
				if secs := int(math.Ceil(ue.RetryAfter.Seconds())); secs > 0 {
					retryAfterSec = secs
					if retryAfterSec > maxRetryAfterSec {
						retryAfterSec = maxRetryAfterSec
					}
				}
			}
			if retryAfterSec == 0 {
				retryAfterSec = 5 // 上游未给口径时的本地兜底（沿用旧 fail-fast 分支的 5s）
			}
		case upstream.ErrHardCredit:
			// 14018/402：积分耗尽。429 + insufficient_quota，message 优先上游
			// 原文（含购买链接；下方统一覆盖）。
			status, quota = http.StatusTooManyRequests, true
			msg = hardCreditMessage
		case upstream.ErrWafBlock:
			if h.wafIP.active() {
				// IP 级拦截措辞（fail-fast 终止路径）：网关出口 IP 被 WAF 拦截、
				// 轮转已止损、窗口过后自动解除。客户端提前重试无意义（换号不换 IP）；
				// 有上游原文时原文优先（下方统一）。
				code = "waf_ip_blocked"
				msg = "waf ip-level block: upstream firewall is blocking the gateway IP, rotation stopped; retry after the block window expires"
			}
		case upstream.ErrModelMissing, upstream.ErrModelBlocked:
			// 11102「该模型 id 上游不存在」：上游原文（下方统一透传）已经写清了原因，
			// 换号无用（模型级，实测全池一字不差）；11158 是「该账号类型无权限」，
			// 也走同一 code。两种情况都不该给 no_healthy_account —— 那是"服务端过载"
			// 的语义，客户端据此会不断重试（#81 里就是 503 → 客户端自动重试 5 次），
			// 而真正该做的是换个模型（11102）或换个有权限的号（11158）。
			// 用 400 + 明确的 code 把不可重试的性质讲清楚。（吸收上游 44d6e04）
			code = "model_unavailable"
			status = http.StatusBadRequest
		}
		if s := strings.TrimSpace(ue.Msg); s != "" {
			// 上游原文优先：透传 code/msg/requestId，不拼接本地前缀。
			msg = s
			upstreamMsgPassed = true
		}
	}
	// 模型级阻塞覆盖上面的通用文案（上游原文优先，本地信息进 hint）。
	// 为什么能覆盖 code 而不丢信息：modelBlock.Reason 就是 BlockModelBackoff 存下的
	// 上游原因，已在 hint 里原样带出，所以覆盖 message 不会丢掉上游信息，反而补上
	// 了上游不会告诉客户端的两件事——「有几个号被挡」和「最早什么时候解封」。
	//
	// 用 400 而非 503：这是"你选的这个模型当前不可用"，不是"服务端暂时过载"。
	// 换号重试必然同样失败，客户端不该按可重试错误处理。
	// 积分耗尽细化（fork 自有）：与上面的 errors.As 分支互斥（无上游原文时才成立），
	// 且优先于模型级阻塞——池里一个号都试不出来时，「没积分」比「换模型」更准确。
	// 轮转耗尽 / WAF 止损等其它退出路径不经过选号失败分支，modelBlock 还是零值：
	// 在这里补一次快照。否则同一件「全池该模型只是忙」的事，走选号失败是
	// 503 model_busy + Retry-After，走轮转耗尽却是 429 rate_limit_exceeded 且没有
	// Retry-After（MaxRotate=1 时必现）。
	if !modelBlock.Blocked {
		modelBlock = h.cfg.Pool.ModelBlockedForRealm(curModel, realm)
	}
	// 长时间额度窗口的结构化字段（对齐上游 unavailable_pool）：全池该模型被「用量
	// 配额」挡住，且最早解封在 10 分钟以外。响应带 reset_at（Unix 秒），客户端
	// （Hermes 等）可立即展示真实重置时刻，而不是按默认退避空转。
	//
	// retryable:false 只给「我们自己按窗口百分比停的车」：那是这个模型的额度真的到顶，
	// 等窗口过去才行。上游 6000/6004 是模型级限流，换模型就能继续跑，标成不可重试会把
	// 客户端整轮打死——它们只带 reset_at，重试语义交给 429 本身。
	//
	// 只在「本次没有上游错误」或「最后一次失败就是 6004 软限流」时取：余额耗尽
	// （14018/ErrHardCredit）有自己的恢复口径（签到/加量包），不能挂上模型窗口的
	// 重置时间；14003 瞬时繁忙也被 modelBlockAllQuota 排除（IsModelBusy）。
	var quotaFields map[string]any
	if ue == nil || ue.Kind == upstream.ErrSoftRate {
		if modelBlockAllQuota(modelBlock) || modelBlockAllWindowQuota(modelBlock) {
			quotaFields = modelQuotaWindowFields(modelBlock.Until, modelBlockAllWindowQuota(modelBlock))
		}
	}
	if ue == nil && h.cfg.Pool != nil && h.cfg.Pool.AllHardCreditForRealm(realm) {
		// 池里一个可试的号都没有，且挡路的全是余额耗尽冷却：把笼统的「无可用账号」
		// 细化成积分耗尽语义——客户端对着必然失败的请求重试只是白等。
		status, quota = http.StatusTooManyRequests, true
		msg = hardCreditMessage
		hint = upstream.GatewayHint(upstream.ErrHardCredit, "", upstream.HintContext{})
	} else if ue == nil && modelBlockAllWindowQuota(modelBlock) {
		// 全池该模型都是「我们自己按窗口百分比提前停的」（#305）：额度确实要等窗口
		// 重置，但 6004 的业务码不是上游给的，不冒充——用网关自己的 429 额度语义。
		// 排在余额耗尽之后：一个号连积分都没了，比「窗口快用完」更根本。
		status, quota = http.StatusTooManyRequests, true
		msg = "every account's free window for this model is nearly used up; retry after the window resets"
		hint = fmt.Sprintf("model_quota_window: %d account(s) parked until their window resets", modelBlock.Count)
		if !modelBlock.Until.IsZero() {
			hint += "; earliest at " + modelBlock.Until.Format(time.RFC3339)
		}
	} else if ue == nil && modelBlockAllQuota(modelBlock) {
		// 全池该模型的锁都是「用量配额」（6004/6000：上游明说用量已超出频率限制、
		// 将在某时刻重置）。重置前重试**必然同样失败**，所以按配额语义回 429 + 上游
		// 原文，且**不发 Retry-After**：客户端普遍把它当「睡多久」的指令（codebuddy
		// CLI 直接 delayMs = retry-after×1000，不设上限），把几十分钟的冷却原样报
		// 出去就是客户端静默挂起——比报错更难排查。
		// 与下面 14003 的可重试分支互补：那个是瞬时繁忙（等就有效），这个是额度窗口
		// （等到重置前都无效）。
		status, quotaCode = http.StatusTooManyRequests, modelQuotaCode(modelBlock.Reason)
		msg = "model usage limit reached on every account; retry after the quota window resets"
		if s := strings.TrimSpace(modelBlock.Reason); s != "" {
			msg = s // 上游原文（含 code 6004 / 重置时刻 / requestId）
		}
		hint = fmt.Sprintf("model_quota: %d account(s) hit this model's usage limit", modelBlock.Count)
		if !modelBlock.Until.IsZero() {
			hint += "; resets at " + modelBlock.Until.Format(time.RFC3339)
		}
	} else if modelBlockAllSoftRate(modelBlock) {
		status = http.StatusTooManyRequests
		code = "rate_limit_exceeded"
		msg = "this model is rate limited on every account; wait for cooldown or choose another model"
		hint = fmt.Sprintf("model_rate_limit: %d account(s) cooling down this model", modelBlock.Count)
		if !modelBlock.Until.IsZero() {
			hint += "; earliest unblock at " + modelBlock.Until.Format(time.RFC3339)
		}
	} else if modelBlock.Blocked && modelBlockIsTransient(modelBlock.Reason) {
		// 全池该模型只是「忙」（14003：模型繁忙，等一等就好）；6004/6000 的用量配额
		// 已在上面按不可重试处置，走到这里的是「等有意义」的那一类。
		// 不是「这个模型不存在或这个号型不允许」——上游对这两种的处置完全不同：
		// 忙是该等（官方客户端就是这么做的：查 /v2/chat/queue/status 排队），
		// 而模型级 11102/11158 是换模型才有用。
		//
		// 此前一律回 400 model_unavailable，客户端（DeepSeek Harness / Codex 等）
		// 据此判定「模型被杀、重试无意义」，高峰期就表现为「DeepSeek 用不了」，
		// 而官方客户端同一时刻还在排队等结果（issue #24）。这里改成可重试语义：
		// 503 + Retry-After（= 最早解封时刻）+ code=model_busy，客户端按头等待重试。
		code = "model_busy"
		status = http.StatusServiceUnavailable
		if !upstreamMsgPassed {
			msg = "model is temporarily busy on every account (per-model cooldown); retry after the cooldown window"
		}
		hint = fmt.Sprintf("model_busy: %d account(s) cooling down this model", modelBlock.Count)
		if !modelBlock.Until.IsZero() {
			if d := time.Until(modelBlock.Until); d > 0 {
				secs := int(math.Ceil(d.Seconds()))
				retryAfterSec = secs
				if retryAfterSec > maxRetryAfterSec {
					retryAfterSec = maxRetryAfterSec // 头是「睡多久」的指令，见常量注释
				}
				hint += fmt.Sprintf("; earliest unblock in %ds", secs)
			}
		}
		if s := strings.TrimSpace(modelBlock.Reason); s != "" {
			hint += "; upstream: " + s
		}
	} else if modelBlock.Blocked {
		code = "model_unavailable"
		// 有上游原文时保留它（含 requestId，用户要拿去向上游反馈），只把"有几个号
		// 被挡、最早何时解封"这类本地调度信息放进 gateway_hint。
		if !upstreamMsgPassed {
			msg = "model is unavailable on every account (per-model cooldown), try another model"
		}
		hint = fmt.Sprintf("model_blocked: %d account(s) cooling down this model", modelBlock.Count)
		if !modelBlock.Until.IsZero() {
			hint += "; earliest unblock at " + modelBlock.Until.Format(time.RFC3339)
		}
		if s := strings.TrimSpace(modelBlock.Reason); s != "" {
			hint += "; upstream: " + s
		}
		status = http.StatusBadRequest
	}
	// 模型规则兜底：池里有号、号也健康，但本域所有账号都被人工规则挡住了这个模型。
	// 规则不会自愈（与模型级冷却不同），落到 no_healthy_account（503）会被客户端当成
	// 上游抖动反复重试；这里回 400 + 可辨识 code，让调用方知道"换模型才有用"。
	if code == "no_healthy_account" && h.cfg.Pool != nil {
		if blocked, eligible := h.cfg.Pool.RulesBlockedForRealm(curModel, realm); eligible > 0 && blocked == eligible {
			status, code = http.StatusBadRequest, "model_not_allowed"
			quota, quotaCode = false, 0
			msg = "this model is not allowed for any account in this group (model rules); try another model"
			hint = fmt.Sprintf("model_rules: %d/%d account(s) blocked by model rules", blocked, eligible)
		}
	}
	// 成因拆解（issue #276）：有号却选不到时，把五类计数直接塞进 gateway_hint —— 用户
	// 不必登服务器翻日志就知道该充钱（reserve）、调阈值（floor）、提并发（in_flight_full）
	// 还是等冷却（cooling）。同一件事此前只有一个 no_healthy_account。
	// 全池在途占满（issue #316）：号是好的，只是每个号都跑满了 max_in_flight。回 503
	// no_healthy_account 等于说「服务挂了」，下游按服务不可用重试反而把槽位压得更满
	// （报告人实测下游 660 次重试 vs 网关 38 次拒绝）。改 429 + Retry-After：标准
	// 「过载，稍后重试」语义，客户端会照着头退避而不是盲目 4 连击。
	// shortcut: Retry-After 固定 5s，不按实际在途时长估算；持续撞满说明并发上限偏小，
	// 该调 pool.max_in_flight，而不是等这一秒。
	if code == "no_healthy_account" && onlyInFlightFull(noPick) {
		status, code = http.StatusTooManyRequests, "pool_busy"
		msg = "all accounts are busy with in-flight requests; retry after a short wait"
		hint = fmt.Sprintf("pool_busy: %d account(s) at max in-flight (pool.max_in_flight); the accounts themselves are fine", noPick.InFlightFull)
		retryAfterSec = poolBusyRetryAfterSec
		quota, quotaCode = false, 0
	}
	if (code == "no_healthy_account" || code == "pool_busy") && noPick.Total > 0 {
		if hint != "" {
			hint += "; "
		}
		hint += "no_pick{" + noPick.String() + "}"
	}
	if proxypool.IsError(lastErr) {
		status, code, msg, hint = http.StatusServiceUnavailable, "proxy_unavailable", lastErr.Error(), ""
		retryAfterSec, quotaCode, quota = 0, 0, false
	}
	if noPickFailed {
		h.logNoSelectable(realm, curModel, status, code, noPick)
	}
	if retryAfterSec > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
	}
	switch {
	case quotaCode != 0:
		writeModelQuotaError(w, quotaCode, msg, hint, quotaFields)
	case quota:
		writeOpenAIQuotaError(w, msg, hint, quotaFields)
	case code == "upstream_busy":
		// 排队错误：响应头已提交时写成客户端能识别的可重试形态，见 writeUpstreamBusyError。
		writeUpstreamBusyError(w, retryAfterSec, msg, hint)
	default:
		writeOpenAIErrorHint(w, status, code, msg, hint, quotaFields)
	}
	st.status = status
	// 上游流级失败（首帧否决 / 流内 error 帧）的观测是 stream_error：客户端拿到 503
	// 只是「网关没能提交流」的结果，不是另一类故障，别在这里洗成 http_error。
	// 客户端主动断连（interrupted）同理：人走了不是网关的 HTTP 错误，别洗成
	// http_error 混进失败统计。
	if st.outcome != reqlog.OutcomeStreamError && st.outcome != reqlog.OutcomeInterrupted {
		st.outcome = reqlog.OutcomeHTTPError
	}
}

// hardCreditMessage 池内无号可试、原因全是积分耗尽时的自有文案（无上游原文可
// 透传的场合；与 gateway_hint 并列，不重复 hint 的「等签到恢复」指向）。
const hardCreditMessage = "all accounts have exhausted upstream credits; retry after credits are restored (daily check-in or add-on packs)"

// maxRetryAfterSec Retry-After 上报上限（秒，10 分钟）。客户端普遍把该头当成
// 「睡多久」的指令（codebuddy CLI 直接 delayMs = retry-after×1000，不设上限），
// 把几十分钟的冷却原样报出去等于让客户端静默挂起；超过上限按上限报，到点重试
// 再拿一次 503 即可（只是选号失败，不打上游）。
const maxRetryAfterSec = 600

// poolBusyRetryAfterSec 全池在途占满时的 Retry-After（秒）。固定值：名额是随请求收尾
// 释放的，无法预估何时空出来；5s 与 upstream_busy 缺省口径一致，够一次对话收尾。
const poolBusyRetryAfterSec = 5

// onlyInFlightFull 本域账号只是「在途名额占满」，没有任何别的拦路成因。
// tried 不在判据里：本轮已试过的号同样是「正在忙」，不该把结论拉回 no_healthy_account。
func onlyInFlightFull(n pool.NoPick) bool {
	return n.InFlightFull > 0 && n.Healthy == 0 && n.Cooling == 0 && n.Paused == 0 &&
		n.Disabled == 0 && n.RulesBlocked == 0 && n.Reserve == 0 && n.Floor == 0
}

// modelBlockIsTransient 判断模型级冷却的原因是「暂时忙/被限流」还是「确定性拒绝」。
//
// 依据是写冷却时存下的 Reason 原文（pool.CooldownModelBusy / CooldownSoftForModel
// 写入，来源就是上游 body）：
//   - 瞬时（可重试）：14003「模型繁忙」、6004「模型限流」；
//   - 确定性（换模型才有效）：11102「该后端无此模型」、11158「号型不允许」。
//
// 6004/6000 的用量配额在调用点已先被 modelBlockAllQuota 判成不可重试，这里保留
// 6004 标记只作兜底（如 6004 与 11102 混锁）。
//
// 两者此前都回 400 model_unavailable，等于把高峰期的一次忙判成「模型永久不可用」，
// 客户端据此不重试——官方客户端同一时刻还在 /v2/chat/queue/status 排队（issue #24）。
func modelBlockIsTransient(reason string) bool {
	s := strings.ToLower(reason)
	if s == "" {
		return false
	}
	for _, marker := range []string{"14003", "6004", "model busy", "model rate limit", "rate limit"} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// modelBlockAllSoftRate 将普通模型限流与模型不存在、无权限和瞬时繁忙区分。
func modelBlockAllSoftRate(blk pool.ModelBlockStatus) bool {
	if !blk.Blocked || len(blk.Reasons) == 0 {
		return false
	}
	for _, reason := range blk.Reasons {
		if !strings.HasPrefix(reason, "429 model rate limit") &&
			(!upstream.IsModelRateLimit(reason) || upstream.IsModelBusy(reason)) {
			return false
		}
	}
	return true
}

// modelBlockAllQuota 报告「全池该模型被挡」是否清一色是「用量配额」型：上游 6004/6000
// 明说用量已超出频率限制、将在某时刻重置。这类锁在重置前重试必然同样失败，客户端
// 该立刻报错（换模型/等额度），而不是像 14003 那样等着重试。
//
// 判据复用 upstream 既有分类：IsModelRateLimit 命中 6004/14003/6000，IsModelBusy
// 只认 14003——「是模型级限流、但不是瞬时繁忙」即用量配额。锁因不是上游原文
// （如本地标记串）时不认，保持旧的兜底行为。
// modelBlockAllWindowQuota 报告「全池该模型被挡」是否清一色是 pool.NoteModelQuota 提前
// 停的车（Reason 带 QuotaWindowReasonPrefix）。与 modelBlockAllQuota 分开是因为那个
// 函数认的是上游业务码原文；我们自己的停车没有上游 code，只能靠自己的前缀识别。
func modelBlockAllWindowQuota(blk pool.ModelBlockStatus) bool {
	if !blk.Blocked || len(blk.Reasons) == 0 {
		return false
	}
	for _, r := range blk.Reasons {
		if !strings.HasPrefix(r, pool.QuotaWindowReasonPrefix) {
			return false
		}
	}
	return true
}

func modelBlockAllQuota(blk pool.ModelBlockStatus) bool {
	if !blk.Blocked || len(blk.Reasons) == 0 {
		return false
	}
	for _, r := range blk.Reasons {
		if !upstream.IsModelRateLimit(r) || upstream.IsModelBusy(r) {
			return false
		}
	}
	return true
}

// quotaWindowNotRetryableAfter 额度窗口剩余超过该时长才算「这一轮等不到」。
// 10 分钟对齐上游 unavailable_pool 的判据：窗口只剩几分钟时正常退避就能等到，
// 标 retryable:false 反而会让客户端放弃本可恢复的重试。
const quotaWindowNotRetryableAfter = 10 * time.Minute

// modelQuotaWindowFields 组装「长时间额度窗口」的结构化字段：reset_at 是最早解封
// 时刻（Unix 秒，与上游 unavailable_pool 同口径）；notRetryable 时另带 retryable:false。
//
// Until 零值（上游没给重置时刻）或剩余不足 quotaWindowNotRetryableAfter 时返回 nil：
// 宁可让客户端按普通可重试处理，也不谎报一个它其实等得到的窗口。
func modelQuotaWindowFields(until time.Time, notRetryable bool) map[string]any {
	if until.IsZero() || time.Until(until) <= quotaWindowNotRetryableAfter {
		return nil
	}
	fields := map[string]any{"reset_at": until.Unix()}
	if notRetryable {
		fields["retryable"] = false
	}
	return fields
}

// modelQuotaCode 返回锁因里的用量配额业务码：6000（kimi 系「用量频率限制」，
// 带换模型提示）与 6004（「使用量已超出频率限制」）同族不同码，按原文区分。
// 两者都是 modelBlockAllQuota 认可的形态，识别不到时按 6004 兜底。
func modelQuotaCode(reason string) int {
	if upstream.HasCodeMarker(reason, "6000") {
		return 6000
	}
	return 6004
}

// tokensPerSecond 计算吐字速率（token/s），返回 (速率, 是否有意义)。（吸收上游 8b18ab8）
//
// 分母用「生成耗时」= 端到端耗时 - 首 token 等待（TTFB），不是端到端耗时。
//
// 为什么要减：不减的话，首 token 等待越长、报告速率被压得越低。同一模型换个
// 上游或网络，TTFB 从 0.3s 涨到 2s，速率能凭空掉一半——读起来像"模型变慢了"，
// 其实只是排队久了（issue #34，维护者也确认速率计算没减首 token 到达时间）。
//
// ttfb<=0 表示没有观测：非流式回复天然没有「首个 data 帧」（日志里那一列记的是
// "-"），也因此拿不到「生成段」。此时**不报速率**（ok=false）：总时长里混着预填
// （实测 RikkaHub 那种 35 万 token 提示、60 个输出 token 的请求，端到端口径只有
// 16~90 tok/s，读起来像模型慢，其实全是在处理提示）。不报比报一个不可比的数诚实。
//
// 同理，ttfb 不小于总耗时时（时钟粒度、或 TTFB 落在计时终点之后）退回端到端耗时，
// 避免零/负分母。token 数为负哨兵值（-1 = 观测缺失）时返回 false。
//
// 扣除后不足 minGenWindow 也退回端到端（吸收上游 e05edb7，issue #127）：ttfb 量的是
// 「首个 SSE 帧到达」，当上游把整个响应攒到最后一次性下发（假流式/中间层攒批刷新——
// 首帧与末帧几乎同时到）时，total−ttfb 只剩几毫秒，拿它当分母会把几百 token 除成
// 上万 tok/s 的幻数。这种形态下「生成时长」根本不可测，诚实的分母只有端到端。
//
// minGenWindow 只拦住「毫秒级」的那个极端；窗口落在 200ms～几百 ms 的「长 TTFB +
// 一次回吐」仍会除出幻数（issue #445 实测：TTFB 34.005s、总 34.256s、1554 token →
// 6191 tok/s，把只有 10 条样本的小时均值拉到 857.5 tok/s）。因此再叠一道可信度守卫：
// 折算速率高过 maxPlausibleTPS、或 TTFB 超过生成窗口的 maxTTFBGenRatio 倍，都视为
// 生成窗口不可测，同样退回端到端（与上面同一兜底语义：保留样本、不改 vn 计数）。
//
// 用量账本（handler）与控制台流水行（logging.go）都走这一个函数：两处各算一遍时
// 口径漂移过一次（流水行漏扣 TTFB、与面板数字对不上），共用是防再次分叉的唯一办法。
func tokensPerSecond(completionTokens int64, total, ttfb time.Duration) (float64, bool) {
	if completionTokens < 0 || total <= 0 || ttfb <= 0 {
		return 0, false
	}
	gen := total
	if g := total - ttfb; g >= minGenWindow {
		rate := float64(completionTokens) / g.Seconds()
		// 可信度守卫（issue #445）：速率或 TTFB/生成窗口比超出合理范围 → 窗口不可测。
		if ttfb <= maxTTFBGenRatio*g && rate <= maxPlausibleTPS {
			gen = g
		}
	}
	return float64(completionTokens) / gen.Seconds(), true
}

// minGenWindow 可信生成窗口的下限：扣除 TTFB 后剩余窗口不足该值即视为「生成时长
// 不可测」，退回端到端耗时（见 tokensPerSecond 注释，issue #127）。真流式下首帧到
// 末帧通常铺满剩余窗口，200ms 远低于正常生成时长，不影响真实快速输出（缓存命中后的
// 爆发）被如实报告。
const minGenWindow = 200 * time.Millisecond

// 生成窗口可信度上限（issue #445）。
//
// maxPlausibleTPS：单次响应能报出的合理速率上限（tok/s）。实测正常样本峰顶约
// 500 tok/s（12-26 18:39，4503ms 生成 2268 token）；攒批回吐的伪速率都在 850+，
// 600 给真实提速留了余量，又能兜住「TTFB 不算太离谱、但窗口仍太短」的样本。
//
// maxTTFBGenRatio：TTFB 超过生成窗口的这个倍数时，说明首帧等了太久、剩下那截
// 窗口不代表真实生成段（攒批样本多为 10~200 倍）。20 倍以内不动——短回答
// （如 10 token / TTFB 4.8s / 窗口 372ms，比值 12.9）应保留原读数。
const (
	maxPlausibleTPS = 600.0
	maxTTFBGenRatio = 20
)

// promptTooLongMessage 11115 透传 message：上游 body 原文（含真实 token 数/
// 上限值/requestId，客户端自行排查）；空 body 兜底为可读分类短文案（不编造原文）。
func promptTooLongMessage(body string) string {
	if strings.TrimSpace(body) == "" {
		return "prompt is too long"
	}
	return body
}

// billedDelta 把一份记账口径的 usage（多次上游调用的纯求和；nil = 没有观测）转成记账入参，
// 与非流式聚合体同一套解析与合法性闸门。
func billedDelta(u map[string]any) (delta pool.TokenUsageDelta, credit float64, total int, hasCredit bool) {
	if u == nil {
		return
	}
	resp := map[string]any{"usage": u}
	credit, total, hasCredit = usageCreditTotal(resp)
	return usageDeltaFromResponse(resp), credit, total, hasCredit
}

// usageCreditTotal 从聚合响应取 usage.credit 与 total_tokens（成本台账非流式入口）。
// 任一字段缺失/非法 → ok=false（不记录）。移植上游 PR #104。
func usageCreditTotal(resp map[string]any) (credit float64, total int, ok bool) {
	usage, _ := resp["usage"].(map[string]any)
	if usage == nil {
		return 0, 0, false
	}
	c, hasCredit := usage["credit"].(float64)
	t, hasTotal := usage["total_tokens"].(float64)
	parsedTotal, validTotal := parseUsageTotalTokens(t)
	if !validTotal {
		return 0, 0, false
	}
	if !validUsageCost(c, hasCredit, parsedTotal, hasTotal) {
		return 0, 0, false
	}
	return c, parsedTotal, true
}

// validUsageCredit 只接受「显式存在、有限、非负」的 credit：0 合法（= 上游确认免费）。
func validUsageCredit(credit float64, present bool) bool {
	return present && !math.IsNaN(credit) && !math.IsInf(credit, 0) && credit >= 0
}

// parseUsageTotalTokens 只接受落在 int 范围的有限正整数（小数/越界/NaN 一律拒绝）。
func parseUsageTotalTokens(total float64) (int, bool) {
	if math.IsNaN(total) || math.IsInf(total, 0) || total <= 0 || math.Trunc(total) != total {
		return 0, false
	}
	// 越界判定必须在 int 转换之前用 float 比较：arm64 的 float→int 越界转换饱和
	// （2^63 变成 MaxInt64），下面 float64(parsed) 的反向校验会被舍入等价骗过，
	// 越界入参被放行（x86 上绕回负数能被 parsed<=0 拦住，故 Linux CI 复现不了，
	// out_of_range_total 用例在 Apple Silicon 上必红）。token 数永远不会逼近 2^63，
	// 前置拒绝零误伤。
	if total >= float64(math.MaxInt64) {
		return 0, false
	}
	parsed := int(total)
	if parsed <= 0 || float64(parsed) != total {
		return 0, false
	}
	return parsed, true
}

// validUsageCost 计费闸门（流式与聚合共用）：credit 合法且 total 为有效正整数。
func validUsageCost(credit float64, hasCredit bool, total int, hasTotal bool) bool {
	return validUsageCredit(credit, hasCredit) && hasTotal && total > 0
}

// rotateBackoff 轮转间指数退避 + 抖动（WAF 403 修复 P0-2）：第 i 次轮转失败
// （continue 换号前）等待 backoffAfter(i)（500ms·2^i 封顶 8s，±25% 抖动），
// ctx 取消（客户端断连/优雅停机）返回 false——调用方立即终止轮转（客户端已走，
// 换号重试无意义）。退避是「换号前歇一下」让上游频控窗口滑过；正常单号请求
// （首次成功）不经过本函数，零开销。
func rotateBackoff(i int, ctx context.Context) bool {
	d := backoffAfter(i)
	if d <= 0 {
		return ctx.Err() == nil
	}
	if !sleepCtx(ctx, d) {
		log.Printf("WARN: [server] rotate backoff aborted: ctx cancelled")
		return false
	}
	return true
}

// egressKey 这次传输层失败该记到哪个出口上。
//
// 键 = "direct:" + 域：cn 与 global 是不同的上游域名与网络环境，共用一条阶梯会让
// 一个域的抖动压住另一个域刚恢复的那几秒。经代理的失败走不到这里（proxypool.Error
// 在上游分支已终止轮转），所以不需要节点身份；真要按节点分级，应取
// proxypool.Error.ProxyID，而不是在账号上猜。
func egressKey(a *auth.Auth) string {
	realm := "cn"
	if a != nil && a.Realm() != "" {
		realm = a.Realm()
	}
	return "direct:" + realm
}

// requestErrorCodes 请求级上游错误 → 400 的 error.code：错在请求本身，同一 body 换任何账号
// 都是同一个拒绝，回 503 会被中转站当成可重试。首帧 error 帧的即刻 400 与托管工具探测的
// 止损共用这张表；码值与轮转循环里 HTTP ≥400 分支的即刻 400 一致。
var requestErrorCodes = map[upstream.ErrKind]string{
	upstream.ErrContentBlocked:    "content_blocked",
	upstream.ErrPromptTooLong:     "prompt_too_long",
	upstream.ErrImageInvalid:      "image_invalid",
	upstream.ErrToolMismatch:      "tool_call_mismatch",
	upstream.ErrBadParams:         "bad_params",
	upstream.ErrModelParamInvalid: "model_param_invalid",
	upstream.ErrEmptyContent:      "empty_content",
	upstream.ErrModelMissing:      "model_unavailable",
}

// applyErrorPolicy 按错误分类对账号施加冷却/禁用/熔断策略（最终版状态机）。
// kind 是唯一权威分类（来自 upstream.Classify / ChatStreamContext 的 *Error 信封），
// 此处不再按原始 status 二次判断。仅在 chatCompletions 轮转循环内调用：内容拦截
// 会立即 400 返回，其余种类 continue 换号（continue 前由 rotateBackoff 退避）。
//
// 十条路径，各司其职：
//   - ErrHardCredit → CooldownUntilTomorrow4AM：即时硬冷却到次日 04:00（等签到恢复）。
//   - ErrSoftRate → 聊天限流均按模型隔离；优先对齐上游重置墙钟，无时间才走有界退避。冷却时长优先采信
//     Retry-After 头（uerr.RetryAfter，body 文案墙钟之外的头形态来源）。
//   - ErrWafBlock → 账号级软冷却：**不 Disable**——WAF 403 是 IP/指纹维频控信号，
//     罚过即走、到期自愈。时长优先 Retry-After 头；缺失按 wafCooldownBase(60s)
//     起 · softStreak 指数、封顶 soft_rate_max 的既有 CooldownSoftRate 有界退避。
//     基数经 jitterDur 抖动（防多账号同相位冷却到期再聚团）。
//   - ErrNotFound → Cooldown(CoolSoft, notFoundCooldown 固定 60s)：短冷却防雪崩。
//   - ErrSessionDead → Disable：session 死亡，永久禁用（需人工重登）。
//   - ErrContentBlocked → 不罚账号；passthrough 首遇触发降级重试，最终仍拦则回 400。
//   - ErrPromptTooLong → 11115：请求的问题不是账号的问题。零动作（不冷却/不熔断/
//     不 NoteError、不喂连败），chatCompletions 已直接透传原文返回不轮转。
//   - ErrImageInvalid → 图片格式/数据无效：请求的问题不是账号的问题（同一 body
//     换任何号都会得到相同的解析错误）。零动作（不冷却/不熔断/不 NoteError、
//     不喂连败），chatCompletions 已直接透传原文返回不轮转。
//   - ErrBadParams → 11101：不罚账号，且与 ErrPromptTooLong/ErrImageInvalid 同待遇：
//     不冷却/不熔断/不 NoteError/不喂连败；换号必然同样失败，故 chatCompletions
//     在轮转循环内即刻 400 透传上游原文终止（吸收上游 fd5c5a6）。
//   - ErrModelParamInvalid → 11133：同上（请求级），零动作 + 循环内即刻 400 终止。
//   - ErrModelMissing → 零动作：11102/14401「该模型 id 上游不存在」是模型级（换遍全池同一句），
//     循环内即刻 400 终止。
//   - ErrModelBlocked → BlockModelBackoff：(账号, 模型) 11158 负缓存避让（换到有权限的号仍可成功）。
//   - ErrServer → NoteError：喂单一连续失败计数器 fails + 累计错误 errTotal，
//     达到 breakerThreshold 触发熔断（指数退避）。
//   - 其他（default：ErrClient/ErrNone）→ 只换号不罚（防雪崩），不喂熔断；ErrClient
//     额外喂连败计数（NoteFailures，issue #114）：未知 4xx 连败 N 次临时出池。
//
// body 仅在 ErrSoftRate/ErrAccountFault 分支用于解析重置时间/分野；model 为请求
// 携带的模型名。uerr 是 ChatStreamContext 返回的分类信封（可携带 RetryAfter）；
// 零值/防御路径下为 nil，冷却时长回落既有计算。
//
// 11140 账号限制的「停止换号 + 连坐计数」不在这里：由调用方随后调 noteRestriction（见 restrict.go）。
// recordUpstreamLimitEvent 把一次真实的 6004/429 命中冻结成账本事件。
// 事件里的 token/积分是本地窗口账本在触发时刻的累计，不是上游内部计数器：
// 6004 响应通常没有 usage，这次失败请求本身也不能当成一次成功 token 消耗。
func (h *Handler) recordUpstreamLimitEvent(realm, uid, model, source string, code int, body string, resetAt time.Time) {
	if h == nil || h.cfg.ModelLimits == nil {
		return
	}
	snap := h.cfg.ModelLimits.UsageSnapshot(realm, uid, model)
	h.cfg.ModelLimits.RecordLimitEvent(ratelimit.LimitEvent{
		At: time.Now(), Realm: realm, UID: uid, Model: model, Source: source,
		Scope:  ratelimit.LimitEventScopeAccount,
		Tokens: snap.Tokens, Credits: snap.Credits, CreditSamples: snap.CreditSamples,
		Requests: snap.Requests, UpstreamCode: code, ResetAt: resetAt, Reason: body,
		RequestID: rateLimitRequestID(body),
	})
}

// rateLimitRequestID 只从结构化 requestId 字段取值；错误体里的其它数字
// （例如 request_id 中恰好含 6004）不能被当成业务 code。
func rateLimitRequestID(body string) string {
	var env struct {
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal([]byte(body), &env) == nil {
		return strings.TrimSpace(env.RequestID)
	}
	return ""
}

func (h *Handler) applyErrorPolicy(uid string, kind upstream.ErrKind, body, model string, uerr *upstream.Error) {
	switch kind {
	case upstream.ErrHardCredit:
		// 402 + 余额关键词即积分耗尽：同步冷却到次日 04:00（签到任务 09/21 点恢复），
		// 不需要异步核查（冗余）。立即换号。
		h.cfg.Pool.CooldownUntilTomorrow4AM(uid, "余额不足")
	case upstream.ErrSoftRate:
		// 聊天限流按账号+模型隔离，无模型上下文时仍由池退回账号级冷却。
		_, model = upstream.SplitRealmPrefix(model)
		// 统一对齐上游重置时间：只要 body 带「将在 … 重置」，就精确冷却到该墙钟、绝不
		// 指数堆加。
		//   - 模型级（6004 / 14003）→ CooldownSoftForModel：写 modelCooldowns[model]，
		//     切模型豁免。**无论有没有解析时间都走这条**——模型忙不是账号坏，按账号冷却
		//     会把一个模型的抖动放大成整池停摆（实测同号换模型立刻可用）。
		// 其余普通 429 同样只停当前模型，不扩大为整号冷却。
		modelRateLimited := upstream.IsModelRateLimit(body)
		// 模型级冷却的 reason 直接存上游原文（不是固定串）：面板要能看出「为什么锁」，
		// 锁池命中时客户端也要拿到上游话术（6004「使用量已超出频率限制，将在 … 重置」）。
		// 普通 429 增加模型级标记，保证冷却期间的本地响应仍是 429。
		modelReason := "model rate limit"
		if s := strings.TrimSpace(body); s != "" {
			modelReason = s
		}
		// 免费额度用尽标记：账号所属域存在 <acctRealm>:<model> 付费 fallback 时，
		// 6004/14003 只打 AuditOnly 标记（不把账号从原模型选池封掉），后续请求
		// 直接按标记走付费线、少打一次免费请求；标记到期自动回免费线。
		// 未命中（cn 账号 / 没配 realm 级键）→ 原冷却逻辑零变化。
		markFreeQuotaExhausted := func() bool {
			if !modelRateLimited || model == "" {
				return false
			}
			_, to, ok := h.realmPaidFallback(uid, model)
			if !ok {
				return false
			}
			now := time.Now()
			until := now.Add(freeQuotaMarkTTL)
			if at, hasReset := upstream.ParseRateReset(body); hasReset && at.After(now) {
				until = at
			}
			// resetAt 用最终 Until（无权威墙钟时等于 TTL 截止），台账展示与到期一致。
			h.cfg.Pool.MarkFreeQuotaExhausted(uid, model, until, until,
				fmt.Sprintf("免费额度用尽(6004/14003)，已转付费线 %s", to))
			return true
		}
		if resetAt, ok := upstream.ParseRateReset(body); ok {
			// 额度窗口登记（pool/window.go）：上游按**首次请求**起算新一轮配额窗口，
			// 到点没有请求进来窗口就不开始——额度一直空转，下一条真实请求来的时候
			// 起点才被动落到那一刻。冷却只做到「允许请求进来」，不做「让窗口开始」。
			// 登记后由 scheduler 的窗口探针在重置时刻发一个最小请求把起点钉住。
			//
			// 只在 model != "" 时登记：没有模型名（账号级 429）时窗口键无从构造，而
			// 账号级冷却的语义本来就与配额窗口无关。
			if modelRateLimited && model != "" {
				h.cfg.Pool.ScheduleModelWindow(uid, model, resetAt, !upstream.IsModelBusy(body), time.Now())
			}
			if modelRateLimited {
				if markFreeQuotaExhausted() {
					return
				}
				h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), resetAt, model, modelReason)
				return
			}
			h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), resetAt, model, "429 model rate limit: "+body)
			return
		}
		// body 无重置文案但带 Retry-After 头 → 冷却到该时刻（不做指数堆加）。
		// 头优先于「有界退避」，但低于 body 重置文案（文案是上游更权威的口径）。
		retryAfter := time.Time{}
		if uerr != nil && uerr.RetryAfter > 0 {
			retryAfter = time.Now().Add(uerr.RetryAfter)
		}
		if modelRateLimited {
			// 6004/14003 且账号域有付费 fallback：只打免费额度用尽标记（12h / resetAt），
			// 不冷却拦截原模型选池（见 markFreeQuotaExhausted 注释）。
			if markFreeQuotaExhausted() {
				return
			}
			// 14003 是「模型繁忙」：没有恢复时刻，上游文案就是让客户端换模型/稍后
			// 重试，不是这个号被限流。给独立短窗口（10s 起、封顶 1m），不套 soft_rate
			// 的 600s→2h 阶梯，否则一次抖动就是十分钟不可用。
			if model != "" && retryAfter.IsZero() && upstream.IsModelBusy(body) {
				h.cfg.Pool.CooldownModelBusy(uid, model, "14003 model busy")
				return
			}
			h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), retryAfter, model, modelReason)
			return
		}
		// 无重置时间时使用模型级有界退避；重复失败不延长当前冷却。
		reason := "429 model rate limit: " + body
		if !retryAfter.IsZero() {
			reason += " (retry-after)"
		}
		h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), retryAfter, model, reason)
	case upstream.ErrWafBlock:
		// WAF 403（无业务信封拦截形态）。软冷却复用 CooldownSoftRate 家族：基数
		// wafCooldownBase（60s，抖动后落 [45s,75s]）、softStreak 指数升级、封顶
		// soft_rate_max、冷却中兜底探测不翻倍——全部继承既有语义。
		// Retry-After 头优先（WAF 拦截页可能带该头）。不 Disable。
		if uerr != nil && uerr.RetryAfter > 0 {
			h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Now().Add(uerr.RetryAfter), "waf 403 block (retry-after)")
			return
		}
		h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "waf 403 block")
	case upstream.ErrSessionDead:
		// 两种形态同属「session 已死，只能重登」，但成因不同、处置强度也不同：
		//   - 业务码 12153（refresh 端点/应用层明说 offline session 失效）→ 一次即禁。
		//   - 网关 401 invalid_token（APISIX HTML 页，无业务信封）→ **连续阈值** 才禁。
		//     理由同 pool.NoteSessionDead 的误杀复盘：边缘节点抖动也会回 401 HTML，
		//     一次就禁会在上游抖一下时把整池打光（这个坑本项目踩过一次）。死号在阈值
		//     内仍会被选中重试，但最多 3 次即出池，不再每请求刷 401。
		if uerr != nil && upstream.IsGatewayUnauthorized(uerr.Status, body) {
			// 并发在途的多个请求会同时吃到同一个 401（#438）：窗口内只让一个进入
			// refresh 求证与计数，其余按同一次事件跳过，避免瞬间打满 3 次阈值。
			if !h.gw401.claim(uid, time.Now()) {
				return
			}
			// 先 refresh 求证再计死：网关 401 有两种成因，响应体完全一样（APISIX/
			// openresty 的 HTML 页，无业务信封），单看 401 分不出来——
			//   a) token 真失效 → refresh 被拒 → 该计死；
			//   b) 网关瞬时拦截（风控/边缘抖动）→ refresh 仍成功 → 不该罚。
			// 实测（2026-10-24 issue #66）：两号各累计 3 次 401 被禁，revive 后立刻
			// 全 200，即情形 b。不清零计数，多次瞬时拦截会累积到阈值误杀健康号。
			// 与 balance_401.go 同一套求证逻辑（那里已验证过）。
			//
			// 代价：每个网关 401 多一次 refresh 往返；refresh 轻量且 401 低频，另由下面
			// 的软冷却兜住「同一账号每请求都来问一次」。
			if acct := h.cfg.Pool.AuthByUID(uid); acct != nil && h.cfg.Upstream != nil {
				switch h.cfg.Upstream.VerifySessionByRefresh(acct) {
				case upstream.VerifyAlive:
					// 上游已轮换 RT：必须落盘，否则重启拿旧 RT 刷新 = 账号真死。
					if serr := acct.SaveAtomicRetry(); serr != nil {
						log.Printf("ERR: [server] 网关 401 后 refresh 成功但落盘失败: %v", serr)
					}
					h.cfg.Pool.ClearSessionDead(uid)
					// 用 CooldownSoftRate 而非固定 Cooldown：60s 起按 softStreak 翻倍
					// （封顶 soft_rate_max），任何一次成功即清零。防「chat 恒 401 但
					// refresh 恒成功」的降级 token 每 60s 轮换一次 RT（1440 次/天）。
					h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "gateway 401 (refresh ok, transient)")
					log.Printf("INFO: [server] 账号 %s 网关 401 但 refresh 成功 → 瞬时拦截，不计 session dead",
						logfmt.Label(uid, ""))
					return
				case upstream.VerifyInconclusive:
					// refresh 未给出明确判词（网络/5xx/429/refresh 端点自身被拦）：
					// 既不能判活也不能判死，只短退避。判死会在同一层再误杀一次。
					h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "gateway 401 (refresh inconclusive)")
					log.Printf("INFO: [server] 账号 %s 网关 401，refresh 未给出明确判词 → 不计 session dead",
						logfmt.Label(uid, ""))
					return
				}
				// VerifyDead：落到下面的计死逻辑。
			}
			// reason 带上「次数 + 已 refresh 验证」两个事实：面板只显示这一行，
			// 运维要能一眼判断是「刚发生」还是「反复出现」，以及「是否已排除网关抖动」。
			if h.cfg.Pool.NoteSessionDeadWith(uid, fmt.Sprintf(
				"网关 401 × %d 且 refresh 验证失败（token 已确认失效）", pool.SessionDeadThreshold())) {
				log.Printf("WARN: [server] 账号 %s 连续 %d 次网关 401 且 refresh 失败（token 确实失效）→ 禁用，需重新登录",
					logfmt.Label(uid, ""), pool.SessionDeadThreshold())
			}
			return
		}
		h.cfg.Pool.Disable(uid, "上游 12153 session dead（业务码明说登录态失效，需重新登录）")
	case upstream.ErrNotFound:
		// 404 短冷却（软冷却），防雪崩。固定 notFoundCooldown，不随 soft_rate 退避：
		// 偶发路径缺失不是限流信号，不该按限流惩罚升级。
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, notFoundCooldown, "upstream 404")
	case upstream.ErrAccountFault:
		// 账号级授权/配额故障按 msg 分野（口径与 Classify 的 accountFaultMarkers 一致）：
		//   - "request illegal" + code "11-128"（**渠道校验**）→ 上游自己的 displayTips 写着
		//     「请求被拦截，请重新发送」「渠道校验失败，可能不是从官方客户端发出的」：请求级
		//     可重试信号（实测凭证/余额/JWT 全正常、换模型换头不改结果、同号在别的客户端可用）。
		//     永久禁用等于把好号踢出池子还要人工解冻 → 软冷却，上游解除后自愈。
		//   - "request illegal" + code 11140（数字）→ auth_forbidden 账号级授权风控：硬禁用。
		//   - 14017（trial not activated）→ register 未完成，补完 register 后可能自愈，
		//     **保持软冷却**（禁用会让用户补完 register 后仍无法用）。
		// 大小写不敏感（与 Classify 的 marker 匹配同口径）。
		if strings.Contains(strings.ToLower(body), "request illegal") {
			if upstream.HasCodeMarker(body, "11-128") {
				h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), time.Time{},
					"channel verification blocked (11-128 request illegal)")
				return
			}
			h.cfg.Pool.Disable(uid, "account restricted by upstream (11140 request illegal); appeal in WorkBuddy (submit feedback) to lift the restriction")
			return
		}
		// 11140 的中文风控文书（"账号存在异常行为，已被限制使用" / "unusual activity"）：
		// 与上面的英文形态同一个判据、同一处置——禁用该号 + 通知调用方停手（restrict.go）。
		if upstream.IsRestricted(body) {
			h.cfg.Pool.Disable(uid, "account restricted by upstream (11140 unusual activity); appeal in WorkBuddy (submit feedback) to lift the restriction")
			return
		}
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, h.softCooldown(), "account fault (14017)")
	case upstream.ErrServer:
		// 5xx 上游故障：Classify 已把 ≥500 判为 ErrServer，在此喂熔断计数（不再手写 status>=500）。
		// 例外：无业务码的裸 HTTP 500（Bare500）不罚号，只换号（hub 5c004c91d）。
		if uerr != nil && uerr.Bare500 {
			log.Printf("WARN: [server] acct=%s: 裸 HTTP 500 无业务码，不罚号（换号继续）", logfmt.Label(uid, ""))
			return
		}
		h.cfg.Pool.NoteError(uid)
	case upstream.ErrContentBlocked:
		// 内容策略拦截（误报）：内容问题非账号问题，不罚账号（无冷却/熔断/NoteError）。
		// passthrough 模式由 chatCompletions 内降级重试处理；custom 模式本不会到此分支。
	case upstream.ErrPromptTooLong:
		// 11115「prompt is too long」：请求的问题不是账号的问题（同一 body 换任何
		// 号都超限）。零动作（不冷却/不熔断/不 NoteError，同 ErrContentBlocked 待遇），
		// chatCompletions 已直接透传原文返回不轮转——该分支只为文档完备。
	case upstream.ErrImageInvalid:
		// 图片格式/数据无效：请求的问题不是账号的问题（同一 body 换任何号都会
		// 得到相同解析错误）。零动作，chatCompletions 已 fail-fast 透传。
	case upstream.ErrUpstreamBusy:
		// 6020「queue.waiting.title」/6021「queue.full.title」渠道级排队/容量满载：
		// 账号余额健康、未限流、session 未死，换号也撞同一堵墙。零动作（不冷却/
		// 不熔断/不 NoteError/不喂连败，同 ErrContentBlocked 待遇）——一旦按
		// ErrSoftRate 罚号，会与全冷却兜底互相喂成整池停摆（2026-10-15 实案）。
		// chatCompletions 轮转耗尽后走末端 ErrUpstreamBusy 分支回 429 + Retry-After，
		// 不罚号原则在此保持不变。
	case upstream.ErrEmptyContent:
		// 11151 空 text 段：请求内容的问题（历史里某个 text 段是空串/缺失），同一 body
		// 换任何账号都是同样的拒绝。零动作（不冷却/不熔断/不 NoteError/不喂连败，同
		// ErrToolMismatch 待遇）；出站前 empty_text_part.go 已补位，走到这里说明补位
		// 没覆盖该端点，chatCompletions 已 fail-fast 400 透传原文、终止轮转。
	case upstream.ErrToolMismatch:
		// 11148 工具配对断裂：请求内容的问题（会话历史里的 tool_calls / tool 结果对不上），
		// 同一 body 换任何账号都是同样的拒绝。零动作（不冷却/不熔断/不 NoteError/不喂
		// 连败，同 ErrBadParams 待遇）；chatCompletions 已 fail-fast 400 透传原文、
		// 终止轮转——该分支只为文档完备。
	case upstream.ErrBadParams:
		// 请求体解析失败（400 + Unmarshal chat params failed / 11101）：发给上游的 body
		// 有问题（网关侧不再截断，均为客户端畸形 JSON）。换上任何账号照样 400，
		// 故零动作（无冷却/熔断/NoteError/连败喂养）；终止轮转与 400 透传原文由
		// chatCompletions 的 ErrBadParams 分支负责（吸收上游 fd5c5a6）。
	case upstream.ErrModelParamInvalid:
		// 11133「参数被模型供应商拒绝」（缺/空 messages、模型不支持图片等）：请求级
		// 错误，与 ErrBadParams/ErrPromptTooLong/ErrImageInvalid 同待遇——零动作
		// （不冷却/不熔断/不 NoteError/**不喂连败计数**：连败降权是 ErrClient 这种
		// 「不知道原因的失败」的兜底，有权威分类的请求级错误不该重复计罚）。
		// 终止轮转与 400 透传原文由 chatCompletions 的请求级参数分支负责。
	case upstream.ErrModelMissing:
		// 11102/14401「该模型 id 在上游不存在」：模型级而非账号级——换遍全池是同一句
		// （issue #280 实测三号一字不差），轮转只会白打号、并把该号该模型刷进负缓存。
		// 零动作（不冷却/不熔断/不 NoteError/不喂连败），终止轮转与 400 透传原文由
		// chatCompletions 的请求级分支负责。
	case upstream.ErrModelBlocked:
		// 11158「该账号类型无此模型权限」（不是 11102——那个走上面的请求级分支）：
		// (账号, 模型) 负缓存避让。复用 modelCooldowns 机制（与 6004 同域），
		// 选号侧 healthyForModel 对该账号自动避开该模型。
		// 立即换号（本轮 continue），该账号该模型冷却，下次选号避开——换到有权限的
		// 账号（如 Pro 号）真能成功，故这里保留轮转。
		h.cfg.Pool.BlockModelBackoff(uid, model, upstream.ModelBlockReasonFor(body))
	default:
		// 其余（ErrClient/ErrNone）：只换号不罚（防雪崩），不喂熔断。
		// ErrClient（未知 4xx）喂连败计数（issue #114）：连续 N 次该形态失败 →
		// 账号临时出池（NoteFailures 达阈降权），单次/偶发不罚（不误伤）。ErrNone
		// 到这里属防御路径（status>=400 但分类成功），语义不明不喂。
		if kind == upstream.ErrClient {
			// 15021 = edgebrowser 的**域名路由策略**拒绝（"domain rejected by via
			// routing policy"），15022 = 上游浏览器连不上目标站（ERR_CONNECTION_REFUSED）：
			// 两者都是域名/边缘级判定，同一 URL 的所有账号返回完全一致的报文，与账号
			// 健康无关。喂连败会让「连续抓几个 Google 文档」把整个 CN 池逐个降到出池
			// （5 次达阈）——这不是账号的问题，故与 ErrContentBlocked 同待遇：
			// 零动作（/v1/fetch 另有换域兜底，见 fetch.go）。
			if upstream.HasCodeMarker(body, "15021") || upstream.HasCodeMarker(body, "15022") {
				return
			}
			h.cfg.Pool.NoteFailures(uid)
		}
	}
	return
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// firstErrorExtra 取 write*Error 的可选扩展字段（变参最多一个；多余参数忽略）。
func firstErrorExtra(extra []map[string]any) map[string]any {
	if len(extra) == 0 {
		return nil
	}
	return extra[0]
}

// mergeErrorExtra 把扩展字段并入 error 对象：同名键以既有字段为准（核心字段不可覆盖）。
func mergeErrorExtra(e, extra map[string]any) {
	for k, v := range extra {
		if _, exists := e[k]; !exists {
			e[k] = v
		}
	}
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrame(status, "api_error", code, msg, "")
		return
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "api_error",
			"code":    code,
		},
	})
}

// wafCooldownBase WAF 403 软冷却基数（建议 60s 起；抖动 ±25% 后落 [45s,75s]，
// 实际进入 CooldownSoftRate 后再按 softStreak 指数、封顶 soft_rate_max）。
// 与 SoftCooldown 分流的原因：WAF 403 是 IP/指纹维频控，信号比 429「账号级限流」轻
// （账号本身健康），但比 404 重（带粘性会连环）；60s 级的快速避让已足够让频控窗口
// 滑过。抖动复用 backoff.go jitterDur（单一来源）。
const wafCooldownBase = 60 * time.Second

// writeOpenAIErrorHint 同 writeOpenAIError，另在 error 对象上附加
// error.gateway_hint（hint 为空串时不带字段——未覆盖形态不编造）。
// message 仍是上游原文透传（hint 只做并列补充，绝不替换/包装 message）。
//
// extra 可选（最多一个）：长时间额度窗口的 retryable/reset_at 这类结构化字段。
// 用变参而不是再造一个函数，是为了不惊动 30 个既有调用点。
// savingDurationText 把剩余等待时长转成人话：<60s 用「N 秒」，否则「N 分钟」（向上取整）。
func savingDurationText(d time.Duration) string {
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	if secs < 60 {
		return fmt.Sprintf("%d 秒", secs)
	}
	mins := (secs + 59) / 60
	return fmt.Sprintf("%d 分钟", mins)
}

// sessionKeyPrefix 日志里只展示会话键前 8 个字符（避免把完整会话标识/派生哈希打进日志）。
func sessionKeyPrefix(key string) string {
	if key == "" {
		return "-"
	}
	if len(key) > 8 {
		return key[:8] + "…"
	}
	return key
}

func writeOpenAIErrorHint(w http.ResponseWriter, status int, code, msg, hint string, extra ...map[string]any) {
	ex := firstErrorExtra(extra)
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrameExtra(status, "api_error", code, msg, hint, ex)
		return
	}
	if hint == "" && ex == nil {
		writeOpenAIError(w, status, code, msg)
		return
	}
	e := map[string]any{
		"message": msg,
		"type":    "api_error",
		"code":    code,
	}
	if hint != "" {
		e["gateway_hint"] = hint
	}
	mergeErrorExtra(e, ex)
	writeJSON(w, status, map[string]any{"error": e})
}

// writeUpstreamBusyError 6020/6021 渠道排队错误出口。
//
// 未提交响应头：标准 429 JSON + Retry-After（调用点已设置），客户端按 OpenAI
// 限流语义退避重试，语义最干净。
//
// 已提交响应头（head keepalive 注释帧已经写出 200）：只能在协议内写 error 帧，
// 但必须把「可重试」说清楚——ZCode 等客户端只认 HTTP 状态码或已知业务码，
// 不认识网关自造的 upstream_busy，会把整轮对话判死（retryable=false）。故帧内用
// OpenAI 限流口径 type/code=rate_limit_error，并附 statusCode=429 与 retry_after
// 秒数；上游原文仍在 message 里原样透传，gateway_hint 保留排队位置等信息。
func writeUpstreamBusyError(w http.ResponseWriter, retryAfterSec int, msg, hint string) {
	extra := map[string]any{"statusCode": http.StatusTooManyRequests}
	if retryAfterSec > 0 {
		extra["retry_after"] = retryAfterSec
	}
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrameExtra(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_error", msg, hint, extra)
		return
	}
	writeOpenAIErrorHint(w, http.StatusTooManyRequests, "upstream_busy", msg, hint)
}

// writeOpenAIQuotaError 积分耗尽专用响应：429 + type/code 同为 insufficient_quota
// （OpenAI 自身 quota 错误的字段口径，客户端按 type 或 code 任一即可识别「不是限流、
// 重试无意义」）。message 照旧装上游原文或自有文案。
func writeOpenAIQuotaError(w http.ResponseWriter, msg, hint string, extra ...map[string]any) {
	ex := firstErrorExtra(extra)
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrameExtra(http.StatusTooManyRequests, "insufficient_quota", "insufficient_quota", msg, hint, ex)
		return
	}
	e := map[string]any{
		"message": msg,
		"type":    "insufficient_quota",
		"code":    "insufficient_quota",
	}
	if hint != "" {
		e["gateway_hint"] = hint
	}
	mergeErrorExtra(e, ex)
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": e})
}

// writeModelQuotaError 全池该模型用量配额耗尽（6004/6000）专用响应：429 + 上游业务码。
// code 用**数字**是刻意的：客户端是按数字业务码判「能不能重试」的（codebuddy CLI
// 对 429 只重试 14003/6001/6002/6005/6006 这类瞬时速率码，6004 直接在黑名单外），
// 写成 "insufficient_quota" 字符串会让它既认不出配额也认不出业务码。
// type 仍标 insufficient_quota：OpenAI 口径里这就是「别重试，去等额度」。
func writeModelQuotaError(w http.ResponseWriter, code int, msg, hint string, extra ...map[string]any) {
	ex := firstErrorExtra(extra)
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrameExtra(http.StatusTooManyRequests, "insufficient_quota", strconv.Itoa(code), msg, hint, ex)
		return
	}
	e := map[string]any{
		"message": msg,
		"type":    "insufficient_quota",
		"code":    code,
	}
	if hint != "" {
		e["gateway_hint"] = hint
	}
	mergeErrorExtra(e, ex)
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": e})
}

// toolNamesIfPresent 是 ToolNameAllowlist 的廉价前置闸门：body 里没有 "tool
// 或 "function 这类键前缀时不可能出现工具名，直接返回 nil（与解析结果为空的
// 语义一致）。文本里偶然出现这些词只会多解析一次，不改变结果。
func toolNamesIfPresent(body []byte) map[string]bool {
	if !bytes.Contains(body, []byte(`"tool`)) && !bytes.Contains(body, []byte(`"function`)) {
		return nil
	}
	return upstream.ToolNameAllowlist(body)
}

// imagePartIfPresent 是 hasImagePart 的前置闸门：hasImagePart 只认 content
// part 的 type == "image_url"，它必然以 "image_url" 子串出现；没有该子串时
// 跳过整段解析。
func imagePartIfPresent(body []byte) bool {
	return bytes.Contains(body, []byte(`"image_url"`)) && hasImagePart(body)
}

// hasImagePart 报告聊天请求体是否携带多模态 image_url part（OpenAI 兼容形态
// messages[].content[] {type:"image_url"}）。畸形/其他形态一律 false（hint 侧
// 宁缺勿滥：判不出带图就不给「模型不支持图片」指向）。
func hasImagePart(body []byte) bool {
	var peek struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &peek) != nil {
		return false
	}
	for _, m := range peek.Messages {
		// Text-only system/history messages use strings; tool-call messages
		// may use null. Neither should hide images in another message.
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			if p.Type == "image_url" {
				return true
			}
		}
	}
	return false
}

// hintContext 组装 chatCompletions 的 gateway_hint 判定上下文：请求裸模型名 +
// 是否带图 + 模型目录 supports_images 声明（目录未收录 → ModelInCatalog=false，
// 不做「不支持」判定，防查不到误判）。仅错误路径调用（成功请求零开销）。
//
// 目录查询只读既有缓存快照（cachedModelsSnapshot），**不触发上游拉取**：错误路径
// 加一次 FetchModels 网络调用既拖慢错误响应、又污染上游调用语义（错误风暴时放大
// 请求量——与 WAF IP fail-fast 的「不放大请求量」哲学相悖）。缓存冷（最近 10min 未
// 拉过）→ ModelInCatalog=false，11133 退中性 hint（宁缺勿滥，不编造能力事实）。
func (h *Handler) hintContext(bareModel string, hasImage bool) upstream.HintContext {
	ctx := upstream.HintContext{Model: bareModel, HasImage: hasImage}
	if bareModel == "" {
		return ctx
	}
	for _, mi := range cachedModelsSnapshot() {
		if mi.ID == bareModel {
			ctx.ModelInCatalog = true
			ctx.ModelSupportsImages = mi.SupportsImages
			ctx.ModelSupportsImagesKnown = mi.SupportsImagesSet
			return ctx
		}
	}
	return ctx
}

// hintOf 末端错误透传的统一 hint 入口：kind + 上游原文 + 请求上下文 →
// gateway_hint 文案（upstream.GatewayHint 单一事实来源）。uerr 为 nil 时回落
// body 原文判定（防御路径）。transport 层错误（lastErr 非 *upstream.Error 且
// 上游没回 body）→ 无 hint（不编造）。
// noHealthyHint 选号失败（no_healthy_account）的 gateway_hint。
//
// 裸模型名默认落 cn 域：池里若只有另一域的号，选号必然失败，而固定文案指向的
// /status 永远是健康的——客户端据此只会一直重试，看不到真正该改的是模型名。
// 这里在「请求确实是裸名」且「另一域有该模型的健康号」时，改写成可操作的带前缀
// 写法；其余情况一律退回固定文案（不编造能力事实）。
//
// 显式带前缀的请求不做改写：前缀不是它失败的原因，建议换域反而误导。
func (h *Handler) noHealthyHint(routeModel, realm, bareModel string) string {
	if routeModel != bareModel {
		return upstream.NoHealthyAccountHint()
	}
	other := "global"
	if realm == "global" {
		other = "cn"
	}
	if len(h.cfg.Pool.AvailableUIDsForModelRealm(bareModel, other)) > 0 {
		return upstream.NoHealthyAccountHintForModel(bareModel, other)
	}
	return upstream.NoHealthyAccountHint()
}

func (h *Handler) hintOf(kind upstream.ErrKind, body, bareModel string, hasImage bool, uerr *upstream.Error) string {
	msg := body
	if uerr != nil && uerr.Msg != "" {
		msg = uerr.Msg
	}
	return upstream.GatewayHint(kind, msg, h.hintContext(bareModel, hasImage))
}

// 本地页面跨域读取（口径照上游 bridge/lib/cors.mjs）。
//
// 只对「本机页面」回发 Access-Control-*：file:// / app:// / null（Electron /
// 文件页）与 localhost / 127.0.0.1 / ::1。远端网页拿不到 CORS 头，浏览器就读
// 不到响应体；非浏览器客户端（curl / SDK / 后端）不带 Origin，本来不需要 CORS。
//
// 不引入 Access-Control-Allow-Origin: *：本网关只有一把管理员 API Key，通配
// 等于让任意网页借浏览器读到带密钥请求的响应。

// localOriginHosts 只认这三个主机名（含 https://localhost，与上游口径一致）。
var localOriginHosts = map[string]struct{}{
	"127.0.0.1": {},
	"localhost": {},
	"::1":       {},
}

// isLocalOrigin 判断 Origin 是否来自本机页面。
//
// authRequired = 网关配了 API Key。没配时（默认配置就是空）浏览器无法区分「本机
// 文件页」与别人的沙箱 iframe——两者的 Origin 都是 "null"，file:// / app:// 同理，
// 于是回 CORS 头等于让任意网页读一个不鉴权的网关。这几种来源只在启用鉴权后放行。
func isLocalOrigin(origin string, authRequired bool) bool {
	if origin == "" {
		return false
	}
	// 浏览器对 file:// 页面发 Origin: null；Electron 渲染进程用 file:// / app://。
	if origin == "null" || strings.HasPrefix(origin, "file://") || strings.HasPrefix(origin, "app://") {
		return authRequired
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	_, ok := localOriginHosts[u.Hostname()] // Hostname() 会去掉 IPv6 的方括号
	return ok
}

// applyCORS 在响应头上写跨域许可；非本地来源不写任何头并返回 false。
// 必须在 WriteHeader 之前调用（ServeHTTP 里就是第一件事）。
//
// Allow-Headers 在 Authorization / Content-Type / X-Api-Key 之外带上
// Anthropic-Version / Anthropic-Beta：withAnthropicAuth 正是靠 anthropic-version
// 头识别 Anthropic 客户端（messages.go），预检不放行它，浏览器里的 Anthropic
// 客户端会在预检阶段就被挡掉。
// anthropic-dangerous-direct-browser-access 是 Anthropic 浏览器 SDK 的开关头，
// 不放行它 SDK 自己就拒绝发请求（与服务端鉴权无关）。
func applyCORS(h http.Header, origin string, authRequired bool) bool {
	if !isLocalOrigin(origin, authRequired) {
		return false
	}
	h.Set("Access-Control-Allow-Origin", origin)
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Api-Key, Anthropic-Version, Anthropic-Beta, anthropic-dangerous-direct-browser-access")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Max-Age", "600")
	h.Add("Vary", "Origin") // 响应随 Origin 变化，避免被共享缓存串用
	return true
}

// abnormalFinishReason 上游流式结束给出的「没跑完」标记（hub 423c771ce）：
// abort/aborted 之外，error / network_error 也不能落进 default 被记成 success。
func abnormalFinishReason(s string) bool {
	switch strings.TrimSpace(strings.ToLower(s)) {
	case "error", "abort", "aborted", "network_error":
		return true
	}
	return false
}

// responseFinishReason 取非流式聚合响应第一个 choice 的 finish_reason（空 = 没给）。
func responseFinishReason(resp map[string]any) string {
	choices, _ := resp["choices"].([]any)
	for _, ci := range choices {
		c, _ := ci.(map[string]any)
		if fr, _ := c["finish_reason"].(string); strings.TrimSpace(fr) != "" {
			return strings.TrimSpace(fr)
		}
	}
	return ""
}
