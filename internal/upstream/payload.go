// payload.go 改写发往上游的 chat 请求体：
//  1. 强制 stream:true（上游拒绝非流式）
//  2. tool_choice 归一化（上游该字段是 string，对象形式会 400 code=11101）
//  3. image_url 归一化（上游只认 OpenAI 对象形态，字符串会 400 code=11101）
package upstream

import (
	"encoding/json"
	"log"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
)

// reuEscape JS 的 \uXXXX / \u{XXXX} 转义（RE2 没有 \u，只有 \x{...}）。
var reuEscape = regexp.MustCompile(`\\u\{([0-9a-fA-F]{1,6})\}|\\u([0-9a-fA-F]{4})`)

// nulPattern 匹配 pattern 里对 NUL 码位的引用：RE2 的 \x{0} / \x00，JS 的 \u0000 / \u{0}。
// issue #333：上游对这类 pattern 回 11133 整包拒收（上报者实测 400，删掉 pattern 即 200）。
// 本网关 29 号池 35 次真号请求复现不到（同一 payload 全 200），但丢掉一条 pattern 只是
// 放宽一条本地入参正则，与 #276 同口径，留着则可能整包工具作废。
var nulPattern = regexp.MustCompile(`\\x\{0+\}|\\x00|\\u0{4}|\\u\{0+\}`)

// re2Pattern 把 JS 正则里 RE2 不认的 \u 转义译成 \x{...}，并验证能编译。
// 不含 \u 时原样返回（正常 pattern 零额外开销）；译后仍编不过返回 false，由调用方丢弃。
func re2Pattern(p string) (string, bool) {
	if !strings.Contains(p, `\u`) {
		return p, true
	}
	q := reuEscape.ReplaceAllStringFunc(p, func(m string) string {
		return `\x{` + strings.Trim(m[2:], "{}") + `}`
	})
	if _, err := regexp.Compile(q); err != nil {
		return "", false
	}
	return q, true
}

// PrepareBodyOpt 单 pass 改写；sanitize=false 时行为完全还原（仅强制 stream + 归一化 tool_choice）。
func PrepareBodyOpt(src []byte, sanitize bool) []byte {
	return PrepareBodyOptWithEffortsAndDefault(src, sanitize, nil, nil)
}

// PrepareBodyOptWithEfforts 在 PrepareBodyOpt 基础上把 reasoning_effort 对齐到模型支持的档位：
// 仅当请求显式携带且模型不支持该档位时，改为**最近**的支持档（同距优先模型默认档，其次偏高）；
// 未知模型/未知档位/未携带该字段一律透传。efforts 为 nil 表示未知（不改写）。
//
// 向后兼容封装：不传 defaultEfforts（无模型声明默认档），thinking.go 回退硬编码 high。
func PrepareBodyOptWithEfforts(src []byte, sanitize bool, efforts map[string][]string) []byte {
	return PrepareBodyOptWithEffortsAndDefault(src, sanitize, efforts, nil)
}

// PrepareBodyOptWithEffortsAndDefault 完整管线：efforts 降级 + thinking.go 按
// defaultEfforts（模型声明默认档）补档。defaultEfforts 为 nil 时与旧行为一致
// （deepseek 缺档回退硬编码 high）。
func PrepareBodyOptWithEffortsAndDefault(src []byte, sanitize bool, efforts map[string][]string, defaultEfforts map[string]string) []byte {
	body, _ := PrepareBodyOptWithEffortsDefaultAndCaps(src, sanitize, efforts, defaultEfforts, nil)
	return body
}

// prepareBodyParses 记录 prepareBodyOpt 对请求体的整树解析次数（观测/回归用）。
// 每个 chat 请求在这里只应解析一次：会话键、首条 role、kimi 工具、会话字段
// 注入都已各自走零分配扫描或并入本次解析。
var prepareBodyParses atomic.Int64

// PrepareBodyParseCount 返回累计整树解析次数（供测试与面板观测）。
func PrepareBodyParseCount() int64 { return prepareBodyParses.Load() }

// ResetPrepareBodyParseCount 归零计数（供测试）。
func ResetPrepareBodyParseCount() { prepareBodyParses.Store(0) }

// SplitRealmPrefix 解析网关的 realm 前缀协议（"[realm:]model"）：
// 取第一个 ":"，前段恰为 "cn"/"global" 才剥离；否则视为裸名，realm 回落 "cn"。
// 大小写敏感（前缀必须是精确的小写枚举）。server.resolveModel 委托本函数，
// 保证选号、粘性、出站重写三处口径一致。
func SplitRealmPrefix(model string) (realm, bare string) {
	if i := strings.IndexByte(model, ':'); i >= 0 {
		switch model[:i] {
		case "cn", "global":
			return model[:i], model[i+1:]
		}
	}
	return "cn", model
}

// normalizeModelName 把出站 model 剥成裸名：上游只认裸名，realm 前缀是网关侧
// 路由协议。model 缺失或非字符串时保持原样（不二次错误化坏 body）。
func normalizeModelName(obj map[string]any) {
	cur, ok := obj["model"].(string)
	if !ok {
		return
	}
	if _, bare := SplitRealmPrefix(cur); bare != cur {
		obj["model"] = bare
	}
}

// PrepareBodyOptWithEffortsDefaultAndCaps 在 …AndDefault 之上接入模型输出上限快照：
// 无显式限额的请求按目录动态值补 max_tokens（见 injectCatalogMaxTokens）。
// maxOut 为 nil 时行为与 …AndDefault 完全一致。
// 返回改写后的请求体与本次**实际生效**的思考档位（未携带该字段/未知模型/未知档位 → ""）。
//
// 导出入口不注入 prompt_cache_key（保持既有公开语义）；生产路径由
// client.prepareBody 调用 prepareBodyOpt 并传入 cache 参数。
func PrepareBodyOptWithEffortsDefaultAndCaps(src []byte, sanitize bool, efforts map[string][]string, defaultEfforts map[string]string, maxOut map[string]int64) ([]byte, string) {
	body, _, eff := prepareBodyOpt(src, sanitize, true, efforts, defaultEfforts, maxOut, "", nil, "", "", false, 0, "", "")
	return body, eff
}

// PrepareBodyOptWithEffortPolicy 在 …Caps 之上接入网关思考档位策略（config
// thinking 节）：客户端缺档补网关默认档；client_priority=false 时按网关档位
// 改写客户端显式档（override_scope 控制是否连「关闭思考」一起改写）。
// realm 用于 thinking.model_defaults 的 "realm:model" 精确匹配；policy 为 nil
// 或未启用时与 …Caps 完全一致。
func PrepareBodyOptWithEffortPolicy(src []byte, sanitize bool, efforts map[string][]string, defaultEfforts map[string]string, maxOut map[string]int64, realm string, policy *EffortPolicy) ([]byte, string) {
	body, _, eff := prepareBodyOpt(src, sanitize, true, efforts, defaultEfforts, maxOut, realm, policy, "", "", false, 0, "", "")
	return body, eff
}

// prepareBodyOpt 保持原签名（导出封装与既有测试使用）：token 预算关闭。
// 生产路径（Client.prepareBody）走 prepareBodyOptBudget。
func prepareBodyOpt(src []byte, sanitize, brandGlobal bool, efforts map[string][]string, defaultEfforts map[string]string, maxOut map[string]int64, realm string, policy *EffortPolicy, cacheUID, cacheConversation string, injectCache bool, keepRounds int, convReqID, traceID string) ([]byte, string, string) {
	return prepareBodyOptBudget(src, sanitize, brandGlobal, efforts, defaultEfforts, maxOut, realm, policy, cacheUID, cacheConversation, injectCache, keepRounds, 0, convReqID, traceID)
}

// prepareBodyOptBudget 是完整管线：tokenBudget>0 时在拍平后的 obj 上再做一次预算裁剪。
// 位置在 trimHistory 之后：先按轮数（用户显式要的语义）裁，再按预算兜底；两者都只
// 落在整轮边界，tool 配对保持完整。
//
// injectCache=true 时在同一次 map 解析里注入 prompt_cache_key（优先级见
// promptCacheKeyFor），避免二次 Unmarshal/Marshal。
//
// 返回 (改写后请求体, 客户端原始请求档位, 本次实际生效档位)：
//   - requested 在 injectThinking 之前抓取，因此不含网关补的默认档——它回答
//     「客户端到底发没发、发的哪一档」（issue #43/#18 的判别依据）；
//   - effective 是降级后的出站档位，未携带/未知模型/未知档位 → ""。
func prepareBodyOptBudget(src []byte, sanitize, brandGlobal bool, efforts map[string][]string, defaultEfforts map[string]string, maxOut map[string]int64, realm string, policy *EffortPolicy, cacheUID, cacheConversation string, injectCache bool, keepRounds, tokenBudget int, convReqID, traceID string) ([]byte, string, string) {
	if len(src) == 0 {
		return src, "", ""
	}
	prepareBodyParses.Add(1)
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return src, "", ""
	}
	// 先剥 realm 前缀：后续 injectCatalogMaxTokens / clampGPTMinMaxTokens /
	// injectThinking / normalizeReasoningEffort 都按裸模型名查表，晚一步就会查空。
	normalizeModelName(obj)
	obj["stream"] = true
	// max_completion_tokens → max_tokens 翻译（吸收上游 PR #116，Closes #117）：
	// OpenAI 规范里 max_tokens 已 deprecated、max_completion_tokens 是新字段；
	// DeepSeek Harness 等新客户端只发别名。WorkBuddy 上游（CN /v2 与 global
	// /console 同源）只认 max_tokens——别名透传会被上游忽略后回落默认输出上限
	// （实测 32000），长流任务被截。
	translateMaxCompletionTokens(obj)
	// GPT 系过小的 max_tokens 抬到上游下限（吸收上游 fd3e142）：
	// Claude Code 切模型时发的探针 max_tokens 极小，上游 GPT 系对 <16 一律
	// 400 code=11133，全号轮转同样被拒 → 客户端永远切不过去。
	clampGPTMinMaxTokens(obj)
	// 目录动态值补默认输出上限（同 PR #116 的另一个缺口：多数客户端连别名都
	// 不发——Codex 实测不带任何限额字段，被上游默认 32000 截断）。
	injectCatalogMaxTokens(obj, maxOut)
	// stream_options 仅当 body 未显式带时补 {include_usage: true}（D7）：
	// 官方 CLI 流式必发该字段，上游据此在末帧返回 usage 用量；显式带则不覆盖。
	if _, has := obj["stream_options"]; !has {
		obj["stream_options"] = map[string]any{"include_usage": true}
	}
	normalizeToolChoice(obj)
	normalizeToolPatterns(obj)
	normalizeRoles(obj)
	normalizeImageURL(obj)
	normalizeStop(obj)
	dropReasoningContentParts(obj)
	// 历史裁剪先于 tool 配对：cut 落在整轮边界上，不会切出半个 tool 配对；
	// 万一客户端自己的历史本来就断了，后面两步照样兜底。
	trimHistory(obj, keepRounds)
	// token 预算裁剪（prompt.token_budget）：与轮数裁剪同一处、同一套整轮边界。
	// 预算换算要读已经补过 catalog 默认值的 max_tokens（injectCatalogMaxTokens
	// 在上方已执行），所以这一步必须放在 trimHistory 之后。
	if tokenBudget > 0 {
		trimToTokenBudget(obj, PromptInputLimit(obj, tokenBudget))
	}
	// tool 配对四步（见 tool_pairing.go）：先并相邻调用批，再重排早到结果，再重排插入物，最后清孤儿。
	// 所有模型一律执行（独立于 deepseek-only 的 sanitize 开关）。这是「让请求通过」的
	// 安全网——不完整配对的 tool_calls/tool 结果会让上游对之后每条消息都返 400，
	// 必须先行剔除；插在结果中间的非 tool 消息（Codex image_resize_notice）同样判
	// 配对断裂，先 repack 挪后，再 cleanup 删孤儿，两侧同口径。
	// mergeAdjacent 排最前：相邻两批 tool_calls（中间夹正文）是「前一批无结果调用」，
	// 不先并批，reorderEarly / repack 都把它当两条独立 assistant 原样放过。
	if msgs, ok := obj["messages"].([]any); ok {
		msgs, _ = mergeAdjacentToolCalls(msgs)
		msgs, _ = reorderEarlyToolResults(msgs)
		msgs, _ = repackToolResultBlocks(msgs)
		msgs, _ = cleanupOrphanToolCalls(msgs)
		// 无改动时两步都返回原 slice，这里回写等于零操作；任一步重排/删除
		// （哪怕后续步骤零改动）也必须落到 obj——不能只在「最后一步改动」时回写，
		// 否则 repack 单独生效的结果会被原 slice 覆盖丢失。
		obj["messages"] = msgs
	}
	// DeepSeek 思维链开关（见 thinking.go）：注入 thinking.type=enabled + 缺档补默认档。
	// requested 必须在 injectThinking 之前抓：它要回答的是「客户端发了什么」，
	// 而 injectThinking 会给缺档的请求补默认档——补完之后两者就再也分不开了
	// （issue #43：客户端设 max、日志显示 high，读者无法判断是「没收到 max」
	// 还是「收到了但降级」，这一列必须能自证）。
	requested := requestedEffort(obj)
	modelName, _ := obj["model"].(string)
	// 网关思考档位策略（见 effort_policy.go）同样先于 injectThinking：
	// override_scope=all 要把客户端的 off/disabled 改写成「开启 + 目标档」，
	// 晚一步就会被 injectThinking 写成 thinking.type=disabled 并删掉档位。
	// client_priority=true 时这里只在「客户端没发档位」时补默认档。
	policyEffort := applyEffortPolicy(obj, modelName, efforts[modelName], policy, realm)
	// DeepSeek 思维链开关（见 thinking.go）：注入 thinking.type=enabled + 缺档补默认档。
	// 先于 normalizeReasoningEffort 执行：补入的默认档也要走既有降级管线，
	// 模型不支持默认档时自动落到 ≤ 默认档的最高支持档（不出站不合规档位）。
	injectThinking(obj, lookupDefaultEffort(defaultEfforts, modelName))
	effort := normalizeReasoningEffort(obj, efforts, defaultEfforts)
	if policyEffort != "" {
		// 网关写入的目标档已是「解析到支持列表」的结果；降级管线不会再改它，
		// 但 effective 以实际写入值为准（off/disabled 被改写的场景 normalize
		// 也可能返回空）。
		effort = policyEffort
	}
	// 输出预算下限（见 output_budget.go）：客户端既要高档位思考、又把 max_tokens
	// 给得比「这一档的思考都装不下」还小的时候，抬到该档的下限。抬的是上限不是
	// 目标长度——模型写完了照样停，只是不再被思考挤掉正文。
	ensureMinOutputBudget(obj, effort, maxOut)
	// DeepSeek 多轮一致性：assistant 消息带 reasoning 痕迹时回填 reasoning_content
	// （requiresReasoningContentOnAssistantMessages，见 thinking.go）。
	backfillReasoningContent(obj)
	// 出站前最后一道形状检查，两条都是「不可自愈的 400」：
	//   - 空 text 段（11151）：客户端重试只会重放同一段历史，换号也救不回来；
	//   - reasoning 镜像：Kimi/GLM/MiniMax 等按 `reasoning` 读历史，只看
	//     reasoning_content 的话它们的多轮一致性校验会挂。
	// 位置必须在 repack/cleanup 之后（那两步会把字符串 content 挪到别的消息上，先补位
	// 再挪动等于漏掉被挪过去的那一段），也必须在 sanitize 之后（只含指纹的 text 段会被
	// 净化洗成空串，先补位的话出站仍带 ""，照样 11151）。
	mirrorUpstreamReasoning(obj)
	if sanitize {
		if msgs, ok := obj["messages"].([]any); ok {
			sanitizeMessages(msgs, brandGlobal)
		}
		// tools 是客户端自带的能力声明，描述由客户端作者撰写，同样会带身份句
		// （上游 issue：只洗 messages 时整段工具描述原样出站）。issue #395 同类。
		// 不看 brandGlobal：工具描述不是用户发言，identity 档下也要洗（issue #337）。
		sanitizeTools(obj["tools"])
	}
	if msgs, ok := obj["messages"].([]any); ok {
		guardEmptyTextParts(msgs)
	}
	// 会话轮级字段（issue #51）：本轮已解析好的 map 就地补，与本函数的序列化合并；
	// 旧实现是在 prepared body 上再 Unmarshal+Marshal 一次（100~500KB 的整树往返）。
	injectConversationFieldsObj(obj, convReqID, traceID)
	// prompt_cache_key：与 body 改写共用同一次 map，避免再 Unmarshal/Marshal 一遍。
	if injectCache {
		if key, ok := promptCacheKeyFor(obj, cacheUID, cacheConversation); ok {
			obj["prompt_cache_key"] = key
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return src, requested, effort
	}
	return out, requested, effort
}

// trimHistory 只保留最近 keep 轮对话（issue #99）：一轮 = 一条 user 消息，连同其后
// 的 assistant/tool 回复。更早的整轮丢弃——长会话的输入 token 几乎全在这里。
//
// 三条约束：
//   - system 消息一条不删。它们是协议与人格，删了上游要么 400 11-128 要么人格丢失；
//     cut 之前出现的 system 也提到前面保留（客户端把 system 插在中间的情况）。
//   - cut 只落在 user 下标上，所以保留段开头永远不是 tool 结果——不会切出半个
//     tool 配对（配不成对的上游直接 400）。客户端自己断掉的历史仍由后面的
//     repack/cleanup 兜底。
//   - keep <= 0 时不动 body（默认关闭，与没有这个功能完全一致）。
func trimHistory(obj map[string]any, keep int) {
	if keep <= 0 {
		return
	}
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return
	}
	users := userRoundStarts(msgs)
	if len(users) <= keep {
		return
	}
	next, ok := dropOldestRounds(msgs, len(users)-keep)
	if !ok {
		return
	}
	obj["messages"] = next
}

// 出站前的 token 预算裁剪（吸收上游 Buddy2api context_budget.py 的
// prepare_dispatch / recovery_payload 与 router.py 的 estimate_prompt_tokens /
// _trim_history，issue #88）。
//
// 与上面的 trimHistory 互补：
//   - trimHistory 按「轮数」裁（prompt.keep_recent_rounds）；
//   - 本段按「估算 token」裁（prompt.token_budget、11115 重试）。
// 两者都只落在 user 消息的整轮边界上，所以不会切出半个 tool 配对；执行顺序是先轮数
// 后预算（见 prepareBodyOptBudget）。

const (
	// DefaultPromptOutputReserve 请求未声明 max_tokens 时给输出预留的 token 数。
	// 与上游 context_budget.OUTPUT_RESERVE 同值。
	DefaultPromptOutputReserve = 8192
	// MaxPromptOutputReserve 输出预留上限：客户端要再大的输出也不能把输入预算挤成
	// 负数（上游 MAX_OUTPUT_RESERVE 同值同口径）。
	MaxPromptOutputReserve = 32768
	// MaxPromptTokenBudget prompt.token_budget 的防御上限：配置多打一个零
	// （2e9）时不该把整段历史裁成空壳。上游 _MAX_PRETRIM_BUDGET 同为 2_000_000。
	MaxPromptTokenBudget = 2_000_000
)

// EstimateTokens 估算任意 JSON 值的 token 数：CJK 1 字 ≈ 1 token，其余 4 字符 ≈
// 1 token；图片 base64（source.data / image_url 的 data 键）按每张固定 1600 记——
// 按字符数算一张截图就能顶到几十万，客户端会误判上下文已满。
//
// 不区分字段语义（model 名、工具名、参数键一起算），几千 token 量级的误差在压缩
// 阈值面前可以忽略；要精确得上游提供计数接口。与 /v1/messages/count_tokens 共用
// 本实现（唯一口径）。
func EstimateTokens(v any) int {
	switch x := v.(type) {
	case string:
		return TextTokens(x)
	case []any:
		n := 0
		for _, it := range x {
			n += EstimateTokens(it)
		}
		return n
	case map[string]any:
		n := 0
		for k, it := range x {
			if k == "data" {
				n += 1600 // 图片 base64 只可能出现在 source.data / image_url.data
				continue
			}
			n += EstimateTokens(it)
		}
		return n
	}
	return 0
}

// TextTokens CJK 1 字 ≈ 1 token，其余 4 字符 ≈ 1 token。
func TextTokens(s string) int {
	cjk, other := 0, 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			cjk++
		} else {
			other++
		}
	}
	return cjk + (other+3)/4
}

// estimatePromptTokens 估算一个 chat 请求体的输入 token：messages 与 tools 是主体
// （MCP 工具声明常有几万 token），顶层 system 字符串一并计入。
func estimatePromptTokens(obj map[string]any) int {
	n := EstimateTokens(obj["messages"]) + EstimateTokens(obj["tools"])
	if s, ok := obj["system"].(string); ok {
		n += TextTokens(s)
	}
	return n
}

// EstimatePromptTokens 估算原始 chat 请求体的输入 token（非 JSON / 无 messages → 0）。
// handler 的 11115 重试路径用它算「裁到一半」的目标。
func EstimatePromptTokens(body []byte) int {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return 0
	}
	return estimatePromptTokens(obj)
}

// PromptInputLimit 把「输入 token 预算」换算成「历史允许的估算 token 上限」：
// 输出预留取请求声明的 max_tokens（钳在 1..MaxPromptOutputReserve），未声明/非正数
// 用 DefaultPromptOutputReserve；预算连输出预留都装不下时退到一半（至少 1）。
// 与上游 context_budget.input_limit 同口径。budget<=0 返回 0（调用方据此关闭裁剪）。
func PromptInputLimit(obj map[string]any, budget int) int {
	if budget <= 0 {
		return 0
	}
	if budget > MaxPromptTokenBudget {
		budget = MaxPromptTokenBudget
	}
	reserve := int64(0)
	switch v := obj["max_tokens"].(type) {
	case float64:
		reserve = int64(v)
	case int64:
		reserve = v
	case int:
		reserve = int64(v)
	}
	if reserve <= 0 {
		reserve = DefaultPromptOutputReserve
	} else if reserve > MaxPromptOutputReserve {
		reserve = MaxPromptOutputReserve
	}
	if budget <= int(reserve) {
		if budget/2 < 1 {
			return 1
		}
		return budget / 2
	}
	return budget - int(reserve)
}

// userRoundStarts 返回每条 user 消息的下标。一轮 = 一条 user 消息及其后的
// assistant/tool 回复；裁剪只允许落在这些下标上（保证保留段开头不是 tool 结果）。
func userRoundStarts(msgs []any) []int {
	starts := make([]int, 0, 8)
	for i, m := range msgs {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "user" {
			starts = append(starts, i)
		}
	}
	return starts
}

// dropOldestRounds 丢掉最老的 n 轮，返回新 slice 与是否真的裁了。
//
// 与 trimHistory 的三条约束一致：system 消息一条不删（cut 之前的 system 提到前面
// 保留）；cut 只落在 user 下标上；n<=0 或轮数不足 → 原 slice 原样返回。
func dropOldestRounds(msgs []any, n int) ([]any, bool) {
	if n <= 0 {
		return msgs, false
	}
	users := userRoundStarts(msgs)
	if len(users) <= n {
		return msgs, false
	}
	cut := users[n]
	kept := make([]any, 0, len(msgs)-cut+4)
	for _, m := range msgs[:cut] {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "system" {
			kept = append(kept, m)
		}
	}
	return append(kept, msgs[cut:]...), true
}

// trimToTokenBudget 从最老的整轮开始丢历史，直到估算输入落进 limit；返回是否有改动。
//   - 最后一轮永远保留：单个超长 prompt 没有更早历史可裁时不动 body，由调用方按原样
//     上报（发给上游就是 11115，客户端自己能看到真实数字）；
//   - limit<=0 / 不带 messages → 不动 body。
//
// 复杂度：每丢一轮重估一次整段历史（O(轮数 × body 大小)）。只有在「已配置预算且超预算」
// 或「上游已经报 11115」时才进这个循环，正常请求零额外开销。
func trimToTokenBudget(obj map[string]any, limit int) bool {
	if limit <= 0 {
		return false
	}
	if _, ok := obj["messages"].([]any); !ok {
		return false
	}
	trimmed := false
	for estimatePromptTokens(obj) > limit {
		msgs, ok := obj["messages"].([]any)
		if !ok {
			return trimmed
		}
		next, ok := dropOldestRounds(msgs, 1)
		if !ok {
			return trimmed // 只剩最后一轮（或本来就没有 user）：没有更早历史可丢
		}
		obj["messages"] = next
		trimmed = true
	}
	return trimmed
}

// TrimToTokenBudget 在原始请求体上按 token 预算裁历史（handler 的 11115 重试路径）。
// 只改 messages，不动 model / max_tokens / tools；非 JSON 或裁不动 → 原样返回 false。
func TrimToTokenBudget(body []byte, limit int) ([]byte, bool) {
	if limit <= 0 {
		return body, false
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return body, false
	}
	if !trimToTokenBudget(obj, limit) {
		return body, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return out, true
}

// translateMaxCompletionTokens 把 OpenAI 别名 max_completion_tokens 翻译为上游
// 认的 max_tokens（吸收上游 PR #116）。规则：显式 max_tokens 优先（别名只删）；
// 别名非正数值（0/null/负数）不翻译（0/null 语义是「未设置」，负数是非法值，
// 翻译等于把垃圾搬进 max_tokens）；非数值别名（字符串等畸形）不翻译（原样
// 透传由上游报 11101 参数错）。两域同口径：CN /v2 与 global /console 是同一套
// API，翻译不分 realm。
func translateMaxCompletionTokens(obj map[string]any) {
	alias, has := obj["max_completion_tokens"]
	delete(obj, "max_completion_tokens") // 无论翻译与否，别名一律删（减少 body 体积与排障噪音）
	if !has {
		return
	}
	if _, explicit := obj["max_tokens"]; explicit {
		return // 显式 max_tokens 优先：别名只删不译
	}
	// json.Unmarshal 数字 → float64（整数去整后回写，避免 1.28e5 科学计数法/小数
	// 尾巴进上游 body）；其他数值类型防御性兼容（int 家族——手构造 map 的调用方）。
	switch v := alias.(type) {
	case float64:
		if v > 0 && v == float64(int64(v)) {
			obj["max_tokens"] = int64(v)
		}
	case int64:
		if v > 0 {
			obj["max_tokens"] = v
		}
	case int:
		if v > 0 {
			obj["max_tokens"] = int64(v)
		}
	}
}

// gptMinMaxTokens GPT 系上游接受的 max_tokens 下限。
const gptMinMaxTokens = 16

// clampGPTMinMaxTokens 把 GPT 系模型过小的 max_tokens 抬到下限（吸收上游 fd3e142）。
//
// 背景：上游 GPT 系（实测 gpt-6-sol / gpt-6-luna / gpt-5.6-sol）对 max_tokens < 16
// 一律 400 code=11133 model_param_invalid（15 拒、16 过，同号同 body 对照）；hy4 等
// 非 GPT 模型无此限制。Claude Code 切模型时发 max_tokens 极小的探针，全号轮转同样
// 被拒 → 客户端 503，模型永远切不过去。账号与 body 其余部分无关，换号无用，只能
// 在发送前修。抬到下限只放宽输出上限、不改语义；未携带字段 / 非数值 / 已达下限一律
// 不动。判据用 id 含 "gpt-"（realm 前缀 global:gpt-… 同时命中）。
func clampGPTMinMaxTokens(obj map[string]any) {
	model, _ := obj["model"].(string)
	if !strings.Contains(strings.ToLower(model), "gpt-") {
		return
	}
	var v int64
	switch n := obj["max_tokens"].(type) {
	case float64:
		v = int64(n)
	case int64:
		v = n
	case int:
		v = int64(n)
	default:
		return
	}
	if v < gptMinMaxTokens {
		obj["max_tokens"] = int64(gptMinMaxTokens)
		log.Printf("max_tokens clamped model=%s %d -> %d", model, v, gptMinMaxTokens)
	}
}

// injectCatalogMaxTokens 无显式输出限额时，按模型目录动态声明的 maxOutputTokens
// 补 max_tokens。上游对缺失限额的请求套保守默认（实测 32000），而目录声明值才是
// 模型真实预算（如 cn:deepseek-v4.1-flash 393216）——Codex 这类不发限额字段的
// 客户端写大文件会在 32000 处被无声截断（长流任务被切）。显式限额（含别名翻译
// 产物）优先，不覆盖；模型未知/目录无值不补（不编造）。
func injectCatalogMaxTokens(obj map[string]any, maxOut map[string]int64) {
	if len(maxOut) == 0 {
		return
	}
	if _, has := obj["max_tokens"]; has {
		return
	}
	model, _ := obj["model"].(string)
	if v, ok := maxOut[model]; ok && v > 0 {
		obj["max_tokens"] = v
	}
}

// effortRank 档位从低到高。
var effortRank = map[string]int{"off": 0, "minimal": 1, "low": 2, "medium": 3, "high": 4, "xhigh": 5, "max": 6}

// requestedEffort 读取客户端原始请求的思考档位（snake 优先，camel 兜底），
// 未携带或非字符串 → ""。与 normalizeReasoningEffort 的取值口径一致，
// 但**不**做降级、不补默认档：它只回答「客户端发了什么」。
//
// 为什么单独留一列：网关对 deepseek 缺档请求会补默认档（thinking.go），
// 之后 requested 与 effective 就再也分不开——日志只报 effective 时，
// 「客户端设了 max、日志却是 high」无法判断是客户端没发出去，还是被降级了
// （issue #43 / #18）。
func requestedEffort(obj map[string]any) string {
	for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
		if v, ok := obj[k].(string); ok {
			if s := strings.TrimSpace(strings.ToLower(v)); s != "" {
				return s
			}
		}
	}
	return ""
}

// normalizeReasoningEffort 把请求档位对齐到模型支持的档位（snake/camel 双字段兼容），
// 返回本次最终生效的档位（未携带字段/未知模型/未知档位/模型未缓存 → ""）。
//   - 请求档位模型支持 → 原样透传
//   - 不支持 → 取**最近**的支持档；距离相同优先模型声明的默认档，其次偏高的一档
//   - 未知模型/未知档位/未携带字段/模型未缓存 → 一律透传
//
// 为什么不一律降级：Codex 等客户端默认发 medium，而 CN 模型常见档位是 low/high/max
// （没有 medium）——一律取「≤ 请求档的最高档」会降到 low，比**不携带该字段**时的模型
// 默认档 high 还弱，客户端完全无感（issue #175）。
func normalizeReasoningEffort(obj map[string]any, efforts map[string][]string, defaultEfforts map[string]string) string {
	if len(efforts) == 0 {
		return ""
	}
	model, _ := obj["model"].(string)
	if model == "" {
		return ""
	}
	// off/none 是「关闭思考」的表达，不是可降级的档位。没有模型声明 off 档位
	// （effortRank 里 rank 0 的 off 只是排序占位），不截住就会被就近降级成最弱
	// 正档——客户端要关闭，网关却给它开了最弱的思考（实测 glm 变 low）。
	// deepseek 的关闭形态由 injectThinking 写成 thinking.type=disabled。
	if effortValueOff(obj) {
		delete(obj, "reasoning_effort")
		delete(obj, "reasoningEffort")
		return ""
	}
	supported, ok := efforts[model]
	if !ok || len(supported) == 0 {
		return ""
	}
	key := ""
	if _, present := obj["reasoning_effort"]; present {
		key = "reasoning_effort"
	} else if _, present := obj["reasoningEffort"]; present {
		key = "reasoningEffort"
	} else {
		return ""
	}
	reqStr, ok := obj[key].(string)
	if !ok {
		return ""
	}
	reqStr = strings.TrimSpace(strings.ToLower(reqStr))
	reqIdx, known := effortRank[reqStr]
	if !known {
		return ""
	}
	// 取最近档：距离最小；同距优先模型默认档，其次偏高的一档。
	def := strings.ToLower(strings.TrimSpace(lookupDefaultEffort(defaultEfforts, model)))
	best, bestIdx, bestDist := "", -1, 1<<30
	for _, s := range supported {
		idx, k := effortRank[strings.TrimSpace(strings.ToLower(s))]
		if !k {
			continue
		}
		dist := idx - reqIdx
		if dist < 0 {
			dist = -dist
		}
		if dist > bestDist {
			continue
		}
		if dist == bestDist {
			curDef := def != "" && strings.EqualFold(strings.TrimSpace(s), def)
			bestDef := def != "" && strings.EqualFold(best, def)
			switch {
			case curDef && !bestDef: // 默认档优先
			case curDef == bestDef && idx > bestIdx: // 同距宁高
			default:
				continue
			}
		}
		best, bestIdx, bestDist = s, idx, dist
	}
	if best == "" {
		return reqStr
	}
	if !strings.EqualFold(best, reqStr) {
		obj[key] = best
		log.Printf("reasoning_effort adjusted model=%s %s -> %s（模型支持 %s）",
			model, reqStr, best, strings.Join(supported, ","))
	}
	return best
}

// normalizeRoles 把 messages 里的 developer 角色归一为 system。
//
// 背景：上游对 messages 的 role 字段做白名单校验，developer 不在白名单内，
// 命中即 HTTP 400 code=11128。developer 是 OpenAI 新规范里 system 的别名
// （Codex / Cursor 等新客户端用它承载 system 级指令），改写为 system 不丢语义。
//
// 此归一化是「协议兼容」（补上游 role 白名单），不是「内容脱敏」，
// 因此有意与 SanitizeFingerprints / sanitize 参数解耦：即使 sanitize=false 也照常归一。
//
// 只认 developer 这一个值：其余 role（system/user/assistant/tool/任意未知值）一律原样保留，
// 不合并、不重排、不删除任何消息（上游对多 system 的行为尚未实测，合并会引入新变量）。
func normalizeRoles(obj map[string]any) {
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return
	}
	for i, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, ok := msg["role"].(string)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(role), "developer") {
			msg["role"] = "system"
			log.Printf("role normalized developer->system idx=%d", i)
		}
	}
}

// normalizeImageURL 兼容 OpenAI chat 多模态内容的两种 image_url 写法。
//
// OpenAI Chat Completions 规范使用对象形态 {"url":"...","detail":"..."}，
// 部分客户端（以及 Responses -> Chat 转换器）会发送字符串形态 "data:..." 或
// "https://..."。WorkBuddy 上游只接受对象形态，字符串会返回 400 code=11101
// "cannot unmarshal string into ... ImageContent"。
//
// 这里只做形状转换：字符串转 {"url": 原值}；已有对象及其中 url/detail/mime_type
// 原样保留；空字符串、缺失值、对象内非法 url 一律不补默认值，让上游返回真实错误。
func normalizeImageURL(obj map[string]any) {
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return
	}
	for _, rawMsg := range msgs {
		msg, ok := rawMsg.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok || part["type"] != "image_url" {
				continue
			}
			imageURL, ok := part["image_url"].(string)
			if !ok || imageURL == "" {
				continue
			}
			part["image_url"] = map[string]any{"url": imageURL}
		}
	}
}

// normalizeStop 兼容 OpenAI chat 请求 stop 字段的两种合法写法。
//
// OpenAI 规范允许 stop 为字符串或字符串数组（≤4 个停止词），部分客户端（SillyTavern
// 等）只发字符串形态；但上游 Go struct 把 stop 定义成 []string，字符串形态直接解码
// 失败：400 code=11101 "cannot unmarshal string into Go struct field ***.stop of type
// []string"。网关把 11101 归 ErrBadParams（不罚号但**仍轮换**），同一 body 换任何号都
// 必然同样 400——全池试完走末端透传，客户端看到「所有账号不可用」，与账号健康无关。
//
// 只做形状转换：字符串 → 单元素数组。**不 TrimSpace**——停止词的前后空白是匹配语义
// 本身（"\n\nHuman:"、"\n\n" 靠前导换行触发），裁剪等于静默改写客户端意图。空串同样
// 转 [""] 保留（不替客户端判定什么是无效值）；数组 / null / 其他类型 / 字段缺失一律不动。
func normalizeStop(obj map[string]any) {
	s, ok := obj["stop"].(string)
	if !ok {
		return
	}
	obj["stop"] = []string{s}
}

// dropReasoningContentParts 剔除 chat content 数组里的 reasoning_text / reasoning 片段
// （吸收上游 PR #159）。
//
// 场景：Codex 只走 /v1/responses，第三方中转的 responses→chat 转换器（如 new-api 的
// openai_responses_to_openai_chat_completions）会把助手历史里的思考片段原样透传进
// /v1/chat/completions；上游 content 类型白名单不含它，命中即 HTTP 400 code=11101
// 「unsupported content type at index 0: reasoning_text」。本仓自己的 responses 入站
// 不产这种片段（客户端回传的 reasoning item 在 convertInputItems 里转成消息级的
// reasoning_content 字段，不进 content），这条是给「链路上游还有别的转换器」兜底。
//
// 思考片段只是模型私有推理，下游续写不需要，剔除无副作用：
//   - 删除 type 为 reasoning_text / reasoning 的片段（TrimSpace 后比较）
//   - 删除后 content 为空且该消息无 tool_calls → 整条消息一并删除；有 tool_calls 则保留
//     （留空数组，避免破坏工具调用配对）
func dropReasoningContentParts(obj map[string]any) {
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return
	}
	out := make([]any, 0, len(msgs))
	for _, rawMsg := range msgs {
		msg, ok := rawMsg.(map[string]any)
		if !ok {
			out = append(out, rawMsg)
			continue
		}
		parts, ok := msg["content"].([]any)
		if !ok {
			out = append(out, rawMsg) // 字符串 content（或字段缺失）不受影响
			continue
		}
		kept := make([]any, 0, len(parts))
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				kept = append(kept, rawPart)
				continue
			}
			ptype, _ := part["type"].(string)
			switch strings.TrimSpace(ptype) {
			case "reasoning_text", "reasoning":
				continue
			}
			kept = append(kept, rawPart)
		}
		if len(kept) == 0 {
			if _, hasToolCalls := msg["tool_calls"]; !hasToolCalls {
				continue // 整条只剩思考片段：删掉，否则上游会为这条空 content 报错
			}
		}
		msg["content"] = kept
		out = append(out, rawMsg)
	}
	obj["messages"] = out
}

// consoleSystemFallback 兜底 system 正文：只写行为约定，不写身份（issue #187）。
const consoleSystemFallback = "Follow the user's instructions and respond in the user's language."

// ensureConsoleSystem global realm 兜底 system 注入（吸收 PR #45，防 console 域上游 code 11-128）：
// 首条消息非 system 时在 messages 最前补一条 fallback system。仅对 global 请求调用
// （CN 现状不动；即使首条就是 system 也不重复注入）。
//
// 兜底文本**不声明身份**（issue #187）：上游的判据只是「首条必须是 system」，正文不参与
// 校验；写成「You are a helpful assistant.」等于网关自己往对话里插一句身份声明，与客户端
// harness 自带的人设并列时，模型会把它当成外部注入而拒绝执行。这里只声明行为约定，
// 不碰身份。
//
// body 不可解析时原样返回（与 prepareBody 语义一致：坏 body 不在这里二次错误化）。
func ensureConsoleSystem(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return body
	}
	first, ok := msgs[0].(map[string]any)
	if ok {
		if role, _ := first["role"].(string); strings.EqualFold(strings.TrimSpace(role), "system") {
			return body // 首条已是 system：不注入
		}
	}
	obj["messages"] = append([]any{map[string]any{"role": "system", "content": consoleSystemFallback}}, msgs...)
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// normalizeToolChoice 按上游 Go struct（string 类型）改写 OpenAI tool_choice。
//   - "none"            → 删 tool_choice + 删 tools/functions
//   - {"type":"none"}   → 同上
//   - {"type":"auto"/"required"} → 字符串 "auto"/"required"
//   - {"type":"function","function":{"name":"x"}} → 字符串 "x"
//   - 其他对象/非标量 → 删 tool_choice
func normalizeToolChoice(obj map[string]any) {
	suppress := func() {
		delete(obj, "tools")
		delete(obj, "functions")
	}
	tc, present := obj["tool_choice"]
	if !present {
		return
	}
	switch v := tc.(type) {
	case string:
		if strings.EqualFold(strings.TrimSpace(v), "none") {
			delete(obj, "tool_choice")
			suppress()
		}
	case map[string]any:
		typ, _ := v["type"].(string)
		typ = strings.ToLower(strings.TrimSpace(typ))
		switch typ {
		case "none":
			delete(obj, "tool_choice")
			suppress()
		case "auto", "required":
			obj["tool_choice"] = typ
		case "function":
			name := ""
			if fn, ok := v["function"].(map[string]any); ok {
				name, _ = fn["name"].(string)
			}
			if name == "" {
				name, _ = v["name"].(string)
			}
			if name = strings.TrimSpace(name); name != "" {
				obj["tool_choice"] = name
			} else {
				obj["tool_choice"] = "auto"
			}
		default:
			delete(obj, "tool_choice")
		}
	default:
		delete(obj, "tool_choice")
	}
}

// normalizeToolPatterns 归一化 tools 子树里 pattern 的非标准转义 `\_`（→ `_`）。
//
// 上游对 tools[].function.parameters 做严格 JSON Schema/正则文法校验，pattern 含
// `\_`（转义的字面量下划线）会整体拒收：400 code=11129 invalid_function_call_
// parameters（displayMsg「工具定义不合规」）。`\_` 不是任何正则文法的合法转义，
// 但所有主流引擎（RE2/PCRE/JS Annex B）都宽容地视为 `_` 本身——上游校验器比它们
// 全部更严（对照 V8 严格文法 u 标志，唯一同样拒绝的实现）。实案：ZCode 的 exa 插件
// agent_run 工具 runId/previousRunId 带 `^agent\_run\_`，deepseek 系全家确定性 400
// → 网关侧归 ErrClient 只换号不罚但喂连败计数 → 轮转烧满 5 连败触发连败降权、
// 客户端 503（2026-09-29/30 两次实案）。schema 级拒绝换账号无用，只能在发送前修。
//
// 归一无损：`\_` 与 `_` 在所有引擎匹配语义相同（各引擎实测 + 上游对照探针：归一后
// 200），工具方功能不变。只动 tools 子树（pattern 值 + patternProperties 键）；
// 消息正文里的 `\_`（如 Windows 路径 C:\_x）不碰。其余非标转义（`\:` 等）未证实
// 触发，不扩面——有实案再议。独立于 sanitize 开关：这是「让请求通过」，不是脱敏。
func normalizeToolPatterns(obj map[string]any) {
	rawTools, ok := obj["tools"].([]any)
	if !ok {
		return
	}
	for _, raw := range rawTools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		// OpenAI 形态 tools[].function.parameters；裸 tools[].parameters 兼容。
		if fn, ok := tool["function"].(map[string]any); ok {
			fn["parameters"] = normalizeToolParameters(fn["parameters"])
		}
		if _, ok := tool["parameters"]; ok {
			tool["parameters"] = normalizeToolParameters(tool["parameters"])
		}
	}
}

// normalizeToolParameters 归一化工具顶层参数定义（补齐 type: object、补齐 properties: {} 等），
// 并递归规整深层 Schema 树，彻底根除 11129 invalid_function_call_parameters。
func normalizeToolParameters(node any) any {
	if node == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	params, ok := node.(map[string]any)
	if !ok {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	// 顶层 $ref：整份参数 schema 指向 $defs 时上游一刀拒收（实测 400 11129），而
	// 嵌套 $ref 实测 200——只有顶层要处理。能就地展开就展开（保住真实参数定义），
	// 展不开（非 #/$defs/ 的 ref、目标缺失、循环）也必须删掉：留着等于保证这颗工具
	// 每次请求都 400，删掉至少退化成一个无参工具。
	if ref, ok := params["$ref"].(string); ok {
		delete(params, "$ref")
		if defs, ok := params["$defs"].(map[string]any); ok && strings.HasPrefix(ref, "#/$defs/") {
			if t, ok := inlineKimiSchema(map[string]any{"$ref": ref}, defs, nil, 0).(map[string]any); ok {
				for k, v := range t {
					if _, dup := params[k]; !dup {
						params[k] = v
					}
				}
			}
		}
	}
	t, ok := params["type"].(string)
	if !ok || strings.TrimSpace(t) == "" {
		params["type"] = "object"
	} else {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "str":
			params["type"] = "string"
		case "int":
			params["type"] = "integer"
		case "float":
			params["type"] = "number"
		case "bool":
			params["type"] = "boolean"
		case "dict":
			params["type"] = "object"
		case "list":
			params["type"] = "array"
		}
	}
	if params["type"] == "object" {
		if _, hasProps := params["properties"].(map[string]any); !hasProps {
			params["properties"] = map[string]any{}
		}
	}
	normalizeSchemaTree(params)
	return params
}

// schemaContainerKeys 定义了 JSON Schema 规范中的容器级 map。
// 容器自身的键是属性名/定义名（用户数据），绝不能当做 Schema 关键字进行判定；
// 递归时仅遍历其子 Schema 节点。
var schemaContainerKeys = map[string]bool{
	"properties":        true,
	"patternProperties": true,
	"$defs":             true,
	"definitions":       true,
	"dependentSchemas":  true,
	// dependentRequired 的值是属性名数组、dependencies（draft-7）的值是属性名数组或子
	// schema：键都是属性名。不当容器，属性名叫 items / type 时会被当成关键字改写
	// （["type"] 被换成 {"type":"string"}）。
	"dependentRequired": true,
	"dependencies":      true,
}

// schemaDataKeys 取值是**数据**而不是 schema 的关键字：default / const / enum /
// example(s) 里的对象就是客户端声明的取值本身，里面出现 type、items、required、null
// 也只是数据。规整只作用于 schema，绝不递归进这些值——否则改写的是模型看到的默认值、
// 常量和枚举项（如 default {"type":"str"} 被改成 "string"）。
var schemaDataKeys = map[string]bool{
	"default":  true,
	"const":    true,
	"enum":     true,
	"example":  true,
	"examples": true,
}

// schemaNumberKeys / schemaBoolKeys / schemaStringKeys 三组关键字的**取值类型**同样被
// 上游按 Go 强类型反序列化校验，类型不符即整体拒收（code=11129，displayMsg「工具定义
// 不合规」）。2026-11-18 在 www.workbuddy.cn 上逐形态单独实测，每个样本只带一处缺陷：
//
//	minimum:"1"        → 400 11129      minimum:1        → 200
//	uniqueItems:"true" → 400 11129      uniqueItems:true → 200
//	description:123    → 400 11129      description:"x"  → 200
//	enum:"x"           → 400 11129      enum:["x"]       → 200
//	additionalProperties:"false" → 400 11129
//
// 弱类型客户端（Python dict、PHP array、手写 JSON 模板）序列化出来就是这些形状；同一
// 实测里联合类型 type:["string","null"]、oneOf、嵌套 $ref + $defs、items:{}、
// required 指向不存在的属性全部 200，所以这里只纠这三组与顶层 $ref，不扩面。
var schemaNumberKeys = []string{
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
	"minLength", "maxLength", "minItems", "maxItems", "minProperties", "maxProperties",
}
var schemaBoolKeys = []string{"uniqueItems", "deprecated", "readOnly", "writeOnly"}
var schemaStringKeys = []string{"description", "title", "format", "pattern"}

// coerceSchemaKeywords 把三组关键字的取值纠成上游能接受的基本类型；纠不动就删键
// （留着一个非法值等于保证整颗工具必然 400，删掉只是丢掉一条约束或注释）。
func coerceSchemaKeywords(n map[string]any) {
	for _, k := range schemaNumberKeys {
		if v, ok := n[k]; ok {
			if num, ok := schemaNumber(v); ok {
				n[k] = num
			} else {
				delete(n, k)
			}
		}
	}
	for _, k := range schemaBoolKeys {
		if v, ok := n[k]; ok {
			if b, ok := schemaBool(v); ok {
				n[k] = b
			} else {
				delete(n, k)
			}
		}
	}
	for _, k := range schemaStringKeys {
		if v, ok := n[k]; ok {
			if _, isStr := v.(string); !isStr {
				delete(n, k)
			}
		}
	}
	if v, ok := n["additionalProperties"]; ok {
		if _, isSchema := v.(map[string]any); !isSchema {
			if b, ok := schemaBool(v); ok {
				n["additionalProperties"] = b
			} else {
				delete(n, "additionalProperties")
			}
		}
	}
	for _, k := range []string{"enum", "examples"} {
		if v, ok := n[k]; ok {
			if _, isList := v.([]any); !isList {
				delete(n, k)
			}
		}
	}
}

// schemaNumber 纠数值关键字：数字原样，纯数字字符串转数值，其余（bool / 对象 /
// NaN / Infinity）判非法。encoding/json 解出来的数字一律 float64，故一并返回 float64。
func schemaNumber(v any) (any, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, false
		}
		return x, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return f, true
	}
	return nil, false
}

// schemaBool 纠布尔关键字：bool 原样，"true"/"false" 转义，其余判非法。
func schemaBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

// normalizeSchemaTree 递归归一化工具参数 schema 树：
//   - 区分 Schema 节点与 Schema 容器：容器自身键为用户属性名，只对其子 Schema 做规整；
//   - 剔除值为 nil 的关键字（description: null、title: null 等导致上游反序列化失败），
//     数据关键字（default / const / enum / example(s)）的 null 保留；
//   - 类型别名归一化（str/int/bool/dict/list 等 Python 非标类型别名映射至 JSON Schema 标准）；
//   - 关键字取值类型纠偏（数值/布尔/字符串关键字，见 coerceSchemaKeywords）；
//   - required 规整（剔除 nil、空字符串及非 string 元素，空列表直接清理）；
//   - array items 规整（解包 tuple 模式，清理 nil items）；
//   - pattern 值与 patternProperties 键里的 `\_` → `_`（patternProperties 的键也是正则；
//     map 键不可原地改，命中时重建该层）；
//   - 只有 enum、没有 type 的属性补上可无损推断的类型（见 inferEnumType）。
func normalizeSchemaTree(node any) {
	switch n := node.(type) {
	case map[string]any:
		// 0. 关键字取值类型纠偏。放在最前：纠不动的键被删掉，后面的 nil 剔除与类型推断
		// 就只看剩下的合法值，不必每步都防一次类型。
		coerceSchemaKeywords(n)
		// 1. 剔除值为 nil 的关键字（避免上游 Go 强类型反序列化失败报 11129）。
		// 数据关键字除外：const:null（只能是 null）、default:null（缺省为 null）是有意义的
		// 取值，删了就改了语义（见 schemaDataKeys）。
		for k, v := range n {
			if v == nil && !schemaDataKeys[k] {
				delete(n, k)
			}
		}

		// 2. 类型别名归一化
		if t, ok := n["type"].(string); ok {
			switch strings.ToLower(strings.TrimSpace(t)) {
			case "str":
				n["type"] = "string"
			case "int":
				n["type"] = "integer"
			case "float":
				n["type"] = "number"
			case "bool":
				n["type"] = "boolean"
			case "dict":
				n["type"] = "object"
			case "list":
				n["type"] = "array"
			case "":
				if _, hasProps := n["properties"]; hasProps {
					n["type"] = "object"
				}
			}
		}

		// 3. 规整 required 字段。重复项也要去重：`["a","a"]` 实测同样 400 11129。
		if req, hasReq := n["required"]; hasReq {
			if reqList, ok := req.([]any); ok {
				var cleaned []any
				seen := make(map[string]bool, len(reqList))
				for _, item := range reqList {
					if s, ok := item.(string); ok {
						s = strings.TrimSpace(s)
						if s != "" && !seen[s] {
							seen[s] = true
							cleaned = append(cleaned, s)
						}
					}
				}
				if len(cleaned) == 0 {
					delete(n, "required")
				} else {
					n["required"] = cleaned
				}
			} else {
				delete(n, "required")
			}
		}

		// 4. 规整 array items
		if items, hasItems := n["items"]; hasItems {
			if items == nil {
				delete(n, "items")
			} else if itemList, ok := items.([]any); ok {
				var firstDict map[string]any
				for _, it := range itemList {
					if d, ok := it.(map[string]any); ok {
						firstDict = d
						break
					}
				}
				if firstDict != nil {
					n["items"] = firstDict
				} else {
					n["items"] = map[string]any{"type": "string"}
				}
			}
		}

		// 5. pattern 转义修复
		//   - `\_`（JS 正则里非法的转义，上游 RE2 也不认）：去掉反斜杠；
		//   - `\uXXXX` / `\u{XXXX}`（JS 合法、RE2 没有 \u 转义）：换成等价的 \x{XXXX}。
		//     issue #276：REA 6.9.0 给每个路径字段挂 ^[^\uD800-\uDFFF]*$，上游按 RE2
		//     解析 → 400/11129「tools 不合规」，整个 tools 请求被拒，客户端所有工具都用
		//     不了。译完仍编不过（混了别的 RE2 不认的语法）就丢掉这个 pattern：丢它只是
		//     放宽一条本地正则，留着等于让整包工具被上游否掉。issue #333：pattern 里引用 NUL
		//     码位（\x{0} / \x00 / \u0000）时上游同样整包 11133 拒收，按同一口径丢弃。
		if p, ok := n["pattern"].(string); ok {
			if strings.Contains(p, `\_`) {
				p = strings.ReplaceAll(p, `\_`, `_`)
			}
			// NUL 引用（含译后的 \x{0}）与裸 NUL 字节一并按「编不过」处理（issue #333）。
			if fixed, compiled := re2Pattern(p); compiled && !nulPattern.MatchString(fixed) && !strings.ContainsRune(fixed, 0) {
				n["pattern"] = fixed
			} else {
				delete(n, "pattern")
			}
		}
		if props, ok := n["patternProperties"].(map[string]any); ok {
			rebuilt := false
			fixed := make(map[string]any, len(props))
			for k, v := range props {
				if strings.Contains(k, `\_`) {
					k = strings.ReplaceAll(k, `\_`, `_`)
					rebuilt = true
				}
				fixed[k] = v
			}
			if rebuilt {
				n["patternProperties"] = fixed
			}
		}

		// 6. enum 缺 type 自动推断
		if _, hasType := n["type"]; !hasType {
			if e, ok := n["enum"].([]any); ok && len(e) > 0 {
				if t := inferEnumType(e); t != "" {
					n["type"] = t
				}
			}
		}

		// 7. 递归子树：容器键只遍历子 Schema，防止容器键（如属性名 required）被当成 Schema 关键字误删
		for k, v := range n {
			if schemaDataKeys[k] {
				continue // 数据值，不是 schema（见 schemaDataKeys）
			}
			if schemaContainerKeys[k] {
				if c, ok := v.(map[string]any); ok {
					for childKey, child := range c {
						if child == nil {
							delete(c, childKey)
							continue
						}
						normalizeSchemaTree(child)
					}
				}
				continue
			}
			normalizeSchemaTree(v)
		}
	case []any:
		for _, v := range n {
			normalizeSchemaTree(v)
		}
	}
}

// inferEnumType 从 enum 取值推断 JSON Schema 类型；推不出唯一类型时返回空（不改写）。
// 数字经 encoding/json 解出来一律是 float64，故按「全为整数值」区分 integer / number。
func inferEnumType(values []any) string {
	var strs, nums, ints, bools int
	for _, v := range values {
		switch x := v.(type) {
		case string:
			strs++
		case bool:
			bools++
		case float64:
			nums++
			if x == math.Trunc(x) {
				ints++
			}
		default:
			return "" // null / 对象 / 数组：类型不唯一，不猜
		}
	}
	n := len(values)
	switch {
	case strs == n:
		return "string"
	case bools == n:
		return "boolean"
	case nums == n && ints == n:
		return "integer"
	case nums == n:
		return "number"
	}
	return ""
}
