// conv_fields.go 把会话轮级字段写进出站消息体，对齐官方桌面端的 chat body 形态
// （issue #51 body 侧）。
//
// 官方实测（国际版 5.8.4 / 国内版 5.8.3 同构，见 capture/raw3、capture/raw8）：
//
//	messages[i] = {
//	  "role": "user",
//	  "content": [{"type":"text","text":"..."}],
//	  "agent": "cli",
//	  "conversationRequestId": "<该轮的 X-Conversation-Request-ID>",   ← 轮级
//	}
//
// 2026-12-18 本地抓包修正（5.13.1 CLI / 2.185.0 与 5.8.4 CLI 均同）：官方 chat body 的
// user 消息只有 role/content/agent/conversationRequestId 四个键，**没有**
// startsNewUserRequest——那是客户端内部 providerData 的字段，序列化到线上前被剥掉。
// 网关此前多写这一键，是可判别的自造形态；已删除。
//
//	messages[i] = {          // assistant
//	  "role": "assistant", ..., "conversationRequestId": "<产出它的那一轮>",
//	  "messageId": "<那条消息的 X-Request-ID>", "traceId": ...,
//	  "model"/"requestModelId"/"requestModelName"/"usage"/"rawUsage"/"reasoning"/"stepSeq"
//	}
//
// 也就是说：客户端把「这一轮属于哪个 request-id」同时写在**头**和**体**里。
// 网关之前只写了头，body 里一条都没有——头体不一致本身就是可判别的形态。
//
// 边界（不伪造）：
//   - 只给「当前轮」的最后一条 user 消息写 conversationRequestId；
//   - 历史消息的轮级 ID 客户端没给（OpenAI 协议无此字段），网关无从得知，**不编造**——
//     宁可少写，也不写一个对不上的值（对不上的 ID 比缺失更容易被关联分析抓出来）；
//   - assistant 消息的 messageId / usage / model 等由真实调用产出，历史部分同样不补。
package upstream

import (
	"encoding/json"
	"strings"

	"github.com/misakano7545/workbuddy2api-panel/internal/orderedjson"
)

// agentCLI 官方 chat 出站每条消息都带的 agent 段（两版实测均为 `cli`）。
const agentCLI = "cli"

// injectConversationFields 在已改写的出站 body 上补会话轮级字段（字节入口）。
//
// 热路径不走这里：prepareBodyOpt 已经持有解析好的 obj，注入与它的序列化合并成
// 一次（见 injectConversationFieldsObj）。本函数保留给测试与独立调用方。
func injectConversationFields(body []byte, convReqID string) []byte {
	if len(body) == 0 || convReqID == "" {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	if !injectConversationFieldsObj(obj, convReqID, "") {
		return body
	}
	return orderedjson.Marshal(body, obj)
}

// injectConversationFieldsObj 在已解析的 obj 上补会话轮级字段，返回是否改动。
// convReqID 为空或没有可写的当前轮时不写轮级字段；traceID 为空时不补链路标注。
// 两者都为空则完全不动（不写空值、不凭空造消息）。
func injectConversationFieldsObj(obj map[string]any, convReqID, traceID string) bool {
	if obj == nil {
		return false
	}
	changed := false
	if traceID != "" {
		changed = stampHistoryTrace(obj, traceID) || changed
	}
	if convReqID != "" {
		changed = stampCurrentTurn(obj, convReqID) || changed
	}
	return changed
}

// stampHistoryTrace 给历史 assistant / tool 消息补 traceId 与 tool 消息的 agent。
//
// 依据 2026-12-02 国际版 5.11.7 抓包（一轮带工具调用的真实 body，assistant 与 tool
// 两条消息都是客户端**重放**的历史）：
//
//	assistant: conversationRequestId/messageId/stepSeq/model/requestModelId/
//	           requestModelName/traceId/reasoning/tool_calls
//	tool:      tool_call_id/conversationRequestId/messageId/stepSeq/agent/model/
//	           requestModelId/requestModelName/traceId
//
// 其中**只有 traceId 与 tool 消息的 agent 是网关如实知道的**：
//   - traceId 是会话级常量（同会话所有消息同值，见 sessionTraceID），重放历史时照样成立；
//   - agent 恒为 `cli`（客户端常量表），与消息属于哪一轮无关。
//
// 其余字段一律不补：messageId / conversationRequestId / stepSeq / model /
// requestModelId 都是**产出那条消息的那一轮**的事实，网关按请求处理、不留历史，
// 编一个对不上的值比缺失更容易被关联分析抓出来（同本文件头部「不伪造」的边界）。
//
// 客户端自带同名字段的原样保留（OpenAI 兼容网关转发官方 body 的场景）。
func stampHistoryTrace(obj map[string]any, traceID string) bool {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	changed := false
	for i, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		switch strings.ToLower(role) {
		case "assistant", "tool":
		default:
			continue
		}
		if v, _ := m["traceId"].(string); v == "" {
			m["traceId"] = traceID
			changed = true
		}
		// 真机只有 user 与 tool 带 agent（assistant 没有），故只给 tool 补。
		if strings.EqualFold(role, "tool") {
			if v, _ := m["agent"].(string); v == "" {
				m["agent"] = agentCLI
				changed = true
			}
		}
		msgs[i] = m
	}
	if changed {
		obj["messages"] = msgs
	}
	return changed
}

// stampCurrentTurn 给当前轮（最后一条 user 消息）补 conversationRequestId / agent
// （不写 startsNewUserRequest：官方线上 body 无此键，见文件头）。
func stampCurrentTurn(obj map[string]any, convReqID string) bool {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	// 找最后一条 user 消息：它就是「当前轮」的起点（官方 startsNewUserRequest 语义）。
	idx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		m, ok := msgs[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); strings.EqualFold(role, "user") {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	cur, ok := msgs[idx].(map[string]any)
	if !ok {
		return false
	}
	// 客户端若已自带（OpenAI 兼容网关转发官方 body 的场景）→ 原值优先，不覆盖。
	if v, _ := cur["conversationRequestId"].(string); v != "" {
		return false
	}
	cur["conversationRequestId"] = convReqID
	if v, _ := cur["agent"].(string); v == "" {
		cur["agent"] = agentCLI
	}
	msgs[idx] = cur
	obj["messages"] = msgs
	return true
}
