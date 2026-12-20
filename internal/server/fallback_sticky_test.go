package server

// issue #407：全池原模型 6004 → 自动降级到等价模型后，粘性在循环外按**原模型**解析
// 一次，可用集合为空 → stickyUID 空，降级模型上每轮加权随机选号（报告实测：同一会话
// 降级后 423 个请求切号 278 次）。修复后降级入口按新模型重解析，会话钉在降级模型的
// 同一账号上。
//
// 判定口径：给两个号，pool 的随机源固定取下标 0（无修复时降级模型恒选 u1）；
// 会话键选成 FNV-1a(key)%2==1（粘性分配恒选 u2）。断言降级模型（-sg）上的两次
// 请求都落在 u2 —— 无修复时第二次是 u1（随机源下标 0），必然红。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// modelAuthUpstream = modelAwareUpstream 加 Authorization 捕获：本测试的判据是
// 「降级模型上的请求用了哪个账号的 token」，只看模型不够。
type modelAuthUpstream struct {
	mu    sync.Mutex
	calls []struct{ model, authz string }
}

func (m *modelAuthUpstream) client() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			model := ""
			if obj := map[string]any{}; json.Unmarshal(raw, &obj) == nil {
				model, _ = obj["model"].(string)
			}
			m.mu.Lock()
			m.calls = append(m.calls, struct{ model, authz string }{model, r.Header.Get("Authorization")})
			m.mu.Unlock()
			// flash 恒 6004（全池限额）；-sg 恒 200。按模型回，不依赖调用序。
			if model == "deepseek-v4.1-flash" {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(rateLimit6004Body)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(okChatSSE)),
			}, nil
		})},
	}
}

func (m *modelAuthUpstream) sgAuthz() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, c := range m.calls {
		if c.model == "deepseek-v4.1-flash-sg" {
			out = append(out, c.authz)
		}
	}
	return out
}

// fnvIndex 复刻 session.hashIndex 的 FNV-1a（hashIndex 未导出，粘性分配的确定性
// 判定只能在本侧重算；session 侧改动会同步更新这里）。
func fnvIndex(key string, n int) int {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h % uint32(n))
}

func TestChatStickySurvivesModelFallback(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at-u2", ExpiresAt: 9999999999},
	)
	st := newBindStore()
	// 按模型可用口径：原模型全池 6004 → 可用集合空；降级模型两号都可用。
	availFor := func(model string) []string {
		if model == "deepseek-v4.1-flash" {
			return nil
		}
		return []string{"u1", "u2"}
	}
	sess := session.New(session.Config{
		TTL:               time.Minute,
		Store:             st,
		AvailableForModel: availFor,
	})
	up := &modelAuthUpstream{}
	h := NewHandler(Config{
		Pool:          p,
		Upstream:      up.client(),
		Session:       sess,
		MaxRotate:     3,
		ModelFallback: func() map[string]string { return map[string]string{"deepseek-v4.1-flash": "deepseek-v4.1-flash-sg"} },
	})
	// 会话键选成粘性哈希落到 u2（下标 1）：与随机源固定的池选号（恒 u1）区分开。
	key := ""
	for i := 0; i < 1000; i++ {
		k := fmt.Sprintf("conv-%d", i)
		if fnvIndex(k, 2) == 1 {
			key = k
			break
		}
	}
	if key == "" {
		t.Fatal("找不到落到下标 1 的会话键")
	}
	body := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"metadata":{"conversation_id":"` + key + `"}}`
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("第 %d 次请求 status=%d body=%s", i+1, rec.Code, rec.Body)
		}
	}
	got := up.sgAuthz()
	if len(got) != 2 {
		t.Fatalf("降级模型应收到 2 次请求，实际 %d（全部调用 %v）", len(got), up.calls)
	}
	for i, a := range got {
		if a != "Bearer at-u2" {
			t.Fatalf("降级模型第 %d 次请求用了 %q，want at-u2（会话粘性在降级后应保持）——全部调用 %v", i+1, a, up.calls)
		}
	}
	if uid, ok := st.lastUID(key); !ok || uid != "u2" {
		t.Fatalf("会话绑定应收敛到 u2，got %q ok=%v", uid, ok)
	}
}
