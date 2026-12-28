//go:build windows

package upstream

import "syscall"

// deviceTokenSysProcAttr CREATE_NO_WINDOW：供给器子进程不弹控制台窗口。
func deviceTokenSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: 0x0800_0000}
}
