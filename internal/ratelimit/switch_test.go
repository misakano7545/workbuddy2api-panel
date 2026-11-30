package ratelimit

import (
	"path/filepath"
	"testing"
	"time"
)

func switchDeps() Deps {
	return Deps{
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
		Accounts: func() []Account {
			return []Account{
				{UID: "a", Realm: "cn", Credits: 10},
				{UID: "b", Realm: "cn", Credits: 10},
			}
		},
		Realms: func() []string { return []string{"cn"} },
		Models: func(string) []string { return []string{"m1", "m2"} },
		Rates:  func(string) map[string]string { return map[string]string{"m1": "1", "m2": "2"} },
		Usage: func(time.Duration) []UsageRow {
			return []UsageRow{
				{Realm: "cn", UID: "a", Model: "m1", Tokens: 60},
				{Realm: "cn", UID: "b", Model: "m1", Tokens: 10},
			}
		},
	}
}

func TestAccountOverrideAndPartialIsDisplayOnly(t *testing.T) {
	p := Policy{Default: Normalize(ModelLimit{
		Source: SourceManual, TokenQuotaPerAccount: 100,
		AccountOverrides: []AccountOverride{{UID: "a", Token: 50}},
		OnHit:            OnHitDegrade,
	})}
	v := Build(p, switchDeps())
	row := rowOf(t, v, "cn", "m1")
	if row.Quota.TokenPerPool != 150 {
		t.Fatalf("池级配额应按账号例外求和 = 150，得到 %d", row.Quota.TokenPerPool)
	}
	var a, b AccountRow
	for _, ar := range row.Accounts {
		if ar.UID == "a" {
			a = ar
		}
		if ar.UID == "b" {
			b = ar
		}
	}
	if a.QuotaTokens != 50 || b.QuotaTokens != 100 {
		t.Fatalf("单号例外没有落到账号行：a=%+v b=%+v", a, b)
	}
	if !a.Limited || b.Limited {
		t.Fatalf("只应 a 到线：a.Limited=%v b.Limited=%v", a.Limited, b.Limited)
	}
	if row.LimitState != "partial" {
		t.Fatalf("一个号到线应为 partial，得到 %q", row.LimitState)
	}
	if d := DecisionOf(row); d.Action != "" {
		t.Fatalf("partial 只跳过该号，不能整行降级/停派，得到 %+v", d)
	}
}

func TestTrackerExcludedAccountsAndOrder(t *testing.T) {
	tr := NewTracker(TrackerConfig{Path: filepath.Join(t.TempDir(), "limits.json"), Deps: switchDeps()})
	_, err := tr.Save(Policy{Default: Normalize(ModelLimit{
		Source: SourceManual, TokenQuotaPerAccount: 100,
		AccountOverrides: []AccountOverride{{UID: "a", Token: 50}},
		LimitOrder:       OrderModelFirst,
	})})
	if err != nil {
		t.Fatal(err)
	}
	ex := tr.ExcludedAccounts("cn", "m1")
	if !ex["a"] || ex["b"] {
		t.Fatalf("排除集应只含 a，得到 %+v", ex)
	}
	if !tr.AccountQuotaExceeded("cn", "m1", "a") || tr.AccountQuotaExceeded("cn", "m1", "b") {
		t.Fatal("账号配额判定不对")
	}
	if got := tr.LimitOrder("cn", "m1"); got != OrderModelFirst {
		t.Fatalf("order = %q, want model_first", got)
	}
	if tr.LocalQuotaExhausted("cn", "m1") {
		t.Fatal("只有 a 到线，不应判全满")
	}
	if got := tr.RoutableAccounts("cn", "m1"); got != 2 {
		t.Fatalf("可路由账号数 = %d, want 2", got)
	}
	if got := tr.RoutableAccounts("cn", "unknown"); got != 0 {
		t.Fatalf("未知模型可路由账号数 = %d, want 0", got)
	}
}

func TestSetLimitOrderDefaultAndOverride(t *testing.T) {
	tr := NewTracker(TrackerConfig{Path: filepath.Join(t.TempDir(), "limits.json"), Deps: switchDeps()})
	if _, err := tr.SetLimitOrder("", "", OrderModelFirst); err != nil {
		t.Fatal(err)
	}
	if got := EffectiveLimit(tr.Policy(), "cn", "m1").LimitOrder; got != OrderModelFirst {
		t.Fatalf("默认 order = %q, want model_first", got)
	}
	if _, err := tr.SetLimitOrder("cn", "m1", OrderAccountFirst); err != nil {
		t.Fatal(err)
	}
	if got := EffectiveLimit(tr.Policy(), "cn", "m1").LimitOrder; got != OrderAccountFirst {
		t.Fatalf("覆盖 order = %q, want account_first", got)
	}
	if got := EffectiveLimit(tr.Policy(), "cn", "m2").LimitOrder; got != OrderModelFirst {
		t.Fatalf("未覆盖模型应继承 model_first，得到 %q", got)
	}
}
