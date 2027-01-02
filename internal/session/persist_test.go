package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newPersistRouter 造一个带本地落盘的 Router（Available 固定两个号）。
func newPersistRouter(path string, avail []string) *Router {
	return New(Config{
		TTL:               30 * time.Minute,
		HistoryDepth:      3,
		PersistPath:       path,
		Available:         func() []string { return avail },
		AvailableForModel: func(string) []string { return avail },
	})
}

// TestPersistRoundTrip 钉住本地 JSON 落盘的往返：绑定/候选顺序/模型都保留，
// Unbind 后重启也不再恢复。
func TestPersistRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-sticky.json")
	avail := []string{"u1", "u2"}
	r := newPersistRouter(path, avail)
	r.BindForModel("k1", "u1", "cn:m")
	r.BindForModel("k1", "u2", "cn:m") // 第二个号 → 候选 [u2, u1]
	r.BindForModel("k2", "u2", "cn:m")
	r.flushPersist()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("落盘文件不存在: %v", err)
	}
	var f persistFile
	if err := json.Unmarshal(raw, &f); err != nil || f.Version != persistVersion {
		t.Fatalf("落盘文件不是合法的 persistFile: %v raw=%s", err, raw)
	}
	if len(f.Entries) != 2 {
		t.Fatalf("应落 2 条绑定，got %d", len(f.Entries))
	}

	// 新实例（模拟进程重启）恢复：命中回原号，候选历史也在。
	r2 := newPersistRouter(path, avail)
	if n := r2.LoadFromFile(); n != 2 {
		t.Fatalf("LoadFromFile=%d want 2", n)
	}
	uid, ok := r2.ResolveForModel("k1", "cn:m")
	if !ok || uid != "u2" {
		t.Fatalf("恢复后 k1 应命中 u2，got %q ok=%v", uid, ok)
	}
	r2.mu.RLock()
	e := r2.entries["k1"]
	r2.mu.RUnlock()
	if len(e.uids) != 2 || e.uids[0] != "u2" || e.uids[1] != "u1" || e.model != "cn:m" {
		t.Fatalf("恢复后的候选列表/模型不对: %+v", e)
	}

	// Unbind → 落盘 → 重启后不再恢复。
	r2.Unbind("k1")
	r2.flushPersist()
	r3 := newPersistRouter(path, avail)
	if n := r3.LoadFromFile(); n != 1 {
		t.Fatalf("Unbind 后 LoadFromFile=%d want 1", n)
	}
	r3.mu.RLock()
	_, still := r3.entries["k1"]
	r3.mu.RUnlock()
	if still {
		t.Fatal("k1 已 Unbind，不应被恢复")
	}
}

// TestPersistSkipsExpiredAndGarbage 钉住加载时的防御：过期/空候选条目丢弃，
// 非法 JSON 或版本不符按空处理（绝不阻断启动）。
func TestPersistSkipsExpiredAndGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-sticky.json")
	now := time.Now()
	f := persistFile{Version: persistVersion, SavedAt: now, Entries: map[string]persistEntry{
		"old":   {UIDs: []string{"u1"}, LastActive: now.Add(-48 * time.Hour), Model: "cn:m"},
		"empty": {UIDs: nil, LastActive: now},
		"zero":  {UIDs: []string{"u1"}},
		"ok":    {UIDs: []string{"u2", "", "u2"}, LastActive: now, Model: "cn:m"},
	}}
	raw, _ := json.Marshal(f)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	r := newPersistRouter(path, []string{"u1", "u2"})
	if n := r.LoadFromFile(); n != 1 {
		t.Fatalf("应只恢复 1 条（ok），got %d", n)
	}
	r.mu.RLock()
	e, ok := r.entries["ok"]
	r.mu.RUnlock()
	if !ok || len(e.uids) != 1 || e.uids[0] != "u2" {
		t.Fatalf("ok 条目恢复不对（应去重/去空）: %+v ok=%v", e, ok)
	}

	// 损坏文件 / 版本不符：按空处理。
	for _, bad := range [][]byte{[]byte("{not-json"), []byte(`{"version":999,"entries":{}}`)} {
		if err := os.WriteFile(path, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		r2 := newPersistRouter(path, []string{"u1"})
		if n := r2.LoadFromFile(); n != 0 {
			t.Fatalf("坏文件 %q 应恢复 0 条，got %d", bad, n)
		}
	}
}

// TestPersistDebounceWritesOnBind 钉住绑定变化后的去抖落盘（不按请求同步写）。
func TestPersistDebounceWritesOnBind(t *testing.T) {
	old := persistDelay
	persistDelay = 10 * time.Millisecond
	defer func() { persistDelay = old }()
	path := filepath.Join(t.TempDir(), "session-sticky.json")
	r := newPersistRouter(path, []string{"u1"})
	r.Bind("k1", "u1")
	deadline := time.Now().Add(2 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			if !strings.Contains(string(raw), "k1") || !strings.Contains(string(raw), "u1") {
				t.Fatalf("落盘内容缺 key/uid: %s", raw)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("去抖窗口后仍未落盘")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStopGCFlushesPersist 钉住关停时同步冲一次落盘（不等去抖窗口）。
func TestStopGCFlushesPersist(t *testing.T) {
	old := persistDelay
	persistDelay = time.Hour // 足够大：只能靠 StopGC 的同步 flush
	defer func() { persistDelay = old }()
	path := filepath.Join(t.TempDir(), "session-sticky.json")
	r := newPersistRouter(path, []string{"u1"})
	r.StartGC()
	r.Bind("k1", "u1")
	r.StopGC()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("StopGC 应同步落盘: %v", err)
	}
	if !strings.Contains(string(raw), "k1") {
		t.Fatalf("StopGC 落盘内容缺 k1: %s", raw)
	}
}
