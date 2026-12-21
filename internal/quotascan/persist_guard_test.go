package quotascan

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 坏文件回退 .bak，不把扫描进度当成空。
func TestLoadCorruptFallsBackToBak(t *testing.T) {
	r, path := newRec(t)
	fixedClock(r, time.Unix(1800000000, 0))
	r.Seed([]Row{{UID: "u1", Model: "m1"}})
	r.flush()
	r.Seed([]Row{{UID: "u2", Model: "m2"}})
	r.flush() // .bak = 首版（1 条），主文件 = 2 条

	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	r2 := Open(path)
	if r2 == nil {
		t.Fatal("Open returned nil")
	}
	defer r2.Close()
	r2.mu.Lock()
	n := len(r2.rows)
	r2.mu.Unlock()
	if n != 1 {
		t.Fatalf("after corrupt load rows=%d want 1 (fallback .bak)", n)
	}
}

// 落盘失败恢复 dirty，否则要等下一次状态变化才重试。
func TestFlushFailureKeepsDirty(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := Open(filepath.Join(blocker, "q.json"))
	if r == nil {
		t.Fatal("Open returned nil")
	}
	defer r.Close()
	fixedClock(r, time.Unix(1800000000, 0))
	r.Seed([]Row{{UID: "u1", Model: "m1"}})
	r.flush()
	r.mu.Lock()
	dirty := r.dirty
	r.mu.Unlock()
	if !dirty {
		t.Fatal("dirty=false after failed flush; later retry would be skipped")
	}
}
