package session

import (
	"testing"
	"time"
)

func TestModelKey(t *testing.T) {
	cases := map[string]string{
		"":                        "",
		"m1":                      "cn:m1",
		"  DeepSeek-V4.1-Flash  ": "cn:deepseek-v4.1-flash",
		"cn:DeepSeek-V4.1-Flash":  "cn:deepseek-v4.1-flash",
		"global:glm-5.3":          "global:glm-5.3",
		"GLOBAL:GLM-5.3":          "global:glm-5.3",
	}
	for in, want := range cases {
		if got := ModelKey(in); got != want {
			t.Errorf("ModelKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func perModelRouter(ttlFor func(model string) time.Duration) *Router {
	return New(Config{
		TTL:       30 * time.Minute,
		Store:     newCountingStore(),
		Available: func() []string { return []string{"a1", "a2"} },
		TTLFor:    ttlFor,
	})
}

// 绑定记录模型；过期判定按请求模型的 TTL：m1=10m 过期，m2=1h 不过期。
func TestResolveForModelUsesPerModelTTL(t *testing.T) {
	ttlFor := func(model string) time.Duration {
		switch ModelKey(model) {
		case "cn:m1":
			return 10 * time.Minute
		case "cn:m2":
			return time.Hour
		}
		return 0
	}

	t.Run("m1 超过 10m 视为过期并重新分配", func(t *testing.T) {
		r := perModelRouter(ttlFor)
		r.BindForModel("k", "a1", "m1")
		r.mu.Lock()
		e := r.entries["k"]
		e.lastActive = time.Now().Add(-20 * time.Minute)
		r.entries["k"] = e
		r.mu.Unlock()

		uid, ok := r.ResolveForModel("k", "m1")
		if !ok || uid != "a2" {
			t.Fatalf("过期后应重新分配（a1 已绑定 → idle 选 a2），got %q ok=%v", uid, ok)
		}
		r.mu.RLock()
		e = r.entries["k"]
		r.mu.RUnlock()
		if e.lead() != "a2" || e.model != "m1" {
			t.Fatalf("重绑后 entry 不对: lead=%q model=%q", e.lead(), e.model)
		}
	})

	t.Run("m2 在 1h 内仍命中原绑定", func(t *testing.T) {
		r := perModelRouter(ttlFor)
		r.BindForModel("k", "a1", "m2")
		r.mu.Lock()
		e := r.entries["k"]
		e.lastActive = time.Now().Add(-20 * time.Minute)
		r.entries["k"] = e
		r.mu.Unlock()

		uid, ok := r.ResolveForModel("k", "m2")
		if !ok || uid != "a1" {
			t.Fatalf("m2 未过期应命中 a1，got %q ok=%v", uid, ok)
		}
	})

	t.Run("按请求模型的 TTL 判定", func(t *testing.T) {
		r := perModelRouter(ttlFor)
		r.BindForModel("k", "a1", "m2") // 绑定时的模型是 m2
		r.mu.Lock()
		e := r.entries["k"]
		e.lastActive = time.Now().Add(-20 * time.Minute)
		r.entries["k"] = e
		r.mu.Unlock()

		// 本次请求 m1（TTL 10m）：已过期 → 重新分配。
		uid, ok := r.ResolveForModel("k", "m1")
		if !ok || uid != "a2" {
			t.Fatalf("按 m1 的 TTL 应判过期并重新分配，got %q ok=%v", uid, ok)
		}
	})

	t.Run("TTLFor 返回 0 回落固定 TTL", func(t *testing.T) {
		r := perModelRouter(func(string) time.Duration { return 0 })
		r.BindForModel("k", "a1", "m1")
		r.mu.Lock()
		e := r.entries["k"]
		e.lastActive = time.Now().Add(-40 * time.Minute) // 超过固定 30m
		r.entries["k"] = e
		r.mu.Unlock()

		uid, ok := r.ResolveForModel("k", "m1")
		if !ok || uid != "a2" {
			t.Fatalf("固定 TTL 过期应重新分配，got %q ok=%v", uid, ok)
		}
	})
}

func TestSetTTLForHotSwap(t *testing.T) {
	r := perModelRouter(nil)
	r.BindForModel("k", "a1", "m1")
	r.mu.Lock()
	e := r.entries["k"]
	e.lastActive = time.Now().Add(-20 * time.Minute)
	r.entries["k"] = e
	r.mu.Unlock()

	// 未设置 TTLFor：固定 30m 未过期。
	if uid, ok := r.ResolveForModel("k", "m1"); !ok || uid != "a1" {
		t.Fatalf("固定 TTL 内应命中 a1，got %q ok=%v", uid, ok)
	}

	// 热替换为 10m：同一 entry 再判已过期。
	r.SetTTLFor(func(string) time.Duration { return 10 * time.Minute })
	r.mu.Lock()
	e = r.entries["k"]
	e.lastActive = time.Now().Add(-20 * time.Minute)
	r.entries["k"] = e
	r.mu.Unlock()
	if uid, ok := r.ResolveForModel("k", "m1"); !ok || uid != "a2" {
		t.Fatalf("热替换 TTL 后应判过期，got %q ok=%v", uid, ok)
	}
}
