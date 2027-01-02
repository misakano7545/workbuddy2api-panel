package main

import (
	"os"
	"strings"
	"testing"
)

// Explorer 重启会清空通知区域，托盘图标必须自己补回来（issue #501）：注册
// TaskbarCreated 广播，在 trayWndProc 收到时复用已有的 hIcon / nid 再 NIM_ADD 一次。
// 用结构断言而不是起进程：desktop_windows.go 带 windows 构建标签，CI 在 ubuntu 上
// 跑 go test ./...，真验要一台 Windows 和一次 Explorer 重启。
func TestTrayReaddsIconOnTaskbarCreated(t *testing.T) {
	src, err := os.ReadFile("desktop_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	all := string(src)
	if !strings.Contains(all, `NewProc("RegisterWindowMessageW")`) || !strings.Contains(all, `"TaskbarCreated"`) {
		t.Fatal("没有注册 TaskbarCreated 广播：Explorer 重启后图标被清掉，进程收不到任何消息")
	}

	proc := all[strings.Index(all, "func trayWndProc("):]
	proc = proc[:strings.Index(proc, "\nfunc ")]
	if !strings.Contains(proc, "taskbarCreatedMsg") {
		t.Fatal("trayWndProc 没处理 TaskbarCreated：消息到了也不会补回图标")
	}

	if n := strings.Count(all, "procShellNotifyIconW.Call(nimAdd"); n < 2 {
		t.Fatalf("NIM_ADD 调用 %d 处，want >=2（启动一处，Explorer 重启补回一处）", n)
	}
	if n := strings.Count(all, "procDestroyIcon.Call"); n != 2 {
		t.Fatalf("DestroyIcon 调用 %d 处，want 2（加图标失败与退出清理）：补回图标要复用 hIcon，不能重建也不能释放", n)
	}
}
