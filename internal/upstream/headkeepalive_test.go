package upstream

import (
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// delayedReader 第一次 Read 前先睡 delay（上游 200 已回、首帧迟到）。
type delayedReader struct {
	r     io.Reader
	delay time.Duration
	slept bool
}

func (d *delayedReader) Read(p []byte) (int, error) {
	if !d.slept {
		d.slept = true
		time.Sleep(d.delay)
	}
	return d.r.Read(p)
}

const hbStream = `data: {"id":"c","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n" +
	`data: {"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
	"data: [DONE]\n\n"

// TestHeadKeepaliveTicksUntilFirstFrame 首帧迟到：等待期间按间隔补注释帧，首帧之后一条都不再补。
func TestHeadKeepaliveTicksUntilFirstFrame(t *testing.T) {
	rec := httptest.NewRecorder()
	r := &delayedReader{r: strings.NewReader(hbStream), delay: 60 * time.Millisecond}
	if err := StreamHint(rec, r, nil, WithHeadKeepalive(10*time.Millisecond)); err != nil {
		t.Fatalf("StreamHint: %v", err)
	}
	body := rec.Body.String()
	first := strings.Index(body, "data: ")
	if first < 0 || strings.Count(body[:first], ": keepalive\n\n") < 2 {
		t.Fatalf("首帧迟到期间心跳不足:\n%s", body)
	}
	if strings.Contains(body[first:], ": keepalive") {
		t.Fatalf("首帧之后还在心跳:\n%s", body)
	}
	if ct := rec.Result().Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("心跳提交的 Content-Type=%q", ct)
	}
}

// TestHeadKeepaliveQuietWhenFast 首帧及时到达：一条注释都不写（正常流零改动）。
func TestHeadKeepaliveQuietWhenFast(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(hbStream), nil, WithHeadKeepalive(time.Second)); err != nil {
		t.Fatalf("StreamHint: %v", err)
	}
	if strings.Contains(rec.Body.String(), ": keepalive") {
		t.Fatalf("首帧及时到达却写了心跳:\n%s", rec.Body)
	}
}

// TestHeadKeepaliveStillVetoesErrorFirstFrame 心跳不关闭首帧否决窗口：首帧是 error 帧时仍返回
// HeadVetoError（handler 照常换号），error 帧本身不写给客户端。
func TestHeadKeepaliveStillVetoesErrorFirstFrame(t *testing.T) {
	rec := httptest.NewRecorder()
	r := &delayedReader{r: strings.NewReader(`data: {"error":{"message":"busy","code":"x"}}` + "\n\n"), delay: 40 * time.Millisecond}
	err := StreamHint(rec, r, nil, WithHeadKeepalive(10*time.Millisecond))
	var hv *HeadVetoError
	if !errors.As(err, &hv) {
		t.Fatalf("err=%v want HeadVetoError", err)
	}
	if strings.Contains(rec.Body.String(), `"error"`) {
		t.Fatalf("被否决的 error 帧写给了客户端:\n%s", rec.Body)
	}
}

// TestPseudoKeepaliveComments 伪流式聚合期间的保活：按间隔写注释帧、stop 之后一条都不再写；
// every<=0 时与不挂完全一致（零写入，也不提前提交响应头）。
func TestPseudoKeepaliveComments(t *testing.T) {
	rec := httptest.NewRecorder()
	stop := PseudoKeepalive(rec, 5*time.Millisecond)
	time.Sleep(40 * time.Millisecond)
	stop()
	n := strings.Count(rec.Body.String(), ": keepalive")
	if n == 0 {
		t.Fatal("聚合期间没有写注释帧")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type=%q", ct)
	}
	time.Sleep(20 * time.Millisecond)
	if m := strings.Count(rec.Body.String(), ": keepalive"); m != n {
		t.Fatalf("stop 之后还在写注释帧：%d → %d", n, m)
	}

	quiet := httptest.NewRecorder()
	PseudoKeepalive(quiet, 0)()
	time.Sleep(20 * time.Millisecond)
	if quiet.Body.Len() != 0 {
		t.Fatalf("every<=0 应零写入，实际 %q", quiet.Body.String())
	}
	if ct := quiet.Header().Get("Content-Type"); ct != "" {
		t.Fatalf("every<=0 不应提前设置 SSE 头，实际 %q", ct)
	}
}
