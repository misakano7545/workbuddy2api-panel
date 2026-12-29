// device_token_feeder_test.go 内置 SDK 设备令牌供给器单测（假 node / 真 node 各一组）。
package upstream

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// fakeNode 写一个模拟 node 的 shell 脚本：记录参数与环境，再输出 FAKE_DT_FILE 里的 JSON。
func fakeNode(t *testing.T, logPath string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell 假 node 仅在非 Windows 测试可执行")
	}
	p := filepath.Join(t.TempDir(), "fake-node.sh")
	script := "#!/bin/sh\n" +
		"printf 'ELECTRON_RUN_AS_NODE=%s\\n' \"$ELECTRON_RUN_AS_NODE\" > \"$FAKE_DT_LOG\"\n" +
		"printf '%s\\n' \"$@\" >> \"$FAKE_DT_LOG\"\n" +
		"cat \"$FAKE_DT_FILE\"\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake node: %v", err)
	}
	return p
}

func fakeSDKDir(t *testing.T, nativeOnly bool) string {
	t.Helper()
	dir := t.TempDir()
	if nativeOnly {
		if err := os.MkdirAll(filepath.Join(dir, "build", "Release"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "build", "Release", "turing_sdk.node"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	if err := os.WriteFile(filepath.Join(dir, "index.cjs"), []byte("module.exports={}"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeJSONFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWinePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("winePath 只在类 Unix 上使用")
	}
	if got := winePath("/opt/turing-linux/sdk"); got != `Z:\opt\turing-linux\sdk` {
		t.Errorf("winePath = %q", got)
	}
}

// TestFetchDeviceTokenViaSDKArgs 验证传给辅助脚本的参数 / 环境与长令牌解析（真机 v3 令牌 1.2–30KB 随软件清单而变，此处取 1.2KB 下限样本）。
func TestFetchDeviceTokenViaSDKArgs(t *testing.T) {
	work := t.TempDir()
	tok := "v3:" + strings.Repeat("a", 1200)
	resp := writeJSONFile(t, work, "resp.json", `{"ok":true,"token":"`+tok+`"}`)
	logPath := filepath.Join(work, "args.log")
	t.Setenv("FAKE_DT_FILE", resp)
	t.Setenv("FAKE_DT_LOG", logPath)
	node := fakeNode(t, logPath)
	sdk := fakeSDKDir(t, false)

	got, err := fetchDeviceTokenViaSDK(context.Background(), node, sdk, "5.13.4")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got != tok {
		t.Fatalf("token len=%d want len=%d", len(got), len(tok))
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read arg log: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("arg log lines=%d: %q", len(lines), string(raw))
	}
	if lines[0] != "ELECTRON_RUN_AS_NODE=1" {
		t.Errorf("env line = %q", lines[0])
	}
	if !strings.HasSuffix(lines[1], "helper.cjs") || lines[2] != sdk || lines[3] != "109144" || lines[4] != "WorkBuddy" || lines[5] != "5.13.4" {
		t.Errorf("args = %q", lines)
	}
}

// TestFetchDeviceTokenViaSDKNativeOnlyLayout 只有 build/Release/turing_sdk.node（无 index.cjs）也要放行。
func TestFetchDeviceTokenViaSDKNativeOnlyLayout(t *testing.T) {
	work := t.TempDir()
	resp := writeJSONFile(t, work, "resp.json", `{"ok":true,"token":"v3:native-only"}`)
	logPath := filepath.Join(work, "args.log")
	t.Setenv("FAKE_DT_FILE", resp)
	t.Setenv("FAKE_DT_LOG", logPath)
	node := fakeNode(t, logPath)
	got, err := fetchDeviceTokenViaSDK(context.Background(), node, fakeSDKDir(t, true), "")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got != "v3:native-only" {
		t.Errorf("token = %q", got)
	}
}

// TestFetchDeviceTokenViaSDKErrors 错误 JSON / 缺模块 / 非法令牌都要报错且不回显令牌。
func TestDeviceSDKVariantCompatibility(t *testing.T) {
	const domestic = `{"variant":"domestic","other":1}`
	for _, tc := range []struct{ name, root, release string }{
		{"legacy unmarked", "", ""},
		{"root only", domestic, ""},
		{"release only", "", domestic},
		{"both", domestic, domestic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeVariantFixtures(t, dir, tc.root, tc.release)
			if err := checkDomesticSDKVariant(dir); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDeviceSDKRejectsNonFileMarker(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "turing-sdk-variant.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkDomesticSDKVariant(dir); err == nil {
		t.Fatal("expected a non-file marker to be refused")
	}
}

func TestDeviceSDKRejectsInvalidVariantBeforeLaunching(t *testing.T) {
	for _, tc := range []struct {
		name, root, release string
	}{
		{"foreign root", `{"variant":"international"}`, ""},
		{"foreign release", "", `{"variant":"international"}`},
		{"conflicting", `{"variant":"domestic"}`, `{"variant":"international"}`},
		{"reverse conflict", `{"variant":"international"}`, `{"variant":"domestic"}`},
		{"corrupt", "{broken", `{"variant":"domestic"}`},
		{"missing field", "", `{}`},
		{"null", `null`, ""},
		{"invalid type", "", `{"variant":false}`},
		{"repeated", `{"variant":"international","variant":"domestic"}`, ""},
		{"trailing data", "", `{"variant":"domestic"}{}`},
		{"nested only", `{"other":{"variant":"domestic"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeVariantFixtures(t, dir, tc.root, tc.release)
			// No SDK, executable or network is needed: reject before any of them.
			_, err := fetchDeviceTokenViaSDK(context.Background(), "", dir, "")
			if err == nil || !strings.Contains(err.Error(), "turing-sdk-variant.json") {
				t.Fatalf("want variant rejection, got %v", err)
			}
			if strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "{broken") {
				t.Fatal("variant diagnostic contains a local path or file content")
			}
		})
	}
}

func writeVariantFixtures(t *testing.T, dir, root, release string) {
	t.Helper()
	for _, f := range []struct{ path, data string }{
		{dir, root}, {filepath.Join(dir, "build", "Release"), release},
	} {
		if f.data == "" {
			continue
		}
		if err := os.MkdirAll(f.path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.path, "turing-sdk-variant.json"), []byte(f.data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFetchDeviceTokenViaSDKErrors(t *testing.T) {
	work := t.TempDir()
	logPath := filepath.Join(work, "args.log")
	node := fakeNode(t, logPath)
	t.Setenv("FAKE_DT_LOG", logPath)

	t.Setenv("FAKE_DT_FILE", writeJSONFile(t, work, "err.json", `{"ok":false,"error":"boom detail"}`))
	if _, err := fetchDeviceTokenViaSDK(context.Background(), node, fakeSDKDir(t, false), ""); err == nil || !strings.Contains(err.Error(), "boom detail") {
		t.Errorf("ok=false err = %v", err)
	}

	t.Setenv("FAKE_DT_FILE", writeJSONFile(t, work, "bad.json", `{"ok":true,"token":"v3:bad\ntoken"}`))
	if _, err := fetchDeviceTokenViaSDK(context.Background(), node, fakeSDKDir(t, false), ""); err == nil || !strings.Contains(err.Error(), "非法令牌") {
		t.Errorf("invalid token err = %v", err)
	}

	empty := t.TempDir()
	if _, err := fetchDeviceTokenViaSDK(context.Background(), node, empty, ""); err == nil || !strings.Contains(err.Error(), "缺少") {
		t.Errorf("missing sdk files err = %v", err)
	}
	if _, err := fetchDeviceTokenViaSDK(context.Background(), node, "", ""); err == nil {
		t.Error("empty sdk dir should fail")
	}
}

// TestFetchDeviceTokenViaSDKWithRealNode 用真 node + 假 index.cjs 走通内嵌辅助脚本。
func TestFetchDeviceTokenViaSDKWithRealNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("本机没有 node")
	}
	sdk := t.TempDir()
	js := `module.exports = {
  isSupported: () => true,
  configure: () => {},
  fetchDeviceToken: async (opts) => {
    if (!opts || opts.includesDeviceInfo !== true) throw new Error('bad opts');
    return 'v3:from-real-node';
  },
};`
	if err := os.WriteFile(filepath.Join(sdk, "index.cjs"), []byte(js), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := fetchDeviceTokenViaSDK(context.Background(), "", sdk, "5.13.2")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got != "v3:from-real-node" {
		t.Errorf("token = %q", got)
	}

	// SDK 抛错要透传错误信息。
	if err := os.WriteFile(filepath.Join(sdk, "index.cjs"), []byte(`module.exports={isSupported:()=>true,configure:()=>{},fetchDeviceToken:async()=>{throw new Error('native exploded')}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchDeviceTokenViaSDK(context.Background(), "", sdk, ""); err == nil || !strings.Contains(err.Error(), "native exploded") {
		t.Errorf("throwing sdk err = %v", err)
	}
}

// TestDeviceTokenFeederTick 供给器取到令牌后落入全局推送槽位（source=auto），失败记错误并保留旧令牌。
func TestDeviceTokenFeederTick(t *testing.T) {
	work := t.TempDir()
	tok := "v3:" + strings.Repeat("b", 1200)
	resp := writeJSONFile(t, work, "resp.json", `{"ok":true,"token":"`+tok+`"}`)
	logPath := filepath.Join(work, "args.log")
	t.Setenv("FAKE_DT_FILE", resp)
	t.Setenv("FAKE_DT_LOG", logPath)
	node := fakeNode(t, logPath)
	sdk := fakeSDKDir(t, false)

	c := &Client{}
	c.ConfigureDeviceTokenFeeder(sdk, node)
	now := time.Now()
	c.deviceTokenFeederTick(context.Background(), now)

	if got := c.resolveDeviceToken(&auth.Auth{UID: "u1"}); got != tok {
		t.Fatalf("resolve = %q want feeder token", got)
	}
	st := c.DeviceTokenStatus()
	if st.Mode != "auto" || st.Source != "auto" || !st.Ready || st.TokenLen != len(tok) {
		t.Fatalf("status = %+v", st)
	}
	if st.TokenPrefix == tok || strings.Contains(st.TokenPrefix, strings.Repeat("b", 20)) {
		t.Errorf("status leaked token prefix: %q", st.TokenPrefix)
	}
	if st.Auto == nil || !st.Auto.Enabled || st.Auto.LastSuccessAt == "" || st.Auto.LastError != "" {
		t.Fatalf("auto status = %+v", st.Auto)
	}

	// 按号推送仍高于内置供给器（按号隔离不被全局自动令牌挡住）。
	if _, err := c.SetPushedDeviceToken("u1", "v3:peruid", 0); err != nil {
		t.Fatal(err)
	}
	if got := c.resolveDeviceToken(&auth.Auth{UID: "u1"}); got != "v3:peruid" {
		t.Errorf("per-uid push should win: %q", got)
	}
	if got := c.resolveDeviceToken(&auth.Auth{UID: "u2"}); got != tok {
		t.Errorf("other uid should fall back to auto token: %q", got)
	}

	// 未到 4 分钟不重复拉起。
	t.Setenv("FAKE_DT_FILE", writeJSONFile(t, work, "fail.json", `{"ok":false,"error":"sdk down"}`))
	c.deviceTokenFeederTick(context.Background(), now.Add(time.Minute))
	if st := c.DeviceTokenStatus(); st.Auto == nil || st.Auto.LastError != "" {
		t.Fatalf("should not retry before interval: %+v", st.Auto)
	}

	// 到周期后失败：记录错误、保留旧令牌（有效期内不消失）。
	c.deviceTokenFeederTick(context.Background(), now.Add(deviceTokenFeederInterval+time.Second))
	st = c.DeviceTokenStatus()
	if st.Auto == nil || !strings.Contains(st.Auto.LastError, "sdk down") {
		t.Fatalf("expected failure recorded: %+v", st.Auto)
	}
	if st.Mode != "auto" || !st.Ready {
		t.Fatalf("old auto token should remain: %+v", st)
	}
	// 失败后 1 分钟内不重试。
	before := st.Auto.LastAttemptAt
	c.deviceTokenFeederTick(context.Background(), now.Add(deviceTokenFeederInterval+30*time.Second))
	if got := c.DeviceTokenStatus().Auto.LastAttemptAt; got != before {
		t.Errorf("should honor retry backoff: %s -> %s", before, got)
	}

	// 恢复后清空错误。
	t.Setenv("FAKE_DT_FILE", writeJSONFile(t, work, "ok2.json", `{"ok":true,"token":"v3:`+strings.Repeat("c", 100)+`"}`))
	c.deviceTokenFeederTick(context.Background(), now.Add(deviceTokenFeederInterval+2*time.Minute))
	st = c.DeviceTokenStatus()
	if st.Auto.LastError != "" || st.Auto.LastSuccessAt == "" || st.Mode != "auto" {
		t.Fatalf("recovery status = %+v / %+v", st, st.Auto)
	}
	if got := c.resolveDeviceToken(&auth.Auth{UID: "u2"}); got != "v3:"+strings.Repeat("c", 100) {
		t.Errorf("new auto token not active: len=%d", len(got))
	}
}

// TestDeviceTokenFeederDisabled 未配置 sdkDir 时 tick 不动作、状态不出现 auto 块。
func TestDeviceTokenFeederDisabled(t *testing.T) {
	c := &Client{}
	c.deviceTokenFeederTick(context.Background(), time.Now())
	if st := c.DeviceTokenStatus(); st.Auto != nil || st.Mode != "none" {
		t.Errorf("status = %+v", st)
	}
	// 配置后清空 = 关闭。
	c.ConfigureDeviceTokenFeeder("/some/sdk", "")
	c.ConfigureDeviceTokenFeeder("", "")
	c.deviceTokenFeederTick(context.Background(), time.Now())
	if st := c.DeviceTokenStatus(); st.Auto != nil {
		t.Errorf("cleared feeder should report nil auto: %+v", st.Auto)
	}
}
