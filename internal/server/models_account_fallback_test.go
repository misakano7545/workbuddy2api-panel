// models_account_fallback_test.go 模型目录探测按账号顺延（不再只试 uids[0]）。
//
// 生态同型缺陷（TraeWorkAssistant#297）：池内首号 401 时目录拉取永远失败，
// 其它健康号从不被尝试；且失败与 chat 熔断无关（不得 NoteError）。
package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

func TestV1ModelsFallsOverToNextAccount(t *testing.T) {
	resetDynamicModelsCache()

	const (
		v3Body   = `{"code":0,"data":{"models":[{"id":"deepseek-v4.1-flash","maxOutputTokens":128000}],"agents":[{"name":"cli","models":["deepseek-v4.1-flash"]}]}}`
		bareBody = `{"code":0,"data":{"models":[{"id":"glm-5.2","maxOutputTokens":32000}],"agents":[{"name":"cli","models":["glm-5.2"]}]}}`
	)
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			// 只有第二个账号的 token 可用；首号（u1/at1，UID 排序在前）恒 401。
			if r.Header.Get("Authorization") != "Bearer at2" {
				return &http.Response{StatusCode: 401,
					Header: http.Header{"Content-Type": []string{"application/json"}},
					Body:   io.NopCloser(strings.NewReader(`{"code":40001,"message":"unauthorized"}`))}, nil
			}
			body := bareBody
			if strings.HasSuffix(r.URL.Path, "/v3/config") {
				body = v3Body
			}
			return &http.Response{StatusCode: 200,
				Header: http.Header{"Content-Type": []string{"application/json"}},
				Body:   io.NopCloser(strings.NewReader(body))}, nil
		})},
		ChatBaseCN:    "https://cn.example",
		BillingBaseCN: "https://cn.example",
	}
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999},
	)
	p.SetBreaker(1, 3600e9, 3600e9) // 阈值 1：目录失败若误记 NoteError 会立刻熔断
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"cn:deepseek-v4.1-flash"`, `"cn:glm-5.2"`} {
		if !strings.Contains(body, want) {
			t.Errorf("目录缺 %s（应来自第二个账号）：%s", want, body)
		}
	}
	if st, _ := p.Status("u1"); st.Cooling {
		t.Errorf("目录探测失败不得熔断 chat 通道健康的账号：%+v", st)
	}
}
