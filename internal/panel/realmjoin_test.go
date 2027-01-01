package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func realmJoinCall(t *testing.T, pn *Panel, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/panel/api/realm_join", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	pn.ServeHTTP(rec, req)
	return rec
}

func realmJoinResp(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	return m
}

// 启用：没有 cn←global 规则时追加一条默认规则；其它规则原样保留。
func TestSetRealmJoinCreatesRule(t *testing.T) {
	var saved map[string]any
	saveCalled := 0
	pn := New(Config{
		Version: "test", APIKey: "k",
		LoadConfig: func() (any, error) {
			return map[string]any{
				"pool": map[string]any{
					"other_pool_key": "keep",
					"realm_pool_join": []any{
						map[string]any{"to_realm": "global", "from_realm": "cn", "models": []any{"glm-5.2"}, "max_share": 0.2},
					},
				},
			}, nil
		},
		SaveConfig: func(raw []byte) ([]string, error) {
			saveCalled++
			if err := json.Unmarshal(raw, &saved); err != nil {
				return nil, err
			}
			return nil, nil
		},
	})
	rec := realmJoinCall(t, pn, `{"model":"cn:deepseek-v4.1-flash","enabled":true}`)
	resp := realmJoinResp(t, rec)
	if resp["ok"] != true || resp["model"] != "deepseek-v4.1-flash" || resp["enabled"] != true || resp["catch_all"] != false {
		t.Fatalf("resp=%v", resp)
	}
	if saveCalled != 1 {
		t.Fatalf("saveCalled=%d want 1", saveCalled)
	}
	poolSec, _ := saved["pool"].(map[string]any)
	rules, _ := poolSec["realm_pool_join"].([]any)
	if len(rules) != 2 {
		t.Fatalf("rules=%v want 2", rules)
	}
	other, _ := rules[0].(map[string]any)
	if other["to_realm"] != "global" || other["from_realm"] != "cn" {
		t.Fatalf("其它规则被改写：%v", other)
	}
	added, _ := rules[1].(map[string]any)
	if added["to_realm"] != "cn" || added["from_realm"] != "global" {
		t.Fatalf("新规则域不对：%v", added)
	}
	models, _ := added["models"].([]any)
	if len(models) != 1 || models[0] != "deepseek-v4.1-flash" {
		t.Fatalf("新规则 models=%v", added["models"])
	}
	if added["max_share"] != 0.15 {
		t.Fatalf("新规则 max_share=%v want 0.15", added["max_share"])
	}
}

// 追加第二个模型：去重、保序、保留原规则 max_share；再启用一次不重复。
func TestSetRealmJoinAppendsModel(t *testing.T) {
	var saved map[string]any
	cur := any(map[string]any{"pool": map[string]any{"realm_pool_join": []any{
		map[string]any{"to_realm": "cn", "from_realm": "global", "models": []any{"deepseek-v4.1-flash"}, "max_share": 0.3},
	}}})
	pn := New(Config{
		Version: "test", APIKey: "k",
		LoadConfig: func() (any, error) { return cur, nil },
		SaveConfig: func(raw []byte) ([]string, error) {
			if err := json.Unmarshal(raw, &saved); err != nil {
				return nil, err
			}
			cur = saved
			return nil, nil
		},
	})
	rec := realmJoinCall(t, pn, `{"model":"cn:glm-5.2","enabled":true}`)
	resp := realmJoinResp(t, rec)
	gotModels := resp["models"].([]any)
	if len(gotModels) != 2 || gotModels[0] != "deepseek-v4.1-flash" || gotModels[1] != "glm-5.2" {
		t.Fatalf("resp models=%v", gotModels)
	}
	poolSec, _ := saved["pool"].(map[string]any)
	rules, _ := poolSec["realm_pool_join"].([]any)
	m := rules[0].(map[string]any)
	if m["max_share"] != 0.3 {
		t.Fatalf("max_share 被改写：%v", m)
	}
	ms, _ := m["models"].([]any)
	if len(ms) != 2 || ms[0] != "deepseek-v4.1-flash" || ms[1] != "glm-5.2" {
		t.Fatalf("models=%v", ms)
	}
	// 重复启用同一模型不产生重复项。
	rec = realmJoinCall(t, pn, `{"model":"deepseek-v4.1-flash","enabled":true}`)
	resp = realmJoinResp(t, rec)
	if got := resp["models"].([]any); len(got) != 2 {
		t.Fatalf("重复启用后 models=%v", got)
	}
}

// 禁用：从所有 cn←global 规则删掉该模型，删空的规则移除，其它规则保留。
func TestSetRealmJoinDisablesAndRemovesEmptyRule(t *testing.T) {
	var saved map[string]any
	pn := New(Config{
		Version: "test", APIKey: "k",
		LoadConfig: func() (any, error) {
			return map[string]any{"pool": map[string]any{"realm_pool_join": []any{
				map[string]any{"to_realm": "cn", "from_realm": "global", "models": []any{"glm-5.2", "deepseek-v4.1-flash"}, "max_share": 0.2},
				map[string]any{"to_realm": "cn", "from_realm": "global", "models": []any{"glm-5.2"}, "max_share": 0.1},
				map[string]any{"to_realm": "global", "from_realm": "cn", "models": []any{"glm-5.2"}, "max_share": 0.2},
			}}}, nil
		},
		SaveConfig: func(raw []byte) ([]string, error) {
			if err := json.Unmarshal(raw, &saved); err != nil {
				return nil, err
			}
			return nil, nil
		},
	})
	rec := realmJoinCall(t, pn, `{"model":"cn:glm-5.2","enabled":false}`)
	resp := realmJoinResp(t, rec)
	if resp["enabled"] != false || resp["catch_all"] != false {
		t.Fatalf("resp=%v", resp)
	}
	if got := resp["models"].([]any); len(got) != 1 || got[0] != "deepseek-v4.1-flash" {
		t.Fatalf("resp models=%v", got)
	}
	poolSec, _ := saved["pool"].(map[string]any)
	rules, _ := poolSec["realm_pool_join"].([]any)
	if len(rules) != 2 {
		t.Fatalf("rules=%v want 2", rules)
	}
	first, _ := rules[0].(map[string]any)
	ms, _ := first["models"].([]any)
	if len(ms) != 1 || ms[0] != "deepseek-v4.1-flash" {
		t.Fatalf("first rule models=%v", ms)
	}
	last, _ := rules[1].(map[string]any)
	if last["to_realm"] != "global" || last["from_realm"] != "cn" {
		t.Fatalf("其它域规则被改写/移除：%v", last)
	}
}

// catch-all（models 为空/缺失）：启用直接 ok 不改配置；关闭 400 要求先收窄。
func TestSetRealmJoinCatchAll(t *testing.T) {
	for _, tc := range []struct {
		name, rule string
		ruleMap    func() map[string]any
	}{
		{"empty", `[]`, func() map[string]any {
			return map[string]any{"to_realm": "cn", "from_realm": "global", "models": []any{}}
		}},
		{"missing", `null`, func() map[string]any {
			return map[string]any{"to_realm": "cn", "from_realm": "global"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := false
			pn := New(Config{
				Version: "test", APIKey: "k",
				LoadConfig: func() (any, error) {
					return map[string]any{"pool": map[string]any{"realm_pool_join": []any{tc.ruleMap()}}}, nil
				},
				SaveConfig: func([]byte) ([]string, error) { saved = true; return nil, nil },
			})
			rec := realmJoinCall(t, pn, `{"model":"cn:glm-5.2","enabled":true}`)
			resp := realmJoinResp(t, rec)
			if resp["catch_all"] != true || saved {
				t.Fatalf("catch-all 启用应直接 ok 不落盘：resp=%v saved=%v", resp, saved)
			}
			rec = realmJoinCall(t, pn, `{"model":"cn:glm-5.2","enabled":false}`)
			if rec.Code != http.StatusBadRequest || saved {
				t.Fatalf("catch-all 关闭应 400 不落盘：code=%d saved=%v body=%s", rec.Code, saved, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "收窄 models") {
				t.Fatalf("错误文案没提示收窄 models：%s", rec.Body.String())
			}
		})
	}
}

// 非法输入（空/非 cn 前缀/空裸名/坏 JSON）一律 400 且不保存。
func TestSetRealmJoinRejectsInvalid(t *testing.T) {
	for _, body := range []string{
		`{"model":"","enabled":true}`,
		`{"model":"global:glm-5.2","enabled":true}`,
		`{"model":"cn:","enabled":true}`,
		`{"model":"eu:glm-5.2","enabled":true}`,
		`not-json`,
	} {
		saved := false
		pn := New(Config{
			Version: "test", APIKey: "k",
			LoadConfig: func() (any, error) { return map[string]any{}, nil },
			SaveConfig: func([]byte) ([]string, error) { saved = true; return nil, nil },
		})
		rec := realmJoinCall(t, pn, body)
		if rec.Code != http.StatusBadRequest || saved {
			t.Errorf("body=%s code=%d saved=%v body=%s", body, rec.Code, saved, rec.Body.String())
		}
	}
}

// 配置读写不可用 → 501。
func TestSetRealmJoinNotImplemented(t *testing.T) {
	load := func() (any, error) { return map[string]any{}, nil }
	save := func([]byte) ([]string, error) { return nil, nil }
	for _, pn := range []*Panel{
		New(Config{Version: "test", APIKey: "k", SaveConfig: save}),
		New(Config{Version: "test", APIKey: "k", LoadConfig: load}),
	} {
		rec := realmJoinCall(t, pn, `{"model":"cn:glm-5.2","enabled":true}`)
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("code=%d want 501 body=%s", rec.Code, rec.Body.String())
		}
	}
}

// LoadConfig 出错 → 500，不影响其它。
func TestSetRealmJoinLoadError(t *testing.T) {
	pn := New(Config{
		Version: "test", APIKey: "k",
		LoadConfig: func() (any, error) { return nil, errors.New("broken config") },
		SaveConfig: func([]byte) ([]string, error) { return nil, nil },
	})
	rec := realmJoinCall(t, pn, `{"model":"cn:glm-5.2","enabled":true}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code=%d want 500 body=%s", rec.Code, rec.Body.String())
	}
}

// withLiveFlags：cn 条目带 realm_join_available（同名 global 是否在本次列表）与
// realm_join（当前配置是否覆盖该裸名）；每次现读 LoadConfig，失败时全 false。
func TestWithLiveFlagsRealmJoin(t *testing.T) {
	calls := 0
	pn := New(Config{
		LoadConfig: func() (any, error) {
			calls++
			return map[string]any{"pool": map[string]any{"realm_pool_join": []any{
				map[string]any{"to_realm": "cn", "from_realm": "global", "models": []any{"deepseek-v4.1-flash"}},
			}}}, nil
		},
	})
	entries := []map[string]any{
		{"id": "cn:deepseek-v4.1-flash"},
		{"id": "cn:glm-5.2"},
		{"id": "cn:only-cn"},
		{"id": "global:deepseek-v4.1-flash"},
		{"id": "global:glm-5.2"},
	}
	got := pn.withLiveFlags(entries)
	if calls != 1 {
		t.Fatalf("LoadConfig calls=%d want 1", calls)
	}
	if got[0]["realm_join_available"] != true || got[0]["realm_join"] != true {
		t.Fatalf("cn:deepseek 应可用且已借调：%v", got[0])
	}
	if got[1]["realm_join_available"] != true || got[1]["realm_join"] != false {
		t.Fatalf("cn:glm 应可用但未借调：%v", got[1])
	}
	if got[2]["realm_join_available"] != false || got[2]["realm_join"] != false {
		t.Fatalf("cn:only-cn 无 global 同名应不可用：%v", got[2])
	}
	if _, has := got[3]["realm_join"]; has {
		t.Fatalf("global 条目不填 realm_join 字段：%v", got[3])
	}

	// catch-all 覆盖所有 cn 模型。
	pnCatch := New(Config{LoadConfig: func() (any, error) {
		return map[string]any{"pool": map[string]any{"realm_pool_join": []any{
			map[string]any{"to_realm": "cn", "from_realm": "global"},
		}}}, nil
	}})
	gotCatch := pnCatch.withLiveFlags([]map[string]any{{"id": "cn:glm-5.2"}, {"id": "global:glm-5.2"}})
	if gotCatch[0]["realm_join"] != true {
		t.Fatalf("catch-all 下 cn:glm 应为已借调：%v", gotCatch[0])
	}

	// LoadConfig 失败：全部 false，列表照常返回。
	pnErr := New(Config{LoadConfig: func() (any, error) { return nil, errors.New("boom") }})
	gotErr := pnErr.withLiveFlags([]map[string]any{{"id": "cn:glm-5.2"}, {"id": "global:glm-5.2"}})
	if gotErr[0]["realm_join"] != false || gotErr[0]["realm_join_available"] != true {
		t.Fatalf("LoadConfig 失败应全部 false：%v", gotErr[0])
	}
}
