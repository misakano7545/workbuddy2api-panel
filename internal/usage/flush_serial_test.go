package usage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 落盘必须串行：后台 ticker 与 Save() 并发进 flush 时，旧快照不能在新快照之后 rename 盖掉它。
func TestFlushStaleSnapshotCannotOverwriteNewer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)

	big := make(map[string]*bucket, 150000)
	for i := 0; i < 150000; i++ {
		m := fmt.Sprintf("model-with-a-long-name-to-make-marshal-slow-%06d", i)
		big["k"+m] = &bucket{Scope: "h:2026-12-21T10", Realm: "cn", UID: "u1", Model: m, Req: 1}
	}
	r.mu.Lock()
	r.buckets = big
	r.dirty = true
	r.mu.Unlock()

	doneA := make(chan struct{})
	go func() { r.flush(false); close(doneA) }()

	// 等 A 完成「持锁快照」那一瞬（dirty 被清）；之后 A 还在慢速 marshal/写盘。
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		d := r.dirty
		r.mu.Unlock()
		if !d {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("flush never snapshotted")
		}
		time.Sleep(time.Millisecond)
	}

	r.mu.Lock()
	r.buckets = map[string]*bucket{
		"k-sentinel": {Scope: "h:2026-12-21T10", Realm: "cn", UID: "u1", Model: "sentinel-new", Req: 1},
	}
	r.dirty = true
	r.mu.Unlock()
	r.flush(false) // B：新快照（串行锁下会等 A 写完再快照，落盘必是最新）
	<-doneA

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Buckets) != 1 || f.Buckets[0].Model != "sentinel-new" {
		t.Fatalf("on-disk buckets=%d (first model=%q) want 1 sentinel-new", len(f.Buckets), func() string {
			if len(f.Buckets) > 0 {
				return f.Buckets[0].Model
			}
			return ""
		}())
	}
}
