// session_saving.go 面板「省积分模式」开关：切换 config session_sticky.saving_mode，
// 经 main 注入的 SaveConfig 走校验 + 落盘 + 热生效（main.saveConfig 会调
// session.Router.SetSaving 热更新）。只提交 session_sticky.saving_mode 一个键，
// 同节其它键由 mergeConfigMaps 深合并保留。
package panel

import (
	"encoding/json"
	"net/http"
)

// setSessionSaving 切换省积分模式。
//
// 请求：POST /panel/api/session_saving  {"enabled": true|false}
// 响应：{"ok":true,"saving_mode":bool}
func (p *Panel) setSessionSaving(w http.ResponseWriter, r *http.Request) {
	if p.cfg.LoadConfig == nil || p.cfg.SaveConfig == nil {
		writeErr(w, http.StatusNotImplemented, "config api not available")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "parse body: "+err.Error())
		return
	}
	body, err := json.Marshal(map[string]any{
		"session_sticky": map[string]any{"saving_mode": req.Enabled},
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "marshal config: "+err.Error())
		return
	}
	if _, err := p.cfg.SaveConfig(body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"saving_mode": req.Enabled,
	})
}

// resetSessionSaving 手动清空省积分模式的所有会话占用（不修改配置）。
//
// 请求：POST /panel/api/session_saving_reset（body 可空）
// 响应：{"ok":true,"cleared":N}
func (p *Panel) resetSessionSaving(w http.ResponseWriter, r *http.Request) {
	if p.cfg.SavingReset == nil {
		writeErr(w, http.StatusNotImplemented, "session saving reset not available")
		return
	}
	cleared := p.cfg.SavingReset()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"cleared": cleared,
	})
}
