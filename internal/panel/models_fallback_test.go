// models_fallback_test.go 面板「模型与档位」的目录探测按账号顺延（同生态同型缺陷
// TraeWorkAssistant#297：首号 401 时目录一直拉不到、其它健康号从不被尝试）。
package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

func TestPanelModelsFallsOverToNextAccount(t *testing.T) {
	up := &upstream.Client{
		HTTP: &http.Client{Transport: fakeRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer at2" {
				return &http.Response{StatusCode: 401,
					Header: http.Header{"Content-Type": []string{"application/json"}},
					Body:   io.NopCloser(strings.NewReader(`{"code":40001,"message":"unauthorized"}`))}, nil
			}
			body := `{"code":0,"data":{"models":[{"id":"glm-5.2","maxOutputTokens":32000}],"agents":[{"name":"cli","models":["glm-5.2"]}]}}`
			if strings.HasSuffix(r.URL.Path, "/v3/config") {
				body = `{"code":0,"data":{"models":[{"id":"deepseek-v4.1-flash","maxOutputTokens":128000}]}}`
			}
			return &http.Response{StatusCode: 200,
				Header: http.Header{"Content-Type": []string{"application/json"}},
				Body:   io.NopCloser(strings.NewReader(body))}, nil
		})},
		ChatBaseCN:    "https://cn.example",
		BillingBaseCN: "https://cn.example",
	}
	p := pool.New("")
	for _, a := range []*auth.Auth{
		{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
		{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
	} {
		p.Add(a)
		p.SetCredits(a.UID, 1000, 0)
	}

	pn := New(Config{Version: "test", APIKey: "k", Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/panel/api/models", nil)
	req.Header.Set("Authorization", "Bearer k")
	pn.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range resp.Models {
		if id, _ := m["id"].(string); id != "" {
			got[id] = true
		}
	}
	for _, want := range []string{"cn:deepseek-v4.1-flash", "cn:glm-5.2"} {
		if !got[want] {
			t.Errorf("缺 %s（应来自第二个账号）：%v", want, resp.Models)
		}
	}
}
