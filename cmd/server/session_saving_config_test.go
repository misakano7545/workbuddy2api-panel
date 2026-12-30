package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/scheduler"
	"github.com/misakano7545/workbuddy2api-panel/internal/server"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

func TestSessionSavingDefaultsAndNormalize(t *testing.T) {
	c, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ss := c.SessionSticky
	if ss.SavingMode || ss.SavingCreditFloor != 10 || ss.SavingBusyPolicy != "wait" || ss.SavingWaitSeconds != 60 || ss.SavingOnCooldown != "wait" || ss.SavingIdleMinutes != 30 {
		t.Fatalf("saving defaults = %+v", ss)
	}
	c, err = ParseConfig([]byte(`{"session_sticky":{"saving_mode":true,"saving_credit_floor":-3,"saving_busy_policy":"bogus","saving_wait_seconds":0,"saving_on_cooldown":"bogus","saving_idle_minutes":0}}`))
	if err != nil {
		t.Fatalf("ParseConfig normalize: %v", err)
	}
	ss = c.SessionSticky
	if !ss.SavingMode || ss.SavingCreditFloor != 0 || ss.SavingBusyPolicy != "wait" || ss.SavingWaitSeconds != 60 || ss.SavingOnCooldown != "wait" || ss.SavingIdleMinutes != 30 {
		t.Fatalf("normalized saving = %+v", ss)
	}
	c, err = ParseConfig([]byte(`{"session_sticky":{"saving_mode":true,"saving_credit_floor":7,"saving_busy_policy":"share","saving_wait_seconds":5,"saving_on_cooldown":"switch","saving_idle_minutes":45}}`))
	if err != nil {
		t.Fatal(err)
	}
	ss = c.SessionSticky
	if !ss.SavingMode || ss.SavingCreditFloor != 7 || ss.SavingBusyPolicy != "share" || ss.SavingWaitSeconds != 5 || ss.SavingOnCooldown != "switch" || ss.SavingIdleMinutes != 45 {
		t.Fatalf("explicit saving = %+v", ss)
	}
}

func TestSaveConfigHotAppliesSavingMode(t *testing.T) {
	cfg := Default()
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	live := livecfg.New(livecfg.Snapshot{})
	p := pool.New("")
	defer p.Close()
	up := upstream.New()
	sch := scheduler.New(scheduler.Config{Pool: p, Upstream: up})
	sr := session.New(session.Config{Available: func() []string { return []string{"u1"} }})
	gw := server.NewHandler(server.Config{Pool: p, Upstream: up, Session: sr})
	fields, err := saveConfig([]byte(`{"session_sticky":{"saving_mode":true,"saving_credit_floor":7,"saving_busy_policy":"error","saving_wait_seconds":5,"saving_on_cooldown":"switch","saving_idle_minutes":5}}`), path, live, p, up, sch, gw, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != 0 {
		t.Fatalf("saving 字段应热生效，不应进重启清单: %v", fields)
	}
	if !sr.SavingEnabled() || sr.SavingCreditFloor() != 7 || sr.SavingBusyPolicy() != "error" || sr.SavingWaitSeconds() != 5 || sr.SavingOnCooldown() != "switch" || sr.SavingIdleRelease() != 5*time.Minute {
		t.Fatalf("Router 未热更新: enabled=%v floor=%d busy=%q wait=%d cooldown=%q idle=%v",
			sr.SavingEnabled(), sr.SavingCreditFloor(), sr.SavingBusyPolicy(), sr.SavingWaitSeconds(), sr.SavingOnCooldown(), sr.SavingIdleRelease())
	}
	// 关闭也热生效。
	if _, err := saveConfig([]byte(`{"session_sticky":{"saving_mode":false}}`), path, live, p, up, sch, gw, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if sr.SavingEnabled() {
		t.Fatal("saving_mode=false 未热生效")
	}
}
