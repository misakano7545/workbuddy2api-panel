package pool

import (
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func mkRealm(uid, realm string) *auth.Auth {
	a := &auth.Auth{UID: uid}
	auth.BackfillRealmFor(a, realm)
	return a
}

// Status 透出在途上限的用例。
//
// 为什么值得单测：这个字段是面板「3 / 3 满」判定的唯一依据。若 realm 分档拿错，
// 面板会把没满的号标红、或把真满的号标正常 —— 两种都误导排查方向。

// TestStatusInFlightMaxFollowsRealm 上限按 realm 分档：global 走独立档，其余走默认。
func TestStatusInFlightMaxFollowsRealm(t *testing.T) {
	p := New("")
	p.Add(mkRealm("cn1", "cn"))
	p.Add(mkRealm("g1", "global"))
	p.SetMaxInFlight(5)
	p.SetMaxInFlightGlobal(2)

	get := func(uid string) int {
		s, ok := p.Status(uid)
		if !ok {
			t.Fatalf("uid %s 不在 Status 里", uid)
		}
		return s.InFlightMax
	}

	if got := get("cn1"); got != 5 {
		t.Fatalf("cn 上限 = %d, want 5", got)
	}
	if got := get("g1"); got != 2 {
		t.Fatalf("global 上限 = %d, want 2（应走独立分档）", got)
	}
}

// TestStatusInFlightMaxUnlimited 未设上限时透出 0（面板据此只显示数字不带分母）。
func TestStatusInFlightMaxUnlimited(t *testing.T) {
	p := New("")
	p.Add(mkRealm("cn1", "cn"))
	p.SetMaxInFlight(0) // 0 = 不限

	s, ok := p.Status("cn1")
	if !ok {
		t.Fatal("账号应在 Status 里")
	}
	if s.InFlightMax != 0 {
		t.Fatalf("不限时 InFlightMax = %d, want 0", s.InFlightMax)
	}
}
