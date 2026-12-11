package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

// 归档事件必须带上实际服务本次请求的账号所在域：面板的模型可用性靠它区分 cn 与 global
// 的同名裸名模型，缺了它 cn 的成功流量会被算成 global 同名模型的「可用」证据。
func TestRequestEventCarriesAccountRealm(t *testing.T) {
	reqLog := reqlog.New(reqlog.Config{})
	h := NewHandler(Config{
		Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: newFakeUpstream(t, func(string) (int, string, bool) {
			return 200, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n", true
		}),
		RequestLog: reqLog,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	recent := reqLog.Snapshot().Recent
	if len(recent) != 1 {
		t.Fatalf("recent = %+v", recent)
	}
	if recent[0].Realm != "cn" {
		t.Fatalf("event realm = %q, want cn", recent[0].Realm)
	}
}

// 归档事件必须带对话归集键与来源：只有 key 没有 source，面板没法把「网关推测」
// 和「客户端声明」分开——前者会把同一句开场白开出的两个对话并成一笔。
func TestRequestEventCarriesConversationKey(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantKey    string
		wantSource string
	}{
		{
			name:       "客户端声明 conversation_id",
			body:       `{"model":"glm-5.2","stream":true,"conversation_id":"conv-abc","messages":[{"role":"user","content":"hi"}]}`,
			wantKey:    "conv-abc",
			wantSource: reqlog.ConversationSourceID,
		},
		{
			name:       "无会话键时用网关派生键",
			body:       `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			wantKey:    "d-",
			wantSource: reqlog.ConversationSourceDerived,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqLog := reqlog.New(reqlog.Config{})
			h := NewHandler(Config{
				Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
				Upstream: newFakeUpstream(t, func(string) (int, string, bool) {
					return 200, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n", true
				}),
				RequestLog: reqLog,
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(tc.body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}
			recent := reqLog.Snapshot().Recent
			if len(recent) != 1 {
				t.Fatalf("recent = %+v", recent)
			}
			if tc.wantKey == "d-" {
				if !strings.HasPrefix(recent[0].ConversationKey, "d-") {
					t.Fatalf("派生键 = %q, want d- 前缀", recent[0].ConversationKey)
				}
			} else if recent[0].ConversationKey != tc.wantKey {
				t.Fatalf("conversation key = %q, want %q", recent[0].ConversationKey, tc.wantKey)
			}
			if recent[0].ConversationSource != tc.wantSource {
				t.Fatalf("conversation source = %q, want %q", recent[0].ConversationSource, tc.wantSource)
			}
		})
	}
}
