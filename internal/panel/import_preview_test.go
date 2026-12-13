package panel

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// importPreviewEnv 面板导入的测试环境：上游一个端点都不实现（全 404），所以任何
// 一次真正的上游请求都会被 refreshCalls 之类的计数器抓到。预览路径本不该发请求。
type importPreviewEnv struct {
	panel        *Panel
	dir          string
	refreshCalls int
	upstreamHits int
}

func newImportPreviewEnv(t *testing.T) *importPreviewEnv {
	t.Helper()
	e := &importPreviewEnv{dir: t.TempDir()}
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc2(func(r *http.Request) (*http.Response, error) {
			e.upstreamHits++
			if strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh") {
				e.refreshCalls++
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":404,"msg":"not found"}`)),
			}, nil
		})},
		ChatBaseCN: "https://cn.example", WebBaseCN: "https://cn.example", BillingBaseCN: "https://cn.example",
	}
	e.panel = New(Config{Pool: pool.New(""), Upstream: up, AuthDir: e.dir})
	return e
}

// post 按表单顺序发多个文件；dryRun 非空时一并带上。
func (e *importPreviewEnv) post(t *testing.T, dryRun string, files map[string][]byte) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	// map 本身无序，这里用固定顺序的键列表保证可断言的决定性行为。
	for _, name := range []string{"a.json", "b.json", "c.json"} {
		raw, ok := files[name]
		if !ok {
			continue
		}
		fw, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if dryRun != "" {
		if err := mw.WriteField("dryRun", dryRun); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/panel/api/import/cockpit", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	e.panel.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

type importPreviewResp struct {
	DryRun     bool             `json:"dry_run"`
	Total      int              `json:"total"`
	Selected   int              `json:"selected"`
	Imported   int              `json:"imported"`
	Skipped    int              `json:"skipped"`
	Creates    int              `json:"creates"`
	Overwrites int              `json:"overwrites"`
	Errors     []string         `json:"errors"`
	Warnings   []string         `json:"warnings"`
	BackupID   string           `json:"backup_id"`
	Limits     map[string]int64 `json:"limits"`
	Entries    []struct {
		Index      int      `json:"index"`
		Source     string   `json:"source"`
		UID        string   `json:"uid"`
		Realm      string   `json:"realm"`
		Valid      bool     `json:"valid"`
		Selected   bool     `json:"selected"`
		Existing   bool     `json:"existing"`
		Creates    bool     `json:"creates"`
		Overwrites bool     `json:"overwrites"`
		Warnings   []string `json:"warnings"`
		Error      string   `json:"error"`
	} `json:"entries"`
}

func decodePreview(t *testing.T, body string) importPreviewResp {
	t.Helper()
	var r importPreviewResp
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode response: %v (%s)", err, body)
	}
	return r
}

// zipMembers 把若干成员打成一个内存 ZIP（按名字排序，保证字节确定）。
func zipMembers(t *testing.T, members map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(members))
	for n := range members {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(members[n]); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// postFields 发一次带任意表单字段的导入请求（fields 按名字排序，保证可复现）。
func (e *importPreviewEnv) postFields(t *testing.T, fields map[string]string, files map[string][]byte) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		fw, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(files[name]); err != nil {
			t.Fatal(err)
		}
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := mw.WriteField(k, fields[k]); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/panel/api/import/cockpit", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	e.panel.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func cockpitFile(t *testing.T, rows ...map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// 预览必须零副作用：不落盘、不发上游请求（尤其是不能真去 refresh——那会轮换掉
// 单次有效的 RT）、不改账号池。变异判据：把 dryRun 早退那段删掉，本用例会红在
// refreshCalls / auths 目录 / 池大小三条上。
func TestImportPreviewHasNoSideEffects(t *testing.T) {
	e := newImportPreviewEnv(t)
	// 池里已有 u9，磁盘上也有它的凭据：预览必须原样保留。
	existingPath := filepath.Join(e.dir, "workbuddy-u9.json")
	old := &auth.Auth{UID: "u9", AccessToken: "old-at", RefreshToken: "old-rt",
		ExpiresAt: time.Now().Add(48 * time.Hour).Unix(), FilePath: existingPath}
	if err := old.SaveAtomic(); err != nil {
		t.Fatalf("prepare existing credential: %v", err)
	}
	e.panel.cfg.Pool.Add(old)

	body := cockpitFile(t,
		map[string]any{"uid": "u1", "access_token": "at1", "refresh_token": "rt1", "expires_at": time.Now().UnixMilli()},
		map[string]any{"uid": "u2", "access_token": "at2", "refresh_token": "rt2", "expires_at": time.Now().UnixMilli()},
		map[string]any{"uid": "u9", "access_token": "new-at", "refresh_token": "new-rt", "expires_at": time.Now().UnixMilli()},
	)
	code, out := e.post(t, "true", map[string][]byte{"a.json": body})
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, out)
	}
	got := decodePreview(t, out)
	if !got.DryRun {
		t.Fatalf("dry_run 应为 true：%s", out)
	}
	if got.Total != 3 || got.Imported != 3 || got.Skipped != 0 {
		t.Fatalf("total/imported/skipped = %d/%d/%d want 3/3/0（%s）", got.Total, got.Imported, got.Skipped, out)
	}
	if got.Creates != 2 || got.Overwrites != 1 {
		t.Fatalf("creates/overwrites = %d/%d want 2/1（%s）", got.Creates, got.Overwrites, out)
	}
	if e.refreshCalls != 0 || e.upstreamHits != 0 {
		t.Fatalf("预览发了上游请求：refresh=%d total=%d", e.refreshCalls, e.upstreamHits)
	}
	entries, err := os.ReadDir(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if ent.Name() != "workbuddy-u9.json" {
			t.Fatalf("预览写入了文件：%s", ent.Name())
		}
	}
	if n := len(e.panel.cfg.Pool.List()); n != 1 {
		t.Fatalf("预览改变了账号池：pool=%d want 1", n)
	}
	saved, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "old-at") {
		t.Fatalf("预览覆盖了已有凭据：%s", saved)
	}
}

// 多文件：按表单顺序解码，批内重复 uid 只保留第一次出现的那条，并说明来源文件。
func TestImportPreviewMultiFileAndDedupe(t *testing.T) {
	e := newImportPreviewEnv(t)
	a := cockpitFile(t,
		map[string]any{"uid": "u1", "access_token": "at1", "refresh_token": "rt1", "expires_at": time.Now().UnixMilli()},
	)
	b := cockpitFile(t,
		map[string]any{"uid": "u1", "access_token": "at1b", "refresh_token": "rt1b", "expires_at": time.Now().UnixMilli()},
		map[string]any{"uid": "u2", "access_token": "at2", "refresh_token": "rt2", "expires_at": time.Now().UnixMilli()},
		map[string]any{"uid": "u3", "access_token": "", "refresh_token": "rt3"},
	)
	code, out := e.post(t, "1", map[string][]byte{"a.json": a, "b.json": b})
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, out)
	}
	got := decodePreview(t, out)
	if got.Total != 4 || got.Imported != 2 || got.Skipped != 2 {
		t.Fatalf("total/imported/skipped = %d/%d/%d want 4/2/2（%s）", got.Total, got.Imported, got.Skipped, out)
	}
	joined := strings.Join(got.Errors, " | ")
	if !strings.Contains(joined, "b.json") || !strings.Contains(joined, "duplicate uid=u1") {
		t.Fatalf("重复 uid 应指名来源文件：%s", joined)
	}
	if !strings.Contains(joined, "b.json: missing required fields") {
		t.Fatalf("缺字段应指名来源文件：%s", joined)
	}
	if e.upstreamHits != 0 {
		t.Fatalf("预览发了上游请求：%d", e.upstreamHits)
	}
}

// 任一文件不可用时整体中止：不做「先导入前面那部分」。
func TestImportMultiFileAbortsWhenOneFileBroken(t *testing.T) {
	e := newImportPreviewEnv(t)
	good := cockpitFile(t, map[string]any{
		"uid": "u1", "access_token": "at1", "refresh_token": "rt1", "expires_at": time.Now().UnixMilli(),
	})
	code, out := e.post(t, "true", map[string][]byte{"a.json": good, "b.json": []byte(`{"broken":`)})
	if code != http.StatusBadRequest {
		t.Fatalf("code=%d want 400（%s）", code, out)
	}
	if !strings.Contains(out, "b.json") {
		t.Fatalf("错误应指名坏掉的文件：%s", out)
	}

	code, out = e.post(t, "true", map[string][]byte{"a.json": good, "b.json": []byte(`{"accounts":[]}`)})
	if code != http.StatusBadRequest || !strings.Contains(out, "empty accounts array") {
		t.Fatalf("空账号列表应整体 400：code=%d %s", code, out)
	}
	if e.upstreamHits != 0 {
		t.Fatalf("中止路径不应发上游请求：%d", e.upstreamHits)
	}
}

// 真实导入（不打 dryRun）照旧落盘：多文件都能进池，已有的那份保留校验行为。
func TestImportMultiFileCommitsWhenNotDryRun(t *testing.T) {
	e := newImportPreviewEnv(t)
	a := cockpitFile(t, map[string]any{
		"uid": "u1", "access_token": "at1", "refresh_token": "rt1", "expires_at": time.Now().UnixMilli(),
	})
	b := cockpitFile(t, map[string]any{
		"uid": "u2", "access_token": "at2", "refresh_token": "rt2", "expires_at": time.Now().UnixMilli(),
	})
	code, out := e.post(t, "", map[string][]byte{"a.json": a, "b.json": b})
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, out)
	}
	got := decodePreview(t, out)
	if got.DryRun {
		t.Fatalf("未带 dryRun 不应标成预览：%s", out)
	}
	if got.Imported != 2 || got.Skipped != 0 || got.Creates != 2 {
		t.Fatalf("imported/skipped/creates = %d/%d/%d want 2/0/2（%s）",
			got.Imported, got.Skipped, got.Creates, out)
	}
	for _, uid := range []string{"u1", "u2"} {
		if _, err := os.Stat(filepath.Join(e.dir, "workbuddy-"+uid+".json")); err != nil {
			t.Fatalf("%s 未落盘：%v", uid, err)
		}
	}
	if n := len(e.panel.cfg.Pool.List()); n != 2 {
		t.Fatalf("pool=%d want 2", n)
	}
}

// 单键 token（BuddyRelay 一类导出：静态 API Key 没有 refresh_token、通常也没有 uid）
// 要能进池：uid 缺省按 addAPIKey 同一口径派生 apikey-<id>，而不是按「缺字段」拒掉。
func TestImportAcceptsSingleTokenAPIKey(t *testing.T) {
	e := newImportPreviewEnv(t)
	body := []byte(`[{"token":"ck_abc.def","nickname":"静态Key"}]`)
	code, out := e.post(t, "", map[string][]byte{"a.json": body})
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, out)
	}
	got := decodePreview(t, out)
	if got.Imported != 1 || got.Skipped != 0 {
		t.Fatalf("imported/skipped = %d/%d want 1/0（%s）", got.Imported, got.Skipped, out)
	}
	a := e.panel.cfg.Pool.AuthByUID("apikey-abc")
	if a == nil {
		t.Fatalf("池里没有 apikey-abc：%s", out)
	}
	if !a.IsAPIKey() || a.ExpiresAt != 0 || a.RefreshTokenValue() != "" {
		t.Fatalf("静态 Key 落池形态不对：isAPIKey=%v expires=%d rt=%q", a.IsAPIKey(), a.ExpiresAt, a.RefreshTokenValue())
	}
	if _, err := os.Stat(filepath.Join(e.dir, "workbuddy-apikey-abc.json")); err != nil {
		t.Fatalf("凭据没落盘：%v", err)
	}
}

// 备注随导出/导入往返：导出带 remark、导入写回池；备份没带备注时不清掉本地已有的。
func TestImportExportKeepsRemark(t *testing.T) {
	e := newImportPreviewEnv(t)
	body := cockpitFile(t, map[string]any{
		"uid": "u1", "access_token": "at1", "refresh_token": "rt1",
		"expires_at": time.Now().UnixMilli(), "remark": "主力号",
	})
	if code, out := e.post(t, "", map[string][]byte{"a.json": body}); code != http.StatusOK {
		t.Fatalf("import code=%d body=%s", code, out)
	}
	if st, ok := e.panel.cfg.Pool.Status("u1"); !ok || st.Remark != "主力号" {
		t.Fatalf("导入没写回备注：ok=%v remark=%q", ok, st.Remark)
	}
	rec := httptest.NewRecorder()
	e.panel.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/api/accounts/export", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("export code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"remark":"主力号"`) {
		t.Fatalf("导出没带备注：%s", rec.Body.String())
	}
	// 再导入一份没有备注的备份：本地备注必须原样保留。
	plain := cockpitFile(t, map[string]any{
		"uid": "u1", "access_token": "at1", "refresh_token": "rt1",
		"expires_at": time.Now().UnixMilli(),
	})
	if code, out := e.post(t, "", map[string][]byte{"b.json": plain}); code != http.StatusOK {
		t.Fatalf("re-import code=%d body=%s", code, out)
	}
	if st, _ := e.panel.cfg.Pool.Status("u1"); st.Remark != "主力号" {
		t.Fatalf("无备注的备份清掉了本地备注：%q", st.Remark)
	}
}

// ZIP 导入：只认 .json 成员，预览可按 selectedIndexes 只勾一部分；source 要能指到
// 「哪个压缩包里的哪个成员」，预览同样零上游请求、零落盘。
func TestImportZipPreviewSelectsSubset(t *testing.T) {
	e := newImportPreviewEnv(t)
	z := zipMembers(t, map[string][]byte{
		"a.json": cockpitFile(t, map[string]any{
			"uid": "u1", "access_token": "at1", "refresh_token": "rt1", "expires_at": time.Now().UnixMilli(),
		}),
		"b.json": cockpitFile(t, map[string]any{
			"uid": "u2", "access_token": "at2", "refresh_token": "rt2", "expires_at": time.Now().UnixMilli(),
		}),
		"_manifest.tsv": []byte("file\tuid\n"),
	})
	code, out := e.postFields(t, map[string]string{"dryRun": "1", "selectedIndexes": "[1]"}, map[string][]byte{"accounts.zip": z})
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, out)
	}
	got := decodePreview(t, out)
	if got.Total != 2 || got.Selected != 1 || got.Imported != 1 || got.Skipped != 0 {
		t.Fatalf("total/selected/imported/skipped = %d/%d/%d/%d want 2/1/1/0（%s）",
			got.Total, got.Selected, got.Imported, got.Skipped, out)
	}
	if len(got.Entries) != 2 {
		t.Fatalf("entries=%d want 2（%s）", len(got.Entries), out)
	}
	if got.Entries[0].Source != "accounts.zip:a.json" || got.Entries[1].Source != "accounts.zip:b.json" {
		t.Fatalf("source 没指到 ZIP 成员：%+v", got.Entries)
	}
	if got.Entries[0].Selected || !got.Entries[1].Selected {
		t.Fatalf("selectedIndexes=[1] 应只勾第二条：%+v", got.Entries)
	}
	if got.Limits["accounts"] != 128 || got.Limits["input_bytes"] != 4<<20 {
		t.Fatalf("limits 未透出：%+v", got.Limits)
	}
	if e.refreshCalls != 0 || e.upstreamHits != 0 {
		t.Fatalf("预览发了上游请求：refresh=%d total=%d", e.refreshCalls, e.upstreamHits)
	}
	ents, err := os.ReadDir(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("预览写入了文件：%v", ents)
	}
}

// duplicatePolicy=skip：池里已有的号直接跳过，不计数为覆盖，也不进求证队列。
func TestImportDuplicatePolicySkip(t *testing.T) {
	e := newImportPreviewEnv(t)
	old := &auth.Auth{UID: "u9", AccessToken: "old-at", RefreshToken: "old-rt",
		ExpiresAt: time.Now().Add(48 * time.Hour).Unix(), FilePath: filepath.Join(e.dir, "workbuddy-u9.json")}
	if err := old.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	e.panel.cfg.Pool.Add(old)

	body := cockpitFile(t, map[string]any{
		"uid": "u9", "access_token": "new-at", "refresh_token": "new-rt", "expires_at": time.Now().UnixMilli(),
	})
	code, out := e.postFields(t, map[string]string{"dryRun": "1", "duplicatePolicy": "skip"}, map[string][]byte{"a.json": body})
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, out)
	}
	got := decodePreview(t, out)
	if got.Imported != 0 || got.Skipped != 1 || got.Creates != 0 || got.Overwrites != 0 {
		t.Fatalf("imported/skipped/creates/overwrites = %d/%d/%d/%d want 0/1/0/0（%s）",
			got.Imported, got.Skipped, got.Creates, got.Overwrites, out)
	}
	if !strings.Contains(strings.Join(got.Warnings, " | "), "duplicatePolicy=skip") {
		t.Fatalf("跳过原因要说清是策略所致：%v", got.Warnings)
	}
	saved, err := os.ReadFile(filepath.Join(e.dir, "workbuddy-u9.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "old-at") {
		t.Fatalf("skip 策略改动了已有凭据：%s", saved)
	}
}

// selectedIndexes 越界要整体 400，不能静默少导。
func TestImportSelectedIndexesOutOfRange(t *testing.T) {
	e := newImportPreviewEnv(t)
	body := cockpitFile(t, map[string]any{
		"uid": "u1", "access_token": "at1", "refresh_token": "rt1", "expires_at": time.Now().UnixMilli(),
	})
	code, out := e.postFields(t, map[string]string{"dryRun": "1", "selectedIndexes": "5"}, map[string][]byte{"a.json": body})
	if code != http.StatusBadRequest || !strings.Contains(out, "selectedIndexes") {
		t.Fatalf("越界索引应 400 并点名参数：code=%d %s", code, out)
	}
}

// 真实导入会留批次备份；rollback 把这一批新建的号删掉、出池，重复回滚 409。
func TestTransferRollbackRemovesImportedAccounts(t *testing.T) {
	e := newImportPreviewEnv(t)
	body := cockpitFile(t, map[string]any{
		"uid": "u1", "access_token": "at1", "refresh_token": "rt1", "expires_at": time.Now().UnixMilli(),
	})
	code, out := e.postFields(t, nil, map[string][]byte{"a.json": body})
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, out)
	}
	got := decodePreview(t, out)
	if got.BackupID == "" {
		t.Fatalf("真实导入应返回 backup_id：%s", out)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "workbuddy-u1.json")); err != nil {
		t.Fatalf("导入未落盘：%v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/panel/api/accounts/transfer/rollback",
		strings.NewReader(`{"backup_id":"`+got.BackupID+`"}`))
	e.panel.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback code=%d body=%s", rec.Code, rec.Body)
	}
	var rb struct {
		OK      bool `json:"ok"`
		Removed int  `json:"removed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rb); err != nil {
		t.Fatal(err)
	}
	if !rb.OK || rb.Removed != 1 {
		t.Fatalf("rollback 结果 ok=%v removed=%d want true/1（%s）", rb.OK, rb.Removed, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "workbuddy-u1.json")); !os.IsNotExist(err) {
		t.Fatalf("回滚后凭据文件应已删除：err=%v", err)
	}
	if n := len(e.panel.cfg.Pool.List()); n != 0 {
		t.Fatalf("回滚后池应为空：%d", n)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/panel/api/accounts/transfer/rollback",
		strings.NewReader(`{"backup_id":"`+got.BackupID+`"}`))
	e.panel.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复回滚应 409：code=%d body=%s", rec.Code, rec.Body)
	}
}

// auth_dir 是相对路径时，同级目录会落到工作目录：必须退回 auth_dir 内的隐藏子目录，
// 否则备份会躺在进程 cwd 里（且和任何「文件系统根同级」的推断都无关）。
func TestTransferBackupRootFallsBackForRelativeAuthDir(t *testing.T) {
	p := New(Config{AuthDir: "auths"})
	if got := p.transferBackupRoot(); got != filepath.Join("auths", ".transfer-backups") {
		t.Fatalf("transferBackupRoot=%q want auths/.transfer-backups", got)
	}
	p = New(Config{AuthDir: "/var/lib/wb2api/auths"})
	if got := p.transferBackupRoot(); got != filepath.Join("/var/lib/wb2api", "account-transfer-backups") {
		t.Fatalf("transferBackupRoot=%q want /var/lib/wb2api/account-transfer-backups", got)
	}
}
