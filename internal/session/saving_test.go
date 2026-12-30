package session

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/redisstore"
)

func newSavingRouter(avail []string, cfg SavingConfig) *Router {
	r := New(Config{
		TTL:       time.Hour,
		Available: func() []string { return append([]string(nil), avail...) },
		Saving:    cfg,
	})
	r.SetTTLFor(nil)
	return r
}

func TestSavingExclusiveAndBusyPolicies(t *testing.T) {
	// error 策略：一号一会话，无空闲号立即 busy。
	r := newSavingRouter([]string{"a1", "a2"}, SavingConfig{Enabled: true, BusyPolicy: SavingBusyError, WaitSeconds: 1})
	u1, ok, busy := r.ResolveForModelCtx(context.Background(), "k1", "m")
	if !ok || busy || u1 == "" {
		t.Fatalf("k1 resolve = (%q,%v,%v)", u1, ok, busy)
	}
	u2, ok, busy := r.ResolveForModelCtx(context.Background(), "k2", "m")
	if !ok || busy || u2 == "" || u2 == u1 {
		t.Fatalf("k2 应拿到另一个空闲号: u1=%q u2=%q ok=%v busy=%v", u1, u2, ok, busy)
	}
	if _, ok, busy := r.ResolveForModelCtx(context.Background(), "k3", "m"); ok || !busy {
		t.Fatalf("无空闲号 error 策略应立即 busy，got ok=%v busy=%v", ok, busy)
	}
	if got := r.Occupancy(); got != 2 {
		t.Fatalf("Occupancy=%d want 2", got)
	}

	// wait 策略：等待期间 Unbind 释放的号能被唤醒拿到。
	r.SetSaving(SavingConfig{Enabled: true, BusyPolicy: SavingBusyWait, WaitSeconds: 2})
	oldTick := savingWaitTick
	savingWaitTick = 10 * time.Millisecond
	defer func() { savingWaitTick = oldTick }()
	go func() {
		time.Sleep(30 * time.Millisecond)
		r.Unbind("k1")
	}()
	got, ok, busy := r.ResolveForModelCtx(context.Background(), "k3", "m")
	if !ok || busy || got != u1 {
		t.Fatalf("wait 策略应等到被释放的 %q，got (%q,%v,%v)", u1, got, ok, busy)
	}

	// wait 超时 busy。
	r.SetSaving(SavingConfig{Enabled: true, BusyPolicy: SavingBusyWait, WaitSeconds: 1})
	start := time.Now()
	_, ok, busy = r.ResolveForModelCtx(context.Background(), "k4", "m")
	if ok || !busy || time.Since(start) < 800*time.Millisecond {
		t.Fatalf("wait 超时应 busy: ok=%v busy=%v elapsed=%v", ok, busy, time.Since(start))
	}

	// ctx 取消返回 ok=false busy=false。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, ok, busy = r.ResolveForModelCtx(ctx, "k5", "m")
	if ok || busy {
		t.Fatalf("ctx 取消应返回 (false,false)，got ok=%v busy=%v", ok, busy)
	}
}

func TestSavingShareFallback(t *testing.T) {
	r := newSavingRouter([]string{"a1", "a2"}, SavingConfig{Enabled: true, BusyPolicy: SavingBusyShare})
	u1, ok, _ := r.ResolveForModelCtx(context.Background(), "k1", "m")
	if !ok {
		t.Fatal("k1 resolve failed")
	}
	_, ok, _ = r.ResolveForModelCtx(context.Background(), "k2", "m")
	if !ok {
		t.Fatal("k2 resolve failed")
	}
	u3, ok, busy := r.ResolveForModelCtx(context.Background(), "k3", "m")
	if !ok || busy || (u3 != "a1" && u3 != "a2") {
		t.Fatalf("share 应退化全池哈希允许复用账号，got (%q,%v,%v)", u3, ok, busy)
	}
	_ = u1
}

func TestSavingSingleValueBinding(t *testing.T) {
	r := newSavingRouter([]string{"a1", "a2"}, SavingConfig{Enabled: true, BusyPolicy: SavingBusyError})
	r.mu.Lock()
	r.entries["k"] = entry{uids: []string{"a1", "a2"}, lastActive: time.Now(), model: "m"}
	r.rebuildByUIDLocked()
	r.mu.Unlock()
	// 开启 saving 时 SetSaving 把多值裁剪为单值（HistoryDepth 强制 1）。
	r.SetSaving(SavingConfig{Enabled: true, BusyPolicy: SavingBusyError})
	r.mu.RLock()
	e := r.entries["k"]
	r.mu.RUnlock()
	if len(e.uids) != 1 || e.uids[0] != "a1" {
		t.Fatalf("saving 单值绑定应只保留 lead，got %v", e.uids)
	}
	// Bind 新号也不保留历史暖号。
	r.BindForModel("k", "a2", "m")
	r.mu.RLock()
	e = r.entries["k"]
	r.mu.RUnlock()
	if len(e.uids) != 1 || e.uids[0] != "a2" {
		t.Fatalf("saving Bind 后应单值 a2，got %v", e.uids)
	}
	// 关闭 saving 后恢复 HistoryDepth 行为（保留暖号）。
	r.SetSaving(SavingConfig{Enabled: false})
	r.BindForModel("k", "a1", "m")
	r.mu.RLock()
	e = r.entries["k"]
	r.mu.RUnlock()
	if len(e.uids) < 2 || e.uids[0] != "a1" {
		t.Fatalf("关闭 saving 后应保留历史候选，got %v", e.uids)
	}
}

func TestSavingByUIDLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sticky.json")
	r := newSavingRouter([]string{"a1", "a2"}, SavingConfig{Enabled: true, BusyPolicy: SavingBusyError})
	r.cfg.PersistPath = path
	r.BindForModel("k1", "a1", "m")
	r.mu.RLock()
	if r.byUID["a1"] != "k1" {
		t.Fatalf("Bind 后 byUID[a1]=%q want k1", r.byUID["a1"])
	}
	r.mu.RUnlock()
	r.BindForModel("k1", "a2", "m")
	r.mu.RLock()
	if _, exists := r.byUID["a1"]; exists {
		t.Fatalf("lead 变更后旧号 a1 应从 byUID 删除: %v", r.byUID)
	}
	if r.byUID["a2"] != "k1" {
		t.Fatalf("byUID[a2]=%q want k1", r.byUID["a2"])
	}
	r.mu.RUnlock()
	// saving 模式 Demote 等同 Unbind。
	r.Demote("k1", "a2")
	r.mu.RLock()
	_, exists := r.entries["k1"]
	_, bound := r.byUID["a2"]
	r.mu.RUnlock()
	if exists || bound {
		t.Fatalf("saving Demote 应解绑并清 byUID: entry=%v byUID=%v", exists, bound)
	}
	// GC 过期清理后 byUID 同步。
	r.mu.Lock()
	r.entries["old"] = entry{uids: []string{"a1"}, lastActive: time.Now().Add(-2 * time.Hour), model: "m"}
	r.rebuildByUIDLocked()
	r.mu.Unlock()
	if n := r.gcOnce(time.Now()); n != 1 {
		t.Fatalf("gcOnce removed=%d want 1", n)
	}
	r.mu.RLock()
	if len(r.byUID) != 0 {
		t.Fatalf("GC 后 byUID 应清空: %v", r.byUID)
	}
	r.mu.RUnlock()

	// 持久化恢复后重建 byUID。
	r.BindForModel("k2", "a2", "m")
	r.flushPersist()
	r2 := newSavingRouter([]string{"a1", "a2"}, SavingConfig{Enabled: true, BusyPolicy: SavingBusyError})
	r2.cfg.PersistPath = path
	if n := r2.LoadFromFile(); n != 1 {
		t.Fatalf("LoadFromFile loaded=%d want 1", n)
	}
	r2.mu.RLock()
	if r2.byUID["a2"] != "k2" {
		t.Fatalf("LoadFromFile 后 byUID 未重建: %v", r2.byUID)
	}
	r2.mu.RUnlock()

	// Redis 恢复后重建 byUID。
	st := &fakeStore{binds: map[string]string{"rk": "a1"}}
	r3 := New(Config{TTL: time.Hour, Store: st, Available: func() []string { return []string{"a1", "a2"} }, Saving: SavingConfig{Enabled: true}})
	r3.LoadFromStore()
	r3.mu.RLock()
	if r3.byUID["a1"] != "rk" {
		t.Fatalf("LoadFromStore 后 byUID 未重建: %v", r3.byUID)
	}
	r3.mu.RUnlock()
}

// fakeStore 最小 redisstore.Store 实现（LoadFromStore 测试用）。
type fakeStore struct{ binds map[string]string }

func (f *fakeStore) SetBind(k, uid string, ttl time.Duration) { f.binds[k] = uid }
func (f *fakeStore) DelBind(k string)                         { delete(f.binds, k) }
func (f *fakeStore) LoadBinds() map[string]string             { return f.binds }
func (f *fakeStore) SaveState(data []byte)                    {}
func (f *fakeStore) LoadState() ([]byte, bool)                { return nil, false }
func (f *fakeStore) Close() error                             { return nil }

var _ redisstore.Store = (*fakeStore)(nil)

func TestSavingConcurrentSameKey(t *testing.T) {
	r := newSavingRouter([]string{"a1"}, SavingConfig{Enabled: true, BusyPolicy: SavingBusyError})
	var wg sync.WaitGroup
	got := make([]string, 20)
	oks := make([]bool, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uid, ok, _ := r.ResolveForModelCtx(context.Background(), "same-key", "m")
			got[i], oks[i] = uid, ok
		}(i)
	}
	wg.Wait()
	for i := range got {
		if !oks[i] || got[i] != "a1" {
			t.Fatalf("goroutine %d got (%q,%v), want same a1", i, got[i], oks[i])
		}
	}
	if n := len(r.entries); n != 1 {
		t.Fatalf("并发同 key 应只产生 1 条 entry，got %d", n)
	}
}

func TestSavingConfigNormalizeAndSetters(t *testing.T) {
	r := New(Config{Available: func() []string { return []string{"a1"} }})
	r.SetSaving(SavingConfig{Enabled: true, CreditFloor: -5, BusyPolicy: "bogus", WaitSeconds: 0, OnCooldown: "bogus"})
	if !r.SavingEnabled() || r.SavingCreditFloor() != 0 || r.SavingBusyPolicy() != "wait" || r.SavingWaitSeconds() != 60 || r.SavingOnCooldown() != "wait" {
		t.Fatalf("normalize failed: enabled=%v floor=%d busy=%q wait=%d cooldown=%q",
			r.SavingEnabled(), r.SavingCreditFloor(), r.SavingBusyPolicy(), r.SavingWaitSeconds(), r.SavingOnCooldown())
	}
	r.SetSaving(SavingConfig{Enabled: true, CreditFloor: 10, BusyPolicy: "share", WaitSeconds: 5, OnCooldown: "switch"})
	if r.SavingCreditFloor() != 10 || r.SavingBusyPolicy() != "share" || r.SavingWaitSeconds() != 5 || r.SavingOnCooldown() != "switch" {
		t.Fatal("SetSaving hot update getters mismatch")
	}
	// 非 saving 模式走原逻辑（无独占限制）。
	r.SetSaving(SavingConfig{Enabled: false})
	u1, ok, busy := r.ResolveForModelCtx(context.Background(), "k1", "m")
	if !ok || busy || u1 != "a1" {
		t.Fatalf("non-saving resolve = (%q,%v,%v)", u1, ok, busy)
	}
	if u2, ok, busy := r.ResolveForModelCtx(context.Background(), "k2", "m"); !ok || busy || u2 != "a1" {
		t.Fatalf("non-saving 应允许多会话共享，got (%q,%v,%v)", u2, ok, busy)
	}
}
