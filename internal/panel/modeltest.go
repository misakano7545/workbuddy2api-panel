// modeltest.go 面板「测一个模型」（issue #334）。
//
// 只做一件事：把一次最小对话发出去，回报能不能通。选号、冷却、权重、额度窗口
// 一律不动——旁路观测，与 quotascan 同口径（一次失败不代表账号坏）。
//
// uid 为空 = 按真实路由同一套权重自动选号（PickExcludingForRealm，含域过滤/在途/
// 冷却/保留积分），不再要求用户从下拉里挑——旧 UI 默认停在列表第一个号（常常是
// 已停用的），点「发」就报错，像坏了；uid 非空 = 仍支持钉在指定账号上（手动选号）。
package panel

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// modelTest POST /panel/api/models/test {uid, model}
//
// 刻意不套 pool.WindowProbeBlocked 那套闸门：用户点「测」就是问「现在这个号能不能
// 调这个模型」，被「冷却中/暂停」挡回去等于不回答。
func (p *Panel) modelTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UID   string `json:"uid"`
		Model string `json:"model"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	req.UID, req.Model = strings.TrimSpace(req.UID), strings.TrimSpace(req.Model)
	if req.Model == "" {
		writeErr(w, http.StatusBadRequest, "model 必填")
		return
	}
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "调度器未接入，无法发测试请求")
		return
	}
	// 前缀不参与出站（上游 body 里是裸名，落哪个域由账号决定），只用来提示
	// 「点了 global 的模型、选的号在 cn」——那注定 11102/11158，先说清楚。
	wantRealm, bare := upstream.SplitRealmPrefix(req.Model)
	auto := req.UID == ""
	if auto {
		// 自动选号：走真实请求同一条路径（权重抽签 + 域/在途/冷却/保留积分过滤）。
		// PickExcluding 会把选中的号标 lastUsed（与真实请求一致），不算旁路副作用。
		if p.cfg.Pool == nil {
			writeErr(w, http.StatusNotImplemented, "号池未接入，无法自动选号")
			return
		}
		a := p.cfg.Pool.PickExcludingForRealm(nil, bare, wantRealm)
		if a == nil {
			writeErr(w, http.StatusServiceUnavailable, "号池当前没有可用于该模型的账号（停用/冷却/在途占满/积分保底）")
			return
		}
		req.UID = a.UID
	}
	st, ok := p.cfg.Pool.Status(req.UID)
	if !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	acctRealm := st.Realm
	if acctRealm == "" {
		acctRealm = "cn"
	}
	res := p.cfg.Scheduler.ProbeModel(r.Context(), req.UID, bare)
	resp := map[string]any{
		"uid":           req.UID,
		"account":       st.Nickname,
		"auto":          auto,
		"model":         req.Model,
		"bare":          bare,
		"account_realm": acctRealm,
		"ok":            res.OK,
		"limited":       res.Limited,
		"elapsed_ms":    res.Elapsed.Milliseconds(),
		"credit":        res.Credit,
		"credit_known":  res.HasCredit,
		"tps":           res.TPS,
		"detail":        res.Detail,
	}
	if wantRealm != "" {
		resp["realm"] = wantRealm
		if wantRealm != acctRealm {
			resp["realm_mismatch"] = true
		}
	}
	if !res.ResetAt.IsZero() {
		resp["reset_at"] = res.ResetAt.Format(time.RFC3339)
	}
	// 结果落盘（data/model-tests.json）：刷新 / 重新获取 / 重开面板后仍能看到
	// 「上次测的结论」（之前只存前端内存，一刷新就没了）。
	if p.cfg.ModelTests != nil {
		rec := ModelTestRecord{
			OK: res.OK, Limited: res.Limited, ElapsedMS: res.Elapsed.Milliseconds(),
			Detail: res.Detail, UID: req.UID, Account: st.Nickname, Auto: auto,
			AccountRealm: acctRealm, Realm: wantRealm,
			Credit: res.Credit, CreditKnown: res.HasCredit, TPS: res.TPS,
		}
		if !res.ResetAt.IsZero() {
			rec.ResetAt = res.ResetAt.Format(time.RFC3339)
		}
		if wantRealm != "" && wantRealm != acctRealm {
			rec.RealmMismatch = true
		}
		p.cfg.ModelTests.Record(req.Model, rec)
	}
	// 日志带上「哪个号 + 扣了多少积分 + 参考速度」：测试消耗对账、排查都靠这一行。
	creditNote := "未知"
	if res.HasCredit {
		creditNote = strconv.FormatFloat(res.Credit, 'f', 2, 64)
	}
	log.Printf("panel: model test acct=%s uid=%s auto=%v model=%s ok=%v limited=%v credit=%s tps=%.1f %s",
		st.Nickname, req.UID, auto, req.Model, res.OK, res.Limited, creditNote, res.TPS, res.Elapsed.Round(time.Millisecond))
	writeJSON(w, http.StatusOK, resp)
}

// modelTests GET /panel/api/model_tests 返回持久化的单模型测试结果
// （{tests: {模型 id → ModelTestRecord}}）。store 为 nil 时给空集。
func (p *Panel) modelTests(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"tests": p.cfg.ModelTests.Snapshot()})
}
