package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCacheStatsEndpoint(t *testing.T) {
	// 未接线（CacheStats=nil）→ 501。
	p := New(Config{Version: "test"})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/api/cache_stats", nil))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("未接线应返回 501，got %d", rec.Code)
	}

	// 接线后返回 ok + data。
	snap := map[string]any{"smart_ttl": true, "models": []any{map[string]any{"model": "cn:m1"}}}
	p2 := New(Config{Version: "test", CacheStats: func() any { return snap }})
	rec = httptest.NewRecorder()
	p2.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/api/cache_stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("接线后应返回 200，got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !out.OK || out.Data["smart_ttl"] != true {
		t.Fatalf("响应内容不对: %+v", out)
	}
}
