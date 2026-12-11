package main

import (
	"slices"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// 老配置（无 cn 段）必须保留内置 CN base，零回归。
func TestCNChatBaseDefaultKeepsBuiltin(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	up := upstream.New()
	want := up.ChatBaseCN
	applyCNChatBase(up, cfg)
	if up.ChatBaseCN != want {
		t.Fatalf("ChatBaseCN=%q want builtin %q", up.ChatBaseCN, want)
	}
}

func TestCNChatBaseOverride(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"cn":{"chat_base":"https://www.workbuddy.cn"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	up := upstream.New()
	applyCNChatBase(up, cfg)
	if up.ChatBaseCN != "https://www.workbuddy.cn" {
		t.Fatalf("ChatBaseCN=%q want override", up.ChatBaseCN)
	}
	// global base 不受 cn 覆盖影响。
	if up.ChatBaseGlobal != "" {
		t.Fatalf("ChatBaseGlobal=%q want untouched", up.ChatBaseGlobal)
	}
}

// cn.chat_base 只在装配期生效，面板保存后须提示重启。
func TestCNChatBaseRequiresRestart(t *testing.T) {
	cfg := Default()
	// 本 fork 的 restartRequiredFields 比较「运行值 vs 新值」，故造一个差异。
	next := Default()
	next.CN.ChatBase = "https://example.invalid"
	if !slices.Contains(restartRequiredFields(cfg, next), "cn.chat_base") {
		t.Fatal("cn.chat_base missing from restart-required fields")
	}
}

// 显式 cn.billing_base（自建/反代）必须清掉换域候选：token 不能被发到没选中的官方域。
func TestCNBillingBaseOverrideDisablesFallback(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"cn":{"billing_base":"https://billing.internal","billing_fallback":["https://www.codebuddy.cn"]}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	up := upstream.New()
	up.BillingFallbackCN = []string{"https://www.codebuddy.cn"} // 前置条件：显式开了换域
	applyCNChatBase(up, cfg)
	if up.BillingBaseCN != "https://billing.internal" {
		t.Fatalf("BillingBaseCN=%q want override", up.BillingBaseCN)
	}
	if len(up.BillingFallbackCN) != 0 {
		t.Fatalf("BillingFallbackCN=%v want nil（显式 base 不得换域）", up.BillingFallbackCN)
	}
}

// 换域默认关：内置 base 下不配 cn.billing_fallback 就一个候选都没有——那是把用户
// token 发到另一台官方主机，不能替运维默认打开；显式配了才生效。
func TestCNBillingFallbackDefaultOff(t *testing.T) {
	up := upstream.New()
	if len(up.BillingFallbackCN) != 0 {
		t.Fatalf("默认不该带换域候选：%v", up.BillingFallbackCN)
	}
	cfg, err := ParseConfig([]byte(`{"cn":{"billing_fallback":["https://www.codebuddy.cn","https://copilot.tencent.com"]}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	applyCNChatBase(up, cfg)
	if len(up.BillingFallbackCN) != 2 || up.BillingFallbackCN[0] != "https://www.codebuddy.cn" {
		t.Fatalf("显式配置应生效：%v", up.BillingFallbackCN)
	}
}
