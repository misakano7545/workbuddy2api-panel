// models_auth_test.go GET /v1/models 的鉴权矩阵回归。
//
// 契约：同一个 API Key，无论走 Anthropic 官方 SDK 的 x-api-key，还是 OpenAI 系
// 客户端的 Authorization: Bearer，都必须能列出模型。
//
// 背景（实案）：Hermes 的 Anthropic 适配器启动时会拉 GET /v1/models 做模型发现，
// 走 x-api-key；而该端点此前只挂 withAuth（只认 Bearer），于是每次启动都报
// "could not reach this custom endpoint's model listing"，模型名只能「未经校验
// 接受」。同一把钥匙能开 /v1/messages 的门却开不了 /v1/models 的门，是路由挂载
// 的对称性缺失——withAnthropicAuth 只应用在了两条 messages 路由上。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
)

// modelsAuthHandler 构造只用于鉴权判定的最小 Handler。
//
// 必须给假上游：modelList 在缓存失效时会起后台 goroutine 打上游拉目录，
// 真去连 codebuddy.cn 既慢又 flaky，而上游为 nil 会直接空指针崩掉整个包。
func modelsAuthHandler(t *testing.T, apiKey string) *Handler {
	t.Helper()
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		return 200, `{"code":0,"data":{"models":[{"id":"glm-5.2","maxInputTokens":200000,"maxOutputTokens":32000}]}}`, false
	})
	return NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1"}),
		Upstream: up,
		APIKey:   apiKey,
	})
}

func TestModelsAcceptsAnthropicXAPIKey(t *testing.T) {
	resetDynamicModelsCache()
	h := modelsAuthHandler(t, "secret")

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", "secret")
	req.Header.Set("anthropic-version", "2023-06-01")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("x-api-key 携带方式应放行，got %d body=%s", rec.Code, rec.Body)
	}
}

func TestModelsAcceptsBearer(t *testing.T) {
	resetDynamicModelsCache()
	h := modelsAuthHandler(t, "secret")

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("Bearer 携带方式应放行，got %d body=%s", rec.Code, rec.Body)
	}
}

// TestModelsRejectsWrongKey 两种携带方式下的错误密钥都必须 401。
func TestModelsRejectsWrongKey(t *testing.T) {
	h := modelsAuthHandler(t, "secret")

	for _, tc := range []struct {
		name   string
		authz  string
		header map[string]string
	}{
		{name: "x-api-key wrong", header: map[string]string{"x-api-key": "nope", "anthropic-version": "2023-06-01"}},
		{name: "bearer wrong", authz: "Bearer nope"},
		{name: "no credentials"},
		{name: "wrong scheme", authz: "Basic secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			if tc.authz != "" {
				req.Header.Set("Authorization", tc.authz)
			}
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("应 401，got %d body=%s", rec.Code, rec.Body)
			}
		})
	}
}

// TestModelsErrorShapePerProtocol 401 的错误体形状必须跟请求方协议走：
// Anthropic 侧要 type=error/authentication_error，OpenAI 侧要 error.code=invalid_api_key。
// 形状错了客户端会解析失败，把「密钥不对」误报成「网关坏了」。
func TestModelsErrorShapePerProtocol(t *testing.T) {
	h := modelsAuthHandler(t, "secret")

	t.Run("anthropic shape", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("x-api-key", "nope")
		req.Header.Set("anthropic-version", "2023-06-01")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		var body struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("响应体不是 JSON: %v body=%s", err, rec.Body)
		}
		if body.Type != "error" || body.Error.Type != "authentication_error" {
			t.Fatalf("Anthropic 侧错误形状不对: %s", rec.Body)
		}
	})

	t.Run("openai shape", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer nope")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		var body struct {
			Error struct {
				Type string `json:"type"`
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("响应体不是 JSON: %v body=%s", err, rec.Body)
		}
		if body.Error.Code != "invalid_api_key" {
			t.Fatalf("OpenAI 侧错误形状不对: %s", rec.Body)
		}
	})
}

// localCORSOriginList 本地来源的全部合法形态（file:// / app:// / null 与三个主机名）。
var localCORSOriginList = []string{
	"null",
	"file://",
	"file:///C:/app/index.html",
	"app://hermes",
	"http://127.0.0.1:3000",
	"http://localhost:60788",
	"https://localhost",
	"http://[::1]:5173",
}

// TestCORSLocalOriginGetsHeaders 本地来源的 Origin 拿到 ACAO 与完整的 Allow-Headers。
func TestCORSLocalOriginGetsHeaders(t *testing.T) {
	h := modelsAuthHandler(t, "secret")
	for _, origin := range localCORSOriginList {
		t.Run(origin, func(t *testing.T) {
			resetDynamicModelsCache()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("Authorization", "Bearer secret")
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Fatalf("ACAO=%q want %q", got, origin)
			}
			allow := rec.Header().Get("Access-Control-Allow-Headers")
			if !strings.Contains(allow, "X-Api-Key") || !strings.Contains(allow, "Anthropic-Version") {
				t.Fatalf("Allow-Headers 缺 x-api-key/anthropic-version：%q", allow)
			}
			if got := rec.Header().Get("Vary"); got != "Origin" {
				t.Fatalf("Vary=%q want Origin", got)
			}
		})
	}
}

// TestCORSNullOriginRequiresAuthOrigin null / file:// / app:// 是浏览器唯一无法区分的
// 来源：本机文件页与别人的沙箱 iframe 都发 "null"。网关没配 API Key（默认配置就是空）时
// 回 CORS 头等于把不鉴权的网关交给任意网页，所以这三种只在启用鉴权后放行；三个
// localhost 主机名不受影响（它们必须真在本机才能被浏览器认）。
func TestCORSNullOriginRequiresAuthOrigin(t *testing.T) {
	h := modelsAuthHandler(t, "") // 空 key = 不鉴权
	for _, origin := range []string{"null", "file://", "file:///C:/app/index.html", "app://hermes"} {
		t.Run("noauth/"+origin, func(t *testing.T) {
			resetDynamicModelsCache()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("未鉴权时 %s 不该拿到 ACAO，got %q", origin, got)
			}
		})
	}
	for _, origin := range []string{"http://127.0.0.1:3000", "http://localhost:60788", "http://[::1]:5173"} {
		t.Run("noauth/ok/"+origin, func(t *testing.T) {
			resetDynamicModelsCache()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Fatalf("未鉴权时本机 http 来源仍应放行：ACAO=%q want %q", got, origin)
			}
		})
	}
}

// TestCORSPreflightLocalOriginNoAuth 预检不带凭据：本地来源 OPTIONS 必须 204。
func TestCORSPreflightLocalOriginNoAuth(t *testing.T) {
	h := modelsAuthHandler(t, "secret")
	req := httptest.NewRequest(http.MethodOptions, "/v1/messages", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("预检应 204，got %d body=%s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:5173" {
		t.Fatalf("ACAO=%q", got)
	}
}

// TestCORSForeignOriginGetsNoHeaders 远端来源：既没有 CORS 头，预检也不放行。
func TestCORSForeignOriginGetsNoHeaders(t *testing.T) {
	h := modelsAuthHandler(t, "secret")
	for _, origin := range []string{"https://evil.example", "http://192.168.1.10:8080", "null-but-not"} {
		t.Run(origin, func(t *testing.T) {
			resetDynamicModelsCache()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("Authorization", "Bearer secret")
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("%s 不该拿到 ACAO，got %q", origin, got)
			}

			opt := httptest.NewRequest(http.MethodOptions, "/v1/messages", nil)
			opt.Header.Set("Origin", origin)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, opt)
			if rec.Code == http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("%s 的预检不该放行：code=%d ACAO=%q", origin, rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
			}
		})
	}
}

// TestCORSPanelExcluded 面板管理面不回 CORS（同机网页不能借管理密钥读面板数据）。
func TestCORSPanelExcluded(t *testing.T) {
	h := modelsAuthHandler(t, "secret")
	req := httptest.NewRequest(http.MethodOptions, "/panel/api/models", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("/panel/ 不该回 ACAO")
	}
}

// TestCORSNoOriginUnaffected 非浏览器客户端（无 Origin）不加头、也不改状态码。
func TestCORSNoOriginUnaffected(t *testing.T) {
	resetDynamicModelsCache()
	h := modelsAuthHandler(t, "secret")
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("无 Origin 不该有 ACAO，got %q", got)
	}
}

// anthropicModelsBody Anthropic ListModelsResponse 的解析目标。
type anthropicModelsBody struct {
	Object  string  `json:"object"`
	HasMore *bool   `json:"has_more"`
	FirstID *string `json:"first_id"`
	LastID  *string `json:"last_id"`
	Data    []struct {
		Type        string `json:"type"`
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		CreatedAt   string `json:"created_at"`
	} `json:"data"`
}

// TestModelsAnthropicShape Anthropic 客户端按 anthropic-version / ?beta 拿 Anthropic
// 形状；其余请求仍是原来的 object:list（老客户端零变化）。
func TestModelsAnthropicShape(t *testing.T) {
	h := modelsAuthHandler(t, "secret")

	cases := []struct {
		name   string
		target string
		apiKey bool // true = x-api-key + anthropic-version
	}{
		{name: "anthropic header", target: "/v1/models", apiKey: true},
		{name: "beta query", target: "/v1/models?beta"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetDynamicModelsCache()
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			if tc.apiKey {
				req.Header.Set("x-api-key", "secret")
				req.Header.Set("anthropic-version", "2023-06-01")
			} else {
				req.Header.Set("Authorization", "Bearer secret")
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}

			var body anthropicModelsBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("响应体不是 JSON: %v body=%s", err, rec.Body)
			}
			if body.Object != "" {
				t.Fatalf("Anthropic 形状不该带 object:list：%s", rec.Body)
			}
			if body.HasMore == nil || *body.HasMore {
				t.Fatalf("has_more 应为 false：%s", rec.Body)
			}
			if len(body.Data) == 0 {
				t.Fatalf("目录非空时 data 不该为空：%s", rec.Body)
			}
			m := body.Data[0]
			if m.Type != "model" || m.ID != "cn:glm-5.2" || m.DisplayName == "" || m.CreatedAt != anthropicModelCreatedAt {
				t.Fatalf("条目形状不对：%+v", m)
			}
			if body.FirstID == nil || *body.FirstID != "cn:glm-5.2" || body.LastID == nil || *body.LastID != "cn:glm-5.2" {
				t.Fatalf("first_id/last_id 不对：%s", rec.Body)
			}
		})
	}

	t.Run("openai default", func(t *testing.T) {
		resetDynamicModelsCache()
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		var body anthropicModelsBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("响应体不是 JSON: %v body=%s", err, rec.Body)
		}
		if body.Object != "list" || body.HasMore != nil {
			t.Fatalf("不带 anthropic-version 应保持 OpenAI 形状：%s", rec.Body)
		}
	})
}

// TestAnthropicModelListShape 纯函数：条目字段与首尾 id；空目录时 first/last 为 null。
func TestAnthropicModelListShape(t *testing.T) {
	got := anthropicModelList([]map[string]any{
		{"id": "cn:glm-5.2", "name": "GLM 5.2"},
		{"id": "global:kimi-k3-1"}, // 没有 name → display_name 回落 id
	}, nil)
	data, ok := got["data"].([]map[string]any)
	if !ok || len(data) != 2 {
		t.Fatalf("data=%v", got["data"])
	}
	if data[0]["type"] != "model" || data[0]["id"] != "cn:glm-5.2" ||
		data[0]["display_name"] != "GLM 5.2" || data[0]["created_at"] != anthropicModelCreatedAt {
		t.Fatalf("第一条不对：%v", data[0])
	}
	if data[1]["display_name"] != "global:kimi-k3-1" {
		t.Fatalf("display_name 应回落 id：%v", data[1])
	}
	if got["has_more"] != false || got["first_id"] != "cn:glm-5.2" || got["last_id"] != "global:kimi-k3-1" {
		t.Fatalf("has_more/first_id/last_id 不对：%v", got)
	}

	empty := anthropicModelList(nil, nil)
	if d, ok := empty["data"].([]map[string]any); !ok || len(d) != 0 {
		t.Fatalf("空目录 data 应是空数组：%v", empty["data"])
	}
	if empty["first_id"] != nil || empty["last_id"] != nil || empty["has_more"] != false {
		t.Fatalf("空目录 first/last 应为 null：%v", empty)
	}
}

// TestAnthropicModelListAliases 别名只从 config models.aliases 来：裸名出裸名（两域
// 同目标只出一条）、仅 global 的带前缀出、通配键跳过。
func TestAnthropicModelListAliases(t *testing.T) {
	aliases := livecfg.NormalizeModelAliases([]string{
		"My-Fable=glm-5.2",            // 裸名 → cn:my-fable + global:my-fable，同目标
		"global:gpt-x=global:glm-5.2", // 只在 global 域配
		"claude-*=glm-5.3",            // 通配键是模式，不是模型 id
	})
	got := anthropicModelList(nil, aliases)
	data, ok := got["data"].([]map[string]any)
	if !ok {
		t.Fatalf("data=%v", got["data"])
	}
	var ids []string
	for _, m := range data {
		ids = append(ids, m["id"].(string))
	}
	want := []string{"my-fable", "global:gpt-x"}
	if len(ids) != len(want) {
		t.Fatalf("别名列表=%v want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("别名列表=%v want %v", ids, want)
		}
	}
}
