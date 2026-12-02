package main

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// failingWriter 模拟无控制台的 windowsgui 构建里的 os.Stderr：句柄无效，写必失败。
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("The handle is invalid.") }

// issue #314：控制台写失败不能吃掉排在它后面的落盘 sink。
func TestErrTolerantKeepsLaterSinksWriting(t *testing.T) {
	var sink bytes.Buffer
	n, err := io.MultiWriter(errTolerant{failingWriter{}}, &sink).Write([]byte("hello"))
	if err != nil || n != 5 {
		t.Fatalf("write = %d, %v; want 5, nil", n, err)
	}
	if sink.String() != "hello" {
		t.Fatalf("sink got %q; want %q", sink.String(), "hello")
	}
}

// 对照组：不加 errTolerant 时 io.MultiWriter 在第一个 writer 出错处就 return，
// 后面的 sink 一个字节都收不到——这正是 #314 的成因。
func TestMultiWriterStopsAtFirstError(t *testing.T) {
	var sink bytes.Buffer
	if _, err := io.MultiWriter(failingWriter{}, &sink).Write([]byte("hello")); err == nil {
		t.Fatal("期望 io.MultiWriter 在第一个 writer 出错时中断")
	}
	if sink.Len() != 0 {
		t.Fatalf("sink 不该收到字节，实得 %q", sink.String())
	}
}
