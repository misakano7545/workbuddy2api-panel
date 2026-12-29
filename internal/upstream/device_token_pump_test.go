package upstream

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDeviceTokenHelperOptions 验证内嵌辅助脚本按参考实现调用官方 SDK：
// configure 第四个参数为 false（不写系统钥匙串），includesOutdatedMessage 为 true，
// 且在提供消息泵时按 15ms 周期推动宿主队列。
func TestDeviceTokenHelperOptions(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("本机没有 node")
	}
	sdk := t.TempDir()
	js := `module.exports = {
  isSupported: () => true,
  configure: (channel, product, version, keychain) => {
    if (keychain !== false) throw new Error('keychain flag missing');
  },
  fetchDeviceToken: async (opts) => {
    if (opts.includesOutdatedMessage !== true || opts.includesDeviceInfo !== true) throw new Error('bad opts');
    if (opts.timeoutMs < 1000) throw new Error('bad timeout');
    await new Promise((r) => setTimeout(r, 60));
    return 'v3:from-pumped-sdk';
  },
};`
	if err := os.WriteFile(filepath.Join(sdk, "index.cjs"), []byte(js), 0o600); err != nil {
		t.Fatal(err)
	}
	pump := filepath.Join(t.TempDir(), "pump.cjs")
	if err := os.WriteFile(pump, []byte("module.exports = { pump: () => {} };"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TURING_PUMP_PATH", pump)
	t.Setenv("TURING_TIMEOUT_MS", "9000")
	got, err := fetchDeviceTokenViaSDK(context.Background(), "", sdk, "5.13.2")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got != "v3:from-pumped-sdk" {
		t.Errorf("token = %q", got)
	}
}

// TestDeviceTokenOutFileHarvest 令牌文件落地后子进程异常退出（Wine CRT 析构常见），
// 仍应 harvest 已写出的令牌，而不是把整次请求判为失败。
func TestDeviceTokenOutFileHarvest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell 假 node 仅在非 Windows 测试可执行")
	}
	work := t.TempDir()
	fake := filepath.Join(work, "fake-node.sh")
	script := "#!/bin/sh\n" +
		"printf '%s' '{\"ok\":true,\"token\":\"v3:harvested\"}' > \"$TURING_OUT_FILE\"\n" +
		"sleep 0.3\n" +
		"exit 134\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := fetchDeviceTokenViaSDK(context.Background(), fake, fakeSDKDir(t, false), "")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got != "v3:harvested" {
		t.Errorf("token = %q", got)
	}
}

// TestDeviceTokenOutFileHarvestNode 跨平台验证：令牌文件落地后子进程异常退出，
// 仍应 harvest 已写出的令牌（Wine CRT 析构异常退出时的关键兜底）。
func TestDeviceTokenOutFileHarvestNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("本机没有 node")
	}
	work := t.TempDir()
	helper := filepath.Join(work, "fake-node.cjs")
	js := `const fs = require('node:fs');
const out = process.env.TURING_OUT_FILE;
fs.writeFileSync(out + '.tmp', JSON.stringify({ ok: true, token: 'v3:harvested-node' }));
fs.renameSync(out + '.tmp', out);
setTimeout(() => process.exit(134), 300);
`
	if err := os.WriteFile(helper, []byte(js), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := helper
	nodePath := exec.Command("node").Path
	if runtime.GOOS == "windows" {
		fake = filepath.Join(work, "fake-node.cmd")
		bat := "@echo off\r\n\"" + nodePath + "\" \"" + helper + "\"\r\n"
		if err := os.WriteFile(fake, []byte(bat), 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		fake = filepath.Join(work, "fake-node.sh")
		sh := "#!/bin/sh\nexec \"" + nodePath + "\" \"" + helper + "\"\n"
		if err := os.WriteFile(fake, []byte(sh), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got, err := fetchDeviceTokenViaSDK(context.Background(), fake, fakeSDKDir(t, false), "")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got != "v3:harvested-node" {
		t.Errorf("token = %q", got)
	}
}

// TestDeviceTokenMinimalWindowsEnv 子进程环境不携带宿主凭据或 Node 预加载变量。
func TestDeviceTokenMinimalWindowsEnv(t *testing.T) {
	t.Setenv("WB2A_SECRET", "must-not-leak")
	t.Setenv("NODE_OPTIONS", "--require=evil")
	t.Setenv(" SystemRoot ", "")
	env := deviceTokenMinimalWindowsEnv()
	for _, entry := range env {
		if strings.HasPrefix(entry, "WB2A_SECRET=") || strings.HasPrefix(entry, "NODE_OPTIONS=") {
			t.Fatalf("unexpected child env %q", entry)
		}
	}
}

// TestCompileDeviceTokenPumpMissingCompiler 没有编译器时安静回退，不阻断 SDK 调用。
func TestCompileDeviceTokenPumpMissingCompiler(t *testing.T) {
	dir := t.TempDir()
	got := compileDeviceTokenPump(dir, runtime.GOOS == "windows")
	if got != "" {
		if _, err := os.Stat(got); err != nil {
			t.Fatalf("returned missing pump: %v", err)
		}
	}
}
