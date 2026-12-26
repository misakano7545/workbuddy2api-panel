package panel

// issue #437：重新导入（覆盖已有账号）时本地备注不该被备份里的旧值/空值改掉；
// 本地没有备注时才采用备份带来的值。

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func importOneFile(t *testing.T, pn *Panel, uid, remark string) {
	t.Helper()
	entry := map[string]any{
		"uid": uid, "access_token": "new-at", "refresh_token": "new-rt",
		"expires_at": time.Now().Add(time.Hour).UnixMilli(),
	}
	if remark != "" {
		entry["remark"] = remark
	}
	raw, _ := json.Marshal([]map[string]any{entry})
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "accounts.json")
	fw.Write(raw)
	mw.Close()
	req := httptest.NewRequest("POST", "/panel/api/import/cockpit", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	pn.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
}

func TestImportOverwritePreservesLocalRemark(t *testing.T) {
	pn, pl, _ := importVerifyEnv(t, 1, func() (int, string) { return http.StatusOK, importRefreshOK })
	if !pl.SetRemark("u", "本地备注") {
		t.Fatal("prepare remark failed")
	}
	importOneFile(t, pn, "u", "备份旧备注")
	st, ok := pl.Status("u")
	if !ok || st.Remark != "本地备注" {
		t.Fatalf("覆盖导入改掉了本地备注：ok=%v remark=%q", ok, st.Remark)
	}
}

func TestImportOverwriteAdoptsRemarkWhenLocalEmpty(t *testing.T) {
	pn, pl, _ := importVerifyEnv(t, 1, func() (int, string) { return http.StatusOK, importRefreshOK })
	importOneFile(t, pn, "u", "备份备注")
	if st, ok := pl.Status("u"); !ok || st.Remark != "备份备注" {
		t.Fatalf("本地无备注时应采用备份备注：ok=%v remark=%q", ok, st.Remark)
	}
	// 备份里没带备注（note 也空）时同样不能清掉刚采纳的备注。
	importOneFile(t, pn, "u", "")
	if st, _ := pl.Status("u"); st.Remark != "备份备注" {
		t.Fatalf("无备注的备份清掉了本地备注：%q", st.Remark)
	}
}
