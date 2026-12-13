package panel

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
)

// issue #287：批量导出账号。导出的文件必须能被本仓自己的导入解析器原样吃回去
// （跨实例迁移是唯一真实用途），所以断言的是 decodeCockpitAccounts 的往返结果。
func TestAccountsExportRoundTripsThroughImport(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"workbuddy-u1.json": `{"accessToken":"at-1","refreshToken":"rt-1","uid":"u1","domain":"www.codebuddy.cn","expiresAt":1800000000}`,
		"workbuddy-g1.json": `{"accessToken":"at-2","refreshToken":"rt-2","uid":"g1","domain":"www.workbuddy.ai","enterpriseId":"e-1"}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	p := New(Config{AuthDir: dir})
	rec := httptest.NewRecorder()
	p.accountsExport(rec, httptest.NewRequest("GET", "/panel/api/accounts/export", nil))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd == "" || cd[:10] != "attachment" {
		t.Fatalf("Content-Disposition = %q（要靠它触发下载）", cd)
	}

	accts, err := decodeCockpitAccounts(rec.Body.Bytes())
	if err != nil {
		t.Fatalf("导出的文件导入侧解不开：%v（body=%s）", err, rec.Body)
	}
	if len(accts) != 2 {
		t.Fatalf("往返后 %d 个账号，want 2：%s", len(accts), rec.Body)
	}
	// 按 uid 排序，凭证与域都得在
	u1, g1 := accts[0], accts[1]
	if u1.UID != "g1" || u1.AccessToken != "at-2" || u1.RefreshToken != "rt-2" ||
		u1.EnterpriseID != "e-1" || u1.Domain != "www.workbuddy.ai" {
		t.Errorf("global 号往返丢了字段：%+v", u1)
	}
	if g1.UID != "u1" || g1.AccessToken != "at-1" || g1.RefreshToken != "rt-1" || g1.ExpiresAt != 1800000000 {
		t.Errorf("cn 号往返丢了字段：%+v", g1)
	}
}

// 按号导出 + ZIP：uids 只导子集，zip 里每号一个 JSON 加 _manifest.tsv，
// 分组/备注一并带走；未知 uid 整体 400，不静默少导。
func TestAccountsExportSubsetZipAndLabels(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"workbuddy-u1.json": `{"accessToken":"at-1","refreshToken":"rt-1","uid":"u1","domain":"www.codebuddy.cn","expiresAt":1800000000}`,
		"workbuddy-u2.json": `{"accessToken":"at-2","refreshToken":"rt-2","uid":"u2","domain":"www.codebuddy.cn","expiresAt":1800000000}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := New(Config{AuthDir: dir, Pool: pool.New("")})
	p.cfg.Pool.Add(&auth.Auth{UID: "u1", AccessToken: "at-1", RefreshToken: "rt-1",
		ExpiresAt: 1800000000, FilePath: filepath.Join(dir, "workbuddy-u1.json")})
	if !p.cfg.Pool.SetGroup("u1", "组A") || !p.cfg.Pool.SetRemark("u1", "备注一") {
		t.Fatal("准备标签失败")
	}

	rec := httptest.NewRecorder()
	p.accountsExport(rec, httptest.NewRequest("GET", "/panel/api/accounts/export?uids=u1&format=zip", nil))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type=%q want application/zip", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasSuffix(cd, `.zip"`) {
		t.Fatalf("Content-Disposition=%q 应是 .zip", cd)
	}

	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("导出不是合法 ZIP：%v", err)
	}
	members := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		members[f.Name] = data
	}
	if len(members) != 2 {
		t.Fatalf("ZIP 成员=%v want 2（1 号 + manifest）", members)
	}
	acct, ok := members["workbuddy-001.json"]
	if !ok {
		t.Fatalf("缺 workbuddy-001.json：%v", members)
	}
	list, err := decodeCockpitAccounts(acct)
	if err != nil || len(list) != 1 {
		t.Fatalf("ZIP 成员不是可导入账号：err=%v list=%v", err, list)
	}
	if list[0].UID != "u1" || list[0].Group != "组A" || list[0].Remark != "备注一" {
		t.Fatalf("标签没随包带走：%+v", list[0])
	}
	manifest := string(members["_manifest.tsv"])
	for _, want := range []string{"file\tuid\tnickname\trealm\tgroup\tremark", "workbuddy-001.json\tu1", "组A", "备注一"} {
		if !strings.Contains(manifest, want) {
			t.Fatalf("_manifest.tsv 缺 %q：%s", want, manifest)
		}
	}

	rec = httptest.NewRecorder()
	p.accountsExport(rec, httptest.NewRequest("GET", "/panel/api/accounts/export?uids=u1,nope", nil))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "nope") {
		t.Fatalf("未知 uid 应整体 400 并点名：code=%d %s", rec.Code, rec.Body)
	}
}
