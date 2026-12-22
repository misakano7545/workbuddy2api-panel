package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestNormalizePanelPath panel.path 归一化：空 = 缺省；档位只允许 [A-Za-z0-9_-] 片段，
// 首段不能撞既有顶层路由——写错要在保存配置时就报错，不能静默回落。
func TestNormalizePanelPath(t *testing.T) {
	ok := []struct{ in, want string }{
		{"", "/panel"},
		{"/panel", "/panel"},
		{"/panel/", "/panel"},
		{"  /secret-x  ", "/secret-x"},
		{"/a/b_2", "/a/b_2"},
	}
	for _, c := range ok {
		got, err := NormalizePanelPath(c.in)
		if err != nil || got != c.want {
			t.Errorf("NormalizePanelPath(%q)=%q,%v want %q", c.in, got, err, c.want)
		}
	}
	bad := []string{"/", "secret", "/v1", "/V1/panel", "/admin", "/healthz", "/a b", "/a//b", "/a/b:c", "/a/."}
	for _, in := range bad {
		if got, err := NormalizePanelPath(in); err == nil {
			t.Errorf("NormalizePanelPath(%q)=%q 应报错", in, got)
		}
	}
}

// TestPanelAtCustomPath 自定义路径：面板只认配置的前缀，内部看到的仍是 /panel/*；
// 旧 /panel/ 与根路径都 404（隐藏入口，根路径不再做跳转）。
func TestPanelAtCustomPath(t *testing.T) {
	var seen []string
	panel := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("panel-index"))
	})
	h := NewHandler(Config{
		Pool:      testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream:  upstream.New(),
		Panel:     panel,
		PanelPath: "/secret-x/",
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/secret-x/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "panel-index" {
		t.Fatalf("GET /secret-x/ code=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/secret-x/api/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /secret-x/api/overview code=%d", rec.Code)
	}
	if len(seen) != 2 || seen[0] != "/panel/" || seen[1] != "/panel/api/overview" {
		t.Fatalf("面板内部看到的路径=%q want [/panel/ /panel/api/overview]", seen)
	}
	for _, p := range []string{"/panel/", "/"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s code=%d want 404", p, rec.Code)
		}
	}
}

// TestPanelPathInvalidFallsBack 非法 panel.path（配置层已拦）在裸用/测试路径回落
// /panel，不挂到奇怪前缀上。
func TestPanelPathInvalidFallsBack(t *testing.T) {
	h := NewHandler(Config{
		Pool:      testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream:  upstream.New(),
		Panel:     http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }),
		PanelPath: "/v1",
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("非法 path 回落缺省失败：GET /panel/ code=%d", rec.Code)
	}
}

// TestRootIs404 没挂面板时根路径 404。
func TestRootIs404(t *testing.T) {
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: upstream.New(),
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET / code=%d want 404", rec.Code)
	}
}

// TestCustomPanelPathNoCORS 自定义路径等同管理面：不回 CORS 头，且不受 IP 黑名单拦。
func TestCustomPanelPathNoCORS(t *testing.T) {
	h := NewHandler(Config{
		Pool:      testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream:  upstream.New(),
		Panel:     http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }),
		PanelPath: "/secret-x",
	})
	req := httptest.NewRequest("GET", "/secret-x/api/overview", nil)
	req.Header.Set("Origin", "http://127.0.0.1:3000")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("面板路径不该回 ACAO，实际=%q", got)
	}
}
