// apikeys.go 面板「API 密钥」页：签发/停用/轮换/删除下游密钥，并查看单把密钥的用量。
//
// 与管理主密钥的分工（写死在这里，别再各处解释）：
//   - 主密钥 = config.api_key（WB2A_API_KEY），面板登录、运维脚本、所有不带独立
//     key 的客户端都用它，**不进本页、不受配额/限流约束**；
//   - 本页签发的是发给别人用的下游密钥：能起名、能设积分配额/到期/每分钟上限，
//     能单独停用与轮换，删了（软删）还能查历史用量。
//
// 明文 token 只在「创建」与「轮换」的响应里出现一次，存储只有 SHA-256（见
// internal/apikey）。页面不会、也无法再次显示明文——要换就轮换。
package panel

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/apikey"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

// apiKeys 返回全部下游密钥（含已停用与软删的，前端自行灰显）+ 汇总计数。
//
//	GET /panel/api/apikeys
func (p *Panel) apiKeys(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key store not available")
		return
	}
	keys := p.cfg.APIKeys.List()
	total, active := p.cfg.APIKeys.Count()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"keys":   keys,
		"master": p.masterKeyInfo(),
		"total":  total,
		"active": active,
		// LastError 只在落盘出错时非空，面板据此提示「密钥文件没写成功」。
		"last_error": p.cfg.APIKeys.LastError(),
	})
}

// masterKeyInfo 管理主密钥的展示信息。
//
// 主密钥就是 config.api_key（或 WB2A_API_KEY）：面板登录、运维脚本、以及不做多 key
// 时客户端用的那一把都走它。它在密钥页固定显示一行，但**不可删除、不可停用、不可
// 轮换**——它是唯一的在线恢复通道，删掉/停掉就等于把自己锁在面板外面。这里只透出
// 脱敏前缀，够运维确认「我现在用的是哪一把」，不构成可直接使用的凭据。
func (p *Panel) masterKeyInfo() map[string]any {
	key := p.cfg.APIKey
	if p.cfg.Live != nil {
		key = p.cfg.Live.Load().APIKey
	}
	prefix, note := "", "未启用鉴权（api_key 为空）：所有请求直接放行"
	if key != "" {
		prefix = maskKey(key)
		note = "config.api_key / WB2A_API_KEY · 管理与运维用，无配额、不限流"
	}
	return map[string]any{
		"id":     "master",
		"name":   "主密钥",
		"prefix": prefix,
		// token 只在有值时给（未启用鉴权的部署没有 key 可显示）。
		"token":   key,
		"note":    note,
		"managed": true,
		"alive":   true,
	}
}

// maskKey 脱敏：前 8 位 + 后 4 位，中间省略。太短的串整体打码，避免「脱敏等于明示」。
func maskKey(key string) string {
	if len(key) <= 12 {
		return "••••••"
	}
	return key[:8] + "…" + key[len(key)-4:]
}

// apiKeyCreate 签发一把新密钥，响应里带一次性明文 token 与脱敏视图。
//
//	POST /panel/api/apikeys/create
//	body: {"name":"…","quota":0,"rpm":0,"expires_days":0,"note":"…"}
func (p *Panel) apiKeyCreate(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key store not available")
		return
	}
	var body struct {
		Name        string  `json:"name"`
		Quota       float64 `json:"quota"`
		RPM         int     `json:"rpm"`
		ExpiresDays int     `json:"expires_days"`
		Note        string  `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if body.Quota < 0 || body.RPM < 0 || body.ExpiresDays < 0 {
		writeErr(w, http.StatusBadRequest, "quota/rpm/expires_days 不能为负")
		return
	}
	key, token, err := p.cfg.APIKeys.Create(body.Name, body.ExpiresDays, body.Quota, body.RPM, body.Note)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("panel: 签发 API 密钥 id=%s name=%q quota=%v rpm=%d 到期天数=%d", key.ID, key.Name, key.Quota, key.RPM, body.ExpiresDays)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key, "token": token})
}

// apiKeyUpdate 改配额 / 每分钟上限 / 到期天数 / 备注。
//
//	POST /panel/api/apikeys/{id}/update
func (p *Panel) apiKeyUpdate(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key store not available")
		return
	}
	id := r.PathValue("id")
	var body struct {
		Quota float64 `json:"quota"`
		RPM   int     `json:"rpm"`
		// ExpiresDays 省略/null = 不改到期时间；0 = 清空为永久；>0 = 重新设天数。
		ExpiresDays *int    `json:"expires_days"`
		Note        *string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if body.Quota < 0 || body.RPM < 0 || (body.ExpiresDays != nil && *body.ExpiresDays < 0) {
		writeErr(w, http.StatusBadRequest, "quota/rpm/expires_days 不能为负")
		return
	}
	key, err := p.cfg.APIKeys.Update(id, body.Quota, body.RPM, body.ExpiresDays, body.Note)
	if err != nil {
		p.writeAPIKeyErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key})
}

// apiKeyStatus 停用/启用。
//
//	POST /panel/api/apikeys/{id}/disable | /enable
func (p *Panel) apiKeyStatus(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p.cfg.APIKeys == nil {
			writeErr(w, http.StatusNotImplemented, "api key store not available")
			return
		}
		key, err := p.cfg.APIKeys.SetStatus(r.PathValue("id"), status)
		if err != nil {
			p.writeAPIKeyErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key})
	}
}

// apiKeyDelete 软删：token 立即失效，历史用量保留。
//
//	POST /panel/api/apikeys/{id}/delete
func (p *Panel) apiKeyDelete(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key store not available")
		return
	}
	if err := p.cfg.APIKeys.Delete(r.PathValue("id")); err != nil {
		p.writeAPIKeyErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// apiKeyRotate 换一把新 token（旧的立即失效），响应里带一次性明文。
//
//	POST /panel/api/apikeys/{id}/rotate
func (p *Panel) apiKeyRotate(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key store not available")
		return
	}
	token, err := p.cfg.APIKeys.Rotate(r.PathValue("id"))
	if err != nil {
		p.writeAPIKeyErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": token})
}

// apiKeyReset 把累计用量清零（配额耗尽但想继续用）。
//
//	POST /panel/api/apikeys/{id}/reset_usage
func (p *Panel) apiKeyReset(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key store not available")
		return
	}
	if err := p.cfg.APIKeys.ResetUsage(r.PathValue("id")); err != nil {
		p.writeAPIKeyErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// keyUsageAgg 一把密钥在事件归档窗口内的汇总。
type keyUsageAgg struct {
	Requests int64
	Tokens   int64
	Credits  float64
	Cost     float64
	Priced   int64
}

// apiKeyUsageAll 全量扫描归档，按密钥汇总窗口内的请求/Token/积分/费用。
//
//	GET /panel/api/apikeys/usage?hours=…|from=…&to=…
//
// 为什么单独一个端点：列表每行都要显示「这段时间这把 key 花了多少」，逐个 key 打一次
// /usage 就是 N 次归档扫描；这里扫一遍按 key_id 分组，成本与 key 数量无关。
//
// 口径边界（写清楚免得再对不上数）：
//   - keys 只含**发出去的下游密钥**；主密钥（归档里 key_id 为空）单独放在
//     master_usage 里，两套数字互不混合（顶部合计只算下游密钥）。
//   - 来源是请求事件归档，受 logging.request_archive_max_mb（默认 100MB）与保留天数
//     限制；归档裁掉的部分不在这里体现，scanned/matched 如实回显扫了多少条。
func (p *Panel) apiKeyUsageAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIKeys == nil || p.cfg.RequestLog == nil {
		writeErr(w, http.StatusNotImplemented, "api key usage not available")
		return
	}
	win, ok := usageWindow(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid window")
		return
	}
	from, to := usageWindowLabel(win)
	// 全量流式聚合：ReadArchive 上限 1000 条（展示口径），用它统计「区间请求/费用」
	// 会被静默截断成 1000——面板上看起来像「这个键只用了 1000 次」，金额也随之偏小。
	aggs := map[string]*keyUsageAgg{}
	// 主密钥单独累计：它要有自己的数（用户要看「主密钥这段时间用了多少」），
	// 但**不能**并进 keys 列表或顶部合计——那些是「发出去的下游密钥」的口径。
	masterAgg := &keyUsageAgg{}
	matched := 0
	scanned, files, err := p.cfg.RequestLog.Aggregate(reqlog.Filter{From: win.From, To: win.To}, func(e reqlog.Event) {
		if e.KeyID == "" {
			masterAgg.Requests++
			masterAgg.Tokens += e.TotalTokens
			masterAgg.Credits += e.Credit
			if cost, ok := p.eventCost(e); ok {
				masterAgg.Cost += cost
				masterAgg.Priced++
			}
			return
		}
		matched++
		keyID := e.KeyID
		a := aggs[keyID]
		if a == nil {
			a = &keyUsageAgg{}
			aggs[keyID] = a
		}
		a.Requests++
		a.Tokens += e.TotalTokens
		a.Credits += e.Credit
		// 部署前的事件没有固化 cost_*：现场按当前价补算，否则「费用」只统计新事件，
		// 与「积分/请求」明显不同源，看起来就是错的。
		if cost, ok := p.eventCost(e); ok {
			a.Cost += cost
			a.Priced++
		}
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	keys := p.cfg.APIKeys.List()
	// 只回下游密钥：主密钥的区间数字不从归档算（见上面的跳过），前端对它显示「—」。
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, usageItem(k.ID, aggs))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"window_from": from,
		"window_to":   to,
		"scanned":     scanned,
		"matched":     matched,
		"files":       files,
		"keys":        out,
		// master_usage 主密钥自己的区间用量（归档口径，独立统计，不并入上面两项）。
		"master_usage": map[string]any{
			"requests":    masterAgg.Requests,
			"tokens":      masterAgg.Tokens,
			"credits":     round4(masterAgg.Credits),
			"cost_est":    round4(masterAgg.Cost),
			"priced_rows": masterAgg.Priced,
		},
		"generated": time.Now().Format(time.RFC3339),
	})
}

// eventCost 单条事件的费用（元）：优先用归档里固化的 cost_est，缺失时按当前价现算。
//
// 现算的兜底口径与网关写事件时一致：没有缓存拆分但给了 prompt 总数就整段按未命中
// 计价（贵的那档），宁可高估也不把开销算成 0；模型未配价则返回 ok=false。
func (p *Panel) eventCost(e reqlog.Event) (float64, bool) {
	if e.CostKnown {
		return e.CostEst, true
	}
	tbl := p.cfg.Pricing
	if tbl == nil {
		return 0, false
	}
	hit, miss, out := e.CacheHitTokens, e.CacheMissTokens, e.CompletionTokens
	if hit == 0 && miss == 0 && e.PromptTokens > 0 {
		miss = e.PromptTokens
	}
	if hit == 0 && miss == 0 && out == 0 {
		return 0, false
	}
	model := e.Model
	if e.ModelEff != "" {
		model = e.ModelEff
	}
	h, m, o, priced, _ := tbl.CostParts(model, hit, miss, out)
	if !priced {
		return 0, false
	}
	cost := h + m + o
	if !tbl.IsPeak(e.Time) {
		cost *= tbl.Ratio()
	}
	return cost, true
}

// usageItem 拼一行区间用量；没有流量的 key 给零值（前端照样能对齐列）。
func usageItem(id string, aggs map[string]*keyUsageAgg) map[string]any {
	item := map[string]any{"id": id, "requests": 0, "tokens": 0, "credits": 0, "cost_est": 0, "priced_rows": 0}
	if a := aggs[id]; a != nil {
		item["requests"] = a.Requests
		item["tokens"] = a.Tokens
		item["credits"] = round4(a.Credits)
		item["cost_est"] = round4(a.Cost)
		item["priced_rows"] = a.Priced
	}
	return item
}

// writeAPIKeyErr 把存储层错误映射成 HTTP 状态：不存在 → 404，其余 → 400。
func (p *Panel) writeAPIKeyErr(w http.ResponseWriter, err error) {
	if err == apikey.ErrNotFound {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeErr(w, http.StatusBadRequest, err.Error())
}
