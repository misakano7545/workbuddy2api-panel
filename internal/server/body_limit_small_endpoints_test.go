package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// 小端点的请求体限额要像全局 readBody 一样：多读 1 字节判超限并回 413 payload_too_large，
// 而不是 LimitReader 静默截断后由 json 解析报 400。
func TestSmallEndpointOverLimitIs413(t *testing.T) {
	h := NewHandler(Config{
		Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream:   newFakeUpstream(t, func(string) (int, string, bool) { return 200, "{}", true }),
		TTSEnabled: true,
	})
	cases := []struct {
		path string
		lim  int
	}{
		{"/v1/search", 1 << 20},
		{"/v1/fetch", 1 << 20},
		{"/v1/audio/speech", 1 << 20},
		{"/v1/videos/generations", 4 << 20},
		{"/mcp", 12 << 20},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			body := `{"x":"` + strings.Repeat("a", c.lim) + `"}`
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", c.path, strings.NewReader(body)))
			if rec.Code != 413 || !strings.Contains(rec.Body.String(), "payload_too_large") {
				t.Fatalf("code=%d body=%s, want 413 payload_too_large", rec.Code, rec.Body.String())
			}
		})
	}
}
