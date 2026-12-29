package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/apikey"
	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// 下游密钥必须和主密钥走同一套路由鉴权：/v1/models 的 Bearer / x-api-key，
// 以及 /v1/messages 的 Anthropic x-api-key 都不能只认主密钥。
func TestDownstreamKeyAcceptedOnDualAndAnthropicAuth(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		return 200, `{"code":0,"data":{"models":[{"id":"glm-5.2","maxInputTokens":200000,"maxOutputTokens":32000}]}}`, false
	})
	store := apikey.New("")
	_, token, err := store.Create("downstream-test", 0, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	resetDynamicModelsCache()
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1"}),
		Upstream: up,
		APIKey:   "master-secret",
		APIKeys:  store,
	})

	for _, tc := range []struct {
		name   string
		header string
		value  string
	}{
		{name: "models bearer", header: "Authorization", value: "Bearer " + token},
		{name: "models x-api-key", header: "x-api-key", value: token},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set(tc.header, tc.value)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("下游密钥应放行，got %d body=%s", rec.Code, rec.Body)
			}
		})
	}

	t.Run("messages x-api-key", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"glm-5.2","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("x-api-key", token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusUnauthorized {
			t.Fatalf("下游密钥在 /v1/messages 不应 401: body=%s", rec.Body)
		}
	})

	t.Run("status bearer", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/status", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("下游密钥应放行 /status，got %d body=%s", rec.Code, rec.Body)
		}
	})
}
