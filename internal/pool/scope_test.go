package pool

import "testing"

// 本文件覆盖号池分区的纯逻辑：值归一、serves 三条规则、开关语义。
// 选号路径的隔离验证在 scope_pick_test.go（需要构造 entry，见那里的 helper）。

func TestNormalizeScope(t *testing.T) {
	cases := map[string]Scope{
		"":       ScopeAny,
		"text":   ScopeText,
		"TEXT":   ScopeText,
		" text ": ScopeText,
		"media":  ScopeMedia,
		"Media":  ScopeMedia,
		"图片":     ScopeAny,
		"bogus":  ScopeAny,
	}
	for in, want := range cases {
		if got := normalizeScope(in); got != want {
			t.Errorf("normalizeScope(%q)=%q want %q", in, got, want)
		}
	}
}

func TestScopeServes(t *testing.T) {
	cases := []struct {
		acct, req Scope
		want      bool
		why       string
	}{
		{ScopeAny, ScopeText, true, "未分配号服务一切"},
		{ScopeAny, ScopeMedia, true, "未分配号服务一切"},
		{ScopeText, ScopeAny, true, "内部调用不限制"},
		{ScopeText, ScopeText, true, "同池"},
		{ScopeText, ScopeMedia, false, "文本号不接媒体"},
		{ScopeMedia, ScopeMedia, true, "同池"},
		{ScopeMedia, ScopeText, false, "媒体号不接文本"},
	}
	for _, c := range cases {
		if got := c.acct.serves(c.req); got != c.want {
			t.Errorf("%s.serves(%s)=%v want %v (%s)", c.acct, c.req, got, c.want, c.why)
		}
	}
}

func TestScopeString(t *testing.T) {
	if ScopeAny.String() != "any" {
		t.Errorf("ScopeAny.String()=%q, 空串在日志里看不出含义所以要显式 any", ScopeAny.String())
	}
	if ScopeText.String() != "text" || ScopeMedia.String() != "media" {
		t.Errorf("text/media 的 String 应原样")
	}
}

// TestScopePredFor 开关关闭或请求为 Any 时谓词恒真——这是零回归的保证。
func TestScopePredFor(t *testing.T) {
	textEntry := &entry{scope: ScopeText}
	mediaEntry := &entry{scope: ScopeMedia}

	if !scopePredFor(false, ScopeMedia)(textEntry) {
		t.Error("开关关闭时任何号都应可服务媒体")
	}
	if !scopePredFor(true, ScopeAny)(mediaEntry) {
		t.Error("请求为 Any 时不应过滤")
	}
	if scopePredFor(true, ScopeMedia)(textEntry) {
		t.Error("开关打开时文本号不应服务媒体")
	}
	if !scopePredFor(true, ScopeMedia)(mediaEntry) {
		t.Error("开关打开时媒体号应服务媒体")
	}
}

// TestSetPoolScope 非法值归一为 Any 而不是报错；未知 uid 返回 false。
func TestSetPoolScope(t *testing.T) {
	p := New("")
	if p.SetPoolScope("nope", ScopeText) {
		t.Error("未知 uid 应返回 false")
	}
}
