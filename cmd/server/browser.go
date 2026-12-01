package main

import (
	"log"
	"os"
	"os/exec"
	"runtime"
)

// desktopStats 是托盘右键菜单顶部的只读统计行，由主程序按当前数据实时生成。
type desktopStats struct {
	CreditsLine string
	TodayLine   string
}

type desktopStatsFunc func() desktopStats

// openBrowserAuto 启动时自动打开控制台：受开关约束。Windows 桌面包默认开；非 Windows
// 默认不开，避免无头服务器每次启动 exec xdg-open。WB2A_NO_BROWSER=1 一律关闭，
// 非 Windows 需显式 WB2A_OPEN_BROWSER=1 才打开。
func browserAutoOpenEnabled(goos string) bool {
	if os.Getenv("WB2A_NO_BROWSER") != "" {
		return false
	}
	if goos != "windows" {
		return os.Getenv("WB2A_OPEN_BROWSER") != ""
	}
	return true
}

// openBrowserAuto 是启动路径专用的自动开闸入口；托盘双击 / 「打开控制台」这类
// 用户显式点击走 openBrowser——WB2A_NO_BROWSER 只关自动打开，不该让点了没反应。
func openBrowserAuto(rawURL string) {
	if !browserAutoOpenEnabled(runtime.GOOS) {
		return
	}
	openBrowser(rawURL)
}

func openBrowser(rawURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", rawURL)
	case "darwin":
		cmd = exec.Command("open", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("WARN: 自动打开控制台失败，请手动访问 %s: %v", rawURL, err)
		return
	}
	go func() { _ = cmd.Wait() }()
}
