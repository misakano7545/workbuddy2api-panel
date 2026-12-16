package upstream

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// 刷新 401 保留 WWW-Authenticate 诊断头（hub e41aa0381）：响应体只有
// "Unauthorized" 时，头里的 error/error_description 是区分网关拦截与凭证失效的凭据。
func TestRefreshFailureKeepsWWWAuthenticate(t *testing.T) {
	withRefreshGrace(t, 0)
	c := testClient(func(r *http.Request) (*http.Response, error) {
		resp := jsonResp(http.StatusUnauthorized, `Unauthorized`)
		resp.Header.Set("WWW-Authenticate", `Bearer realm="corp", error="invalid_token", error_description="jwt expired"`)
		return resp, nil
	})
	err := c.RefreshToken(refreshAuth("u1", "r1", -time.Minute))
	if err == nil {
		t.Fatal("refresh 应失败")
	}
	if !strings.Contains(err.Error(), "WWW-Authenticate") || !strings.Contains(err.Error(), "jwt expired") {
		t.Fatalf("错误信息丢了诊断头: %v", err)
	}
}
