package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestRootRedirectsToPanel 根路径直接跳到面板页：面板用相对路径引 app.js/theme.js，
// 必须在 /panel/ 下打开，所以 / 只做 302 重定向。
func TestRootRedirectsToPanel(t *testing.T) {
	panel := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/panel/" {
			t.Errorf("panel got path %q want /panel/", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("panel-index"))
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: upstream.New(),
		Panel:    panel,
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("GET / code=%d want %d", rec.Code, http.StatusFound)
	}
	if got := rec.Header().Get("Location"); got != "/panel/" {
		t.Errorf("Location=%q want /panel/", got)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "panel-index" {
		t.Errorf("GET /panel/ code=%d body=%q", rec.Code, rec.Body.String())
	}
}

// TestRootWithoutPanelIs404 没挂面板时根路径保持 404，不重定向到不存在的页面。
func TestRootWithoutPanelIs404(t *testing.T) {
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: upstream.New(),
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET / without panel code=%d want %d", rec.Code, http.StatusNotFound)
	}
}

// TestRootRedirectNoCORS 根路径属于管理面入口，不回 CORS 头。
func TestRootRedirectNoCORS(t *testing.T) {
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: upstream.New(),
		Panel:    http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	})
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Origin", "http://127.0.0.1:3000")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("根路径不该回 ACAO，实际=%q", got)
	}
}
