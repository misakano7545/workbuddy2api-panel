package upstream

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// TestReportChatActivitySendsArrayWithUserID 断言出站 body 是数组、含 userId、eventCode 正确。
func TestReportChatActivitySendsArrayWithUserID(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/report" {
			t.Errorf("path=%s want /v2/report", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("method=%s want POST", r.Method)
		}
		raw, _ := io.ReadAll(r.Body)
		var arr []map[string]any
		if err := json.Unmarshal(raw, &arr); err != nil {
			t.Fatalf("body must be a JSON array: %v (body=%s)", err, raw)
		}
		got = arr
		w.Write([]byte(`{"code":0,"msg":"OK"}`))
	}))
	defer srv.Close()

	// 通道是 chatBase（5.9.3 真机 /v2/report 发往 www.workbuddy.cn），不是 billingBase。
	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
	if err := c.ReportChatActivity(&auth.Auth{AccessToken: "at", UID: "u-active"}, "wb2api-123", ""); err != nil {
		t.Fatalf("report: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("events=%d want 1", len(got))
	}
	ev := got[0]
	if ev["eventCode"] != "chat_request_send" {
		t.Errorf("eventCode=%v want chat_request_send", ev["eventCode"])
	}
	if ev["userId"] != "u-active" {
		t.Errorf("userId=%v want u-active（缺失则服务端 200 但静默丢弃）", ev["userId"])
	}
	if ev["conversationId"] != "wb2api-123" {
		t.Errorf("conversationId=%v want wb2api-123", ev["conversationId"])
	}
	if ev["mode"] != "craft" {
		t.Errorf("mode=%v want craft", ev["mode"])
	}
	// 真机键集：agentName/agentType 是 cli/main（旧实现发 default/conversation），
	// VCS 四键恒在（未知仓库为 unknown + 三个空串），buddy 段恒在。
	if ev["agentName"] != "cli" || ev["agentType"] != "main" {
		t.Errorf("agentName/agentType=%v/%v want cli/main", ev["agentName"], ev["agentType"])
	}
	if ev["source"] != "work" {
		t.Errorf("source=%v want work", ev["source"])
	}
	if _, ok := ev["isMaxMode"]; !ok {
		t.Error("缺 isMaxMode（5.9.3 真机必带）")
	}
	if ev["vcsType"] != "unknown" {
		t.Errorf("vcsType=%v want unknown", ev["vcsType"])
	}
	for _, k := range []string{"commit", "releaseDate", "ideVersion", "machineId", "codebuddy.session_id"} {
		if _, ok := ev[k]; !ok {
			t.Errorf("缺设备/包指纹键 %q", k)
		}
	}
	// 出站 body 必须是数组（以 [ 开头），不是单个对象。
}

// TestReportChatActivityServerError 业务 code 非 0 返回 *Error。
func TestReportChatActivityServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`boom`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
	err := c.ReportChatActivity(&auth.Auth{AccessToken: "at", UID: "u1"}, "cid", "")
	if err == nil {
		t.Fatal("want error on 500")
	}
}

// dead401 复刻上游对「session 已作废」的 401 回执（带业务信封）。
func dead401(w http.ResponseWriter) {
	w.WriteHeader(http.StatusUnauthorized)
	w.Write([]byte(`{"code":12153,"msg":"Offline user session not found"}`))
}

// 主域 401 → 备用域 200：签到回执按备用域的真回执解析，主域只被打一次。
func TestBillingFailsOverToAlternateHostOn401(t *testing.T) {
	var primaryHits, altHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		dead401(w)
	}))
	defer primary.Close()

	var altPath, altDomain string
	alt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		altHits.Add(1)
		altPath, altDomain = r.URL.Path, r.Header.Get("X-Domain")
		w.Write([]byte(`{"credit":100,"streak_days":44}`))
	}))
	defer alt.Close()

	c := &Client{
		HTTP: primary.Client(),
		// ChatBaseCN 一并给上：BillingHeaders 会在 domain 为空时回落 billing 主机名。
		ChatBaseCN:        primary.URL,
		BillingBaseCN:     primary.URL,
		BillingFallbackCN: []string{alt.URL},
	}
	rec, err := c.CheckinReceipt(&auth.Auth{AccessToken: "at"})
	if err != nil {
		t.Fatalf("换域后应成功，err=%v", err)
	}
	if rec.State != CheckinChecked || !rec.CreditKnown || rec.Credit != 100 {
		t.Fatalf("state=%q credit=%d/%v want checked/100", rec.State, rec.Credit, rec.CreditKnown)
	}
	if primaryHits.Load() != 1 || altHits.Load() != 1 {
		t.Fatalf("hits primary=%d alt=%d want 1/1", primaryHits.Load(), altHits.Load())
	}
	if altPath != "/v2/billing/meter/daily-checkin" {
		t.Fatalf("alt path=%q want /v2/billing/meter/daily-checkin", altPath)
	}
	// X-Domain 必须跟着实际请求的域走，不能还是主域主机名。
	if altDomain != hostOf(alt.URL, "") {
		t.Fatalf("alt X-Domain=%q want %q", altDomain, hostOf(alt.URL, ""))
	}
}

// 非 401（500）不换域：换域只针对「这个域不认这个 token」。
func TestBillingNoFailoverOnNon401(t *testing.T) {
	var primaryHits, altHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("boom"))
	}))
	defer primary.Close()
	alt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		altHits.Add(1)
		w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	defer alt.Close()

	c := &Client{HTTP: primary.Client(), BillingBaseCN: primary.URL, BillingFallbackCN: []string{alt.URL}}
	if _, err := c.billingJSON(&auth.Auth{AccessToken: "at"}, http.MethodPost, "/billing/meter/daily-checkin", map[string]any{}); err == nil {
		t.Fatal("500 应报错")
	}
	if altHits.Load() != 0 {
		t.Fatalf("500 不该换域，alt hits=%d", altHits.Load())
	}
	if primaryHits.Load() != 1 {
		t.Fatalf("primary hits=%d want 1（不得因换域逻辑重试 5xx）", primaryHits.Load())
	}
}

// 主备都 401：原样把 ErrSessionDead 交给调用方（不吞成成功，也不再多试）。
func TestBillingAllHosts401KeepsSessionDead(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		dead401(w)
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), BillingBaseCN: srv.URL, BillingFallbackCN: []string{srv.URL + "/"}}
	_, err := c.billingJSON(&auth.Auth{AccessToken: "at"}, http.MethodPost, "/billing/meter/get-user-resource", map[string]any{})
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != ErrSessionDead || ue.Status != http.StatusUnauthorized {
		t.Fatalf("err=%v want session_dead/401", err)
	}
	// 候选里重复的主机（只差末尾斜杠）必须去重：主域只打一次。
	if hits.Load() != 1 {
		t.Fatalf("hits=%d want 1（同一主机的不同写法要去重）", hits.Load())
	}
}

// 未配置候选（测试 / 自建 client 的默认形态）：单请求，行为逐字不变。
func TestBillingNoFallbackConfiguredSingleRequest(t *testing.T) {
	var hits atomic.Int32
	var domain string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		domain = r.Header.Get("X-Domain")
		dead401(w)
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), BillingBaseCN: srv.URL}
	if _, err := c.billingJSON(&auth.Auth{AccessToken: "at"}, http.MethodPost, "/billing/meter/get-user-resource", map[string]any{}); err == nil {
		t.Fatal("want 401")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d want 1", hits.Load())
	}
	// 主域请求的 X-Domain 保持既有行为（billing 主机名），不被换域逻辑改写。
	if domain != hostOf(srv.URL, "") {
		t.Fatalf("X-Domain=%q want %q", domain, hostOf(srv.URL, ""))
	}
}

// global realm 不参与 CN 换域：主域 401 直接把错误交给调用方。
func TestBillingNoFailoverForGlobalRealm(t *testing.T) {
	prev := auth.GlobalEnabled()
	auth.SetGlobalEnabled(true)
	defer auth.SetGlobalEnabled(prev)

	var primaryHits, altHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		dead401(w)
	}))
	defer primary.Close()
	alt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		altHits.Add(1)
		w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	defer alt.Close()

	c := &Client{
		HTTP:              primary.Client(),
		BillingBaseGlobal: primary.URL,
		BillingFallbackCN: []string{alt.URL},
		GlobalEnabled:     true,
	}
	a := &auth.Auth{AccessToken: "at", Domain: "www.workbuddy.ai"} // Realm()==global
	if _, err := c.billingJSON(a, http.MethodPost, "/billing/meter/get-user-resource", map[string]any{}); err == nil {
		t.Fatal("global 401 应报错")
	}
	if altHits.Load() != 0 {
		t.Fatalf("global realm 不该走 CN 备用域，alt hits=%d", altHits.Load())
	}
	if primaryHits.Load() != 1 {
		t.Fatalf("primary hits=%d want 1", primaryHits.Load())
	}
}
