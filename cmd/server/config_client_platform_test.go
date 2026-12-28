package main

import (
	"slices"
	"strings"
	"testing"
)

// TestClientPlatformConfig upstream.client_platform：只说 windows/linux，写错值保存即报错
// （静默当默认等于配了不生效）；windows 归一化成空串（默认形态）；env 同名覆盖；改值需重启。
func TestClientPlatformConfig(t *testing.T) {
	c, err := ParseConfig([]byte(`{"upstream":{"client_platform":"linux"}}`))
	if err != nil || c.Upstream.ClientPlatform != "linux" {
		t.Fatalf("linux: %v %q", err, c.Upstream.ClientPlatform)
	}
	c, err = ParseConfig([]byte(`{"upstream":{"client_platform":"windows"}}`))
	if err != nil || c.Upstream.ClientPlatform != "" {
		t.Fatalf("windows 应归一化为空串: %v %q", err, c.Upstream.ClientPlatform)
	}
	if _, err = ParseConfig([]byte(`{"upstream":{"client_platform":"macos"}}`)); err == nil || !strings.Contains(err.Error(), "client_platform") {
		t.Fatalf("非法值应报错: %v", err)
	}

	d := Default()
	t.Setenv("WB2A_CLIENT_PLATFORM", "linux")
	applyEnv(d)
	if d.Upstream.ClientPlatform != "linux" {
		t.Fatalf("WB2A_CLIENT_PLATFORM 未生效: %q", d.Upstream.ClientPlatform)
	}
	if !slices.Contains(d.EnvironmentManagedFields(), "upstream.client_platform") {
		t.Error("EnvironmentManagedFields 缺 upstream.client_platform")
	}

	prev := Default()
	next := *Default()
	next.Upstream.ClientPlatform = "linux"
	if got := restartRequiredFields(prev, &next); !slices.Contains(got, "upstream.client_platform") {
		t.Errorf("改 client_platform 应提示重启，得到 %v", got)
	}
}
