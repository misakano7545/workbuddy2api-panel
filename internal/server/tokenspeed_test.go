package server

import (
	"math"
	"testing"
	"time"
)

// tokensPerSecond：分母应是「生成耗时」= 端到端 - TTFB（吸收上游 8b18ab8，issue #34）。
//
// 这条测试的价值在于把"没有观测就不扣"这一条钉住：非流式回复没有首个 data 帧，
// 若实现改成"没测到就按某个默认 TTFB 扣"，速率会虚高，而单看代码很难发现。
func TestTokensPerSecond(t *testing.T) {
	cases := []struct {
		name      string
		tokens    int64
		total     time.Duration
		ttfb      time.Duration
		want      float64
		wantOk    bool
		tolerance float64
	}{
		{"无 TTFB 观测（非流式）→ 不报速率", 100, 2 * time.Second, 0, 0, false, 0},
		{"扣掉 TTFB：1200ms 里等了 200ms", 100, 1200 * time.Millisecond, 200 * time.Millisecond, 100, true, 0.01},
		{"TTFB 占总耗时一半", 50, time.Second, 500 * time.Millisecond, 100, true, 0.01},
		{"TTFB 超过总耗时 → 退回端到端，不得负/零分母", 100, 100 * time.Millisecond, 500 * time.Millisecond, 1000, true, 0.01},
		{"TTFB 恰好等于总耗时 → 退回端到端", 100, 100 * time.Millisecond, 100 * time.Millisecond, 1000, true, 0.01},
		// issue #127：假流式/攒批下发形态——首帧（=ttfb 观测点）与末帧几乎同时到，
		// total−ttfb 只剩毫秒级。不得拿它当分母除出上万 tok/s 的幻数，退回端到端。
		{"扣除后只剩 50ms（攒批下发）→ 退回端到端", 500, 5 * time.Second, 4950 * time.Millisecond, 100, true, 0.01},
		{"扣除后不足 200ms 下限 → 退回端到端", 100, time.Second, 950 * time.Millisecond, 100, true, 0.01},
		{"恰好达到 200ms 下限 → 照常扣除", 100, time.Second, 800 * time.Millisecond, 500, true, 0.01},
		{"token 为负哨兵（观测缺失）", -1, time.Second, 100 * time.Millisecond, 0, false, 0},
		{"零耗时", 10, 0, 0, 0, false, 0},
		{"零 token 但有观测", 0, time.Second, 200 * time.Millisecond, 0, true, 0.01},
	}
	for _, c := range cases {
		got, ok := tokensPerSecond(c.tokens, c.total, c.ttfb)
		if ok != c.wantOk {
			t.Errorf("%s: ok=%v want %v", c.name, ok, c.wantOk)
			continue
		}
		if !ok {
			continue
		}
		if math.Abs(got-c.want) > c.tolerance {
			t.Errorf("%s: got %.3f want %.3f", c.name, got, c.want)
		}
	}
}

// TestTokensPerSecondTTFBMonotonic 语义回归：TTFB 越大，扣减越多、速率越高。
// 这正是 issue #34 的核心——修复前两者相等（TTFB 完全不影响结果）。
//
// 无观测（ttfb=0）现在不报速率，所以单调性只能在有观测的档位之间比。
func TestTokensPerSecondTTFBMonotonic(t *testing.T) {
	const tok = 200
	total := 2 * time.Second
	if _, ok := tokensPerSecond(tok, total, 0); ok {
		t.Fatal("无 TTFB 观测时不应报速率（分母含预填，不可比）")
	}
	with200, ok200 := tokensPerSecond(tok, total, 200*time.Millisecond)
	with800, ok800 := tokensPerSecond(tok, total, 800*time.Millisecond)
	if !ok200 || !ok800 {
		t.Fatalf("有观测应报速率：ok200=%v ok800=%v", ok200, ok800)
	}
	if !(with200 < with800) {
		t.Fatalf("速率应随 TTFB 增大而上升：200ms -> %.2f, 800ms -> %.2f", with200, with800)
	}
	if math.Abs(with200-111.11) > 0.05 {
		t.Errorf("扣 200ms 后应约 111.11，得到 %.2f", with200)
	}
}

// TestTokensPerSecondBurstGuard 钉住 issue #445 的可信度守卫：长 TTFB + 短生成窗口的
// 「攒批一次回吐」样本不得除出幻数，退回端到端分母；正常短回答/高速真实输出不受影响。
func TestTokensPerSecondBurstGuard(t *testing.T) {
	cases := []struct {
		name      string
		tokens    int64
		total     time.Duration
		ttfb      time.Duration
		want      float64
		tolerance float64
	}{
		// issue #445 实测样本：TTFB 34.005s、总 34.256s、1554 token。
		// 生成窗口 251ms 刚好越过 200ms 门槛，旧口径算出 6191 tok/s，
		// 把只有 10 条样本的小时均值拉成 857.5。守卫命中 → 端到端 45.36。
		{"攒批样本（34s TTFB + 251ms 窗口）→ 退回端到端", 1554, 34256 * time.Millisecond, 34005 * time.Millisecond, 45.36, 0.05},
		// 速率上限单独命中：TTFB 不算太离谱（8.5 倍），但 406ms 吐 347 token=854.7 tok/s。
		{"速率超上限（854 tok/s）→ 退回端到端", 347, 3881 * time.Millisecond, 3475 * time.Millisecond, 89.41, 0.05},
		// 比值条件单独命中：速率只有 45 tok/s（没超上限），但 TTFB 是窗口 28 倍。
		{"TTFB 超窗口 20 倍 → 退回端到端", 10, 6400 * time.Millisecond, 6180 * time.Millisecond, 1.56, 0.05},
		// 边界：比值恰好 20 倍（不触发），速率 400 正常 → 仍扣 TTFB。
		{"比值恰好 20 倍 → 不触发", 100, 5250 * time.Millisecond, 5000 * time.Millisecond, 400, 0.05},
		// 边界：速率恰好 600（不触发）。
		{"速率恰好 600 → 不触发", 120, 2200 * time.Millisecond, 2000 * time.Millisecond, 600, 0.05},
		// 正常短回答：10 token / TTFB 4.79s / 窗口 372ms（比值 12.9）→ 原读数保留。
		{"正常短回答（比值 12.9）→ 保留生成窗口", 10, 5163 * time.Millisecond, 4791 * time.Millisecond, 26.88, 0.05},
		// 正常流式：扣 TTFB 后 2.4s 生成 300 token。
		{"正常流式 → 仍扣 TTFB", 300, 3000 * time.Millisecond, 600 * time.Millisecond, 125, 0.05},
	}
	for _, c := range cases {
		got, ok := tokensPerSecond(c.tokens, c.total, c.ttfb)
		if !ok {
			t.Errorf("%s: 应返回 ok", c.name)
			continue
		}
		if math.Abs(got-c.want) > c.tolerance {
			t.Errorf("%s: got %.2f want %.2f", c.name, got, c.want)
		}
	}
}
