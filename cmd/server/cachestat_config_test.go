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
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// 智能设定会话粘性的默认值：开关默认开，间隔/窗口/样本数/阈值按默认档。
func TestSessionStickySmartTTLDefaults(t *testing.T) {
	c, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if !c.SessionSticky.SmartTTL {
		t.Error("session_sticky.smart_ttl 默认应为 true")
	}
	if c.SessionAutoInterval != 6*time.Hour {
		t.Errorf("SessionAutoInterval = %s, want 6h", c.SessionAutoInterval)
	}
	if c.SessionEvalInterval != 5*time.Minute {
		t.Errorf("SessionEvalInterval = %s, want 5m", c.SessionEvalInterval)
	}
	if c.SessionSampleWindow != 72*time.Hour {
		t.Errorf("SessionSampleWindow = %s, want 72h", c.SessionSampleWindow)
	}
	if c.SessionSticky.MinSamples != 20 || c.SessionSticky.ChangeThresholdPercent != 20 {
		t.Errorf("min_samples/threshold = %d/%d, want 20/20",
			c.SessionSticky.MinSamples, c.SessionSticky.ChangeThresholdPercent)
	}
	if c.SessionTTL != 30*time.Minute {
		t.Errorf("SessionTTL = %s, want 30m（默认粘性兜底）", c.SessionTTL)
	}
	if len(c.SessionModelTTL) != 0 {
		t.Errorf("SessionModelTTL 默认应为空，got %v", c.SessionModelTTL)
	}
}

// 手动按模型 TTL：裸名展开为 cn/global 两域，带域前缀的原样归一化。
func TestSessionStickyModelTTLNormalize(t *testing.T) {
	c, err := ParseConfig([]byte(`{"session_sticky":{"model_ttl":{
		"DeepSeek-V4.1-Flash":"15m",
		"global:glm-5.3":"1h"
	}}}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	want := map[string]time.Duration{
		"cn:deepseek-v4.1-flash":     15 * time.Minute,
		"global:deepseek-v4.1-flash": 15 * time.Minute,
		"global:glm-5.3":             time.Hour,
	}
	if len(c.SessionModelTTL) != len(want) {
		t.Fatalf("SessionModelTTL = %v, want %v", c.SessionModelTTL, want)
	}
	for k, d := range want {
		if c.SessionModelTTL[k] != d {
			t.Errorf("SessionModelTTL[%q] = %s, want %s", k, c.SessionModelTTL[k], d)
		}
	}
}

func TestSessionStickySmartTTLInvalid(t *testing.T) {
	cases := []string{
		`{"session_sticky":{"model_ttl":{"m1":"oops"}}}`,
		`{"session_sticky":{"model_ttl":{"m1":"-5m"}}}`,
		`{"session_sticky":{"model_ttl":{"":"5m"}}}`,
		`{"session_sticky":{"auto_apply_interval":"0s"}}`,
		`{"session_sticky":{"eval_interval":"0s"}}`,
		`{"session_sticky":{"sample_window":"-1h"}}`,
		`{"session_sticky":{"change_threshold_percent":95}}`,
	}
	for _, raw := range cases {
		if _, err := ParseConfig([]byte(raw)); err == nil {
			t.Errorf("ParseConfig(%s) 应报错", raw)
		}
	}
}

// session_sticky.ttl 改为热生效：变化不再进入重启清单；enabled 仍需要重启。
func TestRestartRequiredSessionTTLIsHot(t *testing.T) {
	current, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	next, err := ParseConfig([]byte(`{"session_sticky":{"ttl":"45m","smart_ttl":false,"model_ttl":{"m1":"20m"},"auto_apply_interval":"12h","min_samples":30}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range restartRequiredFields(current, next) {
		if f == "session_sticky.ttl" {
			t.Fatalf("session_sticky.ttl 已热生效，不应出现在重启清单: %v", f)
		}
	}

	next.SessionSticky.Enabled = false
	found := false
	for _, f := range restartRequiredFields(current, next) {
		if f == "session_sticky.enabled" {
			found = true
		}
	}
	if !found {
		t.Fatal("session_sticky.enabled 仍应要求重启")
	}
}

// 面板提交 model_ttl 即整体替换：删掉的模型不能因 mergeConfigMaps 深合并而残留；
// 空串/空对象/显式 null 都清空。保存后热配置同步更新。
func TestSaveConfigReplacesModelTTL(t *testing.T) {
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
	save := func(body string) {
		t.Helper()
		if _, err := saveConfig([]byte(body), path, live, p, up, sch, nil, nil, cfg); err != nil {
			t.Fatalf("save %s: %v", body, err)
		}
	}

	save(`{"session_sticky":{"model_ttl":{"m1":"15m","m2":"1h"}}}`)
	got := live.Load().SessionTuning.ModelTTL
	if got["cn:m1"] != 15*time.Minute || got["cn:m2"] != time.Hour || got["global:m1"] != 15*time.Minute {
		t.Fatalf("首次保存 model_ttl 不对: %v", got)
	}

	// 只留 m2：m1 必须真正被删掉（不是深合并残留）。
	save(`{"session_sticky":{"model_ttl":{"m2":"2h"}}}`)
	got = live.Load().SessionTuning.ModelTTL
	if _, has := got["cn:m1"]; has {
		t.Fatalf("删掉的模型残留: %v", got)
	}
	if got["cn:m2"] != 2*time.Hour {
		t.Fatalf("m2 应更新为 2h: %v", got)
	}

	// 清空。
	save(`{"session_sticky":{"model_ttl":null}}`)
	if got = live.Load().SessionTuning.ModelTTL; len(got) != 0 {
		t.Fatalf("null 应清空 model_ttl: %v", got)
	}
}
