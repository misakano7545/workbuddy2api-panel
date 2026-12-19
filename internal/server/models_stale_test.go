package server

import (
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestFetchDynamicModelsFallsBackToStaleSnapshot 模型目录拉取失败（TTL 已过）时
// 沿用上次成功快照，而不是返回空把 /v1/models 的 cn: 段整段抹掉。
func TestFetchDynamicModelsFallsBackToStaleSnapshot(t *testing.T) {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "stale-cn-model"}}
	dynamicModelsCache.fetched = time.Now().Add(-time.Hour)
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	defer func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = nil
		dynamicModelsCache.fetched = time.Time{}
		dynamicModelsCache.lastFail = time.Time{}
		dynamicModelsCache.Unlock()
	}()

	var calls int
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		return 500, `{"code":0,"msg":"boom"}`, false
	})
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}), Upstream: up})

	got := h.fetchDynamicModels()
	if len(got) != 1 || got[0].ID != "stale-cn-model" {
		t.Fatalf("失败应回退上次成功快照，got=%v", got)
	}
	if calls == 0 {
		t.Fatal("TTL 已过应真去拉一次上游")
	}
	if len(h.fetchDynamicModels()) != 1 {
		t.Fatal("负缓存期内也应继续返回旧快照")
	}
}
