package main

import "io"

// errTolerant 吞掉底层写错误并按全量返回。
//
// 为什么需要：Windows 发布包用 -H=windowsgui 构建（.github/workflows/binaries.yml），
// 进程没有控制台，os.Stderr / os.Stdout 是无效句柄、每次 Write 都返回
// "The handle is invalid."。io.MultiWriter 遇到第一个错误就 return，排在控制台
// **后面**的落盘 writer 一个字节都拿不到——issue #314：托盘版面板「运行日志」停在
// 旧进程最后一行，连 %APPDATA%\workbuddy2api\wb2api-*.log 都没生成（那正是链尾）。
type errTolerant struct{ w io.Writer }

func (e errTolerant) Write(p []byte) (int, error) {
	_, _ = e.w.Write(p)
	return len(p), nil
}
