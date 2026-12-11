package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// bareRealmChoice 的判定表（issue #320）：域目录是硬前提——目录未知或明确没有
// 该模型的域不参与选择，宁可退回 cn 也不把裸名打到接不住它的域上（上游回请求级
// 4xx、换号也没用）。
func TestBareRealmChoice(t *testing.T) {
	cn := []string{"deepseek-v4.1-flash", "hunyuan-image-alpha"}
	gl := []string{"deepseek-v4.1-flash", "gpt-5.4"}
	cases := []struct {
		name           string
		pref, bare     string
		cnIDs, glNames []string
		capCN, capGL   int
		want           string
	}{
		// 默认档：任何输入都回 cn（现状零变化）。
		{"default-unset", "", "deepseek-v4.1-flash", cn, gl, 3, 5, "cn"},
		{"default-cn", "cn", "deepseek-v4.1-flash", cn, gl, 0, 5, "cn"},
		{"default-junk", "loadbalance", "deepseek-v4.1-flash", cn, gl, 0, 5, "cn"},
		// global 档：global 有号有模型才走；cn 兜底永远成立。
		{"global-yes", "global", "deepseek-v4.1-flash", cn, gl, 3, 5, "global"},
		{"global-no-capacity", "global", "deepseek-v4.1-flash", cn, gl, 3, 0, "cn"},
		{"global-lacks-model", "global", "hunyuan-image-alpha", cn, gl, 3, 5, "cn"},
		{"global-catalog-unknown", "global", "deepseek-v4.1-flash", cn, nil, 3, 5, "cn"},
		{"global-no-accounts", "global", "deepseek-v4.1-flash", cn, gl, 3, 0, "cn"},
		// 生产形态：global 档不查 CN 目录，cnIDs 恒为 nil。cn 号还在不能让 global 档失效
		// （#320 真号实测：cn 有 27 号时裸名恒落 cn）。
		{"global-cn-catalog-unknown", "global", "deepseek-v4.1-flash", nil, gl, 3, 5, "global"},
		{"global-cn-catalog-unknown-no-cap", "global", "deepseek-v4.1-flash", nil, gl, 0, 5, "global"},
		// auto 档：两域目录都已知才比较；平手回 cn。
		{"auto-global-more", "auto", "deepseek-v4.1-flash", cn, gl, 3, 5, "global"},
		{"auto-cn-more", "auto", "deepseek-v4.1-flash", cn, gl, 5, 3, "cn"},
		{"auto-tie", "auto", "deepseek-v4.1-flash", cn, gl, 4, 4, "cn"},
		{"auto-lacks-both", "auto", "kling-video-v3", cn, gl, 3, 5, "cn"},
		{"auto-cn-unknown", "auto", "deepseek-v4.1-flash", nil, gl, 3, 5, "cn"},
		{"auto-gl-unknown", "auto", "deepseek-v4.1-flash", cn, nil, 3, 5, "cn"},
	}
	for _, tc := range cases {
		if got := bareRealmChoice(tc.pref, tc.bare, tc.cnIDs, tc.glNames, tc.capCN, tc.capGL); got != tc.want {
			t.Errorf("%s: bareRealmChoice(%q,%q) = %q, want %q", tc.name, tc.pref, tc.bare, got, tc.want)
		}
	}
}

// TestForwardPrefixChatRoutesToBypass 前缀反代（config.forward）：model 带 "trae:"
// 的 /v1/chat/completions 整请求交给旁路服务，出站 model 重写为裸名、带上该服务的
// key。handler 没装配 Pool——请求一旦落到选号就会 nil panic，所以这条用例本身
// 就是「没进选号/冷却/记账管线」的证据。
func TestForwardPrefixChatRoutesToBypass(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"fw-1","object":"chat.completion","model":"glm-5.2","choices":[]}`))
	}))
	defer srv.Close()

	h := NewHandler(Config{Forwards: map[string]*ForwardTarget{
		"trae": {BaseURL: srv.URL, APIKey: "sk-bypass"},
	}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"trae:glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("旁路服务收到 %q，want /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer sk-bypass" {
		t.Errorf("旁路服务收到 Authorization=%q，want Bearer sk-bypass", gotAuth)
	}
	var out map[string]any
	if err := json.Unmarshal(gotBody, &out); err != nil {
		t.Fatalf("出站 body 解析失败: %v (%s)", err, gotBody)
	}
	if got := out["model"]; got != "glm-5.2" {
		t.Errorf("出站 model = %v, want glm-5.2（前缀只属于网关）", got)
	}
	if !strings.Contains(rec.Body.String(), `"model":"glm-5.2"`) {
		t.Errorf("响应未原样透传: %s", rec.Body)
	}
}

// TestForwardModelsMergeAndHidden /v1/models 以 "<prefix>:" 并入旁路模型；models.hidden
// 写 "fwd:glm-5.2" 时列表不列、点名调用也拒（与池内模型同一判据）。
func TestForwardModelsMergeAndHidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("旁路服务收到 %q，want /v1/models", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"glm-5.2"},{"id":"kimi-k2"}]}`))
	}))
	defer srv.Close()

	ids := func(h *Handler) map[string]bool {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
		}
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatalf("列表解析失败: %v (%s)", err, rec.Body)
		}
		out := map[string]bool{}
		for _, m := range list.Data {
			out[m.ID] = true
		}
		return out
	}

	// 池内目录可能已被同包其它用例预热（dynamicModelsCache 是进程级 TTL 缓存），
	// modelList 命中缓存时会走 h.cfg.Upstream.HTTP，所以这里给一个不联网的 client。
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}

	plain := NewHandler(Config{
		Pool:     testPoolWith(),
		Upstream: up,
		Forwards: map[string]*ForwardTarget{"fwd": {BaseURL: srv.URL}},
	})
	if got := ids(plain); !got["fwd:glm-5.2"] || !got["fwd:kimi-k2"] {
		t.Errorf("旁路模型未并入列表: %v", got)
	}

	hidden := NewHandler(Config{
		Pool:     testPoolWith(),
		Upstream: up,
		Forwards: map[string]*ForwardTarget{"fwd": {BaseURL: srv.URL}},
		Live: livecfg.New(livecfg.Snapshot{
			HiddenModels: livecfg.NormalizeHiddenModels([]string{"fwd:glm-5.2"}),
		}),
	})
	if got := ids(hidden); got["fwd:glm-5.2"] {
		t.Errorf("隐藏的旁路模型仍出现在列表: %v", got)
	}
	rec := httptest.NewRecorder()
	hidden.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"fwd:glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("点名调用隐藏的旁路模型 status=%d body=%s, want 400", rec.Code, rec.Body)
	}
}
