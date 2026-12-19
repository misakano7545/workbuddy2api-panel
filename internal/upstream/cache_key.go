// cache_key.go 注入上游 prompt_cache_key 字段（P0 费用优化）。
//
// 逆向实测（buddy-adapter.ts:706-714）：上游服务端支持 prompt_cache_key，
// 同一段 8k token 前缀：
//   - 不带 → prompt_cache_hit_tokens=0, credit≈0.34
//   - 带   → prompt_cache_hit_tokens=7808, credit≈0.02（费用降 ~17×）
//
// 网关在此为每个出站 chat 请求注入一个稳定、按账号隔离的 cache key，
// 让同一客户端对同一账号的连续请求复用上游前缀缓存。
//
// 2026-12-18 本地抓包备注（5.13.1 CLI / 2.185.0）：官方 chat body 里没有
// prompt_cache_key 字段（product.json 与实抓 body 均无）——这是网关自加的字段，
// 但它是已实测的费用优化（不带→credit≈0.34 / 带→≈0.02），且客户端自带 key 时原值
// 优先（Codex 等会发）。保留注入；形态对齐上由 orderedjson 保证它在 canonical
// 位置追加，不破坏键序。
package upstream

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/misakano7545/workbuddy2api-panel/internal/orderedjson"
)

// promptCacheKeyFor 计算应写入的 prompt_cache_key。ok=false 表示客户端已带非空
// key，调用方必须保留原值（不覆盖、不重新序列化）。
//
// 优先级：客户端原值 > body 的 conversation_id > conversationId > 入参 conversationID。
// 生成键按账号隔离（uid8 段），跨账号绝不碰撞。
func promptCacheKeyFor(obj map[string]any, uid, conversationID string) (string, bool) {
	// 优先级 1：客户端已显式带 key → 绝不覆盖。
	if existing, ok := obj["prompt_cache_key"].(string); ok && existing != "" {
		return "", false
	}
	// 优先级 2：body 里的 conversation_id / conversationId 做会话哈希源。
	conv := conversationID
	if v := strField(obj, "conversation_id"); v != "" {
		conv = v
	} else if v := strField(obj, "conversationId"); v != "" {
		conv = v
	}
	return buildCacheKey(uid, conv), true
}

// InjectPromptCacheKey 在已改写的出站 body 上注入 prompt_cache_key 字段。
//
// 优先级：
//  1. body 已带 prompt_cache_key → 原值保留（客户端自知复用哪个键）
//  2. body 已带 conversation_id / conversationId → 用它做会话哈希源
//  3. 都没有 → 用入站 conversationID 参数（来自 X-Conversation-ID 头解析）
//
// 安全约束——按账号隔离：
//   - 生成键格式 = UUID v4 形态 36 字符（见 buildCacheKey），与官方 X-Conversation-ID 同形
//   - uid 是哈希输入的一部分，跨账号绝不相同 → 跨账号缓存键绝不碰撞
//   - 跨账号复用同一 cache key 会让上游命中错账号的前缀缓存、泄露对方对话，故 uid 是硬隔离因子
//   - 键里不再出现项目缩写或 uid 明文段（issue #51：那三处都是可判别指纹）
//
// 入参 uid 为账号 UID（空则哈希只由会话源决定，跨账号隔离退化但仍注入键；调用方应保证传真实 UID）。
// 入参 conversationID 为网关解析出的会话标识（body 里没有 conversation_id 时用它做哈希源）。
// 两源都空时哈希源固化为空串（每次新会话不复用前缀；uid 非空时仍按账号隔离）。
// body 不可解析时原样返回（与 prepareBody 语义一致：坏 body 不二次错误化）。
//
// 生产路径已在 prepareBody 的同一次解析里注入（见 prepareBodyOpt）；本函数保留为
// 独立入口与测试锚点，两者共用 promptCacheKeyFor，规则不会漂移。
func InjectPromptCacheKey(body []byte, uid, conversationID string) []byte {
	if len(body) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	key, ok := promptCacheKeyFor(obj, uid, conversationID)
	if !ok {
		return body // 客户端已有非空 key：原样返回，不重新序列化
	}
	obj["prompt_cache_key"] = key
	return orderedjson.Marshal(body, obj)
}

// cacheKeySource prompt_cache_key 的会话段来源：客户端声明的会话（ConversationID）优先，
// 否则用网关派生的粘性会话键（CacheKeyID，见 ChatMeta）。两者都空 → 沿用每账号常量槽
// （原行为，空会话不复用前缀）。
func cacheKeySource(meta ChatMeta) string {
	if meta.ConversationID != "" {
		return meta.ConversationID
	}
	return meta.CacheKeyID
}

// buildCacheKey 生成与官方客户端同形的会话标识：UUID v4 形态的 36 字符。
//
// 为什么不再带前缀（issue #51，真机取证见 capture/REPORT.md）：官方出站
// X-Conversation-ID 实测恒为 `xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx`（36 字符带横线
// UUID）。旧实现 `wb2a-<uid8>-<convHex>` 长 48、自带项目缩写、并把账号 UID 前 8 位
// 明文写进请求头与 body——三处都可与官方值区分，等于自证网关身份。
//
// 语义不变：
//   - uid 仍参与哈希输入 → 跨账号绝不碰撞（隔离靠哈希输入，不再靠明文 uid 段）；
//   - 同 (uid, conversation) 恒得同值 → 会话级前缀缓存槽语义与旧实现一致；
//   - 空会话源时参数固化，仍不复用其他会话的槽。
func buildCacheKey(uid, conversation string) string {
	return buildStableUUID(uid, conversation, "")
}

// buildStableUUID 由 (uid, conversation, purpose) 稳定派生一个 UUID v4 形态的 36 字符值。
//
// purpose 是**域分隔段**：同一 (账号, 会话) 需要多个互不相同又各自稳定的标识时用它区分
// （例如会话 ID 与 acp-connection-id —— 官方这两个值不同，但都按会话稳定）。
// purpose 为空时输入与历史 `buildCacheKey` 逐字节一致，已有缓存槽零漂移。
//
// 版本/变体位按 RFC 4122 置位（第 7 字节 0x40、第 9 字节 0x80），使形态与真 UUID v4
// 完全一致——否则 `4xxx`/`89ab` 位置出现别的值，反而是另一种可判别特征。
func buildStableUUID(uid, conversation, purpose string) string {
	in := uid + "|" + conversation
	if purpose != "" {
		in += "|" + purpose
	}
	sum := sha256.Sum256([]byte(in))
	var u [16]byte
	copy(u[:], sum[:16])
	u[6] = (u[6] & 0x0f) | 0x40 // version 4
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// buildTimeOrderedUUID 由 (uid, conversation, purpose) 稳定派生一个 **UUIDv7 形态**的
// 36 字符值（48 bit 时间位 + 版本 7 + RFC 4122 变体位）。
//
// 为什么会话类 ID 必须 v7 而不是 v4：5.9.3 真机 X-Conversation-ID / acp-connection-id
// 恒为 `01a1815d-dacf-75f1-…`（第 13 位恒 7、前 48 bit 解出该次操作时刻，见
// session.NewTimeOrderedID 的取证注释）。派生分支若摆 v4 位（第 13 位 4），是**与真机
// 相反**的形态特征——比「不走派生」更容易被判别。cn_contract_test 的 uuidV7Re 钉这条。
//
// 稳定性与伪时间位：时间位不能取 time.Now()，否则同一 (账号, 会话) 每轮换值、前缀缓存
// 槽全废。故 48 bit 时间位也做成**哈希派生的伪时间**：锚定 2026-01-01，24 个月窗口，
// 落点由 sha256(uid|conv|purpose) 决定 —— 同签名恒同值，解出来是合理的历史时刻，
// 不是越界到 1974/5000 年那种一眼假的值（上游若解码时间位也看不出破绽）。
//
// 注：prompt_cache_key 仍走 buildStableUUID（v4 形态），刻意不改——那一侧无真机对照，
// 改了等于让存量会话的前缀缓存槽整体漂移一次。头部族（X-Conversation-ID /
// acp-connection-id）改 v7 后同样会有一次性的槽位重暖，之后照旧稳定。
func buildTimeOrderedUUID(uid, conversation, purpose string) string {
	in := uid + "|" + conversation
	if purpose != "" {
		in += "|" + purpose
	}
	sum := sha256.Sum256([]byte(in))
	const (
		anchorMS = int64(1767225600000)                 // 2026-01-01T00:00:00Z
		windowMS = int64(24 * 30 * 24 * 60 * 60 * 1000) // ≈24 个月
	)
	ms := uint64(anchorMS + int64(binary.BigEndian.Uint64(sum[8:16])%uint64(windowMS)))
	var u [16]byte
	u[0] = byte(ms >> 40)
	u[1] = byte(ms >> 32)
	u[2] = byte(ms >> 24)
	u[3] = byte(ms >> 16)
	u[4] = byte(ms >> 8)
	u[5] = byte(ms)
	copy(u[6:], sum[:10])
	u[6] = (u[6] & 0x0f) | 0x70 // version 7
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// strField 从 map 取 string 字段，非 string 或空串返回 ""。
func strField(obj map[string]any, key string) string {
	v, ok := obj[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}
