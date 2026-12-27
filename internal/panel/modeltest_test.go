package panel

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/scheduler"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestModelTestEndpoint 单模型测试（issue #334）：无调度器 501、未知账号 404、
// 正常路径出站是**裸名**（前缀只决定域提示，不进上游 body）。
//
// 假上游要照能力探针的判据回话：面板「测试」只认「Read + 本次随机 token」的
// tool_call，只回文本会被判不可用（见 scheduler.TestProbeModelRequiresToolCall）。
func TestModelTestEndpoint(t *testing.T) {
	useRealmForTest(t)
	tokenRe := regexp.MustCompile(`/external/probe-([0-9a-f]+)\.txt`)
	var gotBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody.Store(string(b))
		token := "deadbeef"
		if m := tokenRe.FindSubmatch(b); len(m) == 2 {
			token = string(m[1])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"Read\",\"arguments\":\"{\\\"file_path\\\":\\\"/external/probe-%s.txt\\\"}\"}}]}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":12,\"total_tokens\":32,\"credit\":0.12}}\n\ndata: [DONE]\n\n", token)
	}))
	defer srv.Close()

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL}
	p := pool.New("")
	p.Add(testRealmAuth(t, "cn-1", "cn"))

	post := func(pn *Panel, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		pn.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/panel/api/models/test", strings.NewReader(body)))
		return rec
	}

	noSched := New(Config{Pool: p, Upstream: up})
	if rec := post(noSched, `{"uid":"cn-1","model":"cn:m"}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("无调度器 status=%d want 501 body=%s", rec.Code, rec.Body.String())
	}

	sch := scheduler.New(scheduler.Config{Pool: p, Upstream: up})
	testStore := NewModelTestStore(filepath.Join(t.TempDir(), "model-tests.json"))
	pn := New(Config{Pool: p, Upstream: up, Scheduler: sch, ModelTests: testStore})
	if rec := post(pn, `{"uid":"nobody","model":"cn:m"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号 status=%d want 404 body=%s", rec.Code, rec.Body.String())
	}
	if rec := post(pn, `{"uid":"cn-1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 model status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}

	rec := post(pn, `{"uid":"cn-1","model":"cn:deepseek-v4.1-flash"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK           bool    `json:"ok"`
		Bare         string  `json:"bare"`
		AccountRealm string  `json:"account_realm"`
		Realm        string  `json:"realm"`
		Credit       float64 `json:"credit"`
		CreditKnown  bool    `json:"credit_known"`
		TPS          float64 `json:"tps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Bare != "deepseek-v4.1-flash" || resp.Realm != "cn" || resp.AccountRealm != "cn" {
		t.Fatalf("resp=%+v", resp)
	}
	// 实扣积分与参考速度（末帧 usage）：面板测试结果要显示「扣了多少 + 跑多快」。
	if !resp.CreditKnown || math.Abs(resp.Credit-0.12) > 1e-9 {
		t.Fatalf("credit=%v known=%v want 0.12/true", resp.Credit, resp.CreditKnown)
	}
	if resp.TPS <= 0 {
		t.Fatalf("tps=%v want > 0", resp.TPS)
	}
	if body, _ := gotBody.Load().(string); !strings.Contains(body, `"model":"deepseek-v4.1-flash"`) {
		t.Fatalf("上游 body 里应是裸名，实际: %s", body)
	}

	// 不给 uid = 按选号权重自动挑号（与真实路由同一套），并把挑中的号回给前端显示。
	rec2 := post(pn, `{"model":"cn:deepseek-v4.1-flash"}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("auto status=%d want 200 body=%s", rec2.Code, rec2.Body.String())
	}
	var autoResp struct {
		UID     string `json:"uid"`
		Account string `json:"account"`
		Auto    bool   `json:"auto"`
		OK      bool   `json:"ok"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &autoResp); err != nil {
		t.Fatal(err)
	}
	if !autoResp.Auto || autoResp.UID != "cn-1" || !autoResp.OK {
		t.Fatalf("auto resp=%+v", autoResp)
	}

	// 空号池自动选号 → 503 明说没有可用账号（不得静默挑个停用号）。
	pEmpty := pool.New("")
	schEmpty := scheduler.New(scheduler.Config{Pool: pEmpty, Upstream: up})
	pnEmpty := New(Config{Pool: pEmpty, Upstream: up, Scheduler: schEmpty})
	if rec := post(pnEmpty, `{"model":"cn:deepseek-v4.1-flash"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("空池 auto status=%d want 503 body=%s", rec.Code, rec.Body.String())
	}

	// 结果持久化：GET /panel/api/model_tests 能读到最近一次结果（刷新/重新获取后恢复）。
	if rec, ok := testStore.Snapshot()["cn:deepseek-v4.1-flash"]; !ok || !rec.OK || !rec.Auto || rec.UID != "cn-1" {
		t.Fatalf("测试结果未落盘/字段不对：ok=%v rec=%+v", ok, rec)
	}
	getRec := httptest.NewRecorder()
	pn.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/panel/api/model_tests", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET model_tests status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var listed struct {
		Tests map[string]ModelTestRecord `json:"tests"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if r, ok := listed.Tests["cn:deepseek-v4.1-flash"]; !ok || !r.OK {
		t.Fatalf("GET model_tests 未返回持久化结果：%v", listed.Tests)
	}
}
