package pool

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func TestFreeQuotaMarkLifecycle(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai"})
	p.SetCredits("g1", 1000, 0)
	now := time.Now()
	model := "deepseek-v4.1-flash"
	until := now.Add(12 * time.Hour)
	p.MarkFreeQuotaExhausted("g1", model, until, until, "免费额度用尽(6004/14003)，已转付费线 deepseek-v4.1-flash-sg")

	got, ok := p.FreeQuotaMarked("g1", model, now.Add(time.Hour))
	if !ok || !got.Equal(until) {
		t.Fatalf("FreeQuotaMarked = (%v,%v), want (%v,true)", got, ok, until)
	}
	// AuditOnly 标记不拦截选号：带标记的账号仍在原模型候选池里。
	if picked := p.PickExcludingForModel(nil, model); picked == nil || picked.UID != "g1" {
		t.Fatalf("带免费额度标记的账号仍应可选，got %+v", picked)
	}
	p.mu.RLock()
	mc := p.byUID["g1"].modelCooldowns[model]
	acctUntil := p.byUID["g1"].until
	p.mu.RUnlock()
	if !mc.AuditOnly {
		t.Errorf("标记应为 AuditOnly=true: %+v", mc)
	}
	if !acctUntil.IsZero() {
		t.Errorf("标记不得碰账号级 until: %v", acctUntil)
	}

	// 已有更晚 Until 不被缩短；更晚的新标记可以延长。
	later := now.Add(24 * time.Hour)
	p.MarkFreeQuotaExhausted("g1", model, now.Add(time.Hour), now.Add(time.Hour), "shorter")
	if got, _ := p.FreeQuotaMarked("g1", model, now); !got.Equal(until) {
		t.Errorf("较短的标记不应缩短已有 Until: got %v want %v", got, until)
	}
	p.MarkFreeQuotaExhausted("g1", model, later, later, "longer")
	if got, _ := p.FreeQuotaMarked("g1", model, now); !got.Equal(later) {
		t.Errorf("更晚的标记应延长 Until: got %v want %v", got, later)
	}

	// 到期后不再算标记。
	if got, ok := p.FreeQuotaMarked("g1", model, later.Add(time.Second)); ok {
		t.Fatalf("过期后 FreeQuotaMarked 应 false，got %v", got)
	}

	// 写入已过期 Until 同样立即失效（新模型名避免与上面的后置 Until 合并）。
	p.MarkFreeQuotaExhausted("g1", "past-model", now.Add(-time.Minute), time.Time{}, "past")
	if _, ok := p.FreeQuotaMarked("g1", "past-model", now); ok {
		t.Fatal("Until 已过期的标记不应生效")
	}
}

func TestFreeQuotaMarkPersistsAndShowsInStatus(t *testing.T) {
	dir := t.TempDir()
	fp := dir + "/state.json"
	p := New(fp)
	p.Add(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai"})
	until := time.Now().Add(12 * time.Hour).Truncate(time.Second)
	model := "deepseek-v4.1-flash"
	p.MarkFreeQuotaExhausted("g1", model, until, until, "免费额度用尽(6004/14003)，已转付费线 deepseek-v4.1-flash-sg")
	p.Flush()
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"audit_only": true`) {
		t.Errorf("state.json 应持久化 audit_only 标记: %s", raw)
	}
	if st, ok := p.Status("g1"); !ok || len(st.RateLimitedModels) == 0 {
		t.Errorf("Status.RateLimitedModels 应展示免费额度标记: %+v ok=%v", st, ok)
	}

	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai"})
	got, ok := p2.FreeQuotaMarked("g1", model, time.Now())
	if !ok || !got.Equal(until) {
		t.Fatalf("重载后标记丢失: got=%v ok=%v want=%v", got, ok, until)
	}
	p2.mu.RLock()
	mc := p2.byUID["g1"].modelCooldowns[model]
	p2.mu.RUnlock()
	if !mc.AuditOnly {
		t.Errorf("重载后 AuditOnly 应为 true: %+v", mc)
	}
	p2.SetCredits("g1", 1000, 0)
	if picked := p2.PickExcludingForModel(nil, model); picked == nil || picked.UID != "g1" {
		t.Fatalf("重载后的 AuditOnly 标记不得拦截选号，got %+v", picked)
	}
}

// 已有正在生效的真模型冷却不能被免费标记降级成 AuditOnly（否则会解除拦截）。
func TestFreeQuotaMarkKeepsActiveRoutingCooldown(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai"})
	now := time.Now()
	model := "deepseek-v4.1-flash"
	p.CooldownSoftForModel("g1", time.Hour, now.Add(time.Hour), model, "11102 model not found")
	p.MarkFreeQuotaExhausted("g1", model, now.Add(12*time.Hour), now.Add(12*time.Hour), "free quota")
	p.mu.RLock()
	mc := p.byUID["g1"].modelCooldowns[model]
	p.mu.RUnlock()
	if mc.AuditOnly {
		t.Fatalf("已有生效中的路由冷却不应被降级为 AuditOnly: %+v", mc)
	}
	if p.byUID["g1"].healthyForModel(now.Add(time.Minute), model) {
		t.Fatal("已有路由冷却仍应拦截该模型选号")
	}
}
