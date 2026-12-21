package server

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"testing"
)

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// 超限 multipart 必须在读侧就被钳住（不能把整份 body 先落 /tmp 再拒）。
func TestWatermarkMultipartBodyCappedBeforeSpool(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("image", "big.bin")
	_, _ = fw.Write(bytes.Repeat([]byte("x"), watermarkMaxBytes+128<<10))
	_ = mw.Close()
	total := buf.Len()

	cr := &countReader{r: bytes.NewReader(buf.Bytes())}
	r := httptest.NewRequest("POST", "/v1/watermark/strip", nil)
	r.Body = io.NopCloser(cr)
	r.ContentLength = int64(total)
	r.Header.Set("Content-Type", mw.FormDataContentType())

	_, err := parseWatermarkRequest(r)
	var tooBig *watermarkTooLargeError
	if !errors.As(err, &tooBig) {
		t.Fatalf("err=%T %v want watermarkTooLargeError", err, err)
	}
	if cr.n >= int64(total) {
		t.Fatalf("read %d of %d bytes: whole over-limit body consumed before reject", cr.n, total)
	}
	if cr.n > watermarkMaxBytes+128<<10 {
		t.Fatalf("read %d bytes, want bounded by limit+slack", cr.n)
	}
}
