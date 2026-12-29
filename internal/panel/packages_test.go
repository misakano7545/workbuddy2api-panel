package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

func packagesTestPanel(t *testing.T, calls map[string]int, mu *sync.Mutex) *Panel {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/get-user-resource") {
			http.NotFound(w, r)
			return
		}
		uid := r.Header.Get("X-User-Id")
		mu.Lock()
		calls[uid]++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[` +
			`{"PackageName":"gift","CycleCapacitySize":100,"CycleCapacityRemain":80,"CycleCapacityUsed":20}` +
			`]}}}}`))
	}))
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.HTTP, up.BillingBaseCN, up.BillingFallbackCN = srv.Client(), srv.URL, nil
	p := pool.New("")
	p.Add(testRealmAuth(t, "cn-1", "cn"))
	p.Add(testRealmAuth(t, "cn-2", "cn"))
	return New(Config{Pool: p, Upstream: up})
}

func getPackages(t *testing.T, p *Panel) ([]map[string]any, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panel/api/packages", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/panel/api/packages status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Accounts == nil {
		t.Fatalf("accounts 应为空数组而非 null: %s", rec.Body.String())
	}
	return out.Accounts, rec.Body.String()
}

func TestPackagesSkipsDisabledAccounts(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	p := packagesTestPanel(t, calls, &mu)
	p.cfg.Pool.Disable("cn-1", "test")

	accts, raw := getPackages(t, p)
	if len(accts) != 1 {
		t.Fatalf("accounts=%d want 1 (body=%s)", len(accts), raw)
	}
	if accts[0]["uid"] != "cn-2" {
		t.Fatalf("uid=%v want cn-2 (body=%s)", accts[0]["uid"], raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls["cn-1"] != 0 || calls["cn-2"] != 1 || len(calls) != 1 {
		t.Fatalf("上游调用=%v want map[cn-2:1]", calls)
	}
}

func TestPackagesAllDisabledReturnsEmpty(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	p := packagesTestPanel(t, calls, &mu)
	p.cfg.Pool.Disable("cn-1", "test")
	p.cfg.Pool.Disable("cn-2", "test")

	accts, raw := getPackages(t, p)
	if len(accts) != 0 {
		t.Fatalf("accounts=%d want 0 (body=%s)", len(accts), raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 0 {
		t.Fatalf("全禁用不该打上游：%v", calls)
	}
}

func TestPackagesIncludesPausedAccounts(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	p := packagesTestPanel(t, calls, &mu)
	p.cfg.Pool.Pause("cn-2")

	accts, raw := getPackages(t, p)
	if len(accts) != 2 {
		t.Fatalf("accounts=%d want 2 (body=%s)", len(accts), raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls["cn-1"] != 1 || calls["cn-2"] != 1 || len(calls) != 2 {
		t.Fatalf("上游调用=%v want map[cn-1:1 cn-2:1]", calls)
	}
}
