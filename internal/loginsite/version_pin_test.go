package loginsite

import "testing"

// TestVersionConstantsPinShippedDistro 用**字面量**钉住当前分发包的版本段，
// 不引用常量自身（TestEndpointHeaders 的 wantUA 是从常量拼的，常量写错它也跟着错，
// 抓不出漂移）。
//
// 依据 2026-12-25 本机分发包静态拆包：
//   - 国际版 WorkBuddy AI 5.13.4：install-manifest appVersion = 5.13.4、
//     cli/product.json genieVersion = 5.13.4、cli/package.json @genie/agent-cli = 2.185.0
//     （5.12.5 的 2.181.0 → 2.185.0，与国内版并档）。
//   - 国内版 WorkBuddy 5.13.2：appVersion = 5.13.2、genieVersion = 5.13.2、
//     @genie/agent-cli = 2.185.0（与 5.13.1 同档）。
func TestVersionConstantsPinShippedDistro(t *testing.T) {
	cases := []struct{ name, got, want string }{
		{"ClientVersionWorkBuddyCN", ClientVersionWorkBuddyCN, "5.13.2"},
		{"ClientVersionWorkBuddyGL", ClientVersionWorkBuddyGL, "5.13.4"},
		{"ClientVersionBuiltinCLICN", ClientVersionBuiltinCLICN, "2.185.0"},
		{"ClientVersionBuiltinCLIGL", ClientVersionBuiltinCLIGL, "2.185.0"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %q want %q（按当前分发包重新取证后再改）", c.name, c.got, c.want)
		}
	}
}

// TestSiteUserAgentLiteral 三条端点 UA 的最终串，同样用字面量钉住。
// CN 默认档为 CLI 2.191.3，桌面 5.13.2 仅作 workbuddy 回退档。
func TestSiteUserAgentLiteral(t *testing.T) {
	const (
		cnUA    = "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0"
		cliCNUA = "CLI/2.191.3 CodeBuddy/2.191.3"
		glUA    = "workbuddy-ai/5.13.4 workbuddy-ai/5.13.4 CLI/2.185.0"
	)
	for _, c := range []struct {
		site Site
		want string
	}{
		{For(SiteCN), cliCNUA},
		{ForCNProtocol("workbuddy"), cnUA},
		{For(SiteIntl), glUA},
		{For(SiteWorkBuddy), glUA},
	} {
		if got := c.site.userAgent(); got != c.want {
			t.Errorf("%s UA=%q want %q", c.site.ID, got, c.want)
		}
	}
}

// TestAuthURLVersionLiteral 授权链接的 version 参数取包版本（真机同源）。
func TestAuthURLVersionLiteral(t *testing.T) {
	const base = "https://example.com/login?platform=CLI&state=abc"
	for _, c := range []struct {
		site Site
		want string
	}{
		{For(SiteCN), "2.191.3"},
		{ForCNProtocol("workbuddy"), "5.13.2"},
		{For(SiteIntl), "5.13.4"},
		{For(SiteWorkBuddy), "5.13.4"},
	} {
		got := DecorateAuthURL(base, c.site, "", "")
		if !containsParam(t, got, "version", c.want) {
			t.Errorf("%s 授权链接 version 不是 %q: %s", c.site.ID, c.want, got)
		}
	}
}
