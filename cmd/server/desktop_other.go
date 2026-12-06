//go:build !windows

package main

import (
	"context"
	"io"
	"os"
)

// prepareDesktopUI 在非 Windows 上没有控制台窗口需要隐藏，日志保持原有输出。
func prepareDesktopUI() {}

func desktopLogTargets(extra io.Writer) []io.Writer {
	return []io.Writer{errTolerant{os.Stderr}, extra}
}

// startDesktop 在非 Windows 上没有内置托盘，也不默认打开浏览器。
// 需要打开时显式设置 WB2A_OPEN_BROWSER=1；WB2A_NO_BROWSER=1 仍可强制关闭。
func startDesktop(_ context.Context, _ context.CancelFunc, panelURL string, _ desktopStatsFunc, _ string) {
	openBrowserAuto(panelURL)
}
