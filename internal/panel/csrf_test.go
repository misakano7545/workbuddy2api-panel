package panel

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
)

// 跨站写闸：浏览器跨站 POST 必带 Origin/Sec-Fetch-Site，拦掉即挡住空 api_key 部署下的
// CSRF；同源 POST 与不带这些头的脚本调用照常工作。
func TestCrossSiteWriteBlocked(t *testing.T) {
	p := New(Config{Pool: pool.New("")})
	post := func(headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/panel/api/config", strings.NewReader(`{}`))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(map[string]string{"Origin": "http://evil.example"}); rec.Code != 403 {
		t.Fatalf("cross-site Origin POST: code=%d want 403", rec.Code)
	}
	if rec := post(map[string]string{"Origin": "null"}); rec.Code != 403 {
		t.Fatalf("null-origin POST: code=%d want 403", rec.Code)
	}
	if rec := post(map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != 403 {
		t.Fatalf("cross-site Sec-Fetch-Site POST: code=%d want 403", rec.Code)
	}
	if rec := post(map[string]string{"Referer": "http://evil.example/x"}); rec.Code != 403 {
		t.Fatalf("cross-site Referer POST: code=%d want 403", rec.Code)
	}
	// 无跨站证据：脚本调用照常进入（空 key 部署下能真正到达 handler，绝不是闸的 403）。
	if rec := post(nil); rec.Code == 403 {
		t.Fatalf("headerless POST blocked by gate: code=%d", rec.Code)
	}
	// 同源 POST：与 Host 一致的 Origin 照常进入。
	if rec := post(map[string]string{"Origin": "http://example.com"}); rec.Code == 403 {
		t.Fatalf("same-origin POST blocked by gate: code=%d", rec.Code)
	}
	// 反代把 Host 改写成 127.0.0.1:7863 时，浏览器的同源 Origin 与 r.Host 不等；
	// Sec-Fetch-Site: same-origin 是权威信号，不能再按 Origin/Host 误拦。
	if rec := post(map[string]string{"Origin": "https://panel.example.com", "Sec-Fetch-Site": "same-origin"}); rec.Code == 403 {
		t.Fatalf("same-origin behind host-rewriting proxy blocked: code=%d", rec.Code)
	}
	// GET 不受闸影响。
	req := httptest.NewRequest("GET", "/panel/api/overview", nil)
	req.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code == 403 {
		t.Fatalf("cross-site GET blocked by gate: code=%d", rec.Code)
	}
}
