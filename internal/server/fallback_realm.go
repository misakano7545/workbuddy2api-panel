package server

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
