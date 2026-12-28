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
	if c.Pool.ExpiringFirstDays != 7 {
		t.Fatalf("expiring_first_days 默认应为 7（含今天 7 天），得到 %d", c.Pool.ExpiringFirstDays)
	}

	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	if err := os.WriteFile(fp, []byte(`{"pool":{"expiring_today_first":true,"expiring_first_days":3}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Pool.ExpiringTodayFirst {
		t.Fatal("文件 expiring_today_first:true 应生效")
	}
	if c.Pool.ExpiringFirstDays != 3 {
		t.Fatalf("文件 expiring_first_days:3 应生效，得到 %d", c.Pool.ExpiringFirstDays)
	}
	if !c.Pool.PreferExpiring {
		t.Fatal("开启硬路由不应改动 prefer_expiring 的默认值")
	}

	// 旧配置没有这个键：默认 false（与 prefer_expiring 默认 true 的兼容口径不同），
	// 窗口天数缺键回落 7（默认窗口）。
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
	if c.Pool.ExpiringFirstDays != 7 {
		t.Fatalf("缺键旧配置的 expiring_first_days 应回落 7，得到 %d", c.Pool.ExpiringFirstDays)
	}

	t.Setenv("WB2A_EXPIRING_TODAY_FIRST", "true")
	t.Setenv("WB2A_EXPIRING_FIRST_DAYS", "2")
	c, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Pool.ExpiringTodayFirst {
		t.Fatal("WB2A_EXPIRING_TODAY_FIRST=true 应覆盖配置")
	}
	if c.Pool.ExpiringFirstDays != 2 {
		t.Fatalf("WB2A_EXPIRING_FIRST_DAYS=2 应覆盖配置，得到 %d", c.Pool.ExpiringFirstDays)
	}
	managed := map[string]bool{}
	for _, f := range c.EnvironmentManagedFields() {
		managed[f] = true
	}
	for _, want := range []string{"pool.expiring_today_first", "pool.expiring_first_days"} {
		if !managed[want] {
			t.Fatalf("EnvironmentManagedFields 应包含 %s", want)
		}
	}
}

// TestExpiringFirstDaysClamp：窗口天数范围 1..7；显式 0/负数回落 1（关闭由总开关控制），
// 大于 7 夹到 7。
func TestExpiringFirstDaysClamp(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{`{"pool":{"expiring_first_days":0}}`, 1},
		{`{"pool":{"expiring_first_days":-3}}`, 1},
		{`{"pool":{"expiring_first_days":1}}`, 1},
		{`{"pool":{"expiring_first_days":2}}`, 2},
		{`{"pool":{"expiring_first_days":3}}`, 3},
		{`{"pool":{"expiring_first_days":7}}`, 7},
		{`{"pool":{"expiring_first_days":8}}`, 7},
		{`{"pool":{"expiring_first_days":999}}`, 7},
	}
	for _, tc := range cases {
		c, err := ParseConfig([]byte(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if c.Pool.ExpiringFirstDays != tc.want {
			t.Fatalf("%s: expiring_first_days=%d want %d", tc.raw, c.Pool.ExpiringFirstDays, tc.want)
		}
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
	if !strings.Contains(string(raw), `"expiring_first_days"`) {
		t.Fatal("config.example.json 缺少 pool.expiring_first_days")
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.Pool.ExpiringTodayFirst {
		t.Fatal("config.example.json 的 expiring_today_first 应为 false")
	}
	if c.Pool.ExpiringFirstDays != 7 {
		t.Fatalf("config.example.json 的 expiring_first_days 应为 7，得到 %d", c.Pool.ExpiringFirstDays)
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

	fields, err := saveConfig([]byte(`{"pool":{"expiring_today_first":true,"expiring_first_days":3}}`), path, live, p, up, sch, nil, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !p.ExpiringTodayFirst() {
		t.Fatal("保存 expiring_today_first=true 后 pool 应立即开启")
	}
	if got := p.ExpiringFirstDays(); got != 3 {
		t.Fatalf("保存 expiring_first_days=3 后窗口应立即生效，得到 %d", got)
	}
	for _, f := range fields {
		if f == "pool.expiring_today_first" || f == "pool.expiring_first_days" {
			t.Fatalf("expiring_today_first/expiring_first_days 应热生效，不应出现在重启清单: %v", fields)
		}
	}

	// 只提交开关（旧表单/旧调用）时窗口保持当前值（此处 3），不会被隐式改回 7。
	if _, err := saveConfig([]byte(`{"pool":{"expiring_today_first":false}}`), path, live, p, up, sch, nil, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if p.ExpiringTodayFirst() {
		t.Fatal("保存 expiring_today_first=false 后 pool 应立即关闭")
	}
	if got := p.ExpiringFirstDays(); got != 0 {
		t.Fatalf("关闭硬路由后 ExpiringFirstDays 应返回 0，得到 %d", got)
	}
	if _, err := saveConfig([]byte(`{"pool":{"expiring_today_first":true,"expiring_first_days":7}}`), path, live, p, up, sch, nil, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if got := p.ExpiringFirstDays(); got != 7 {
		t.Fatalf("重新开启且 days=7 后应返回 7，得到 %d", got)
	}
}
