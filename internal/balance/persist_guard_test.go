package balance

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 坏文件不能把唯一历史当成空再覆盖：主文件损坏时 safefile.Read 回退 .bak。
func TestLoadCorruptFallsBackToBak(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "balance.json")
	r := New(path)
	t0 := time.Unix(1700000000, 0)
	r.clock = func() time.Time { return t0 }
	if !r.Add("u1", 1000) {
		t.Fatal("first add rejected")
	}
	r.Save() // 主文件 = 1 点，无 .bak
	t0 = t0.Add(time.Hour)
	if !r.Add("u1", 980) {
		t.Fatal("second add rejected")
	}
	r.Save() // .bak = 1 点旧版，主文件 = 2 点

	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	r2 := New(path)
	r2.mu.Lock()
	n := len(r2.points)
	r2.mu.Unlock()
	if n != 1 {
		t.Fatalf("after corrupt load points=%d want 1 (fallback .bak)", n)
	}
}

// 写盘失败要恢复 dirty，否则下一次采样前都不会重试，期间崩溃即丢。
func TestFlushFailureKeepsDirty(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "balance.json") // 父路径是普通文件 → MkdirAll 必失败
	r := New(path)
	r.clock = func() time.Time { return time.Unix(1700000000, 0) }
	r.Add("u1", 5)
	r.flush(false)
	r.mu.Lock()
	dirty := r.dirty
	r.mu.Unlock()
	if !dirty {
		t.Fatal("dirty=false after failed flush; later retry would be skipped")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	r.flush(false) // 障碍解除后应补写成功
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file not written after retry: %v", err)
	}
}
