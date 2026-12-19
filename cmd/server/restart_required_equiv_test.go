package main

import (
	"slices"
	"testing"
)

// TestRestartRequiredQuotaScanModelsNilEqualsEmpty：旧配置缺键/null（nil 切片）与面板
// 空输入提交的 []（非 nil 空切片）语义相同（都不限白名单），不得报告需重启。
//
// 线上实案（2026-12-19）：config.json 的 pool.quota_scan_models 原为 null，面板每次保存
// 都提交 []，reflect.DeepEqual(nil, []string{}) 为 false → 右下角常驻「需重启生效：
// pool.quota_scan_models」，让用户误以为新开关不是热生效。
func TestRestartRequiredQuotaScanModelsNilEqualsEmpty(t *testing.T) {
	current, err := ParseConfig([]byte(`{"pool":{"quota_scan_models":null}}`))
	if err != nil {
		t.Fatal(err)
	}
	next, err := ParseConfig([]byte(`{"pool":{"quota_scan_models":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if fields := restartRequiredFields(current, next); slices.Contains(fields, "pool.quota_scan_models") {
		t.Fatalf("null 与 [] 语义相同，不应报告需重启：%v", fields)
	}

	// 缺键（也是 nil）→ [] 同理。
	missing, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if fields := restartRequiredFields(missing, next); slices.Contains(fields, "pool.quota_scan_models") {
		t.Fatalf("缺键与 [] 语义相同，不应报告需重启：%v", fields)
	}

	// 真实改动必须仍被报告（白名单只在启动装配期注入 scheduler）。
	changed, err := ParseConfig([]byte(`{"pool":{"quota_scan_models":["deepseek-v4.1-flash"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if fields := restartRequiredFields(current, changed); !slices.Contains(fields, "pool.quota_scan_models") {
		t.Fatalf("模型白名单真实变化必须报告需重启：%v", fields)
	}
}

// TestRestartRequiredModelIdleTimeoutNilEqualsEmpty：上一条同类的 map 字段（nil/缺键 vs
// 空对象），同样只在真实条目变化时才报告重启。
func TestRestartRequiredModelIdleTimeoutNilEqualsEmpty(t *testing.T) {
	current, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	next, err := ParseConfig([]byte(`{"upstream":{"model_idle_timeout_seconds":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if fields := restartRequiredFields(current, next); slices.Contains(fields, "upstream.model_idle_timeout_seconds") {
		t.Fatalf("nil 与空 map 语义相同，不应报告需重启：%v", fields)
	}
	changed, err := ParseConfig([]byte(`{"upstream":{"model_idle_timeout_seconds":{"deepseek-v4.1-flash":600}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if fields := restartRequiredFields(current, changed); !slices.Contains(fields, "upstream.model_idle_timeout_seconds") {
		t.Fatalf("model_idle_timeout_seconds 真实变化必须报告需重启：%v", fields)
	}
}
