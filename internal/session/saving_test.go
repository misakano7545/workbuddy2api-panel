package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

func TestSavingIdleReleaseWindow(t *testing.T) {
	r := newSavingRouter([]string{"a1"}, SavingConfig{
		Enabled: true, BusyPolicy: SavingBusyError, IdleRelease: 100 * time.Millisecond,
	})
	u1, ok, _ := r.ResolveForModelCtx(context.Background(), "k1", "m")
	if !ok || u1 != "a1" {
		t.Fatalf("k1 resolve = (%q,%v)", u1, ok)
	}
	if _, ok, busy := r.ResolveForModelCtx(context.Background(), "k2", "m"); ok || !busy {
		t.Fatalf("活跃占用时 k2 应 busy，got ok=%v busy=%v", ok, busy)
	}
	// 超过空闲释放窗口后旧 entry 不再占账号。
	r.mu.Lock()
	e := r.entries["k1"]
	e.lastActive = time.Now().Add(-2 * time.Second)
	r.entries["k1"] = e
	r.mu.Unlock()
	if n := r.Occupancy(); n != 0 {
		t.Fatalf("空闲释放后 Occupancy=%d want 0", n)
	}
	if occ, earliest := r.BusyInfo(); occ != 0 || earliest != 0 {
		t.Fatalf("空闲释放后 BusyInfo=(%d,%v) want (0,0)", occ, earliest)
	}
	// 新 key 能拿到该号，且旧 stale key 被删掉（不出现两个 key 同 lead）。
	u2, ok, busy := r.ResolveForModelCtx(context.Background(), "k2", "m")
	if !ok || busy || u2 != "a1" {
		t.Fatalf("k2 应拿到释放的 a1，got (%q,%v,%v)", u2, ok, busy)
	}
	r.mu.RLock()
	_, oldExists := r.entries["k1"]
	_, newExists := r.entries["k2"]
	by := r.byUID["a1"]
	leadCount := 0
	for _, en := range r.entries {
		if en.lead() == "a1" {
			leadCount++
		}
	}
	r.mu.RUnlock()
	if oldExists || !newExists || by != "k2" || leadCount != 1 {
		t.Fatalf("旧 stale key 应被删除: old=%v new=%v byUID=%q leadCount=%d", oldExists, newExists, by, leadCount)
	}
	// 旧会话回来时不能抢走新 key 正在占用的号（独占 busy）。
	if _, ok, busy := r.ResolveForModelCtx(context.Background(), "k1", "m"); ok || !busy {
		t.Fatalf("旧 key 回来应正常重新分配/busy，不能双占: ok=%v busy=%v", ok, busy)
	}
	// 新 key 释放后旧 key 可重新拿到该号。
	r.Unbind("k2")
	if u, ok, _ := r.ResolveForModelCtx(context.Background(), "k1", "m"); !ok || u != "a1" {
		t.Fatalf("释放后旧 key 应重新拿到 a1，got (%q,%v)", u, ok)
	}
}

func TestSavingActiveEntryStaysExclusiveAndTouchRefreshes(t *testing.T) {
	r := newSavingRouter([]string{"a1"}, SavingConfig{
		Enabled: true, BusyPolicy: SavingBusyError, IdleRelease: time.Hour,
	})
	if _, ok, _ := r.ResolveForModelCtx(context.Background(), "k1", "m"); !ok {
		t.Fatal("k1 resolve failed")
	}
	// 让 lastActive 变旧但仍在 1h 窗口内；同一会话再次解析会 touch 刷新。
	r.mu.Lock()
	e := r.entries["k1"]
	e.lastActive = time.Now().Add(-30 * time.Minute)
	r.entries["k1"] = e
	r.mu.Unlock()
	if n := r.Occupancy(); n != 1 {
		t.Fatalf("窗口内仍应占用，Occupancy=%d", n)
	}
	if _, ok, _ := r.ResolveForModelCtx(context.Background(), "k1", "m"); !ok {
		t.Fatal("同会话解析失败")
	}
	r.mu.RLock()
	fresh := time.Since(r.entries["k1"].lastActive) < time.Minute
	r.mu.RUnlock()
	if !fresh {
		t.Fatal("同会话活跃应 touch 刷新 lastActive")
	}
	if _, ok, busy := r.ResolveForModelCtx(context.Background(), "k2", "m"); ok || !busy {
		t.Fatalf("活跃 entry 仍应独占: ok=%v busy=%v", ok, busy)
	}
}

func TestSavingIdleReleaseIgnoredInNormalModeAndHotUpdate(t *testing.T) {
	// 非 saving 模式：IdleRelease 不影响模型 TTL。
	r := newSavingRouter([]string{"a1"}, SavingConfig{Enabled: false, IdleRelease: 50 * time.Millisecond})
	r.BindForModel("k1", "a1", "m")
	r.mu.Lock()
	e := r.entries["k1"]
	e.lastActive = time.Now().Add(-10 * time.Second)
	r.entries["k1"] = e
	r.mu.Unlock()
	if n := r.Occupancy(); n != 1 {
		t.Fatalf("非 saving 模式不应受 IdleRelease 影响，Occupancy=%d want 1", n)
	}
	if !r.HasBindingForModel("k1", "m") {
		t.Fatal("非 saving 模式 10s 旧绑定仍在模型 TTL 内")
	}

	// saving 模式热更新 IdleRelease 生效：缩小窗口后旧 entry 立即不再占用。
	r2 := newSavingRouter([]string{"a1"}, SavingConfig{Enabled: true, BusyPolicy: SavingBusyError, IdleRelease: time.Hour})
	r2.BindForModel("k1", "a1", "m")
	r2.mu.Lock()
	e2 := r2.entries["k1"]
	e2.lastActive = time.Now().Add(-10 * time.Minute)
	r2.entries["k1"] = e2
	r2.mu.Unlock()
	if n := r2.Occupancy(); n != 1 {
		t.Fatalf("10m 前活跃、窗口 1h 应仍占用: %d", n)
	}
	r2.SetSaving(SavingConfig{Enabled: true, BusyPolicy: SavingBusyError, IdleRelease: 5 * time.Minute})
	if n := r2.Occupancy(); n != 0 {
		t.Fatalf("热更新 IdleRelease=5m 后 10m 旧 entry 应释放: Occupancy=%d", n)
	}
	if r2.SavingIdleRelease() != 5*time.Minute {
		t.Fatalf("SavingIdleRelease=%v want 5m", r2.SavingIdleRelease())
	}
}

func TestSavingBusyInfo(t *testing.T) {
	r := newSavingRouter([]string{"a1", "a2"}, SavingConfig{
		Enabled: true, BusyPolicy: SavingBusyError, IdleRelease: 30 * time.Minute,
	})
	r.mu.Lock()
	r.entries["k1"] = entry{uids: []string{"a1"}, lastActive: time.Now().Add(-20 * time.Minute), model: "m"}
	r.entries["k2"] = entry{uids: []string{"a2"}, lastActive: time.Now().Add(-25 * time.Minute), model: "m"}
	r.rebuildByUIDLocked()
	r.mu.Unlock()
	occ, earliest := r.BusyInfo()
	if occ != 2 {
		t.Fatalf("BusyInfo occupied=%d want 2", occ)
	}
	if earliest < 4*time.Minute || earliest > 6*time.Minute {
		t.Fatalf("BusyInfo earliest=%v want ~5m（a2 最早释放）", earliest)
	}
	if r.ClearAllBindings() != 2 {
		t.Fatal("ClearAllBindings 应返回 2")
	}
	if occ, earliest := r.BusyInfo(); occ != 0 || earliest != 0 {
		t.Fatalf("清空后 BusyInfo=(%d,%v)", occ, earliest)
	}
}

func TestSavingClearAllBindingsWakesWaiter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sticky.json")
	r := newSavingRouter([]string{"a1", "a2"}, SavingConfig{
		Enabled: true, BusyPolicy: SavingBusyWait, WaitSeconds: 2, IdleRelease: time.Hour,
	})
	r.cfg.PersistPath = path
	r.BindForModel("k1", "a1", "m")
	r.BindForModel("k2", "a2", "m")
	oldTick := savingWaitTick
	savingWaitTick = 10 * time.Millisecond
	defer func() { savingWaitTick = oldTick }()
	type res struct {
		uid  string
		ok   bool
		busy bool
	}
	ch := make(chan res, 1)
	go func() {
		u, ok, busy := r.ResolveForModelCtx(context.Background(), "k3", "m")
		ch <- res{u, ok, busy}
	}()
	time.Sleep(30 * time.Millisecond)
	if n := r.ClearAllBindings(); n != 2 {
		t.Fatalf("ClearAllBindings=%d want 2", n)
	}
	select {
	case got := <-ch:
		if !got.ok || got.busy || (got.uid != "a1" && got.uid != "a2") {
			t.Fatalf("清空后等待者应拿到空闲号，got %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("ClearAllBindings 未唤醒等待者")
	}
	if n := r.Occupancy(); n != 1 {
		t.Fatalf("等待者拿到号后 Occupancy=%d want 1", n)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"entries": {}`) {
		t.Fatalf("清空后应落盘空 entries: %s", raw)
	}
}
