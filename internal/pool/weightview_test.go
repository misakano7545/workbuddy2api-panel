package pool

import (
	"testing"
	"time"
)

// WeightSnapshot 的用例。
//
// 这是**只读可观测性**，不参与决策，所以用例重点是「拆解与 weightOfScaled 一致」
// 和「口径与真实选号同基准」，而不是穷举公式。

// TestWeightSnapshotMatchesWeightOfScaled ⭐ 拆解算出的 Total 必须与真实权重的
// 加性部分一致（延迟乘数单独列出，Base 就是 weightOfScaled(creditScale=1) 去掉乘数）。
func TestWeightSnapshotMatchesWeightOfScaled(t *testing.T) {
	p := New("")
	p.Add(mkRealm("a", "cn"))
	p.Add(mkRealm("b", "cn"))
	p.SetCredits("a", 8000, 10000)
	p.SetCredits("b", 2000, 10000)

	snap := p.WeightSnapshot("")
	if len(snap) != 2 {
		t.Fatalf("应返回 2 个候选，实际 %d", len(snap))
	}
	va, vb := snap["a"], snap["b"]
	if va.Total <= vb.Total {
		t.Fatalf("余额多的号权重应更高：a=%.2f b=%.2f", va.Total, vb.Total)
	}
	// 无延迟样本 → 乘数 1.0，Total 应等于 Base。
	if va.LatencyFactor != 1.0 || vb.LatencyFactor != 1.0 {
		t.Fatalf("无样本时延迟乘数应为 1.0，实际 a=%.2f b=%.2f", va.LatencyFactor, vb.LatencyFactor)
	}

	p.mu.Lock()
	fresh := p.byUID["a"]
	want := p.weightOfScaled(fresh, secondCredits([]*entry{p.byUID["a"], p.byUID["b"]}), time.Now(), 1, 0)
	p.mu.Unlock()
	if diff := va.Total - want; diff > 0.01 || diff < -0.01 {
		t.Fatalf("Total=%.3f 与 weightOfScaled=%.3f 不一致（拆解公式漂移）", va.Total, want)
	}
}

// TestWeightSnapshotReflectsLatency 慢号的延迟乘数 <1，Total 被压低。
func TestWeightSnapshotReflectsLatency(t *testing.T) {
	p := New("")
	p.Add(mkRealm("fast", "cn"))
	p.Add(mkRealm("slow", "cn"))
	p.SetCredits("fast", 5000, 10000)
	p.SetCredits("slow", 5000, 10000)
	for i := 0; i < 20; i++ {
		p.NoteLatency("fast", 1000)
		p.NoteLatency("slow", 9000)
	}

	snap := p.WeightSnapshot("")
	f, s := snap["fast"], snap["slow"]
	if s.LatencyFactor >= f.LatencyFactor {
		t.Fatalf("慢号乘数应更低：fast=%.3f slow=%.3f", f.LatencyFactor, s.LatencyFactor)
	}
	if s.Total >= f.Total {
		t.Fatalf("余额相同时慢号 Total 应更低：fast=%.2f slow=%.2f", f.Total, s.Total)
	}
	if f.LatencyRefMs <= 0 {
		t.Fatal("应透出延迟基准值，便于运维核对")
	}
}

// TestWeightSnapshotSkipsDisabled 禁用号不参与候选（它本来就不在抽签里）。
func TestWeightSnapshotSkipsDisabled(t *testing.T) {
	p := New("")
	p.Add(mkRealm("a", "cn"))
	p.Add(mkRealm("dead", "cn"))
	p.Disable("dead", "test")

	snap := p.WeightSnapshot("")
	if _, ok := snap["dead"]; ok {
		t.Fatal("禁用号不应出现在权重快照里（它不在本次抽签中）")
	}
	if _, ok := snap["a"]; !ok {
		t.Fatal("健康号应出现")
	}
}
