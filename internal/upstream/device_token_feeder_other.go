//go:build !windows

package upstream

import "syscall"

func deviceTokenSysProcAttr() *syscall.SysProcAttr { return nil }
