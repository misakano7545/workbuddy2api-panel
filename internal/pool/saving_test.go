package pool

import (
	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"sync"
	"testing"
)

func TestSavingExhaustedEstimate(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	// 未采样/余额未知（creditsTotal==0）不误判耗尽。
	if p.SavingExhausted("u1", 10) {
		t.Fatal("creditsTotal=0 未知余额不应判耗尽")
	}
	p.SetCreditsSnapshot("u1", CreditsSnapshot{Remain: 100, Total: 100})
	if p.SavingExhausted("u1", 10) {
		t.Fatal("remain=100 floor=10 不应耗尽")
	}
	// 本地估算：remain 100 - 85 = 15 > 10。
	p.NoteCreditSpent("u1", 85)
	if p.SavingExhausted("u1", 10) {
		t.Fatal("est=15 floor=10 不应耗尽")
	}
	// 小数扣减后 est=10 <= floor → 耗尽。
	p.NoteCreditSpent("u1", 5)
	if !p.SavingExhausted("u1", 10) {
		t.Fatal("est=10 floor=10 应判耗尽")
	}
	// floor<=0 仅 remain<=0 才算：est=10 > 0。
	if p.SavingExhausted("u1", 0) {
		t.Fatal("floor=0 且 est=10 不应耗尽")
	}
	// 继续扣到 0 以下。
	p.NoteCreditSpent("u1", 10.5)
	if !p.SavingExhausted("u1", 0) {
		t.Fatal("floor=0 且 est=-0.5 应耗尽")
	}
	// 余额刷新（SetCreditsSnapshot）清零 spentSinceRefresh 并重置基准。
	p.SetCreditsSnapshot("u1", CreditsSnapshot{Remain: 50, Total: 100})
	if p.SavingExhausted("u1", 10) {
		t.Fatal("刷新后 remain=50 不应耗尽")
	}
	p.NoteCreditSpent("u1", 41)
	if !p.SavingExhausted("u1", 10) {
		t.Fatal("刷新后 est=9 floor=10 应耗尽")
	}
	// 无效 credit 忽略。
	p.NoteCreditSpent("u1", 0)
	p.NoteCreditSpent("u1", -5)
	if !p.SavingExhausted("u1", 10) {
		t.Fatal("非正 credit 不应改变估算")
	}
	// 未知账号/空 uid 不耗尽。
	if p.SavingExhausted("missing", 10) || p.SavingExhausted("", 10) {
		t.Fatal("未知/空账号不应判耗尽")
	}
}

func TestSavingExhaustedConcurrentSpend(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditsSnapshot("u1", CreditsSnapshot{Remain: 100, Total: 100})
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.NoteCreditSpent("u1", 0.9)
		}()
	}
	wg.Wait()
	// 100 * 0.9 = 90 → est 10 <= floor 10。
	if !p.SavingExhausted("u1", 10) {
		t.Fatal("并发累加 90 后 est=10 应判耗尽")
	}
}

func TestSavingExhaustedBaselineAfterRestoreAndReenable(t *testing.T) {
	dir := t.TempDir()
	fp := dir + "/state.json"
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditsSnapshot("u1", CreditsSnapshot{Remain: 20, Total: 100})
	p.Flush()
	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"})
	if p2.SavingExhausted("u1", 10) {
		t.Fatal("恢复后 remain=20 floor=10 不应耗尽")
	}
	p2.NoteCreditSpent("u1", 15)
	if !p2.SavingExhausted("u1", 10) {
		t.Fatal("恢复后扣 15 → est=5 应耗尽")
	}
	p2.ReenableIfCredits("u1", 100, 100)
	if p2.SavingExhausted("u1", 10) {
		t.Fatal("ReenableIfCredits 后基准/已扣应重置")
	}
}
