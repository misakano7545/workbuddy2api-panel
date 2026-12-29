// device_token_feeder.go 内置设备令牌供给器（X-Device-Token）。
//
// 借鉴社区做法（WorkBuddy-Switch2api 的进程内取令牌、ai-gateway 的缺 index.cjs
// 时直载原生模块、hub 的 Wine 管道阻塞规避）：进程按固定周期拉起本机已安装的
// 官方 WorkBuddy 自带原生 Turing SDK，取一枚 v3 令牌存入内存全局推送槽位
// （优先级同 PUT /panel/api/device_token，仍低于按号推送与 device_token_file）。
//
// 本仓仍不打包、不下载官方 SDK / Node / Wine：只在用户显式配置了 SDK 目录时
// 才启动；由 WorkBuddy 桌面端自带 Electron（ELECTRON_RUN_AS_NODE=1）或已装
// node 执行内嵌辅助脚本，不复制、不修改官方原生文件。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// deviceTokenFeederPoll 调度检查粒度：配置热改 / 到期后最多晚这么久发起。
	deviceTokenFeederPoll = 15 * time.Second
	// deviceTokenFeederInterval 成功后的刷新周期：官方约 5 分钟刷新，留 1 分钟余量。
	deviceTokenFeederInterval = 4 * time.Minute
	// deviceTokenFeederRetry 失败后的重试间隔（避免每次检查都拉起子进程）。
	deviceTokenFeederRetry = time.Minute
	// deviceTokenFeederTimeout 子进程硬超时。
	deviceTokenFeederTimeout = 25 * time.Second
	// deviceTokenFeederPushTTL 写入全局推送槽位的 TTL：供给器停止后 15 分钟自动失效，
	// 不会让过期令牌无限期留在内存里。
	deviceTokenFeederPushTTL = 15 * time.Minute

	deviceTokenFeederChannel         = 109144
	deviceTokenFeederProduct         = "WorkBuddy"
	deviceTokenDefaultProductVersion = "5.13.2"
)

// deviceTokenFeeder 内置供给器的可变状态（配置 + 最近一次运行结果）。
type deviceTokenFeeder struct {
	mu            sync.Mutex
	sdkDir        string
	node          string
	next          time.Time
	lastAttempt   time.Time
	lastSuccess   time.Time
	lastErr       string
	loggedSuccess bool
}

// DeviceTokenAutoStatus 内置供给器脱敏状态（不含令牌正文）。
type DeviceTokenAutoStatus struct {
	Enabled       bool   `json:"enabled"`
	SDKDir        string `json:"sdk_dir,omitempty"`
	Node          string `json:"node,omitempty"`
	LastAttemptAt string `json:"last_attempt_at,omitempty"`
	LastSuccessAt string `json:"last_success_at,omitempty"`
	NextAttemptAt string `json:"next_attempt_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
}

// ConfigureDeviceTokenFeeder 更新内置供给器配置（启动装配 + 面板保存热生效）。
// sdkDir 为空 = 关闭。配置变化时立即安排下一次尝试。
func (c *Client) ConfigureDeviceTokenFeeder(sdkDir, nodeExe string) {
	if c == nil {
		return
	}
	sdkDir = strings.TrimSpace(sdkDir)
	nodeExe = strings.TrimSpace(nodeExe)
	c.dtFeed.mu.Lock()
	if c.dtFeed.sdkDir != sdkDir || c.dtFeed.node != nodeExe {
		c.dtFeed.sdkDir, c.dtFeed.node = sdkDir, nodeExe
		c.dtFeed.next = time.Time{}
		c.dtFeed.lastErr = ""
	}
	c.dtFeed.mu.Unlock()
}

// deviceTokenAutoStatus 当前供给器状态；未配置过 SDK 目录且从未尝试时返回 nil。
func (c *Client) deviceTokenAutoStatus() *DeviceTokenAutoStatus {
	if c == nil {
		return nil
	}
	c.dtFeed.mu.Lock()
	defer c.dtFeed.mu.Unlock()
	if c.dtFeed.sdkDir == "" && c.dtFeed.lastAttempt.IsZero() {
		return nil
	}
	st := &DeviceTokenAutoStatus{
		Enabled:   c.dtFeed.sdkDir != "",
		SDKDir:    c.dtFeed.sdkDir,
		Node:      c.dtFeed.node,
		LastError: c.dtFeed.lastErr,
	}
	setTime := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	st.LastAttemptAt = setTime(c.dtFeed.lastAttempt)
	st.LastSuccessAt = setTime(c.dtFeed.lastSuccess)
	st.NextAttemptAt = setTime(c.dtFeed.next)
	return st
}

// RunDeviceTokenFeeder 后台循环：按配置周期生成令牌并写入全局推送槽位，ctx 结束即退。
func (c *Client) RunDeviceTokenFeeder(ctx context.Context) {
	if c == nil {
		return
	}
	t := time.NewTicker(deviceTokenFeederPoll)
	defer t.Stop()
	for {
		c.deviceTokenFeederTick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// deviceTokenFeederTick 到期则尝试一次。测试直接调用以控制时钟。
func (c *Client) deviceTokenFeederTick(ctx context.Context, now time.Time) {
	c.dtFeed.mu.Lock()
	if c.dtFeed.sdkDir == "" || now.Before(c.dtFeed.next) {
		c.dtFeed.mu.Unlock()
		return
	}
	sdkDir, nodeExe, prevErr := c.dtFeed.sdkDir, c.dtFeed.node, c.dtFeed.lastErr
	// 先占位：失败默认 1 分钟后重试，成功后再改 4 分钟。
	c.dtFeed.next = now.Add(deviceTokenFeederRetry)
	c.dtFeed.lastAttempt = now
	c.dtFeed.mu.Unlock()

	fctx, cancel := context.WithTimeout(ctx, deviceTokenFeederTimeout)
	tok, err := fetchDeviceTokenViaSDK(fctx, nodeExe, sdkDir, c.ClientVersion)
	cancel()
	if ctx.Err() != nil {
		return // 进程退出中，不记失败
	}

	done := time.Now()
	c.dtFeed.mu.Lock()
	defer c.dtFeed.mu.Unlock()
	recordErr := func(msg string) {
		c.dtFeed.lastErr = msg
		if msg != prevErr {
			log.Printf("[设备令牌] 内置 SDK 供给器失败（%s 后重试）: %s", deviceTokenFeederRetry, msg)
		}
	}
	if err != nil {
		recordErr(conciseText(err.Error(), 300))
		return
	}
	if err := c.putPushedDeviceToken("", tok, deviceTokenFeederPushTTL, true); err != nil {
		recordErr(conciseText(err.Error(), 300))
		return
	}
	c.dtFeed.lastSuccess = done
	c.dtFeed.lastErr = ""
	c.dtFeed.next = done.Add(deviceTokenFeederInterval)
	if !c.dtFeed.loggedSuccess || prevErr != "" {
		log.Printf("[设备令牌] 内置 SDK 供给器已生成令牌（长度 %d，%s 后刷新）", len(tok), deviceTokenFeederInterval)
		c.dtFeed.loggedSuccess = true
	}
}

// checkDomesticSDKVariant 在启动子进程前检查两个位置。旧版没有标记文件时
// 保持原行为；有多个标记时必须全部有效，不能用其中一个覆盖另一个。
func checkDomesticSDKVariant(dir string) error {
	const name = "turing-sdk-variant.json"
	for _, rel := range []string{name, filepath.Join("build", "Release", name)} {
		path := filepath.Join(dir, rel)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("无法检查 SDK 区域标记 %s", rel)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("无法读取 SDK 区域标记 %s", rel)
		}
		if !validDomesticMarker(data) {
			return fmt.Errorf("SDK 区域标记 %s 无效或不属于国内版", rel)
		}
	}
	return nil
}

// 普通 map 解码只保留同名字段的最后一个值，会掩盖冲突的区域声明。
func validDomesticMarker(data []byte) bool {
	if !json.Valid(data) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return false
	}
	found := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		if key != "variant" {
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return false
			}
			continue
		}
		var variant string
		if found || dec.Decode(&variant) != nil || variant != "domestic" {
			return false
		}
		found = true
	}
	return found
}

// fetchDeviceTokenViaSDK 拉起 node / WorkBuddy 自带 Electron（或 Wine）执行内嵌辅助
// 脚本，从官方 native/turing-sdk 取一枚 v3 令牌。nodeExe 为空时用 PATH 里的 node。
func fetchDeviceTokenViaSDK(ctx context.Context, nodeExe, sdkDir, version string) (string, error) {
	sdkDir = strings.TrimSpace(sdkDir)
	if sdkDir == "" {
		return "", errors.New("device_token_sdk_dir 未配置")
	}
	info, err := os.Stat(sdkDir)
	if err != nil {
		return "", errors.New("SDK 目录不可用，请检查目录是否存在及读取权限")
	}
	if !info.IsDir() {
		return "", errors.New("device_token_sdk_dir 不是目录")
	}
	if err := checkDomesticSDKVariant(sdkDir); err != nil {
		return "", err
	}
	has := func(rel ...string) bool {
		_, err := os.Stat(filepath.Join(append([]string{sdkDir}, rel...)...))
		return err == nil
	}
	if !has("index.cjs") && !has("build", "Release", "turing_sdk.node") {
		return "", errors.New("SDK 目录缺少 index.cjs 与 build/Release/turing_sdk.node")
	}
	exe, err := resolveDeviceTokenNode(nodeExe)
	if err != nil {
		return "", err
	}
	if version == "" {
		version = deviceTokenDefaultProductVersion
	}

	tmpDir, err := os.MkdirTemp("", "wb2a-dt-*")
	if err != nil {
		return "", fmt.Errorf("创建临时目录失败: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	helper := filepath.Join(tmpDir, "helper.cjs")
	if err := os.WriteFile(helper, []byte(deviceTokenHelperScript), 0o600); err != nil {
		return "", fmt.Errorf("写辅助脚本失败: %w", err)
	}

	runExe := exe
	scriptArg, sdkArg, nativeDir := helper, sdkDir, sdkDir
	var args []string
	// 非 Windows 上指向 .exe（Windows 版 node.exe / WorkBuddy-app.exe）时自动走 Wine；
	// 传给 Windows 程序的路径必须转成 Z:\ 形式。
	if runtime.GOOS != "windows" && strings.HasSuffix(strings.ToLower(exe), ".exe") {
		wine, err := lookWine()
		if err != nil {
			return "", err
		}
		absSDK, err := filepath.Abs(sdkDir)
		if err != nil {
			return "", fmt.Errorf("解析 SDK 目录绝对路径失败: %w", err)
		}
		runExe = wine
		args = append(args, exe)
		scriptArg, sdkArg = winePath(helper), winePath(absSDK)
		nativeDir = sdkArg
	}
	args = append(args, scriptArg, sdkArg,
		strconv.Itoa(deviceTokenFeederChannel), deviceTokenFeederProduct, version)

	isWinBinary := runtime.GOOS == "windows" || (runtime.GOOS != "windows" && strings.HasSuffix(strings.ToLower(exe), ".exe"))
	underWine := runtime.GOOS != "windows" && isWinBinary
	// 官方 SDK 的异步完成回调挂在宿主消息队列上：macOS 要推 CFRunLoop，
	// Windows 要推 Win32 消息循环。按需编译极小的 N-API 泵；没有编译器则直连 SDK。
	pump := compileDeviceTokenPump(tmpDir, isWinBinary)
	tokenOutPath := filepath.Join(tmpDir, "token.json")
	timeoutMs := 15000
	if deadline, ok := ctx.Deadline(); ok {
		if ms := int(time.Until(deadline) / time.Millisecond); ms >= 2000 {
			timeoutMs = ms
		}
	}

	// stdout/stderr 落到文件而不是管道：wineserver 可能继承管道写端导致 Wait 永久卡死。
	outPath := filepath.Join(tmpDir, "stdout.txt")
	errPath := filepath.Join(tmpDir, "stderr.txt")
	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("创建输出文件失败: %w", err)
	}
	errFile, err := os.OpenFile(errPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		outFile.Close()
		return "", fmt.Errorf("创建错误输出文件失败: %w", err)
	}

	// Wine 下 CRT 析构可能在令牌写出后异常退出；令牌文件一旦落地就 harvest 并结束子进程。
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopPoll := make(chan struct{})
	defer close(stopPoll)
	go func() {
		t := time.NewTicker(80 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopPoll:
				return
			case <-t.C:
				data, err := os.ReadFile(tokenOutPath)
				if err != nil {
					continue
				}
				if p, err := parseDeviceTokenHelperOutput(data); err == nil && p.OK && p.Token != "" {
					cancel()
					return
				}
			}
		}
	}()

	cmd := exec.CommandContext(runCtx, runExe, args...)
	cmd.Stdout = outFile
	cmd.Stderr = errFile
	cmd.Stdin = nil
	cmd.WaitDelay = 3 * time.Second
	cmd.SysProcAttr = deviceTokenSysProcAttr()
	baseEnv := os.Environ()
	if runtime.GOOS == "windows" && !underWine {
		baseEnv = deviceTokenMinimalWindowsEnv()
	}
	cmd.Env = append(baseEnv,
		"ELECTRON_RUN_AS_NODE=1",
		"ELECTRON_NO_ATTACH_CONSOLE=1",
		"WB_TURING_NATIVE_DIR="+nativeDir,
		"TURING_OUT_FILE="+deviceTokenGuestPath(tokenOutPath, underWine),
		"TURING_TIMEOUT_MS="+strconv.Itoa(timeoutMs),
		"TURING_KEYCHAIN_STORAGE=0",
		"TURING_CHANNEL_ID="+strconv.Itoa(deviceTokenFeederChannel),
		"TURING_PRODUCT_NAME="+deviceTokenFeederProduct,
		"TURING_PRODUCT_VERSION="+version,
	)
	if pump != "" {
		cmd.Env = append(cmd.Env, "TURING_PUMP_PATH="+deviceTokenGuestPath(pump, underWine))
	}
	runErr := cmd.Run()
	outFile.Close()
	errFile.Close()

	stdout, _ := os.ReadFile(outPath)
	stderr, _ := os.ReadFile(errPath)
	payload, parseErr := parseDeviceTokenHelperOutput(stdout)
	if data, err := os.ReadFile(tokenOutPath); err == nil {
		if p, err := parseDeviceTokenHelperOutput(data); err == nil && p.OK && p.Token != "" {
			payload, parseErr = p, nil
		}
	}
	if parseErr != nil {
		if detail := conciseText(string(stderr), 300); detail != "" {
			return "", fmt.Errorf("%v (exit=%v; stderr: %s)", parseErr, runErr, detail)
		}
		return "", fmt.Errorf("%v (exit=%v)", parseErr, runErr)
	}
	if !payload.OK {
		msg := payload.Error
		if msg == "" {
			msg = "unknown"
		}
		return "", fmt.Errorf("Turing SDK 报错: %s", conciseText(msg, 200))
	}
	tok, err := cleanDeviceToken(payload.Token)
	if err != nil {
		return "", fmt.Errorf("Turing SDK 返回非法令牌: %w", err)
	}
	return tok, nil
}

type deviceTokenHelperPayload struct {
	OK    bool   `json:"ok"`
	Token string `json:"token"`
	Error string `json:"error"`
}

// parseDeviceTokenHelperOutput 从辅助脚本 stdout 里取最后一行 JSON（容忍前导日志）。
func parseDeviceTokenHelperOutput(out []byte) (deviceTokenHelperPayload, error) {
	var payload deviceTokenHelperPayload
	lines := strings.Split(string(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(strings.TrimRight(lines[i], "\r"))
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if err := json.Unmarshal([]byte(line), &payload); err != nil {
			return payload, fmt.Errorf("辅助脚本输出不是合法 JSON: %w", err)
		}
		return payload, nil
	}
	return payload, errors.New("辅助脚本没有输出令牌 JSON")
}

// resolveDeviceTokenNode 解析 node / Electron 可执行文件路径。
func resolveDeviceTokenNode(nodeExe string) (string, error) {
	nodeExe = strings.TrimSpace(nodeExe)
	if nodeExe == "" {
		nodeExe = "node"
	}
	if strings.ContainsAny(nodeExe, `/\`) || filepath.IsAbs(nodeExe) {
		info, err := os.Stat(nodeExe)
		if err != nil {
			return "", fmt.Errorf("device_token_node 不可用: %w", err)
		}
		if info.IsDir() {
			return "", errors.New("device_token_node 是目录")
		}
		return nodeExe, nil
	}
	p, err := exec.LookPath(nodeExe)
	if err != nil {
		return "", fmt.Errorf("找不到可执行文件 %q（可配置 upstream.device_token_node）: %w", nodeExe, err)
	}
	return p, nil
}

func lookWine() (string, error) {
	for _, name := range []string{"wine64", "wine"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("device_token_node 是 Windows .exe，但本机找不到 wine64 / wine")
}

// winePath 把 Unix 绝对路径转成 Wine 的 Z:\ 盘路径（传给 Windows node 的参数）。
func winePath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return "Z:" + strings.ReplaceAll(filepath.ToSlash(p), "/", `\`)
}

// conciseText 压成单行并截断，避免把多行 stderr / 过长错误整段打进日志或 API。
func conciseText(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// deviceTokenHelperScript 内嵌辅助脚本（只读加载官方 SDK，输出一行 JSON）。
// 参数：<sdkDir> <channelId> <productName> <productVersion>。
// 兼容两种客户端布局：带 index.cjs 的垫片目录，以及只有 build/Release/turing_sdk.node
// 的国内客户端（社区实测缺 index.cjs 会导致整条链路静默失效）。
const deviceTokenHelperScript = `'use strict';
const fs = require('node:fs');
const path = require('node:path');
const [, , moduleDir, channelId, productName, productVersion] = process.argv;
const outFile = (process.env.TURING_OUT_FILE || '').trim();
const pumpPath = (process.env.TURING_PUMP_PATH || '').trim();
const timeoutMs = Math.max(2000, Number.parseInt(process.env.TURING_TIMEOUT_MS || '', 10) || 15000);
let done = false;

function finish(payload) {
  if (done) return;
  done = true;
  const line = JSON.stringify(payload);
  if (outFile) {
    try {
      const tmp = outFile + '.tmp';
      fs.writeFileSync(tmp, line, { encoding: 'utf8', mode: 0o600 });
      fs.renameSync(tmp, outFile);
    } catch {}
  }
  try { process.stdout.write(line); } catch {}
  process.exit(0);
}

const watchdog = setTimeout(() => {
  finish({ ok: false, error: 'timeout' });
}, timeoutMs);
if (typeof watchdog.unref === 'function') watchdog.unref();

function loadBinding() {
  const shim = path.join(moduleDir, 'index.cjs');
  if (fs.existsSync(shim)) return require(shim);
  const native = path.join(moduleDir, 'build', 'Release', 'turing_sdk.node');
  if (fs.existsSync(native)) return require(native);
  throw new Error('turing-sdk: index.cjs and build/Release/turing_sdk.node both missing');
}

(async () => {
  try {
    const binding = loadBinding();
    if (typeof binding.isSupported === 'function' && !binding.isSupported()) {
      finish({ ok: false, error: (typeof binding.getLoadError === 'function' && binding.getLoadError()) || 'unsupported' });
      return;
    }
    if (typeof binding.configure !== 'function' || typeof binding.fetchDeviceToken !== 'function') {
      finish({ ok: false, error: 'turing-sdk: configure/fetchDeviceToken missing' });
      return;
    }
    // 第四个参数关掉 SDK 的系统钥匙串写入，避免代理进程改动桌面端凭据。
    binding.configure(Number(channelId), productName, productVersion, false);
    let request = Promise.resolve().then(() => binding.fetchDeviceToken({
      usingCachedMessage: true,
      includesOutdatedMessage: true,
      includesDeviceInfo: true,
      timeoutMs: Math.max(1000, timeoutMs - 2000),
    }));
    // TuringShield 的异步完成回调挂在宿主 UI 循环上，libuv 不会自动推动它。
    if (pumpPath) {
      let pump = null;
      try { pump = require(pumpPath).pump; } catch {}
      if (typeof pump === 'function') {
        const timer = setInterval(() => { try { pump(); } catch {} }, 15);
        if (typeof timer.unref === 'function') timer.unref();
        request = request.finally(() => clearInterval(timer));
      }
    }
    const token = await request;
    if (typeof token !== 'string' || token.trim() === '') {
      finish({ ok: false, error: 'empty token' });
      return;
    }
    finish({ ok: true, token: token.trim() });
  } catch (error) {
    finish({ ok: false, error: String((error && (error.message || error)) || error) });
  }
})();
`
