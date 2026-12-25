// payload_extras.go 出站 chat body 的客户端形态字段：cache_retention / reasoning_summary / extra_vars。
//
// 依据 2026-12-25 双版本真机抓包（CN 5.13.2 / GL 5.13.4 各 2 条 /v2/chat/completions：
// 标题生成 aux + 主对话 main）与静态拆包（cli/dist/codebuddy-lite-wb.mjs 的客户端实现）：
//
//	{"cache_retention":"long","extra_vars":{...},"max_tokens":...,
//	 "messages":[...],"model":"...","reasoning_effort":"high",
//	 "reasoning_summary":"auto","stream":true,"stream_options":{"include_usage":true},...}
//
// 三条规则（与客户端逐条对齐，均「缺才补、已有不动」）：
//
//  1. cache_retention —— 客户端 resolveCacheRetention()：缺省 "long"（仅当环境变量
//     CODEBUDDY_DISABLE_PROMPT_CACHING_1H 为真才 "short"）。官方每个 chat 请求都带。
//  2. reasoning_summary —— 客户端 injectReasoningSummaryIfNeeded()：
//     enableThinking() || typeof reasoning_effort === "string" || typeof reasoning?.effort === "string"
//     且 body 尚无 reasoning_summary 时写 "auto"。抓包实测：标题请求 reasoning_effort="none"
//     也带 summary（"none" 也是 string）；主对话 reasoning_effort="high" 带 summary。
//  3. extra_vars —— 客户端 message_initiator_request_processor 写 {initiator, interactionType}，
//     buildHarnessMetadata 另写 harnessMetadata（**JSON 字符串**，不是对象）：
//     {"schemaVersion":1,"harnessVersion":"<CLI 版本>","stepIndex":0,"contextWindowId":"<UUIDv7>",
//     "agent":{"depth":0}}
//
// 边界（不伪造 / 不覆盖）：
//   - 客户端已带同名键 → 一律不动（官方 body 透传场景保持原样）；
//   - extra_vars.growthEvent 不补：它来自宿主 prompt 的 _meta（本网关无从得知），官方
//     标题请求也没有它；harnessMetadata 里的 harnessVersion 取本网关出站 CLI 版本（与 UA
//     的 CLI/ 段同源，是真的），stepIndex 恒 0（网关按单请求处理、不追踪轮内步序）；
//   - contextWindowId 按会话键派生（同一会话稳定，对齐官方「同一上下文窗口同一个 id」），
//     不是每次新造。
package upstream

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// defaultCacheRetention 客户端缺省的 prompt 缓存保留档（resolveCacheRetention 的 "long"）。
const defaultCacheRetention = "long"

// procStartMs 进程启动毫秒时间：派生 contextWindowId 的 UUIDv7 时间字段用它（见 contextWindowIDFor）。
var procStartMs = time.Now().UnixMilli()

// harnessMetadata 是 extra_vars.harnessMetadata 里那段 JSON 的结构（字段顺序照抄客户端
// buildHarnessMetadata 的对象字面量：schemaVersion → harnessVersion → stepIndex →
// contextWindowId → agent）。
type harnessMetadata struct {
	SchemaVersion   int                 `json:"schemaVersion"`
	HarnessVersion  string              `json:"harnessVersion"`
	StepIndex       int                 `json:"stepIndex"`
	ContextWindowID string              `json:"contextWindowId"`
	Agent           harnessMetadataAgnt `json:"agent"`
}

type harnessMetadataAgnt struct {
	Depth int `json:"depth"`
}

// injectClientExtras 在已解析的出站 body 上补三条客户端形态字段。
//
// cliVersion 为出站 UA 的 CLI/ 段版本（空串时回落 defaultCliVersionCN）；
// convKey 为会话键（cacheKeySource，决定 contextWindowId 的稳定性）；
// convReqID 为会话轮级 ID（无会话键时的兜底种子）。
func injectClientExtras(obj map[string]any, cliVersion, convKey, convReqID string) {
	if obj == nil {
		return
	}
	if _, has := obj["cache_retention"]; !has {
		obj["cache_retention"] = defaultCacheRetention
	}
	if _, has := obj["reasoning_summary"]; !has && reasoningRequested(obj) {
		obj["reasoning_summary"] = "auto"
	}
	if _, has := obj["extra_vars"]; !has {
		obj["extra_vars"] = buildClientExtraVars(obj, cliVersion, convKey, convReqID)
	}
}

// reasoningRequested 复刻客户端 injectReasoningSummaryIfNeeded 的开启判据：
// reasoning_effort / reasoningEffort / reasoning.effort 任一为字符串，或 thinking.type=enabled。
//
// 不看 thinking.type=disabled：客户端「关思考」时仍带 reasoning_effort="none"（也是 string）
// 所以照样写 summary；本网关对关闭态会把 reasoning_effort 删掉并写 thinking.type=disabled，
// 此时不补 summary 才自洽（关思考的请求不该再要推理摘要）。
func reasoningRequested(obj map[string]any) bool {
	for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
		if _, ok := obj[k].(string); ok {
			return true
		}
	}
	if r, ok := obj["reasoning"].(map[string]any); ok {
		if _, ok := r["effort"].(string); ok {
			return true
		}
	}
	if th, ok := obj["thinking"].(map[string]any); ok {
		if typ, _ := th["type"].(string); strings.EqualFold(strings.TrimSpace(typ), "enabled") {
			return true
		}
	}
	return false
}

// buildClientExtraVars 组装 extra_vars（客户端 message_initiator_request_processor +
// buildHarnessMetadata 的形态）。
//
//	initiator:       末条消息 role=user → "user"，否则 "agent"（客户端
//	                 resolveTrailingMessageInitiator 的默认分支）
//	interactionType: 恒 "prompt"（resolveModelInteractionType 在非 auxiliary/compaction/
//	                 subagent 身份下落到 prompt）
//	harnessMetadata: JSON 字符串（不是对象），见 harnessMetadata 结构体
func buildClientExtraVars(obj map[string]any, cliVersion, convKey, convReqID string) map[string]any {
	if cliVersion == "" {
		cliVersion = defaultCliVersionCN
	}
	raw, err := json.Marshal(harnessMetadata{
		SchemaVersion:   1,
		HarnessVersion:  cliVersion,
		StepIndex:       0,
		ContextWindowID: contextWindowIDFor(convKey, convReqID),
		Agent:           harnessMetadataAgnt{Depth: 0},
	})
	if err != nil {
		return nil
	}
	return map[string]any{
		"harnessMetadata": string(raw),
		"initiator":       trailingInitiator(obj),
		"interactionType": "prompt",
	}
}

// trailingInitiator 末条消息的发起方：role=user → "user"，其余（tool / assistant /
// system 等续跑形态）→ "agent"。客户端按消息内嵌标记判定（本网关的 OpenAI 兼容
// 入口没有那些标记），用 role 作等价近似。
func trailingInitiator(obj map[string]any) string {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return "user"
	}
	last, ok := msgs[len(msgs)-1].(map[string]any)
	if !ok {
		return "user"
	}
	if role, _ := last["role"].(string); strings.EqualFold(strings.TrimSpace(role), "user") {
		return "user"
	}
	return "agent"
}

// contextWindowIDFor 派生上下文窗口 ID（UUIDv7 形态，36 字符带横线）。
//
// 官方这个 id 是「一个上下文窗口一个 UUIDv7」：同一窗口的多轮请求同值，compaction 换新。
// 本网关按会话键派生 → 同一会话稳定、不同会话不同；时间字段取进程启动毫秒（合法且
// 可解码成真实时刻，不是每次新造的随机值），版本位 7 / variant 10 与客户端一致。
// 无会话键时回落轮级 ID 作种子；两者皆空（匿名/测试直调）取进程级固定值——仍是合法
// UUIDv7，且保证同一进程内同一入参出同一字节（prepareBody 的确定性是既有测试约束）。
func contextWindowIDFor(convKey, convReqID string) string {
	seed := convKey
	if seed == "" {
		seed = convReqID
	}
	if seed == "" {
		seed = "\x00no-conversation"
	}
	sum := sha256.Sum256([]byte("wb2a:ctxwin:" + seed))
	var b [16]byte
	ms := uint64(procStartMs)
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	copy(b[6:], sum[:10])
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
