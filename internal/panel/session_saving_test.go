package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
)

func sessionSavingCall(t *testing.T, pn *Panel, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/panel/api/session_saving", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	pn.ServeHTTP(rec, req)
	return rec
}

func TestSetSessionSavingEndpoint(t *testing.T) {
	var saved map[string]any
	called := 0
	pn := New(Config{
		Version: "test", APIKey: "k",
		LoadConfig: func() (any, error) { return map[string]any{"session_sticky": map[string]any{"ttl": "30m"}}, nil },
		SaveConfig: func(raw []byte) ([]string, error) {
			called++
			if err := json.Unmarshal(raw, &saved); err != nil {
				return nil, err
			}
			return nil, nil
		},
	})
	rec := sessionSavingCall(t, pn, `{"enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["ok"] != true || resp["saving_mode"] != true {
		t.Fatalf("resp=%v", resp)
	}
	if called != 1 {
		t.Fatalf("SaveConfig called=%d want 1", called)
	}
	ss, _ := saved["session_sticky"].(map[string]any)
	if ss["saving_mode"] != true {
		t.Fatalf("saved session_sticky=%v want saving_mode=true", ss)
	}
	if _, has := ss["ttl"]; has {
		t.Fatalf("只应提交 saving_mode 一个键: %v", ss)
	}

	// disabled=false 同样返回 ok/saving_mode=false。
	called = 0
	rec = sessionSavingCall(t, pn, `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	resp = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["ok"] != true || resp["saving_mode"] != false || called != 1 {
		t.Fatalf("disable resp=%v called=%d", resp, called)
	}
}

func TestSetSessionSavingEndpointErrors(t *testing.T) {
	// 未注入配置回调 → 501（与 realm_join 一致）。
	pn := New(Config{Version: "test", APIKey: "k"})
	if rec := sessionSavingCall(t, pn, `{"enabled":true}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("no config api code=%d want 501", rec.Code)
	}
	// 非法 JSON → 400。
	pn = New(Config{Version: "test", APIKey: "k", LoadConfig: func() (any, error) { return nil, nil }, SaveConfig: func([]byte) ([]string, error) { return nil, nil }})
	if rec := sessionSavingCall(t, pn, `{bad`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json code=%d want 400", rec.Code)
	}
	// SaveConfig 报错 → 400。
	pn = New(Config{Version: "test", APIKey: "k", LoadConfig: func() (any, error) { return nil, nil }, SaveConfig: func([]byte) ([]string, error) { return nil, errors.New("save failed") }})
	if rec := sessionSavingCall(t, pn, `{"enabled":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("save error code=%d want 400", rec.Code)
	}
}

func TestOverviewExposesSavingFields(t *testing.T) {
	p := pool.New("")
	defer p.Close()
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.Disable("u2", "test disabled")
	pn := New(Config{
		Version: "test", APIKey: "k", Pool: p,
		SavingMode:     func() bool { return true },
		SavingOccupied: func() int { return 1 },
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/panel/api/overview", nil)
	req.Header.Set("Authorization", "Bearer k")
	pn.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["saving_mode"] != true {
		t.Errorf("saving_mode=%v want true", resp["saving_mode"])
	}
	if resp["saving_occupied"] != float64(1) {
		t.Errorf("saving_occupied=%v want 1", resp["saving_occupied"])
	}
	if resp["saving_total"] != float64(1) {
		t.Errorf("saving_total=%v want 1（total 2 - disabled 1）", resp["saving_total"])
	}
}

func sessionSavingResetCall(t *testing.T, pn *Panel) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/panel/api/session_saving_reset", nil)
	req.Header.Set("Authorization", "Bearer k")
	pn.ServeHTTP(rec, req)
	return rec
}

func TestSessionSavingResetEndpoint(t *testing.T) {
	sr := session.New(session.Config{
		TTL:       time.Hour,
		Available: func() []string { return []string{"u1"} },
		Saving: session.SavingConfig{
			Enabled: true, BusyPolicy: session.SavingBusyError, IdleRelease: time.Hour,
		},
	})
	sr.BindForModel("old-session", "u1", "")
	if _, ok, busy := sr.ResolveForModelCtx(t.Context(), "new-session", "m"); ok || !busy {
		t.Fatalf("reset 前新会话应 busy，got ok=%v busy=%v", ok, busy)
	}
	pn := New(Config{Version: "test", APIKey: "k", SavingReset: sr.ClearAllBindings})
	rec := sessionSavingResetCall(t, pn)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["ok"] != true || resp["cleared"] != float64(1) {
		t.Fatalf("resp=%v want ok=true cleared=1", resp)
	}
	if sr.Occupancy() != 0 {
		t.Fatalf("reset 后 Occupancy=%d want 0", sr.Occupancy())
	}
	if uid, ok, busy := sr.ResolveForModelCtx(t.Context(), "new-session", "m"); !ok || busy || uid != "u1" {
		t.Fatalf("reset 后 worker 不应再 busy，got (%q,%v,%v)", uid, ok, busy)
	}
}

func TestSessionSavingResetMissingCallback(t *testing.T) {
	pn := New(Config{Version: "test", APIKey: "k"})
	rec := sessionSavingResetCall(t, pn)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("code=%d want 501 body=%s", rec.Code, rec.Body.String())
	}
}
