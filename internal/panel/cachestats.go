// cachestats.go 面板「模型缓存时间统计」接口：只读快照，供配置页展示每模型
// 的缓存存活样本、建议 TTL 与当前生效值。真正的统计与自动应用在 internal/cachestat。
package panel

import "net/http"

// cacheStats 返回模型缓存时间统计快照；未接线时 501。
func (p *Panel) cacheStats(w http.ResponseWriter, r *http.Request) {
	if p.cfg.CacheStats == nil {
		writeErr(w, http.StatusNotImplemented, "cache stats not available")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": p.cfg.CacheStats(),
	})
}
