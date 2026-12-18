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

// TestExpiringTodayFirstConfigDefaultsAndOverrides：默认关闭、文件可开、旧配置缺键保持关闭、
// 环境变量可覆盖并在面板托管清单里登记。
func TestExpiringTodayFirstConfigDefaultsAndOverrides(t *testing.T) {
	c := Default()
	if c.Pool.ExpiringTodayFirst {
		t.Fatal("expiring_today_first 默认应为 false")
	}

	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	if err := os.WriteFile(fp, []byte(`{"pool":{"expiring_today_first":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Pool.ExpiringTodayFirst {
		t.Fatal("文件 expiring_today_first:true 应生效")
	}
	if !c.Pool.PreferExpiring {
		t.Fatal("开启硬路由不应改动 prefer_expiring 的默认值")
	}

	// 旧配置没有这个键：默认 false（与 prefer_expiring 默认 true 的兼容口径不同）。
	legacy := filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(legacy, []byte(`{"pool":{"prefer_expiring":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.ExpiringTodayFirst {
		t.Fatal("缺键旧配置的 expiring_today_first 应为 false")
	}

	t.Setenv("WB2A_EXPIRING_TODAY_FIRST", "true")
	c, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Pool.ExpiringTodayFirst {
		t.Fatal("WB2A_EXPIRING_TODAY_FIRST=true 应覆盖配置")
	}
	found := false
	for _, f := range c.EnvironmentManagedFields() {
		if f == "pool.expiring_today_first" {
			found = true
		}
	}
	if !found {
		t.Fatal("EnvironmentManagedFields 应包含 pool.expiring_today_first")
	}
}

// TestExpiringTodayFirstInConfigExample：新开关必须在示例里可见（默认 false）。
func TestExpiringTodayFirstInConfigExample(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"expiring_today_first"`) {
		t.Fatal("config.example.json 缺少 pool.expiring_today_first")
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.Pool.ExpiringTodayFirst {
		t.Fatal("config.example.json 的 expiring_today_first 应为 false")
	}
}

// TestExpiringTodayFirstHotReload：面板保存后立即调用 pool.SetExpiringTodayFirst，
// 且不进入重启清单（热生效）。
func TestExpiringTodayFirstHotReload(t *testing.T) {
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

	fields, err := saveConfig([]byte(`{"pool":{"expiring_today_first":true}}`), path, live, p, up, sch, nil, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !p.ExpiringTodayFirst() {
		t.Fatal("保存 expiring_today_first=true 后 pool 应立即开启")
	}
	for _, f := range fields {
		if f == "pool.expiring_today_first" {
			t.Fatalf("expiring_today_first 应热生效，不应出现在重启清单: %v", fields)
		}
	}

	if _, err := saveConfig([]byte(`{"pool":{"expiring_today_first":false}}`), path, live, p, up, sch, nil, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if p.ExpiringTodayFirst() {
		t.Fatal("保存 expiring_today_first=false 后 pool 应立即关闭")
	}
}
