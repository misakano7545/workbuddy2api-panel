package ratelimit

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// 面板并发改策略（Upsert 是 读 Policy→改→落盘）：不串行会互相盖掉对方的改动。
func TestConcurrentUpsertKeepsAllOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.json")
	tr := NewTracker(TrackerConfig{Path: path, Deps: switchDeps()})
	const workers, per = 6, 6
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				_, _ = tr.Upsert(ModelLimit{
					Realm: "cn", Model: fmt.Sprintf("m-%d-%d", w, i),
					TokenQuotaPerAccount: 1000,
				})
			}
		}(w)
	}
	wg.Wait()
	reloaded, err := LoadPolicy(path)
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}
	if got := len(reloaded.Overrides); got != workers*per {
		t.Fatalf("overrides=%d want %d (lost updates)", got, workers*per)
	}
}
