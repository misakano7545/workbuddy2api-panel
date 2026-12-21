package upstream

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStreamInterruptedEmitsErrorFrame 上游既没给 finish_reason 也没发 data: [DONE]
// 就 EOF（连接说一半断了）时补一条 error 帧：客户端据此走请求失败的重试/退避。
// 此前补的是 finish_reason=length —— 那是「模型撞了输出上限」的语义，Agent 客户端
// （Codex/DSH 等）收到就当这一轮正常结束、不再重试（issue #418）。
func TestStreamInterruptedEmitsErrorFrame(t *testing.T) {
	raw := ": keepalive\n\n" +
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"半句"}}]}` + "\n\n"
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil); err != nil {
		t.Fatalf("StreamHint: %v", err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, StreamInterruptedPayload) {
		t.Fatalf("断流未补 error 帧，body=%s", body)
	}
	// 恰好一个 error 帧：[DONE] 之后不得再出现第二个。
	if n := strings.Count(body, `"code":"upstream_stream_interrupted"`); n != 1 {
		t.Fatalf("断流 error 帧应恰好一帧，got %d", n)
	}
	// 断流不得再伪装成长度截断。
	if strings.Contains(body, `"finish_reason":"`+TruncationFinishReason+`"`) {
		t.Fatalf("断流不该补 finish_reason=length，body=%s", body)
	}
}

// TestStreamInterruptedPayloadNotUpstreamError 网关补的断流帧不是上游错误：不得被
// 归类成上游错误码（否则会触发账号处罚或误报成额度/限流）。
func TestStreamInterruptedPayloadNotUpstreamError(t *testing.T) {
	if k := FrameKind(StreamInterruptedPayload); k != ErrNone {
		t.Fatalf("FrameKind(StreamInterruptedPayload)=%v want ErrNone", k)
	}
}

// TestStreamNormalDoneNoExtraTerminal 上游正常收尾（给了 [DONE]、且带 finish_reason）
// 时不得多补终态：两个 finish_reason 会让客户端把后一个当真正的收尾，也不该多补 error 帧。
func TestStreamNormalDoneNoExtraTerminal(t *testing.T) {
	raw := `data: {"id":"c1","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n" +
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil); err != nil {
		t.Fatalf("StreamHint: %v", err)
	}
	body := rec.Body.String()
	if strings.Contains(body, `"finish_reason":"`+TruncationFinishReason+`"`) {
		t.Fatalf("正常收尾不该补截断终态，body=%s", body)
	}
	if strings.Contains(body, StreamInterruptedPayload) {
		t.Fatalf("正常收尾不该补 error 帧，body=%s", body)
	}
	if n := strings.Count(body, `"finish_reason":"stop"`); n != 1 {
		t.Fatalf("正常终态应恰好一帧，got %d", n)
	}
}
