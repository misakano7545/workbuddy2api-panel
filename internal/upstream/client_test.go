package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   ErrKind
	}{
		{402, ``, ErrHardCredit},
		{400, `{"code":1,"msg":"余额不足"}`, ErrHardCredit},
		{403, `insufficient credits`, ErrHardCredit},
		{200, `{"code":10001,"msg":"积分不足，请充值"}`, ErrHardCredit},
		{400, `{"code":1,"msg":"额度用尽"}`, ErrHardCredit},
		{429, ``, ErrSoftRate},
		// 限流文案（issue #28）：状态码不是 429 时也必须识别为软限流，
		// 否则账号不会被冷却，下次请求仍会被选中。
		{200, `{"code":11140,"msg":"The model provider is rate-limiting requests. Please wait a moment and try again."}`, ErrSoftRate},
		{400, `rate limit`, ErrSoftRate},
		{403, `usage limit reached`, ErrSoftRate},
		// "model usage limit exceeded" 不是余额语义（无 credit/quota/积分/额度 等计费词），
		// 属于模型侧用量节流 → 短冷却（误判为硬冷却会把有余量的号停到次日 04:00）。
		{200, `{"code":1,"msg":"model usage limit exceeded"}`, ErrSoftRate},
		{200, `{"code":1,"msg":"too many requests"}`, ErrSoftRate},
		{500, `rate-limited upstream`, ErrSoftRate}, // 限流文案优先于 5xx 分类
		// 内容策略拦截（HTTP 400 + 审核文案）：误报信号，不罚账号，走降级重试。
		{400, `Illegal API invocation from an unapproved channel`, ErrContentBlocked},
		{400, `{"code":11128,"msg":"blocked by security policy"}`, ErrContentBlocked},
		// 11128 换文案 / 只回业务码时也必须归内容拦截：落 ErrClient 会全池轮转并
		// 喂 NoteFailures 连败降权（健康号被未知 4xx 拖下水）。
		{400, `{"code":11128,"msg":"channel verification failed, resend the request"}`, ErrContentBlocked},
		// 只有 requestId 带 11128 不算通道风控（业务码必须是 code 字段）。
		{400, `{"requestId":"11128-abc","msg":"bad request"}`, ErrClient},
		{400, `unapproved channel`, ErrContentBlocked},
		// 11140 的第二种形态：内容安全审核（官方会打断会话的那条文案）。
		// 未收录时落 ErrClient：只换号不罚号、也不走降级重试，客户端拿到必然失败的答复。
		{400, `{"code":11140,"msg":"Content failed safety review. Please revise it"}`, ErrContentBlocked},
		// 14003 RateLimitError：模型忙（官方文案「当前模型请求繁忙，请切换模型」），
		// 不是额度耗尽；200 信封形态也必须归软限流（否则账号不会被停车）。
		{429, `{"code":14003,"msg":"too many requests","displayMsg":{"zh":"请求过于频繁，请稍后重试。"}}`, ErrSoftRate},
		{200, `{"code":14003,"msg":"too many requests","displayMsg":{"zh":"请求过于频繁，请稍后重试。"}}`, ErrSoftRate},
		// 通用 4xx（非审核文案）：仍判 ErrClient，只换号不罚。
		{400, `bad request`, ErrClient},
		// ErrBadParams：请求体解析失败（HTTP 400 + Unmarshal chat params failed / code 11101）。
		// 这是"发给上游的 body 有问题"（网关截断已由 413 消灭，剩余为客户端畸形 JSON），
		// 换了账号也一样 400，不罚号。具体词优先于通用 4xx。
		{400, `{"code":11101,"msg":"Unmarshal chat params failed with error: unexpected EOF"}`, ErrBadParams},
		{400, `Unmarshal chat params failed`, ErrBadParams},
		{400, `{"code":11101,"msg":"x"}`, ErrBadParams},
		// 11129 工具定义不合规：确定性请求级错误，分类后不轮转、不罚号。
		{400, `{"code":11129,"msg":"invalid function call parameters"}`, ErrBadParams},
		{400, `invalid function call parameters`, ErrBadParams},
		// 11353（TEI 嵌入后端 413，上游套 500 外壳）：输入过大是请求内容的问题，
		// 同一 body 换任何账号都是同一句 → 请求级 fail-fast（issue #290）。
		{500, `{"code":11353,"msg":"Generate embedding failed with error: 11353:generate bemdding by tei failed with status code: [413]"}`, ErrBadParams},
		// 不带 [413] 的 11353 是 TEI 自身故障，仍按 5xx 处理。
		{500, `{"code":11353,"msg":"generate embedding by tei failed"}`, ErrServer},
		{400, `{"extError":{"code":"invalid_function_parameters"}}`, ErrBadParams},
		// 图片格式/数据错误是确定性请求错误，分类后不轮转、不罚号。
		{400, `{"code":11101,"msg":"Parse message failed: invalid image_url content at index 2: json: cannot unmarshal string into Go value of type v2.ImageContent"}`, ErrImageInvalid},
		{400, `{"code":11135,"msg":"invalid_image_data"}`, ErrImageInvalid},
		{400, `invalid_image_data`, ErrImageInvalid},
		// 11135 业务码须容忍 JSON 空白（5d5223d：字面量 marker 只覆盖紧凑形态）。
		{400, `{"code": 11135, "msg":"image data invalid"}`, ErrImageInvalid},
		{400, `{"error":{"code": "11135", "message":"image invalid"}}`, ErrImageInvalid},
		// 防过宽：11133（模型不支持图片）不进 image_invalid——它自成一类确定性请求级
		// 错误（ErrModelParamInvalid），与 11135/11115 同待遇：不轮转、不罚号、末端 400 透传。
		{400, `{"code": 11133, "msg":"model does not support image"}`, ErrModelParamInvalid},
		// 11133 家族实测形态（缺/空 messages）：extError.param=messages + StatusCode 400。
		{400, `{"code":11133,"msg":"the request parameters were rejected by the model provider","extError":{"code":"400002","param":"messages","type":"invalid_request_error","StatusCode":400}}`, ErrModelParamInvalid},
		{400, `{"code":"11133","msg":"model_param_invalid"}`, ErrModelParamInvalid},
		{400, `invalid request parameters`, ErrModelParamInvalid},
		{400, `the request parameters do not meet the current model requirements`, ErrModelParamInvalid},
		// 状态码先于业务码：429/5xx 上的 11133 不得抢走限流/服务端语义。
		{429, `{"code":11133,"msg":"the request parameters were rejected"}`, ErrSoftRate},
		{503, `{"code":11133,"msg":"the request parameters were rejected"}`, ErrServer},
		{200, `quota exceeded`, ErrHardCredit},
		// session 死亡优先于限流文案（401+12153 需人工重登，短冷却无意义）。
		{401, `{"code":12153,"msg":"Offline user session not found, rate limit"}`, ErrSessionDead},
		{401, `Offline user session not found`, ErrSessionDead},
		{401, `{"code":12153,"msg":"Offline user session not found"}`, ErrSessionDead},
		{401, `{"code":9999,"msg":"bad token"}`, ErrClient},
		{500, `boom`, ErrServer},
		{503, `unavailable`, ErrServer},
		{200, ``, ErrNone},
		// 11102「该模型 id 上游不存在」：模型级确定性答复（换遍全池同一句）→ 请求级
		// ErrModelMissing：不轮转、不罚号（issue #280 实测三号一字不差）。
		{404, `{"code":11102,"msg":"model [deepseek-v3-2-volc] service info not found"}`, ErrModelMissing},
		{400, `{"error":{"code":"11102","message":"model service info not found"}}`, ErrModelMissing},
		{400, `{"msg":"service info not found"}`, ErrModelMissing},
		// 11158 是账号类型级模型权限拒绝：同一模型换有权限的账号仍可能成功，
		// 按 (账号, 模型) 避让；不能落入 ErrClient 轮转后误报 503。
		{400, `{"code":11158,"msg":"model [gpt-5.6-sol] is not allowed for user type [personal_free_user]"}`, ErrModelBlocked},
		{400, `{"error":{"code":"11158","message":"model is not allowed for user type"}}`, ErrModelBlocked},
		{429, `{"code":11158,"msg":"model is not allowed for user type"}`, ErrSoftRate},
		// 11102 撞在 requestId 上不算（不得误避让可用模型）。
		{404, `{"requestId":"11102","msg":"ok"}`, ErrNotFound},
		// 429 + 11102 → 限流语义（ErrSoftRate），不是模型不存在。
		{429, `{"code":11102,"msg":"service info not found"}`, ErrSoftRate},
		// 429 + 余额措辞 → 限流语义（fork-scan-absorb T-3，本次修复点）：限流响应
		// body 高频携带 "quota exceeded"/"额度不足" 等跨计费/限流两界的措辞，
		// hardRule 在 429 之前会误判 ErrHardCredit 硬冷却到次日 04:00，白扔号约 12h。
		// 状态码是比关键词更权威的信号：真余额耗尽走 402，非 429 的 quota 措辞
		// 仍归 hardRule（上方 {200,"quota exceeded"} 语义不变）。
		{429, `quota exceeded`, ErrSoftRate},
		{429, `{"code":1,"msg":"quota exceeded, please wait"}`, ErrSoftRate},
		{429, `insufficient credits`, ErrSoftRate},
		{429, `{"code":1,"msg":"额度不足"}`, ErrSoftRate},
		{429, `积分不足，请充值`, ErrSoftRate},
		// 429 + 账号级故障码防回归（accountFault 仍先于 429 判定）：429+14017 若
		// 落到 status==429 兜底会误归 soft_rate，账号级故障等不来自愈。
		{429, `{"code":14017,"msg":"trial not activated"}`, ErrAccountFault},
		{429, `{"error":{"data":{"code":11140,"msg":"request illegal"}}}`, ErrAccountFault},
		// Issue #175：14018 明确表示账号积分耗尽，即使 HTTP 状态是 429 也必须
		// 走硬积分冷却；仅有相同文案而无该业务码的普通 429 仍保持软限流。
		{429, `{"code":14018,"msg":"Credits exhausted"}`, ErrHardCredit},
		{429, `{"error":{"data":{"code":"14018","msg":"Credits exhausted"}}}`, ErrHardCredit},
		{429, `{"requestId":"14018","msg":"Credits exhausted"}`, ErrSoftRate},
		{429, `{"code":1,"msg":"Credits exhausted"}`, ErrSoftRate},
		// WAF 403（P0-1）：403 + 无业务信封（无 "code":/"msg": 字段）→ ErrWafBlock。
		// 空体 / HTML 拦截页 / 纯文本 / 非信封 JSON 均命中。
		{403, ``, ErrWafBlock},
		{403, `<html><body>403 Forbidden</body></html>`, ErrWafBlock},
		{403, `Forbidden`, ErrWafBlock},
		{403, `{"message":"blocked by waf"}`, ErrWafBlock},
		{403, `<head><script>...</script></head><body>blocked</body>`, ErrWafBlock},
		// 403 带业务信封的仍走既有分类（P0-1 约束：不劫持业务 403）。
		{403, `{"code":11128,"msg":"blocked by security policy"}`, ErrContentBlocked},
		{403, `{"code":60001,"msg":"quota exceeded"}`, ErrHardCredit},
		{403, `{"code":1,"msg":"unknown business error"}`, ErrClient},
		// 非 403 的无信封错误体不进 WAF 分类（WAF 判定绑定 403 形态）。
		{400, `bad request`, ErrClient},
		{429, ``, ErrSoftRate},
		// 网关 401（APISIX `invalid_token` 页，无业务信封）→ session 死亡，需重登。
		// 夹具是 2026-10-17 实测原文（CN 站 /v2/chat/completions，token 被上游作废）。
		// 旧行为落 ErrClient（只换号不罚）⇒ 死号永久留在池里，每请求刷一排 401。
		{401, "<html><head><title>401 Authorization Required</title></head><body><center><h1>401 Authorization Required</h1></center><hr><center>openresty</center><p><em>Powered by APISIX.</em></p></body></html>", ErrSessionDead},
		{401, ``, ErrSessionDead},
		{401, `Unauthorized`, ErrSessionDead},
		// 业务层 401 带信封的维持既有语义：12153 仍是 session 死亡；
		// 其他业务码不劫持（不许把网关 401 的判定扩张到带信封的响应）。
		{401, `{"code":12153,"msg":"12153:refresh token is invalid"}`, ErrSessionDead},
		{401, `{"code":1,"msg":"unknown business error"}`, ErrClient},
		// 6020「queue.waiting.title」/ 6021「queue.full.title」渠道级排队/队列满：
		// 任意状态码都判 upstream_busy（防上游换状态码），结构化 code 主判、
		// requestId 含 "6020"/"6021" 不误伤。
		{429, `{"code":6020,"msg":"queue.waiting.title","requestId":"01a16e3d95b4a000e3385c807c"}`, ErrUpstreamBusy},
		{429, `{"code":6021,"msg":"queue.full.title","requestId":"341738971737c911985e5b9e67a4eceb"}`, ErrUpstreamBusy},
		{500, `{"code":6021,"msg":"queue.full.title"}`, ErrUpstreamBusy},
		// 防过宽：普通 429（无 queue 语义）仍是账号级软限流。
		{429, `{"code":1,"msg":"too many requests"}`, ErrSoftRate},
		{429, `{"requestId":"6021","msg":"rate limit"}`, ErrSoftRate},
		{429, `{"requestId":"6020","msg":"rate limit"}`, ErrSoftRate},
		// 11134「model provider is temporarily unavailable」：供应商过载，与账号无关。
		// 落 ErrServer 会按 5xx 罚号 + 换号，而换号撞同一 provider 且打断账号级前缀缓存
		// （issue #188）。认结构化 code；只有文案、没有 code 的仍是普通 5xx。
		{500, `{"code":11134,"msg":"the model provider is temporarily unavailable, please retry later or switch to another model","requestId":"01a1b4d1b3f45f4b99c406eb04d68909","retry_policy":{"retry":true,"retry_after":8}}`, ErrUpstreamBusy},
		{503, `{"code":11134,"msg":"the model provider is temporarily unavailable"}`, ErrUpstreamBusy},
		{500, `{"msg":"the model provider is temporarily unavailable"}`, ErrServer},
		// 11148 工具配对断裂：请求内容级（上游「直接重试无效，请新建任务」），
		// 换号/重试必然同样失败——不得落 ErrClient 白轮转全池。
		{400, `{"code":11148,"msg":"tool calls and tool results do not match"}`, ErrToolMismatch},
		// 5xx 外壳同样认（上游对同因有时换状态码）。
		{500, `{"code": 11148,"msg":"tool calls and tool results do not match"}`, ErrToolMismatch},
		// 防过宽：相邻错误码不误伤（11140 账号级风控、11115 超长各有归属）。
		{400, `{"code":11140,"msg":"request illegal"}`, ErrAccountFault},
		{400, `{"code":11115,"msg":"prompt is too long"}`, ErrPromptTooLong},
		// 11151 空 text 段（a message has empty content）：请求内容级，出站前由
		// empty_text_part.go 补位；真打到这里说明补位没覆盖，也不能轮转全池。
		{400, `{"code":11151,"msg":"a message has empty content"}`, ErrEmptyContent},
		{400, `{"code": 11151 , "msg":"a message has empty content"}`, ErrEmptyContent},
		// 只认结构化 code：文案单独出现不算（用户自己的消息里可能就有这句）。
		{400, `{"msg":"a message has empty content"}`, ErrClient},
		// 非 400 不认（上游目前只用 400，放宽会让别的状态码误入不轮转通道）。
		{500, `{"code":11151,"msg":"a message has empty content"}`, ErrServer},
	}
	for _, c := range cases {
		if got := Classify(c.status, c.body); got != c.want {
			t.Errorf("Classify(%d,%q)=%v want %v", c.status, c.body, got, c.want)
		}
	}
}

// TestIsRefreshThrottled 刷新频控判据：按文案判瞬时拒绝，不按 12153 这个码判
// （同一码还承载真死：Offline user session not found / invalid_grant）。
func TestIsRefreshThrottled(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"12153 刷新太频繁", &Error{Kind: ErrSessionDead, Status: 401, Msg: `code=12153 msg=刷新太频繁，请稍后再试`}, true},
		{"12153 本地化 稍后重试", &Error{Kind: ErrClient, Status: 200, Msg: `code=12153 msg=操作过于频繁，请稍后重试`}, true},
		{"429 rate limit", &Error{Kind: ErrSoftRate, Status: 429, Msg: `{"code":12153,"msg":"rate limit exceeded"}`}, true},
		{"12153 offline session（真死）", &Error{Kind: ErrSessionDead, Status: 401, Msg: `code=12153 msg=Offline user session not found`}, false},
		{"12153 invalid_grant（真死）", &Error{Kind: ErrSessionDead, Status: 401, Msg: `code=12153 msg=invalid_grant: refresh token revoked`}, false},
		{"传输层错误", errors.New("connection reset by peer"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsRefreshThrottled(tc.err); got != tc.want {
				t.Fatalf("IsRefreshThrottled=%v want %v", got, tc.want)
			}
		})
	}
}

// TestIsModelRateLimit 判断 429 body 是否明确指向模型级限流（code 6004）。
func TestIsModelRateLimit(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		// 6004：模型级限流（issue #31 的核心场景）。
		{`{"code":6004,"msg":"将在 2026-09-11 18:33:27 UTC+8 重置"}`, true},
		{`{"code": 6004,"msg":"x"}`, true},
		// 6000：上游新码，文案带「切换其他模型」才按模型级（2026-10-24 kimi 实测）。
		{`{"code":6000,"msg":"您的使用量已超出频率限制，将在 2026-10-24 19:25:18 UTC+8 重置，您也可以切换其他模型继续使用。"}`, true},
		{`{"code": 6000, "msg":"您也可以切换其他模型继续使用"}`, true},
		// 6000 但无换模型提示：账号级，不能放宽成模型级。
		{`{"code":6000,"msg":"账号并发超限"}`, false},
		// 其他 code（非模型级限流）→ 不算。
		{`{"code":11140,"msg":"The model provider is rate-limiting requests."}`, false},
		{`{"code":1,"msg":"429 rate limit"}`, false},
	}
	for _, c := range cases {
		if got := IsModelRateLimit(c.body); got != c.want {
			t.Errorf("IsModelRateLimit(%q)=%v want %v", c.body, got, c.want)
		}
	}
}

// TestParseSoftRateReset 解析上游 429 6004 msg 里的「将在 … 重置」时间（## UTC+8）。
func TestParseSoftRateReset(t *testing.T) {
	future := time.Now().Add(35 * time.Minute)
	ts := future.In(softRateResetLoc).Format("2006-01-02 15:04:05")
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{"6004 带时间+UTC+8 后缀", `{"code":6004,"msg":"将在 ` + ts + ` UTC+8 重置"}`, true},
		{"6004 带时间无后缀", `{"code":6004,"msg":"将在 ` + ts + ` 重置"}`, true},
		{"6004 无时间文案", `{"code":6004,"msg":"model usage limit exceeded"}`, false},
		{"非 6004 但带时间（ParseRateReset 统一解析；模型级豁免由调用侧按 6004 判定）", `{"code":11140,"msg":"将在 ` + ts + ` UTC+8 重置"}`, true},
		{"非法时间格式", `{"code":6004,"msg":"将在 明天 重置"}`, false},
		{"空 body", ``, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := ParseRateReset(c.body)
			if ok != c.ok {
				t.Fatalf("ok=%v want %v (body=%s)", ok, c.ok, c.body)
			}
			if ok {
				// 解析结果 = ts 在 UTC+8 解释下的墙钟（截断到分钟），应与 future 相差 ±2 分钟。
				if d := got.Sub(future); d < -2*time.Minute || d > 2*time.Minute {
					t.Errorf("parsed=%v want ~%v (diff %v)", got, future, d)
				}
				if got.Location() != time.UTC {
					// 不同指针的 FixedZone 实例相等性按 offset 判，这里只断言 offset。
					if _, off := got.Zone(); off != 8*60*60 {
						t.Errorf("zone offset=%d want +08:00", off)
					}
				}
			}
		})
	}
}

// TestParseQueueRetryAfter 6020 排队信封的重试口径在 body（data.retry_after，
// 实测真机：429 + code 6020，data 含 queue_position/retry_after/estimated_wait，
// 头侧无 Retry-After）。ParseRetryAfter 只认头，拿不到这个口径——
// parseQueueRetryAfter 补上 body 侧，供末端 429 的 Retry-After 上报使用。
func TestParseQueueRetryAfter(t *testing.T) {
	cases := []struct {
		name string
		body string
		want time.Duration
		ok   bool
	}{
		{"6020 真机形态", `{"code":6020,"msg":"queue.waiting.title","requestId":"01a181ca3b67934d01c3f64599c8490c","data":{"queue_position":2502,"queue_size":"999+","retry_after":40,"estimated_wait":12510}}`, 40 * time.Second, true},
		{"retry_after=0（不该出现的边界）", `{"code":6020,"data":{"retry_after":0}}`, 0, false},
		{"6021 无 data（queue.full 无等待口径）", `{"code":6021,"msg":"queue.full.title","requestId":"b1bc87ea"}`, 0, false},
		// 11134 供应商过载：口径在 retry_policy.retry_after（issue #188 生产实测形态）。
		{"11134 retry_policy 形态", `{"code":11134,"msg":"the model provider is temporarily unavailable, please retry later or switch to another model","requestId":"01a1b4d1b3f45f4b99c406eb04d68909","retry_policy":{"retry":true,"retry_after":8}}`, 8 * time.Second, true},
		{"11134 retry_policy 无 retry_after", `{"code":11134,"msg":"model unavailable","retry_policy":{"retry":true}}`, 0, false},
		{"非 JSON", `upstream unavailable`, 0, false},
		{"空 body", ``, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseQueueRetryAfter([]byte(c.body))
			if ok != c.ok {
				t.Fatalf("ok=%v want %v (body=%s)", ok, c.ok, c.body)
			}
			if ok && got != c.want {
				t.Errorf("got=%v want %v", got, c.want)
			}
		})
	}
	// 上限封顶：异常大的 retry_after 按 retryAfterSanity 截断，不把天文数字带回
	//（estimated_wait 是另一个字段不会误入；防上游口径漂移）。
	if d, ok := parseQueueRetryAfter([]byte(`{"code":6020,"data":{"retry_after":999999}}`)); !ok || d != retryAfterSanity {
		t.Errorf("cap: got=%v,%v want %v,true", d, ok, retryAfterSanity)
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func testClient(fn rtFunc) *Client {
	return &Client{
		HTTP:          &http.Client{Transport: fn},
		ChatBaseCN:    "https://chat.example",
		BillingBaseCN: "https://billing.example",
	}
}

func TestRefreshSuccess(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh") {
			return nil, errors.New("wrong path: " + r.URL.Path)
		}
		if r.Header.Get("X-Refresh-Token") != "oldrt" {
			return nil, errors.New("missing X-Refresh-Token")
		}
		return jsonResp(200, `{"code":0,"msg":"ok","data":{"accessToken":"newat","refreshToken":"newrt","expiresIn":3600}}`), nil
	})
	a := &auth.Auth{AccessToken: "at", RefreshToken: "oldrt", ExpiresAt: 1}
	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if a.AccessToken != "newat" || a.RefreshToken != "newrt" {
		t.Errorf("tokens not updated: %+v", a)
	}
	if a.ExpiresAt <= 1 {
		t.Errorf("expiresAt not advanced: %d", a.ExpiresAt)
	}
}

func TestRefreshPreservesExpiryWhenOmitted(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, `{"code":0,"data":{"accessToken":"newat"}}`), nil
	})
	a := &auth.Auth{AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1753600000}
	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if a.ExpiresAt != 1753600000 {
		t.Errorf("expiresAt should be preserved, got %d", a.ExpiresAt)
	}
	if a.RefreshToken != "rt" {
		t.Errorf("refreshToken should be preserved, got %s", a.RefreshToken)
	}
}

func TestRefreshSessionDead(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 401,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":12153,"msg":"Offline user session not found"}`)),
		}, nil
	})
	a := &auth.Auth{AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1}
	err := c.RefreshToken(a)
	if err == nil {
		t.Fatal("want error")
	}
	var ue *Error
	if !errors.As(err, &ue) {
		t.Fatalf("want *Error, got %T %v", err, err)
	}
	if ue.Kind != ErrSessionDead {
		t.Errorf("kind=%v want ErrSessionDead", ue.Kind)
	}
}

func TestChatStreamSendsHeadersAndStreamTrue(t *testing.T) {
	var gotAuth, gotUID, gotProduct string
	var gotBody []byte
	c := testClient(func(r *http.Request) (*http.Response, error) {
		gotAuth = r.Header.Get("Authorization")
		gotUID = r.Header.Get("X-User-Id")
		gotProduct = r.Header.Get("X-Product")
		gotBody, _ = io.ReadAll(r.Body)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}, nil
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1", EnterpriseID: "e1"}
	rc, status, respBody, err := c.ChatStream(a, []byte(`{"model":"glm-5.2","messages":[]}`), "", ChatMeta{})
	if err != nil || status != 200 {
		t.Fatalf("chat: status=%d err=%v", status, err)
	}
	if respBody != nil {
		t.Errorf("200 response should carry nil body, got %q", respBody)
	}
	rc.Close()
	if gotAuth != "Bearer at" || gotUID != "u1" || gotProduct != "SaaS" {
		t.Errorf("headers: auth=%q uid=%q product=%q", gotAuth, gotUID, gotProduct)
	}
	if !bytes.Contains(gotBody, []byte(`"stream":true`)) {
		t.Errorf("stream not forced: %s", gotBody)
	}
}

func TestFetchModelsEffortsDriveBodyDowngrade(t *testing.T) {
	var outbound []byte
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/console/enterprises/personal/models"):
			return jsonResp(200, `{"code":0,"data":{"models":[
				{"id":"glm-5.2","name":"GLM-5.2","maxInputTokens":131072,"maxOutputTokens":8192,"reasoning":{"effort":"high","supportedEfforts":["low","high"]}}
			],"agents":[{"name":"cli","models":["glm-5.2"]}]}}`), nil
		case strings.HasSuffix(r.URL.Path, "/v3/config"):
			return jsonResp(200, `{"code":0,"data":{"models":[]}}`), nil
		default:
			outbound, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			}, nil
		}
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	infos, err := c.FetchModels(a)
	if err != nil {
		t.Fatalf("fetch models: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("infos=%+v", infos)
	}
	// ModelInfo.Efforts 应携带 supportedEfforts，DefaultEffort 应携带 reasoning.effort
	if len(infos[0].Efforts) != 2 || infos[0].Efforts[0] != "low" {
		t.Errorf("infos[0].Efforts=%v", infos[0].Efforts)
	}
	if infos[0].DefaultEffort != "high" {
		t.Errorf("infos[0].DefaultEffort=%q want high", infos[0].DefaultEffort)
	}
	// glm-5.2 只支持 low/high，请求 max → 降级为 high
	rc, status, _, err := c.ChatStream(a, []byte(`{"model":"glm-5.2","reasoning_effort":"max","messages":[]}`), "", ChatMeta{})
	if err != nil || status != 200 {
		t.Fatalf("chat: status=%d err=%v", status, err)
	}
	rc.Close()
	var m map[string]any
	if err := json.Unmarshal(outbound, &m); err != nil {
		t.Fatalf("outbound unmarshal: %v (%s)", err, outbound)
	}
	if got, _ := m["reasoning_effort"].(string); got != "high" {
		t.Errorf("reasoning_effort=%v want high (outbound=%s)", m["reasoning_effort"], outbound)
	}
}

func TestEffortPolicyWiredThroughChatStream(t *testing.T) {
	// 策略接线测试：SetEffortPolicy → prepareBody → 出站 JSON。单元测试直接调
	// applyEffortPolicy，这条补上「客户端实例真的把策略带进请求」的缺口。
	var outbound []byte
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/console/enterprises/personal/models"):
			return jsonResp(200, `{"code":0,"data":{"models":[
				{"id":"glm-5.2","name":"GLM-5.2","maxInputTokens":131072,"maxOutputTokens":8192,"reasoning":{"effort":"high","supportedEfforts":["low","high"]}}
			],"agents":[{"name":"cli","models":["glm-5.2"]}]}}`), nil
		case strings.HasSuffix(r.URL.Path, "/v3/config"):
			return jsonResp(200, `{"code":0,"data":{"models":[]}}`), nil
		default:
			outbound, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			}, nil
		}
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	if _, err := c.FetchModels(a); err != nil {
		t.Fatalf("fetch models: %v", err)
	}
	send := func(body string) map[string]any {
		t.Helper()
		rc, status, _, err := c.ChatStream(a, []byte(body), "", ChatMeta{})
		if err != nil || status != 200 {
			t.Fatalf("chat: status=%d err=%v", status, err)
		}
		rc.Close()
		var m map[string]any
		if err := json.Unmarshal(outbound, &m); err != nil {
			t.Fatalf("outbound unmarshal: %v (%s)", err, outbound)
		}
		return m
	}

	c.SetEffortPolicy(&EffortPolicy{Enabled: true, DefaultEffort: "max", OverrideScope: OverrideScopeLevel})
	// 客户端没发档位 → 网关补 max 解析后的最高档 high
	if got := send(`{"model":"glm-5.2","messages":[]}`)["reasoning_effort"]; got != "high" {
		t.Errorf("filled effort=%v want high", got)
	}
	// 网关优先 → 客户端 low 被改写 high
	if got := send(`{"model":"glm-5.2","reasoning_effort":"low","messages":[]}`)["reasoning_effort"]; got != "high" {
		t.Errorf("gateway-priority effort=%v want high", got)
	}
	// 客户端优先 → 保留 low
	c.SetEffortPolicy(&EffortPolicy{Enabled: true, ClientPriority: true, DefaultEffort: "max"})
	if got := send(`{"model":"glm-5.2","reasoning_effort":"low","messages":[]}`)["reasoning_effort"]; got != "low" {
		t.Errorf("client-priority effort=%v want low", got)
	}
	// 策略关闭 → 逐字节透传（只剩既有的支持档钳制，low 本身合规）
	c.SetEffortPolicy(&EffortPolicy{Enabled: false, DefaultEffort: "max"})
	if got := send(`{"model":"glm-5.2","messages":[]}`)["reasoning_effort"]; got != nil {
		t.Errorf("policy off should not inject, got %v", got)
	}
}

func TestChatStreamHardCreditError(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(402, `{"code":1,"msg":"余额不足"}`), nil
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	_, status, respBody, err := c.ChatStream(a, []byte(`{}`), "", ChatMeta{})
	if status != 402 {
		t.Errorf("status=%d", status)
	}
	// 错误信封一次成型：≥400 返回已分类的 *Error（Kind + body 全量仍经 respBody 透出）
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != ErrHardCredit {
		t.Fatalf("hard credit should return classified *Error envelope, got %v", err)
	}
	if len(respBody) == 0 {
		t.Errorf("body should still be returned for passthrough")
	}
}

// TestChatStreamReadsMultipleChunksOverRealTransport 走真实 net/http 传输层，
// 回归 defer cancel() 导致第二块起 body Read 返回 context canceled 的断流 bug。
func TestChatStreamReadsMultipleChunksOverRealTransport(t *testing.T) {
	const frames = 6
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("http.ResponseWriter does not implement http.Flusher")
			return
		}
		for i := 1; i <= frames; i++ {
			if _, err := fmt.Fprintf(w, "data: chunk-%d\n\n", i); err != nil {
				return
			}
			flusher.Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer srv.Close()

	c := New()
	c.ChatBaseCN = srv.URL
	c.IdleTimeout = 5 * time.Second

	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	rc, status, _, err := c.ChatStream(a, []byte(`{"model":"glm-5.2","messages":[]}`), "", ChatMeta{})
	if err != nil || status != 200 {
		t.Fatalf("chat: status=%d err=%v", status, err)
	}
	defer rc.Close()

	buf := make([]byte, 1)
	var got string
	for i := 0; i < frames; i++ {
		if _, err := io.ReadFull(rc, buf); err != nil {
			t.Fatalf("read %d: %v (real transport body must not be cut)", i, err)
		}
		got += string(buf)
	}
	if strings.Contains(got, "context canceled") {
		t.Fatalf("body read hit context canceled, got %q", got)
	}
}

func TestUserResourceAggregation(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/get-user-resource") {
			return nil, errors.New("wrong path: " + r.URL.Path)
		}
		if r.Method != http.MethodPost {
			return nil, errors.New("want POST")
		}
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte(`"ProductCode":"p_tcaca"`)) {
			return nil, errors.New("missing ProductCode: " + string(body))
		}
		return jsonResp(200, `{"code":0,"data":{"Response":{"Data":{"TotalCount":2,"TotalDosage":3000,"Accounts":[
			{"PackageName":"签到包","CapacitySize":2000,"CapacityRemain":1200,"CapacityUsed":800,"CycleCapacitySize":2000,"CycleCapacityRemain":1200,"CycleCapacityUsed":800},
			{"PackageName":"体验包","CapacitySize":1000,"CapacityRemain":300,"CapacityUsed":700,"CycleCapacitySize":1000,"CycleCapacityRemain":300,"CycleCapacityUsed":700}
		]}}}}`), nil
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	remain, total, err := c.UserResource(a)
	if err != nil {
		t.Fatalf("resource: %v", err)
	}
	if remain != 1500 {
		t.Errorf("remain=%d want 1500", remain)
	}
	if total != 3000 {
		t.Errorf("total=%d want 3000", total)
	}
}

func TestUserResourceNegativeClamped(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, `{"code":0,"data":{"Response":{"Data":{"Accounts":[
			{"PackageName":"p","CycleCapacitySize":100,"CycleCapacityRemain":-50,"CycleCapacityUsed":150}
		]}}}}`), nil
	})
	remain, total, err := c.UserResource(&auth.Auth{AccessToken: "at"})
	if err != nil || remain != 0 {
		t.Errorf("remain=%d err=%v, want 0 (clamped)", remain, err)
	}
	if total != 100 {
		t.Errorf("total=%d want 100", total)
	}
}

func TestDailyCheckinAlready(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/daily-checkin") {
			return nil, errors.New("wrong path")
		}
		return jsonResp(200, `{"code":14001,"msg":"今日已签到"}`), nil
	})
	err := c.DailyCheckin(&auth.Auth{AccessToken: "at"})
	if err == nil || !strings.Contains(err.Error(), "已签到") {
		t.Errorf("err=%v", err)
	}
}

func TestBasesAlwaysCN(t *testing.T) {
	c := testClient(nil)
	cn := &auth.Auth{Domain: ""}
	other := &auth.Auth{Domain: "example.com"}
	if c.chatBase(cn) != "https://chat.example" || c.billingBase(cn) != "https://billing.example" {
		t.Error("cn bases wrong")
	}
	// 恒 CN：domain 不同不改变上游 host。
	if c.chatBase(other) != c.chatBase(cn) || c.billingBase(other) != c.billingBase(cn) {
		t.Error("bases must be CN regardless of domain")
	}
}

// TestGlobalBaseByDomain 覆盖 global 域按 auth 文件 domain 选上游主机：
// codebuddy.ai → 官方国际站，workbuddy.ai → 旧桌面端，其它/空 → 默认（官方国际站）。
//
// 为什么必须按 domain：国际域两套主机名并存（老账号 workbuddy.ai、官方 CLI 新登录
// codebuddy.ai），只按 realm 选主机必然把一半账号打到非其签发域。
func TestGlobalBaseByDomain(t *testing.T) {
	c := New()
	c.ChatBaseGlobal = ""
	c.BillingBaseGlobal = ""

	cases := []struct {
		name        string
		domain      string
		realm       string
		wantChat    string
		wantBilling string
		wantWeb     string
	}{
		{name: "官方国际站", domain: "www.codebuddy.ai",
			wantChat: "https://www.codebuddy.ai", wantBilling: "https://www.codebuddy.ai", wantWeb: "https://www.codebuddy.ai"},
		{name: "官方国际站裸域", domain: "codebuddy.ai",
			wantChat: "https://www.codebuddy.ai", wantBilling: "https://www.codebuddy.ai", wantWeb: "https://www.codebuddy.ai"},
		{name: "旧桌面端", domain: "www.workbuddy.ai",
			wantChat: "https://www.workbuddy.ai", wantBilling: "https://www.workbuddy.ai", wantWeb: "https://www.workbuddy.ai"},
		{name: "旧桌面端裸域", domain: "workbuddy.ai",
			wantChat: "https://www.workbuddy.ai", wantBilling: "https://www.workbuddy.ai", wantWeb: "https://www.workbuddy.ai"},
		// 显式 realm=global 但 domain 缺失/非国际域（手写扁平 auth）→ 回落官方国际站默认，
		// 不按 domain 猜。
		{name: "global 无 domain 回落默认", realm: "global", domain: "",
			wantChat: "https://www.codebuddy.ai", wantBilling: "https://www.codebuddy.ai", wantWeb: "https://www.codebuddy.ai"},
		{name: "global 非国际域回落默认", realm: "global", domain: "example.com",
			wantChat: "https://www.codebuddy.ai", wantBilling: "https://www.codebuddy.ai", wantWeb: "https://www.codebuddy.ai"},
		// 非 global 账号恒走 CN 三域（realm 决定域，domain 只在 global 内选主机）。
		// CN 三个 base 同源（2026-10-28 起）：客户端把 chat / billing / web 全打到
		// www.workbuddy.cn（5.9.3 真机 23 条 checkin + 12 条 resource + 13 条 growth 全在此域）。
		{name: "空 domain 非 global 走 CN", domain: "",
			wantChat: "https://www.workbuddy.cn", wantBilling: "https://www.workbuddy.cn", wantWeb: "https://www.workbuddy.cn"},
		{name: "非国际域非 global 走 CN", domain: "example.com",
			wantChat: "https://www.workbuddy.cn", wantBilling: "https://www.workbuddy.cn", wantWeb: "https://www.workbuddy.cn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &auth.Auth{Domain: tc.domain, AccessToken: "at"}
			if tc.realm != "" {
				if _, err := auth.BackfillRealmFor(a, tc.realm); err != nil {
					t.Fatalf("set realm: %v", err)
				}
			}
			if got := c.chatBase(a); got != tc.wantChat {
				t.Errorf("chatBase(realm=%q domain=%q)=%q want %q", a.Realm(), tc.domain, got, tc.wantChat)
			}
			if got := c.billingBase(a); got != tc.wantBilling {
				t.Errorf("billingBase(realm=%q domain=%q)=%q want %q", a.Realm(), tc.domain, got, tc.wantBilling)
			}
			if got := c.webBase(a); got != tc.wantWeb {
				t.Errorf("webBase(realm=%q domain=%q)=%q want %q", a.Realm(), tc.domain, got, tc.wantWeb)
			}
		})
	}

	// 显式配置优先于 domain 推断（部署侧要指到自建反代时不能被 domain 覆盖）。
	c.ChatBaseGlobal = "https://chat.global.example"
	c.BillingBaseGlobal = "https://billing.global.example"
	a := &auth.Auth{Domain: "www.codebuddy.ai", AccessToken: "at"}
	if got := c.chatBase(a); got != "https://chat.global.example" {
		t.Errorf("显式 ChatBaseGlobal 被 domain 覆盖：%q", got)
	}
	if got := c.billingBase(a); got != "https://billing.global.example" {
		t.Errorf("显式 BillingBaseGlobal 被 domain 覆盖：%q", got)
	}
}

func TestNewChatClientNoTotalTimeoutAndSharedTransport(t *testing.T) {
	c := New()
	if c.ChatHTTP == nil {
		t.Fatal("ChatHTTP should be initialized")
	}
	if c.ChatHTTP.Timeout != 0 {
		t.Errorf("ChatHTTP.Timeout=%v want 0 (no total cap)", c.ChatHTTP.Timeout)
	}
	// 共享同一个 Transport 实例，连接池不重复。
	if c.ChatHTTP.Transport != c.HTTP.Transport {
		t.Errorf("ChatHTTP and HTTP must share the same *http.Transport")
	}
	htr, ok := c.ChatHTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type=%T", c.ChatHTTP.Transport)
	}
	if htr.ResponseHeaderTimeout != 60*time.Second { // 连接层加固：响应头上限从 120s 收到 60s（慢冷启动留 3.75× 余量）
		t.Errorf("ResponseHeaderTimeout=%v want 60s", htr.ResponseHeaderTimeout)
	}
}

func TestChatStreamRoutesToChatHTTP(t *testing.T) {
	// 显式注入 ChatHTTP（可辨识标记），验证 ChatStream 走它而非 HTTP。
	chatHit, httpHit := false, false
	c := testClient(func(*http.Request) (*http.Response, error) {
		httpHit = true
		return jsonResp(200, `{}`), nil
	})
	c.ChatHTTP = &http.Client{Transport: rtFunc(func(*http.Request) (*http.Response, error) {
		chatHit = true
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}, nil
	})}
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	rc, status, _, err := c.ChatStream(a, []byte(`{}`), "", ChatMeta{})
	if err != nil || status != 200 {
		t.Fatalf("chat: status=%d err=%v", status, err)
	}
	rc.Close()
	if !chatHit {
		t.Error("ChatStream should use ChatHTTP")
	}
	if httpHit {
		t.Error("ChatStream must not use HTTP")
	}
}

func TestChatHTTPNilFallsBackToHTTP(t *testing.T) {
	c := testClient(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}, nil
	})
	if c.chatHTTP() != c.HTTP {
		t.Error("chatHTTP() should fall back to HTTP when ChatHTTP is nil")
	}
}

func TestFetchModelsDefaultEffortDualKeyAndSizes(t *testing.T) {
	// 上游双键：老模型 reasoning.effort（hy3），新模型（glm-5.3 系）只有 reasoning.defaultEffort；
	// credits/maxAllowedSize/canDisableThinking/supportsReasoning 等尺寸与能力字段应一并透出。
	//
	// 注：这条用例原先拿 auto 当「老键模型」，但 auto 是客户端自动模式开关、已从
	// 名单里剔掉（见 clientpick.go 的 autoModeIDs），故换 hy3——它同样只带老键。
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, `{"code":0,"data":{"models":[
			{"id":"glm-5.3","maxInputTokens":1000000,"maxOutputTokens":48000,"maxAllowedSize":1000000,"credits":"x0.79","supportsReasoning":true,"reasoning":{"defaultEffort":"high","canDisableThinking":true,"supportedEfforts":["low","high","max"]}},
			{"id":"hy3","maxInputTokens":192000,"maxOutputTokens":64000,"supportsReasoning":true,"reasoning":{"effort":"high"}}
		],"agents":[{"name":"cli","models":["glm-5.3","hy3"]}]}}`), nil
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	infos, err := c.FetchModels(a)
	if err != nil {
		t.Fatalf("fetch models: %v", err)
	}
	byID := map[string]ModelInfo{}
	for _, mi := range infos {
		byID[mi.ID] = mi
	}
	g := byID["glm-5.3"]
	if g.DefaultEffort != "high" {
		t.Errorf("glm-5.3 DefaultEffort=%q want high (from defaultEffort key)", g.DefaultEffort)
	}
	if !g.CanDisableThinking || !g.SupportsReasoning {
		t.Errorf("glm-5.3 capability flags: canDisable=%v supportsReasoning=%v want true/true", g.CanDisableThinking, g.SupportsReasoning)
	}
	if g.MaxAllowedSize != 1000000 || g.MaxTokens != 48000 || g.Credits != "x0.79" {
		t.Errorf("glm-5.3 sizes: maxAllowed=%d maxOut=%d credits=%q", g.MaxAllowedSize, g.MaxTokens, g.Credits)
	}
	if got := c.ModelRate("cn", "glm-5.3"); got != "0.79" {
		t.Errorf("glm-5.3 ModelRate=%q want 0.79", got)
	}
	if au := byID["hy3"]; au.DefaultEffort != "high" {
		t.Errorf("hy3 DefaultEffort=%q want high (from legacy effort key)", au.DefaultEffort)
	}
}

func TestModelRateCacheEffectiveAndNormalized(t *testing.T) {
	c := New()
	factor := 0.5
	c.storeModelRates("cn", []ModelInfo{
		{ID: "base", Credits: "x0.50 credits"},
		{ID: "promo", Credits: "x0.80", PromoFactor: &factor, PromoCredits: "0.50x"},
	})
	if got := c.ModelRate("cn", "base"); got != "0.5" {
		t.Fatalf("base rate=%q want 0.5", got)
	}
	if got := c.ModelRate("cn", "promo"); got != "0.5" {
		t.Fatalf("promo rate=%q want 0.5", got)
	}
	if got := normalizeModelRate("x0.05 credits"); got != "0.05" {
		t.Fatalf("normalizeModelRate=%q want 0.05", got)
	}
	c.storeModelRates("cn", []ModelInfo{{ID: "base", Credits: "x0.79"}})
	if got := c.ModelRate("cn", "base"); got != "0.79" {
		t.Fatalf("refreshed base rate=%q want 0.79", got)
	}
	if got := c.ModelRate("cn", "promo"); got != "" {
		t.Fatalf("stale promo rate=%q want empty after full refresh", got)
	}
}

func TestFetchModelsOverlaysV3ConfigCapabilities(t *testing.T) {
	// CLI 目录给 flash 精简字段（128K / 固定 high）；IDE /v3/config 给完整能力。
	var sawIDE bool
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/console/enterprises/personal/models"):
			return jsonResp(200, `{"code":0,"data":{"models":[
				{"id":"deepseek-v4.1-flash","name":"Deepseek-V4.1-Flash","maxInputTokens":1000000,"maxOutputTokens":128000,"credits":"x0.03 credits","supportsReasoning":true,"onlyReasoning":true,"reasoning":{"effort":"high","summary":"auto"}}
			],"agents":[{"name":"cli","models":["deepseek-v4.1-flash"]}]}}`), nil
		case strings.HasSuffix(r.URL.Path, "/v3/config"):
			sawIDE = true
			if r.Header.Get("User-Agent") != v3ProbeUACNForTest {
				t.Errorf("v3/config UA=%q want %s", r.Header.Get("User-Agent"), v3ProbeUACNForTest)
			}
			if r.Header.Get("X-Product") != "SaaS" {
				t.Errorf("X-Product=%q want SaaS", r.Header.Get("X-Product"))
			}
			if r.Header.Get("X-User-Id") != "u1" {
				t.Errorf("X-User-Id=%q want u1", r.Header.Get("X-User-Id"))
			}
			return jsonResp(200, `{"code":0,"data":{"models":[
				{"id":"deepseek-v4.1-flash","name":"Deepseek-V4.1-Flash","maxInputTokens":1000000,"maxOutputTokens":393216,"credits":"x0.03","supportsReasoning":true,"onlyReasoning":true,"reasoning":{"canDisableThinking":true,"defaultEffort":"high","summary":"auto","supportedEfforts":["low","high","max"]}}
			]}}`), nil
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			return jsonResp(404, `{}`), nil
		}
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1", Domain: "copilot.tencent.com"}
	infos, err := c.FetchModels(a)
	if err != nil {
		t.Fatalf("fetch models: %v", err)
	}
	if !sawIDE {
		t.Fatal("expected /v3/config request")
	}
	if len(infos) != 1 {
		t.Fatalf("infos=%+v", infos)
	}
	mi := infos[0]
	if mi.MaxTokens != 393216 {
		t.Errorf("MaxTokens=%d want 393216", mi.MaxTokens)
	}
	if mi.ContextWindow != 1000000 {
		t.Errorf("ContextWindow=%d want 1000000", mi.ContextWindow)
	}
	if !mi.CanDisableThinking || !mi.SupportsReasoning {
		t.Errorf("flags canDisable=%v supportsReasoning=%v", mi.CanDisableThinking, mi.SupportsReasoning)
	}
	if mi.DefaultEffort != "high" {
		t.Errorf("DefaultEffort=%q want high", mi.DefaultEffort)
	}
	if got := strings.Join(mi.Efforts, ","); got != "low,high,max" {
		t.Errorf("Efforts=%v want low,high,max", mi.Efforts)
	}
}

// TestV3PromotionsEmbedImageModel 出图模型只出现在 modelPromotions 里时也要进目录。
//
// 实测（2026-10-22，global 个人号）：/v3/config 的 data.models 里**没有任何**图片模型，
// 可用的 hy-image-3.5 只以纯模型定义形态夹在 modelPromotions 中
// （{"id":"hy-image-3.5","name":...,"tags":["text-to-image","image-to-image"]}，
// 没有 kind/discount）。只解析 models 会得出「国际版没有出图模型」的假结论，
// 而它实际可调（200 + usage{output_image_tokens:15000, credit:0.27}）。
func TestV3PromotionsEmbedImageModel(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/v3/config") {
			return jsonResp(200, `{"code":0,"data":{"models":[
				{"id":"glm-5.2","name":"GLM-5.2","maxInputTokens":1000000,"maxOutputTokens":65536}
			],"modelPromotions":[
				{"id":"hy3-free","kind":"discount","modelIds":["glm-5.2"],"priority":200,"discount":{"discountedCredits":"0x","factor":0}},
				{"id":"hy-image-3.5","name":"HY-Image-3.5","tags":["text-to-image","image-to-image"]},
				{"id":"kling-video-v3","name":"Kling-Video-V3","tags":["text-to-video","image-to-video"]}
			]}}`), nil
		}
		return jsonResp(200, `{"code":0,"data":{"models":[]}}`), nil
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1", Domain: "www.workbuddy.ai"}
	if _, err := c.FetchModels(a); err != nil {
		t.Fatalf("fetch models: %v", err)
	}
	kinds := map[string]string{}
	for _, m := range c.GenerationModels("cn") {
		kinds[m.ID] = m.GenerationKind
	}
	if kinds["kling-video-v3"] != "video" {
		t.Errorf("modelPromotions 里的出视频模型应进留存，实际 %+v", kinds)
	}
	// 注意：GenerationModels 还会按 imageRouteRealm 做域过滤（hy-image-3.5 是 global
	// 模型），所以这里直接看留存本体，验证的是「解析有没有把它收进目录」。
	stashed := map[string]bool{}
	for _, m := range c.imageModels["cn"] {
		stashed[m.ID] = true
	}
	if !stashed["hy-image-3.5"] {
		t.Errorf("modelPromotions 里的出图模型未进留存：%v", c.imageModels["cn"])
	}
	// 折扣条目（id 是优惠名而非模型名）不得被当成模型塞进目录。
	if stashed["hy3-free"] {
		t.Errorf("折扣条目不应被当作模型：%v", c.imageModels["cn"])
	}
}

// TestIsModelRateLimitCodes 模型级限流的 code 集合：6004（已有）与 14003（模型忙）。
// 14003 若漏收，槽位会落到账号级冷却——一个模型抖动就能冷掉整池（同类实现的线上事故形态）。
func TestIsModelRateLimitCodes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"6004 完整形态", `{"code":6004,"msg":"将在 2026-10-05 20:00:00 重置"}`, true},
		{"6004 带空格", `{"code": 6004}`, true},
		{"14003 模型忙", `{"code":14003,"msg":"too many requests"}`, true},
		{"14003 字符串码", `{"code":"14003"}`, true},
		{"14018 额度耗尽不算模型级", `{"code":14018,"msg":"credits exhausted"}`, false},
		{"11140 账号风控不算模型级", `{"code":11140,"msg":"request illegal"}`, false},
		{"无 code", `{"msg":"too many requests"}`, false},
	}
	for _, c := range cases {
		if got := IsModelRateLimit(c.body); got != c.want {
			t.Errorf("%s: IsModelRateLimit=%v want %v", c.name, got, c.want)
		}
	}
}

// TestIsModelBusy 区分「模型繁忙」14003 与「额度窗口用满」6004：前者没有恢复
// 时刻，只能短窗口退避；后者带「将在 … 重置」的权威墙钟。两者混用会让一次
// 瞬时抖动被停成十分钟（线上国际版就是这样整池冷 10 分钟）。
func TestIsModelBusy(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"14003 完整形态", `{"code":14003,"msg":"too many requests","displayMsg":{"zh":"模型繁忙，请换模型或稍后重试"}}`, true},
		{"14003 带空格", `{"code": 14003}`, true},
		{"14003 字符串码", `{"code":"14003"}`, true},
		{"6004 不是繁忙", `{"code":6004,"msg":"将在 2026-10-20 16:37:47 UTC+8 重置"}`, false},
		{"requestId 里出现 14003 不误判", `{"code":1,"requestId":"14003abc"}`, false},
	}
	for _, c := range cases {
		if got := IsModelBusy(c.body); got != c.want {
			t.Errorf("%s: IsModelBusy=%v want %v", c.name, got, c.want)
		}
	}
}
