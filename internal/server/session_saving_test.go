package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

type savingCall struct {
	model string
	authz string
}

type savingUpstream struct {
	mu    sync.Mutex
	calls []savingCall
	// reply 按调用序号返回 (status, body)；越界用最后一个。
	reply []struct {
		status int
		body   string
	}
}

func (s *savingUpstream) client() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var obj map[string]any
			model := ""
			if json.Unmarshal(raw, &obj) == nil {
				model, _ = obj["model"].(string)
			}
			s.mu.Lock()
			s.calls = append(s.calls, savingCall{model: model, authz: r.Header.Get("Authorization")})
			idx := len(s.calls) - 1
			if idx >= len(s.reply) {
				idx = len(s.reply) - 1
			}
			rep := s.reply[idx]
			s.mu.Unlock()
			ct := "application/json"
			if strings.HasPrefix(rep.body, "data: ") {
				ct = "text/event-stream"
			}
			return &http.Response{
				StatusCode: rep.status,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader(rep.body)),
			}, nil
		})},
	}
}

func (s *savingUpstream) snapshot() []savingCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]savingCall, len(s.calls))
	copy(out, s.calls)
	return out
}

func newSavingTestRouter(p *pool.Pool, cfg session.SavingConfig) *session.Router {
	return session.New(session.Config{
		TTL:       time.Hour,
		Available: p.AvailableUIDs,
		AvailableForModel: func(model string) []string {
			realm, bare := resolveModel(model)
			return p.WeightedAvailableUIDsForModelRealm(bare, realm)
		},
		Saving: cfg,
	})
}

func doSavingChat(h *Handler, key string) *httptest.ResponseRecorder {
	body := `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"metadata":{"conversation_id":"` + key + `"}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	return rec
}

func TestSavingModeBusyReturns429(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999})
	p.SetCredits("u1", 1000, 1000)
	sr := newSavingTestRouter(p, session.SavingConfig{
		Enabled: true, CreditFloor: 10, BusyPolicy: session.SavingBusyError,
		WaitSeconds: 1, OnCooldown: session.SavingCooldownWait,
	})
	sr.BindForModel("other-session", "u1", "")
	up := &savingUpstream{reply: []struct {
		status int
		body   string
	}{{200, okChatSSE}}}
	h := NewHandler(Config{Pool: p, Upstream: up.client(), Session: sr, MaxRotate: 3})
	rec := doSavingChat(h, "conv-a")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("busy 应回 429，got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "saving_busy") {
		t.Fatalf("429 body 应含 code=saving_busy: %s", body)
	}
	if !strings.Contains(body, "1/1") || !strings.Contains(body, "最早约") || !strings.Contains(body, "分钟") {
		t.Fatalf("429 body 应含占用/总数/最早释放: %s", body)
	}
	if !strings.Contains(body, "顶栏关闭省积分模式") {
		t.Fatalf("429 body 应提示可在顶栏关闭省积分模式: %s", body)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatal("saving_busy 应设置 Retry-After 响应头")
	}
	if calls := up.snapshot(); len(calls) != 0 {
		t.Fatalf("busy 拒绝不应打上游，got %+v", calls)
	}
}

func TestSavingModeExhaustedSwitchesAccount(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at-u2", ExpiresAt: 9999999999},
	)
	p.SetCredits("u1", 100, 100)
	p.SetCredits("u2", 1000, 1000)
	p.NoteCreditSpent("u1", 95) // est=5 <= floor 10
	sr := newSavingTestRouter(p, session.SavingConfig{
		Enabled: true, CreditFloor: 10, BusyPolicy: session.SavingBusyError,
		WaitSeconds: 1, OnCooldown: session.SavingCooldownWait,
	})
	sr.BindForModel("conv-a", "u1", "")
	up := &savingUpstream{reply: []struct {
		status int
		body   string
	}{{200, okChatSSE}}}
	h := NewHandler(Config{Pool: p, Upstream: up.client(), Session: sr, MaxRotate: 3})
	rec := doSavingChat(h, "conv-a")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	calls := up.snapshot()
	if len(calls) != 1 || calls[0].authz != "Bearer at-u2" {
		t.Fatalf("耗尽应换到 u2，实际 calls=%+v", calls)
	}
	if uid, ok, _ := sr.ResolveForModelCtx(t.Context(), "conv-a", "glm-5.2"); !ok || uid != "u2" {
		t.Fatalf("会话应绑定到 u2，got (%q,%v)", uid, ok)
	}
	if sr.Occupancy() != 1 {
		t.Fatalf("Occupancy=%d want 1", sr.Occupancy())
	}
}

func TestSavingModeFreeQuotaMarkHardSwitches(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at-u2", ExpiresAt: 9999999999},
	)
	p.SetCredits("u1", 1000, 1000)
	p.SetCredits("u2", 1000, 1000)
	until := time.Now().Add(12 * time.Hour)
	p.MarkFreeQuotaExhausted("u1", "glm-5.2", until, until, "免费额度用尽")
	sr := newSavingTestRouter(p, session.SavingConfig{
		Enabled: true, CreditFloor: 10, BusyPolicy: session.SavingBusyError,
		WaitSeconds: 1, OnCooldown: session.SavingCooldownWait,
	})
	sr.BindForModel("conv-m", "u1", "")
	up := &savingUpstream{reply: []struct {
		status int
		body   string
	}{{200, okChatSSE}}}
	h := NewHandler(Config{Pool: p, Upstream: up.client(), Session: sr, MaxRotate: 3})
	rec := doSavingChat(h, "conv-m")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	calls := up.snapshot()
	if len(calls) != 1 || calls[0].authz != "Bearer at-u2" {
		t.Fatalf("免费额度标记应视为硬不可用并换到 u2，实际 calls=%+v", calls)
	}
}

func TestSavingModeOnCooldownWaitRetriesSameSticky(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at-u2", ExpiresAt: 9999999999},
	)
	p.SetCredits("u1", 1000, 1000)
	p.SetCredits("u2", 1000, 1000)
	sr := newSavingTestRouter(p, session.SavingConfig{
		Enabled: true, CreditFloor: 10, BusyPolicy: session.SavingBusyError,
		WaitSeconds: 2, OnCooldown: session.SavingCooldownWait,
	})
	sr.BindForModel("conv-w", "u1", "")
	const rate429 = `{"error":{"code":429,"message":"rate limit"}}`
	up := &savingUpstream{reply: []struct {
		status int
		body   string
	}{{429, rate429}, {200, okChatSSE}}}
	h := NewHandler(Config{Pool: p, Upstream: up.client(), Session: sr, MaxRotate: 3, SoftCooldown: 150 * time.Millisecond})
	rec := doSavingChat(h, "conv-w")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	calls := up.snapshot()
	if len(calls) != 2 || calls[0].authz != "Bearer at-u1" || calls[1].authz != "Bearer at-u1" {
		t.Fatalf("on_cooldown=wait 应等待并重试原粘性号 u1，实际 calls=%+v", calls)
	}
}

func TestSavingModeOnCooldownSwitch(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at-u2", ExpiresAt: 9999999999},
	)
	p.SetCredits("u1", 1000, 1000)
	p.SetCredits("u2", 1000, 1000)
	sr := newSavingTestRouter(p, session.SavingConfig{
		Enabled: true, CreditFloor: 10, BusyPolicy: session.SavingBusyError,
		WaitSeconds: 2, OnCooldown: session.SavingCooldownSwitch,
	})
	sr.BindForModel("conv-s", "u1", "")
	const rate429 = `{"error":{"code":429,"message":"rate limit"}}`
	up := &savingUpstream{reply: []struct {
		status int
		body   string
	}{{429, rate429}, {200, okChatSSE}}}
	h := NewHandler(Config{Pool: p, Upstream: up.client(), Session: sr, MaxRotate: 3, SoftCooldown: time.Minute})
	rec := doSavingChat(h, "conv-s")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	calls := up.snapshot()
	if len(calls) != 2 || calls[0].authz != "Bearer at-u1" || calls[1].authz != "Bearer at-u2" {
		t.Fatalf("on_cooldown=switch 应立即换到 u2，实际 calls=%+v", calls)
	}
}
