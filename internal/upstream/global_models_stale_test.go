package upstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// TestGlobalModelsFallsBackToStaleSnapshot global 目录探测失败时沿用上次成功快照，
// 不再把 names/infos 清成 nil（与 CN 目录同一「失败回退」口径）。
func TestGlobalModelsFallsBackToStaleSnapshot(t *testing.T) {
	prev := auth.GlobalEnabled()
	auth.SetGlobalEnabled(true)
	defer auth.SetGlobalEnabled(prev)

	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"models": []map[string]any{{"id": "g-stale-model"}},
		}})
	}))
	defer srv.Close()

	c := New()
	c.HTTP = srv.Client()
	c.ChatBaseGlobal = srv.URL
	c.GlobalEnabled = true
	a := &auth.Auth{UID: "g1", AccessToken: "at", Domain: "www.workbuddy.ai"}

	first := c.FetchGlobalModels(a)
	if len(first) == 0 || first[0] != "g-stale-model" {
		t.Fatalf("首次探测应拿到目录，got=%v", first)
	}
	// 让缓存过期，然后上游全挂。
	c.globalModels.Lock()
	c.globalModels.fetched = time.Now().Add(-2 * time.Hour)
	c.globalModels.Unlock()
	fail.Store(true)

	got := c.FetchGlobalModels(a)
	if len(got) != 1 || got[0] != "g-stale-model" {
		t.Fatalf("探测失败应沿用上次成功快照，got=%v", got)
	}
	if infos := c.FetchGlobalModelInfos(a); len(infos) > 0 && infos[0].ID != "g-stale-model" {
		t.Fatalf("infos 快照也被清坏：%+v", infos)
	}
	// 负缓存期内再问一次仍是快照（不再打上游、也不清空）。
	if again := c.FetchGlobalModels(a); len(again) != 1 || again[0] != "g-stale-model" {
		t.Fatalf("负缓存期内应继续返回快照，got=%v", again)
	}
}
