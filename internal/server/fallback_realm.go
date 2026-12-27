package server

import "time"

// 跨域借调场景的模型降级查表（pool.model_fallback）。
//
// 背景：开启 pool.realm_pool_join 后，cn 请求的候选里会并入 global 账号。
// fallbackTo 原本一律按**请求域**查表：cn 请求借调到 global 账号撞 6004 时，
// 会查到 cn 的 deepseek-v4.1-flash→deepseek-v4-flash 并把 v4 发给 global 上游
// （global 没这个模型），而不是切到 global 的付费变体 -sg。
//
// fallbackLookup 把「用哪个域查表」抽成纯函数：
//   - borrowed = acctRealm 非空且 != 请求域 realm。
//   - 借调：只查账号域前缀键 acctRealm+":"+curModel，**不回落裸名键**——
//     裸名键是请求域语义（cn 配的 v4-flash 在 global 上游不存在），宁可不
//     降级，也不能把错模型发到别域上游。
//   - 同域 / acctRealm 空（预检查、选不到号）：保持既有顺序，先请求域前缀键
//     realm+":"+curModel，再回落裸名键 curModel（两域共用）。
func fallbackLookup(m map[string]string, realm, acctRealm, curModel string) (to string, borrowed bool) {
	borrowed = acctRealm != "" && acctRealm != realm
	if borrowed {
		if m == nil {
			return "", true
		}
		return m[acctRealm+":"+curModel], true
	}
	if m == nil {
		return "", false
	}
	if v := m[realm+":"+curModel]; v != "" {
		return v, false
	}
	return m[curModel], false
}

// freeQuotaMarkTTL 免费额度用尽标记的默认有效期（用户允许 12h / 24h，取 12h）。
// 上游 6004 能解析出未来 resetAt 时优先用 resetAt；否则用这个 TTL。
// 包级 var 便于测试按需调整，勿在运行时热改。
var freeQuotaMarkTTL = 12 * time.Hour

// markedPaidTarget 根据「免费额度用尽标记」决定本次出站模型是否直接改走账号域的
// 付费 fallback。
//
// 规则：标记生效（marked=true）时，只认账号域前缀键 acctRealm+":"+curModel
// （acctRealm 为空时退回 realm）；目标非空、不同于当前模型，且 permitted(realm, to)
// 放行（调用方传 allowedModel && !hiddenModel）才生效。裸名键不参与——那是 cn 同域
// 老降级语义，不能被账号级标记改道（cn 账号 6004 仍走原冷却逻辑，不写此标记）。
func markedPaidTarget(fb map[string]string, realm, acctRealm, curModel string, marked bool,
	permitted func(realm, model string) bool) (to string, ok bool) {
	if !marked || fb == nil || curModel == "" {
		return "", false
	}
	if acctRealm == "" {
		acctRealm = realm
	}
	if acctRealm == "" {
		return "", false
	}
	to = fb[acctRealm+":"+curModel]
	if to == "" || to == curModel {
		return "", false
	}
	if permitted != nil && !permitted(acctRealm, to) {
		return "", false
	}
	return to, true
}

// realmPaidFallback 查账号域前缀的付费降级目标（仅 <acctRealm>:<model> 键，
// 且目标必须通过该域白/黑名单校验）。用于 6004/14003 后写免费额度用尽标记。
func (h *Handler) realmPaidFallback(uid, model string) (acctRealm, to string, ok bool) {
	if h.cfg.Pool == nil || h.cfg.ModelFallback == nil || model == "" {
		return "", "", false
	}
	acct := h.cfg.Pool.AuthByUID(uid)
	if acct == nil {
		return "", "", false
	}
	acctRealm = acct.Realm()
	if acctRealm == "" {
		return "", "", false
	}
	fb := h.cfg.ModelFallback()
	if fb == nil {
		return "", "", false
	}
	to = fb[acctRealm+":"+model]
	if to == "" || to == model {
		return "", "", false
	}
	if !h.allowedModel(acctRealm, to) || h.hiddenModel(acctRealm, to) {
		return "", "", false
	}
	return acctRealm, to, true
}
