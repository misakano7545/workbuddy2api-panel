package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestInsecureKeyError 空 api_key（完全不鉴权）与样例占位符 test_key 叠加
// 非回环监听时拒绝加载/保存（issue #458）；强 key 或只听回环放行。
func TestInsecureKeyError(t *testing.T) {
	cases := []struct {
		listen, apiKey string
		wantErr        bool
	}{
		{":7863", "", true},                    // 所有网卡 + 不鉴权
		{":7863", "test_key", true},            // 照抄样例占位符
		{"0.0.0.0:7863", "", true},             // 显式全网卡
		{"192.168.1.5:7863", "test_key", true}, // 具体内网地址
		{"127.0.0.1:7863", "", false},          // 只听回环
		{"[::1]:7863", "", false},              // IPv6 回环
		{"localhost:7863", "", false},          // localhost
		{":7863", "strong-key-xyz", false},     // 有有效 key
	}
	for _, c := range cases {
		err := insecureKeyError(c.listen, c.apiKey)
		if (err != nil) != c.wantErr {
			t.Errorf("insecureKeyError(%q, %q) = %v, want 拒绝=%v", c.listen, redact(c.apiKey), err, c.wantErr)
		}
	}
}

// TestExposedWeakKeyRejectedAtLoad 校验落点：文件里照抄样例 + 非回环监听时
// Load 直接失败；WB2A_API_KEY 覆盖后放行（docker-compose 的修法）；回环监听放行。
func TestExposedWeakKeyRejectedAtLoad(t *testing.T) {
	write := func(t *testing.T, body string) string {
		t.Helper()
		fp := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(fp, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return fp
	}
	if _, err := Load(write(t, `{"listen":"0.0.0.0:7863","api_key":"test_key"}`)); err == nil {
		t.Fatal("非回环监听 + test_key 应当被拒绝")
	}
	if _, err := Load(write(t, `{"listen":"0.0.0.0:7863"}`)); err == nil {
		t.Fatal("非回环监听 + 空 api_key 应当被拒绝")
	}
	if _, err := Load(write(t, `{"listen":"127.0.0.1:7863","api_key":"test_key"}`)); err != nil {
		t.Fatalf("回环监听不应被拒: %v", err)
	}

	fp := write(t, `{"listen":"0.0.0.0:7863","api_key":"test_key"}`)
	t.Setenv("WB2A_API_KEY", "sk-strong-123456")
	if _, err := Load(fp); err != nil {
		t.Fatalf("WB2A_API_KEY 覆盖后应放行: %v", err)
	}
}

func redact(key string) string {
	if key == "" {
		return "<empty>"
	}
	return "<set>"
}
