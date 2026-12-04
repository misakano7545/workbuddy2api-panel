package pool

import (
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// 本文件验证「选号路径」上的分区行为（scope.go 只测纯逻辑，这里测 pick）。
//
// 三条必须守住的语义：
//  1. 开关关闭 → scope 完全不影响选号（零回归）；
//  2. 开关打开 → 文本请求选不到媒体号、媒体请求选不到文本号；
//  3. 目标池全冷却 → 回 nil（503），**绝不跨池兜底**。

// seedScoped 造一个带两个号（一文本一媒体）的池，均健康。
func seedScoped(t *testing.T) *Pool {
	t.Helper()
	p := New("")
	now := time.Now()
	for _, u := range []struct{ uid string; sc Scope }{{"t1", ScopeText}, {"m1", ScopeMedia}} {
		e := &entry{
			a:           &auth.Auth{UID: u.uid},
			scope:       u.sc,
			lastUsed:    now,
			credits:     100000,
			creditsTotal: 100000,
		}
		p.byUID[u.uid] = e
	}
	return p
}

// TestPickScopeOffIgnoresScope 开关关闭时两个号都可能被选中（零回归）。
func TestPickScopeOffIgnoresScope(t *testing.T) {
	p := seedScoped(t)
	p.SetScopeSeparation(false)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		if a := p.PickForScope(nil, "", "", ScopeMedia); a != nil {
			seen[a.UID] = true
		}
	}
	if !seen["t1"] || !seen["m1"] {
		t.Fatalf("关闭分区时两个号都应可能被选中, got %v", seen)
	}
}

// TestPickScopeMediaNeverPicksText 打开分区后媒体请求只能选媒体号。
func TestPickScopeMediaNeverPicksText(t *testing.T) {
	p := seedScoped(t)
	p.SetScopeSeparation(true)
	for i := 0; i < 200; i++ {
		a := p.PickForScope(nil, "", "", ScopeMedia)
		if a == nil {
			t.Fatal("有可用媒体号时不应返回 nil")
		}
		if a.UID != "m1" {
			t.Fatalf("媒体请求选中了文本号 %q", a.UID)
		}
	}
}

// TestPickScopeTextNeverPicksMedia 反向同理。
func TestPickScopeTextNeverPicksMedia(t *testing.T) {
	p := seedScoped(t)
	p.SetScopeSeparation(true)
	for i := 0; i < 200; i++ {
		a := p.PickForScope(nil, "", "", ScopeText)
		if a == nil {
			t.Fatal("有可用文本号时不应返回 nil")
		}
		if a.UID != "t1" {
			t.Fatalf("文本请求选中了媒体号 %q", a.UID)
		}
	}
}

// TestPickScopeAnyUnaffected 内部调用（ScopeAny）不受分区影响。
func TestPickScopeAnyUnaffected(t *testing.T) {
	p := seedScoped(t)
	p.SetScopeSeparation(true)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		if a := p.PickForScope(nil, "", "", ScopeAny); a != nil {
			seen[a.UID] = true
		}
	}
	if !seen["t1"] || !seen["m1"] {
		t.Fatalf("ScopeAny 应两类都能选, got %v", seen)
	}
}

// TestPickScopeNoCrossPoolFallback 目标池全冷却时只在池内兜底，绝不跨池。
//
// 这是本特性最容易写错的一条：pick 末尾有「全部冷却 → 选最早解冻的号」兜底，
// 若那条路不带 scope 谓词，媒体请求会在文本号上跑起来，隔离形同虚设。
func TestPickScopeNoCrossPoolFallback(t *testing.T) {
	p := seedScoped(t)
	p.SetScopeSeparation(true)
	// 媒体号进冷却；文本号健康。
	p.byUID["m1"].coolKind = CoolSoft
	p.byUID["m1"].until = time.Now().Add(time.Hour)

	// 媒体池只剩冷却的 m1 → 兜底只能选 m1（同池），绝不能滑到健康的 t1。
	if a := p.PickForScope(nil, "", "", ScopeMedia); a == nil || a.UID != "m1" {
		t.Fatalf("媒体池全冷却时应在池内兜底 m1, got %v", a)
	}
	// 文本侧不受影响。
	if a := p.PickForScope(nil, "", "", ScopeText); a == nil || a.UID != "t1" {
		t.Fatalf("文本池应仍可选到 t1")
	}
}

// TestPickScopeEmptyPoolReturnsNil 目标池里一个号都没有时回 nil（503），
// 而不是拿另一个池的健康号顶上。
func TestPickScopeEmptyPoolReturnsNil(t *testing.T) {
	p := New("")
	p.byUID["t1"] = &entry{
		a: &auth.Auth{UID: "t1"}, lastUsed: time.Now(),
		scope: ScopeText, // ★必须显式标注：零值 ScopeAny = 通用，会两类都服务
		credits: 100000, creditsTotal: 100000,
	}
	p.SetScopeSeparation(true)
	if a := p.PickForScope(nil, "", "", ScopeMedia); a != nil {
		t.Fatalf("媒体池为空时应回 nil, got %q", a.UID)
	}
	if a := p.PickForScope(nil, "", "", ScopeText); a == nil || a.UID != "t1" {
		t.Fatalf("文本池应可选到 t1")
	}
}

// TestPickScopeUnassignedServesBoth 未标注的号两类都服务（不做隐式默认 text）。
func TestPickScopeUnassignedServesBoth(t *testing.T) {
	p := New("")
	p.byUID["u1"] = &entry{
		a: &auth.Auth{UID: "u1"}, lastUsed: time.Now(),
		credits: 100000, creditsTotal: 100000,
	}
	p.SetScopeSeparation(true)
	for _, sc := range []Scope{ScopeText, ScopeMedia} {
		if a := p.PickForScope(nil, "", "", sc); a == nil || a.UID != "u1" {
			t.Fatalf("未标注的号应服务 %s", sc)
		}
	}
}