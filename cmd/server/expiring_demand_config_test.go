package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/scheduler"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestExpiringDemandConfigDefaultsAndOverrides：新二层配置默认值、文件覆盖、旧配置缺键兼容、
// 非法值归一化。
func TestExpiringDemandConfigDefaultsAndOverrides(t *testing.T) {
	c := Default()
	if !c.Pool.PreferExpiring {
		t.Fatal("prefer_expiring 默认应为 true")
	}
	if c.Pool.ExpiringTodayFirst {
		t.Fatal("expiring_today_first 默认应为 false")
	}
	if c.Pool.ExpiringFirstDays != 7 {
		t.Fatalf("expiring_first_days 默认应为 7，得到 %d", c.Pool.ExpiringFirstDays)
	}
	if c.Pool.ExpiringFirstMinTotal != 100 {
		t.Fatalf("expiring_first_min_total 默认应为 100，得到 %v", c.Pool.ExpiringFirstMinTotal)
	}
	if c.Pool.ExpiringFirstBypassSticky {
		t.Fatal("expiring_first_bypass_sticky 默认应为 false")
	}

	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	raw := `{"pool":{"prefer_expiring":false,"expiring_today_first":true,"expiring_first_days":4,"expiring_first_min_total":150,"expiring_first_bypass_sticky":true}}`
	if err := os.WriteFile(fp, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.PreferExpiring || !c.Pool.ExpiringTodayFirst || c.Pool.ExpiringFirstDays != 4 || c.Pool.ExpiringFirstMinTotal != 150 || !c.Pool.ExpiringFirstBypassSticky {
		t.Fatalf("文件配置未生效: %+v", c.Pool)
	}

	legacy := filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(legacy, []byte(`{"pool":{"prefer_expiring":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.ExpiringFirstDays != 7 || c.Pool.ExpiringFirstMinTotal != 100 || c.Pool.ExpiringFirstBypassSticky {
		t.Fatalf("旧配置缺键应保持默认 7/100/false，得到 %d/%v/%v", c.Pool.ExpiringFirstDays, c.Pool.ExpiringFirstMinTotal, c.Pool.ExpiringFirstBypassSticky)
	}

	neg := filepath.Join(dir, "neg.json")
	if err := os.WriteFile(neg, []byte(`{"pool":{"expiring_first_days":0,"expiring_first_min_total":-2}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(neg)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.ExpiringFirstDays != 1 || c.Pool.ExpiringFirstMinTotal != 0 {
		t.Fatalf("0 天/负总额应归一化为 1/0，得到 %d/%v", c.Pool.ExpiringFirstDays, c.Pool.ExpiringFirstMinTotal)
	}
}

// TestExpiringDemandEnv 环境变量覆盖与面板托管字段登记。
func TestExpiringDemandEnv(t *testing.T) {
	t.Setenv("WB2A_PREFER_EXPIRING", "false")
	t.Setenv("WB2A_EXPIRING_TODAY_FIRST", "true")
	t.Setenv("WB2A_EXPIRING_FIRST_DAYS", "4")
	t.Setenv("WB2A_EXPIRING_FIRST_MIN_TOTAL", "150.5")
	t.Setenv("WB2A_EXPIRING_FIRST_BYPASS_STICKY", "true")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.PreferExpiring || !c.Pool.ExpiringTodayFirst || c.Pool.ExpiringFirstDays != 4 || c.Pool.ExpiringFirstMinTotal != 150.5 || !c.Pool.ExpiringFirstBypassSticky {
		t.Fatalf("env 覆盖未完全生效: %+v", c.Pool)
	}
	managed := map[string]bool{}
	for _, f := range c.EnvironmentManagedFields() {
		managed[f] = true
	}
	for _, want := range []string{"pool.expiring_first_days", "pool.expiring_first_min_total", "pool.expiring_first_bypass_sticky"} {
		if !managed[want] {
			t.Fatalf("EnvironmentManagedFields 应包含 %s", want)
		}
	}
}

// TestExpiringDemandInConfigExample 示例配置必须包含新键且与默认值一致。
func TestExpiringDemandInConfigExample(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"expiring_first_min_total"`, `"expiring_first_bypass_sticky"`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("config.example.json 缺少 %s", key)
		}
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.Pool.ExpiringFirstDays != 7 || c.Pool.ExpiringFirstMinTotal != 100 || c.Pool.ExpiringFirstBypassSticky {
		t.Fatalf("示例配置应为 7/100/false，得到 %d/%v/%v", c.Pool.ExpiringFirstDays, c.Pool.ExpiringFirstMinTotal, c.Pool.ExpiringFirstBypassSticky)
	}
}

// TestExpiringDemandHotReload 面板保存后立即注入池、且不进入重启清单（热生效）。
func TestExpiringDemandHotReload(t *testing.T) {
	cfg := Default()
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	live := livecfg.New(livecfg.Snapshot{})
	p := pool.New("")
	defer p.Close()
	p.Add(&auth.Auth{UID: "u1"})
	up := upstream.New()
	sch := scheduler.New(scheduler.Config{Pool: p, Upstream: up})

	fields, err := saveConfig([]byte(`{"pool":{"expiring_first_min_total":150,"expiring_first_bypass_sticky":true}}`), path, live, p, up, sch, nil, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.ExpiringFirstMinTotal(); got != 150 {
		t.Fatalf("保存后池最低总额应变为 150，得到 %v", got)
	}
	if !p.ExpiringFirstBypassSticky() {
		t.Fatal("保存后池 bypass 应变为 true")
	}
	for _, f := range fields {
		if f == "pool.expiring_first_min_total" || f == "pool.expiring_first_bypass_sticky" {
			t.Fatalf("该字段应热生效，不应出现在重启清单: %v", fields)
		}
	}

	if _, err := saveConfig([]byte(`{"pool":{"expiring_first_min_total":0,"expiring_first_bypass_sticky":false}}`), path, live, p, up, sch, nil, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if got := p.ExpiringFirstMinTotal(); got != 0 {
		t.Fatalf("保存 0 后最低总额应为 0，得到 %v", got)
	}
	if p.ExpiringFirstBypassSticky() {
		t.Fatal("保存 false 后 bypass 应关闭")
	}
}
