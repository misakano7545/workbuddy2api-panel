package main

import (
	"slices"
	"strings"
	"testing"
)

// TestCNProtocolConfig upstream.cn_protocol：默认 codebuddy，workbuddy 桌面回退，
// 写错值保存即报错；env 同名覆盖；改值需重启。
func TestCNProtocolConfig(t *testing.T) {
	c, err := ParseConfig([]byte(`{"upstream":{}}`))
	if err != nil || c.Upstream.CNProtocol != "codebuddy" {
		t.Fatalf("默认应为 codebuddy: %v %q", err, c.Upstream.CNProtocol)
	}
	c, err = ParseConfig([]byte(`{"upstream":{"cn_protocol":"workbuddy"}}`))
	if err != nil || c.Upstream.CNProtocol != "workbuddy" {
		t.Fatalf("workbuddy: %v %q", err, c.Upstream.CNProtocol)
	}
	if _, err = ParseConfig([]byte(`{"upstream":{"cn_protocol":"desktop"}}`)); err == nil || !strings.Contains(err.Error(), "cn_protocol") {
		t.Fatalf("非法值应报错: %v", err)
	}

	d := Default()
	t.Setenv("WB2A_CN_PROTOCOL", "workbuddy")
	applyEnv(d)
	if d.Upstream.CNProtocol != "workbuddy" {
		t.Fatalf("WB2A_CN_PROTOCOL 未生效: %q", d.Upstream.CNProtocol)
	}
	if !slices.Contains(d.EnvironmentManagedFields(), "upstream.cn_protocol") {
		t.Error("EnvironmentManagedFields 缺 upstream.cn_protocol")
	}

	prev := Default()
	next := *Default()
	next.Upstream.CNProtocol = "workbuddy"
	if got := restartRequiredFields(prev, &next); !slices.Contains(got, "upstream.cn_protocol") {
		t.Errorf("改 cn_protocol 应提示重启，得到 %v", got)
	}
}
