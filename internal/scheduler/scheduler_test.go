package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/cst"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// schedFor 只让 cfg 显式配了小时数的那几类参与：New 会给未配的补默认整点
// （activity 10 点 / keepalive 22 点等），不静音就会把断言撑满与用例无关的类别。
func schedFor(cfg Config) *Scheduler {
	if len(cfg.CheckinHours) == 0 {
		cfg.CheckinDisabled = true
	}
	if len(cfg.TravelHours) == 0 {
		cfg.TravelDisabled = true
	}
	if len(cfg.ActivityHours) == 0 {
		cfg.ActivityDisabled = true
	}
	if len(cfg.KeepaliveHours) == 0 {
		cfg.KeepaliveDisabled = true
	}
	if len(cfg.GrowthHours) == 0 {
		cfg.GrowthDisabled = true
	}
	return New(cfg)
}

// 启动补跑（missedToday）：今天时点全过 → 补；今天还有更晚的时点 → 不补。
func TestMissedToday(t *testing.T) {
	cases := []struct {
		name string
		now  time.Time
		cfg  Config
		want []taskKind
	}{
		{"今天的时点已过 → 补", time.Date(2026, 10, 15, 10, 0, 0, 0, cst.Loc),
			Config{CheckinHours: []int{9}}, []taskKind{taskCheckin}},
		{"今天还有更晚的时点 → 不补（当天照常会跑，补跑是多余的）", time.Date(2026, 10, 15, 10, 0, 0, 0, cst.Loc),
			Config{CheckinHours: []int{9, 21}}, nil},
		{"时点还没到 → 不补", time.Date(2026, 10, 15, 10, 0, 0, 0, cst.Loc),
			Config{CheckinHours: []int{11}}, nil},
		{"禁用任务不进候选", time.Date(2026, 10, 15, 10, 0, 0, 0, cst.Loc),
			Config{CheckinHours: []int{9}, CheckinDisabled: true, TravelHours: []int{8}}, []taskKind{taskTravel}},
		{"多类一起补", time.Date(2026, 10, 15, 10, 0, 0, 0, cst.Loc),
			Config{CheckinHours: []int{9}, TravelHours: []int{8}, KeepaliveHours: []int{7}, GrowthHours: []int{11}},
			[]taskKind{taskCheckin, taskTravel, taskKeepalive}},
		{"跨年：12/31 的时点已过 → 补", time.Date(2026, 12, 31, 10, 0, 0, 0, cst.Loc),
			Config{CheckinHours: []int{1}}, []taskKind{taskCheckin}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := schedFor(c.cfg).missedToday(c.now)
			if len(got) != len(c.want) {
				t.Fatalf("missed=%v want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("missed=%v want %v", got, c.want)
				}
			}
		})
	}
}

// nextWake 与 missedToday 必须共用同一套「有哪些任务族」口径：新增任务族漏改一处，
// 排程或补跑会静默少一类（正是「同一件事两套纪律」那类缺口）。
func TestEnabledSlotsSingleSourceOfTruth(t *testing.T) {
	now := time.Date(2026, 10, 15, 10, 0, 0, 0, cst.Loc)
	all := Config{
		CheckinHours: []int{9}, TravelHours: []int{8}, ActivityHours: []int{7},
		KeepaliveHours: []int{6}, GrowthHours: []int{4},
	}
	if got := New(all).enabledSlots(now); len(got) != 5 {
		t.Fatalf("启用任务族应为 5 类，got %d: %v", len(got), got)
	}
	if got := New(all).missedToday(now); len(got) != 5 {
		t.Fatalf("时点全过时 5 类都应补跑，got %v", got)
	}
}

// Run 启动时必须真的把「今天已过时点」的任务补一轮（不只是算出来）。
func TestRunCatchesUpMissedSlots(t *testing.T) {
	f := &fakeUpstream{}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}

	// 取「今天已经过去」的整点：CST 当前的上一小时（CST 00:xx 时取 0 点，其 00:00 也已过）。
	//
	// 必须用 cst.Now() 取小时：排程把小时数解释成 CST 时点（nextFireKind 用 cst.Loc），
	// 而 CI runner 在 UTC。用宿主的 time.Now().Hour() 时，UTC 16:00–23:59 期间取到的
	// 小时在 CST 是「今天还没到」，missedToday 判不出补跑，断言必然失败
	// （binaries #317 实测：UTC 16:13 失败，此前所有 run 都在 15:42 UTC 之前）。
	past := cst.Now().Hour() - 1
	if past < 0 {
		past = 0
	}
	s := New(Config{
		Pool: p, Upstream: up, CheckinHours: []int{past},
		TravelDisabled: true, ActivityDisabled: true, KeepaliveDisabled: true,
	})
	old := wakeupGraceDelay
	wakeupGraceDelay = 0 // 测试不等启动宽限
	defer func() { wakeupGraceDelay = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	// 补跑在 Run 进入主循环之前派发；命中即退出，不等固定时长。
	deadline := time.Now().Add(10 * time.Second)
	for f.checkinCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if n := f.checkinCalls.Load(); n == 0 {
		t.Fatal("启动补跑未触发签到（今天的时点已过，应补一轮）")
	}
}

func TestNextFire(t *testing.T) {
	loc := cst.Loc
	now := time.Date(2026, 7, 27, 10, 0, 0, 0, loc)
	next := nextFire(now, []int{9, 21})
	if next.Hour() != 21 || next.Day() != 27 {
		t.Errorf("next=%v want 21:00 same day", next)
	}
	now = time.Date(2026, 7, 27, 22, 0, 0, 0, loc)
	next = nextFire(now, []int{9, 21})
	if next.Hour() != 9 || next.Day() != 28 {
		t.Errorf("next=%v want 09:00 next day", next)
	}
	now = time.Date(2026, 7, 27, 9, 0, 0, 0, loc)
	next = nextFire(now, []int{9})
	if next.Day() != 28 {
		t.Errorf("exact match should roll to next day: %v", next)
	}
}

func TestNextFireMergesSchedules(t *testing.T) {
	now := time.Date(2026, 7, 27, 20, 0, 0, 0, cst.Loc)
	next := nextFire(now, []int{9, 21, 22})
	if next.Hour() != 21 {
		t.Errorf("next=%v want 21 (earliest of 21/22)", next)
	}
}

// TestNextWakeKeepaliveOnly 签到已过点时按保活整点唤醒。
func TestNextWakeKeepaliveOnly(t *testing.T) {
	s := New(Config{CheckinHours: []int{9}, KeepaliveHours: []int{22},
		TravelDisabled: true, ActivityDisabled: true})
	at, kinds := s.nextWake(time.Date(2026, 9, 11, 20, 0, 0, 0, cst.Loc))
	if want := time.Date(2026, 9, 11, 22, 0, 0, 0, cst.Loc); !at.Equal(want) {
		t.Errorf("next=%v want %v", at, want)
	}
	if len(kinds) != 1 || kinds[0] != taskKeepalive {
		t.Errorf("kinds=%v want [keepalive]", kinds)
	}
}

// TestNextWakeSameInstantFiresAll 签到与保活配到同一整点时两类任务都要执行。
func TestNextWakeSameInstantFiresAll(t *testing.T) {
	s := New(Config{
		CheckinHours:     []int{9, 22},
		TravelHours:      []int{}, // 禁用旅行时点干扰（仅测签到+保活同整点）
		ActivityHours:    []int{}, // 禁用活跃时点干扰
		KeepaliveHours:   []int{22},
		TravelDisabled:   true,
		ActivityDisabled: true,
	})
	at, kinds := s.nextWake(time.Date(2026, 9, 11, 21, 30, 0, 0, cst.Loc))
	if want := time.Date(2026, 9, 11, 22, 0, 0, 0, cst.Loc); !at.Equal(want) {
		t.Errorf("next=%v want %v", at, want)
	}
	if !hasKind(kinds, taskCheckin) || !hasKind(kinds, taskKeepalive) {
		t.Errorf("kinds=%v want checkin+keepalive（同一时刻两任务）", kinds)
	}

	// 22 点过后下一次是次日 09:00，且只含签到（旅行/活跃已禁用）。
	at, kinds = s.nextWake(time.Date(2026, 9, 11, 22, 30, 0, 0, cst.Loc))
	if want := time.Date(2026, 9, 12, 9, 0, 0, 0, cst.Loc); !at.Equal(want) {
		t.Errorf("next=%v want %v", at, want)
	}
	if len(kinds) != 1 || kinds[0] != taskCheckin {
		t.Errorf("kinds=%v want [checkin]", kinds)
	}
}

// TestNextWakeNothingScheduled 两类任务全空时返回零值，Run 只等退出信号。
func TestNextWakeNothingScheduled(t *testing.T) {
	s := &Scheduler{cfg: Config{}}
	at, kinds := s.nextWake(time.Now())
	if !at.IsZero() || len(kinds) != 0 {
		t.Errorf("at=%v kinds=%v want zero/nil", at, kinds)
	}
}

// TestNextWakeCheckinDisabled 显式禁用签到后，排程里不再有签到时点（保活照常）。
func TestNextWakeCheckinDisabled(t *testing.T) {
	s := New(Config{CheckinDisabled: true, CheckinHours: []int{9, 21}, KeepaliveHours: []int{22},
		TravelDisabled: true, ActivityDisabled: true})
	at, kinds := s.nextWake(time.Date(2026, 9, 11, 20, 0, 0, 0, cst.Loc))
	if want := time.Date(2026, 9, 11, 22, 0, 0, 0, cst.Loc); !at.Equal(want) {
		t.Errorf("next=%v want %v（不应再有 21 点签到）", at, want)
	}
	if len(kinds) != 1 || kinds[0] != taskKeepalive {
		t.Errorf("kinds=%v want [keepalive]", kinds)
	}
}

// TestNextWakeKeepaliveDisabled 显式禁用保活后，排程里不再有保活时点（签到照常）。
func TestNextWakeKeepaliveDisabled(t *testing.T) {
	s := New(Config{KeepaliveDisabled: true, CheckinHours: []int{9, 21}, KeepaliveHours: []int{22},
		TravelDisabled: true, ActivityDisabled: true})
	at, kinds := s.nextWake(time.Date(2026, 9, 11, 20, 0, 0, 0, cst.Loc))
	if want := time.Date(2026, 9, 11, 21, 0, 0, 0, cst.Loc); !at.Equal(want) {
		t.Errorf("next=%v want %v（不应再有 22 点保活）", at, want)
	}
	if len(kinds) != 1 || kinds[0] != taskCheckin {
		t.Errorf("kinds=%v want [checkin]", kinds)
	}
}

// TestNextWakeBothDisabledNothingScheduled 五类任务都显式禁用 → 无可唤醒时点。
func TestNextWakeBothDisabledNothingScheduled(t *testing.T) {
	s := New(Config{
		CheckinDisabled:   true,
		TravelDisabled:    true,
		ActivityDisabled:  true,
		KeepaliveDisabled: true,
		GrowthDisabled:    true,
		CheckinHours:      []int{9, 21},
		KeepaliveHours:    []int{22},
	})
	at, kinds := s.nextWake(time.Now())
	if !at.IsZero() || len(kinds) != 0 {
		t.Errorf("at=%v kinds=%v want zero/nil", at, kinds)
	}
}

// TestRunAllDisabledNoSpinNoCalls 四类任务全禁用：Run 不空转（只等退出信号），
// 且不能触发任何上游请求。
func TestRunAllDisabledNoSpinNoCalls(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "no upstream call expected", 404)
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{
		HTTP:          srv.Client(),
		ChatBaseCN:    srv.URL,
		BillingBaseCN: srv.URL,
	}
	s := New(Config{
		Pool:              p,
		Upstream:          up,
		CheckinDisabled:   true,
		TravelDisabled:    true,
		ActivityDisabled:  true,
		KeepaliveDisabled: true,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	s.Run(ctx) // 阻塞到 ctx 取消为止（无时点可等，不构造 timer）
	elapsed := time.Since(start)

	if calls.Load() != 0 {
		t.Errorf("upstream calls=%d want 0（四类全禁用）", calls.Load())
	}
	if elapsed < 200*time.Millisecond {
		t.Errorf("Run returned after %v, before ctx done（不应提前返回）", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Errorf("Run took %v（不应空转/忙等）", elapsed)
	}
}

func hasKind(kinds []taskKind, k taskKind) bool {
	for _, v := range kinds {
		if v == k {
			return true
		}
	}
	return false
}

// fakeUpstream 同时模拟 billing 与 refresh。
type fakeUpstream struct {
	checkinCalls   atomic.Int32
	refreshCalls   atomic.Int32
	travelCalls    atomic.Int32
	resourceRemain int64
	resourceEnd    string
}

func (f *fakeUpstream) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			f.checkinCalls.Add(1)
			w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource"):
			// remain 需 <= size（取数钳 [0,size]：脏数据 remain>size 会被钳到 size
			// ——上游真实数据恒一致，实测 Cycle{17,482,500}）。
			end := ""
			if f.resourceEnd != "" {
				end = `,"CycleEndTime":` + jsonString(f.resourceEnd)
			}
			w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":` +
				jsonI64(f.resourceRemain) + `,"CycleCapacityUsed":0` + end + `}]}}}}`))
		case strings.HasSuffix(r.URL.Path, "/buddy/info"):
			// 有猫 → travelOne 继续查状态（nil 会转去领养流程，测不到状态调用）。
			w.Write([]byte(`{"code":0,"data":{"buddy":{"id":1,"name":"cat"}}}`))
		case strings.HasSuffix(r.URL.Path, "/travel/status"):
			f.travelCalls.Add(1)
			// traveling：只查状态、不发动作，一次账号一趟恰好一次状态调用。
			w.Write([]byte(`{"code":0,"data":{"state":"traveling","record_id":7,"daily_limit_reached":false}}`))
		case strings.HasSuffix(r.URL.Path, "/token/refresh"):
			f.refreshCalls.Add(1)
			w.Write([]byte(`{"code":0,"data":{"accessToken":"new","expiresIn":3600}}`))
		default:
			http.Error(w, "not found", 404)
		}
	}))
}

func jsonI64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func jsonString(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestRunCheckinReenablesCoolingAccount(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
	p.Add(a)
	p.Cooldown("u1", pool.CoolHard, time.Hour, "余额不足")

	up := &upstream.Client{
		HTTP:          srv.Client(),
		ChatBaseCN:    srv.URL,
		BillingBaseCN: srv.URL,
	}
	s := New(Config{
		Pool:           p,
		Upstream:       up,
		CheckinHours:   []int{9, 21},
		KeepaliveHours: []int{22},
	})
	s.RunCheckinNow()
	if f.checkinCalls.Load() != 1 {
		t.Errorf("checkin calls=%d", f.checkinCalls.Load())
	}
	st, _ := p.Status("u1")
	if st.Cooling {
		t.Errorf("account should be reenabled after checkin with credits: %+v", st)
	}
	if st.Credits != 500 {
		t.Errorf("credits=%d want 500", st.Credits)
	}
}

func TestRunKeepaliveRefreshesTokens(t *testing.T) {
	f := &fakeUpstream{}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 1}
	p.Add(a)

	up := &upstream.Client{
		HTTP:          srv.Client(),
		ChatBaseCN:    srv.URL,
		BillingBaseCN: srv.URL,
	}
	s := New(Config{Pool: p, Upstream: up})
	s.RunKeepaliveNow()
	if f.refreshCalls.Load() != 1 {
		t.Errorf("refresh calls=%d", f.refreshCalls.Load())
	}
	if a.AccessToken != "new" {
		t.Errorf("token not updated: %s", a.AccessToken)
	}
}

// TestRunKeepaliveRefreshDeadButAccessTokenAlive 刷新恒回 12153、但 access token
// 仍远未过期 → 不计 session dead，永远不会禁用（issue #83）。
//
// 生产实测依据：29 个账号里 4 个 refresh 恒 12153，AT 还剩 26~333 天，chat 全 200。
// 旧行为会在连续 3 轮保活后把这种健康号禁用，面板一片橙色。
func TestRunKeepaliveRefreshDeadButAccessTokenAlive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"code":12153,"msg":"12153:refresh token failed:400 Bad Request: invalid_grant: Session doesn't have required client"}`))
	}))
	defer srv.Close()

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt",
		ExpiresAt: time.Now().Add(26 * 24 * time.Hour).Unix()}
	p.Add(a)

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})

	for i := 0; i < pool.SessionDeadThreshold()+2; i++ {
		s.RunKeepaliveNow()
	}
	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("AT 仍有效时不该禁用（refresh 死 ≠ 账号死）: %+v", st)
	}
	if st.SessionDeadFails != 0 {
		t.Errorf("session dead 计数=%d want 0", st.SessionDeadFails)
	}
}

func TestRunKeepaliveSessionDeadDisables(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"code":12153,"msg":"Offline user session not found"}`))
	}))
	defer srv.Close()

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 1}
	p.Add(a)

	up := &upstream.Client{
		HTTP:          srv.Client(),
		ChatBaseCN:    srv.URL,
		BillingBaseCN: srv.URL,
	}
	s := New(Config{Pool: p, Upstream: up})
	// P0-1：12153 连续 N 次才禁用。前 2 次刷新失败不应杀号（误判防护）。
	s.RunKeepaliveNow()
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("第 1 次 12153 不应禁用: %+v", st)
	}
	s.RunKeepaliveNow()
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("第 2 次 12153 不应禁用: %+v", st)
	}
	// 第 3 次连续 12153 → 禁用。
	s.RunKeepaliveNow()
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Errorf("第 3 次连续 12153 应禁用: %+v", st)
	}
	if st.DisabledReason != "12153 session dead" {
		t.Errorf("disabled_reason=%q want 12153 session dead", st.DisabledReason)
	}
}

// TestRunKeepaliveSessionDeadResetBySuccess 两次 12153 后刷新成功 → 计数清零，
// 再来的 12153 从第 1 次重新计（不会因历史失败被继续追杀）。
func TestRunKeepaliveSessionDeadResetBySuccess(t *testing.T) {
	var fails atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fails.Add(1) == 3 { // 第 3 次（本次调度循环的第二轮）刷新成功
			w.Write([]byte(`{"code":0,"data":{"accessToken":"new","expiresIn":3600}}`))
			return
		}
		w.WriteHeader(401)
		w.Write([]byte(`{"code":12153,"msg":"Offline user session not found"}`))
	}))
	defer srv.Close()

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 1}
	p.Add(a)

	up := &upstream.Client{
		HTTP:          srv.Client(),
		ChatBaseCN:    srv.URL,
		BillingBaseCN: srv.URL,
	}
	s := New(Config{Pool: p, Upstream: up})
	s.RunKeepaliveNow() // 12153 #1
	s.RunKeepaliveNow() // 12153 #2
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("precondition: 前 2 次不应禁用: %+v", st)
	}
	s.RunKeepaliveNow() // 刷新成功 → 清计数
	// 刷新成功后 AT 有效期 1h，按 issue #83 判据这期间不累计（号确实能用）。
	// 这里把 AT 重新标为已过期，模拟「新 token 也过期了」的下一轮，继续验计数语义。
	a.Lock()
	a.ExpiresAt = 1
	a.Unlock()
	// 接下来连续 2 次 12153：从新计数重新算，仍不应禁用（历史计数已清）。
	s.RunKeepaliveNow() // 12153 #1（新计数）
	s.RunKeepaliveNow() // 12153 #2（新计数）
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("刷新成功清计数后连续 2 次 12153 不应禁用: %+v", st)
	}
	s.RunKeepaliveNow() // 12153 #3（新计数）→ 禁用
	if st, _ := p.Status("u1"); !st.Disabled {
		t.Fatalf("新计数第 3 次 12153 应禁用: %+v", st)
	}
}

func TestCheckinErrorDoesNotCrash(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`boom`))
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{
		HTTP:          srv.Client(),
		ChatBaseCN:    srv.URL,
		BillingBaseCN: srv.URL,
	}
	s := New(Config{Pool: p, Upstream: up})
	// 不应 panic
	s.RunCheckinNow()
	s.RunKeepaliveNow()
	_ = errors.New("unused")
}

// TestRunBalanceRefreshNowUpdatesCreditsAndRevives 只查余额（不签到）即可更新 credits
// 并解冻余额恢复的冷却账号——面板手动刷新与后台周期任务共用该语义。
func TestRunBalanceRefreshNowUpdatesCreditsAndRevives(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 777}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Cooldown("u1", pool.CoolHard, time.Hour, "余额不足")
	p.Disable("u2", "manual")

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})
	s.RunBalanceRefreshNow()

	st, _ := p.Status("u1")
	if st.Cooling || st.Credits != 777 {
		t.Errorf("u1 want revived with credits=777: cooling=%v credits=%d", st.Cooling, st.Credits)
	}
	if f.checkinCalls.Load() != 0 {
		t.Errorf("balance refresh must not checkin, got %d calls", f.checkinCalls.Load())
	}
	// 禁用账号不参与：其 credits 保持 0（未被 UserResource 覆盖解冻）。
	if st2, _ := p.Status("u2"); !st2.Disabled {
		t.Errorf("u2 must stay disabled")
	}
}

// TestNextWakeGrowthSlot growth 排程进候选 + 禁用退场（每日自动执行成长任务队列）。
func TestRunBalanceRefreshReplacesExpirySnapshot(t *testing.T) {
	end := time.Now().In(time.FixedZone("CST", 8*3600)).Add(24 * time.Hour).Format("2006-01-02 15:04:05")
	f := &fakeUpstream{resourceRemain: 100, resourceEnd: end}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.SetCreditsDetailed("u1", 999, 999, 999, time.Now().Add(time.Hour), 999)

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up, ExpiringSoonWindow: 7 * 24 * time.Hour})
	s.RunBalanceRefreshNow()

	st, _ := p.Status("u1")
	if st.Credits != 100 || st.CreditsExpiring != 100 || st.CreditsEarliestRemaining != 100 || st.CreditsEarliestExpiry.IsZero() {
		t.Fatalf("snapshot=%+v", st)
	}

	f.resourceEnd = ""
	s.RunBalanceRefreshNow()
	st, _ = p.Status("u1")
	if st.CreditsExpiring != 0 || st.CreditsEarliestRemaining != 0 || !st.CreditsEarliestExpiry.IsZero() {
		t.Fatalf("zero expiry refresh did not clear snapshot=%+v", st)
	}
}

func TestSetExpiringSoonWindowClearsSnapshot(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditsDetailed("u1", 100, 100, 50, time.Now().Add(time.Hour), 50)
	s := New(Config{Pool: p, ExpiringSoonWindow: 7 * 24 * time.Hour})

	s.SetExpiringSoonWindow(24 * time.Hour)
	if got := s.ExpiringSoonWindow(); got != 24*time.Hour {
		t.Fatalf("window=%v want 24h", got)
	}
	st, _ := p.Status("u1")
	if st.CreditsExpiring != 0 || st.CreditsEarliestRemaining != 0 {
		t.Fatalf("window change did not clear snapshot=%+v", st)
	}
}

// ---------------------------------------------------------------------------
// schedule.include_disabled_in_tasks：保号类四任务是否覆盖「已禁用」账号
// ---------------------------------------------------------------------------

// poolWithDisabledAccount 建一个两账号池：u1 可用、u2 被人工禁用（终态）。
func poolWithDisabledAccount() *pool.Pool {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Disable("u2", "manual disable (test)")
	return p
}

// TestRunCheckinSkipsDisabledByDefault 缺省（开关未开）下禁用账号不签到——锁定既有行为。
func TestRunCheckinSkipsDisabledByDefault(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()

	p := poolWithDisabledAccount()
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up, CheckinHours: []int{9, 21}, KeepaliveHours: []int{22}})

	s.RunCheckinNow()
	if got := f.checkinCalls.Load(); got != 1 {
		t.Errorf("checkin calls=%d want 1（仅 u1；禁用号默认跳过）", got)
	}
}

// TestRunCheckinIncludesDisabledWhenConfigured 开关打开后禁用账号也签到，
// 但**不被解冻**（ReenableIfCredits 对 disabled 是 no-op），且**仍不参与选号**。
func TestRunCheckinIncludesDisabledWhenConfigured(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()

	p := poolWithDisabledAccount()
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{
		Pool: p, Upstream: up,
		CheckinHours:           []int{9, 21},
		IncludeDisabledInTasks: true,
	})

	s.RunCheckinNow()
	if got := f.checkinCalls.Load(); got != 2 {
		t.Errorf("checkin calls=%d want 2（u1 + 禁用号 u2）", got)
	}
	if st, _ := p.Status("u2"); !st.Disabled {
		t.Errorf("禁用号签到后不应被自动解冻: %+v", st)
	}
	// 选号侧不受本开关影响：禁用号依旧不可选。
	if got := p.Pick(); got == nil || got.UID != "u1" {
		t.Errorf("选号应仍只给 u1, got %+v", got)
	}
}

// TestRunKeepaliveIncludesDisabledRenewsToken 开关打开后禁用账号也续期 token
// （轮换用法下保持闲置号可用的关键）。
func TestRunKeepaliveIncludesDisabledRenewsToken(t *testing.T) {
	f := &fakeUpstream{}
	srv := f.server()
	defer srv.Close()

	p := poolWithDisabledAccount()
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up, IncludeDisabledInTasks: true})

	s.RunKeepaliveNow()
	if got := f.refreshCalls.Load(); got != 2 {
		t.Errorf("refresh calls=%d want 2（含禁用号续期 token）", got)
	}
}

// TestRunBalanceRefreshIncludesDisabledUpdatesCredits 开关打开后禁用账号的积分也被刷新
// （面板据此判断下一个该启用谁），但不会被解冻。
func TestRunBalanceRefreshIncludesDisabledUpdatesCredits(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 700}
	srv := f.server()
	defer srv.Close()

	p := poolWithDisabledAccount()
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up, IncludeDisabledInTasks: true})

	s.RunBalanceRefreshNow()
	st, _ := p.Status("u2")
	// 断言 CreditsRaw 而非 Credits：credits 是对外报告的「当前可用量」，禁用号必须为 0
	// （否则面板积分总计把死钱算进可用额度）；但刷新本身必须落库，供轮换判断用。
	if st.CreditsRaw != 700 {
		t.Errorf("禁用号真实快照 credits_raw=%d want 700（余额刷新应覆盖禁用号）", st.CreditsRaw)
	}
	if st.Credits != 0 {
		t.Errorf("禁用号对外 credits=%d want 0（快照不是可用量）", st.Credits)
	}
	if !st.Disabled {
		t.Errorf("余额刷新不得解冻禁用号: %+v", st)
	}
}

// TestReconfigureIncludesDisabledInTasksHot 面板保存配置走 Reconfigure 热更新，
// 开关立即生效（且不动其它排程参数）。
func TestReconfigureIncludesDisabledInTasksHot(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()

	p := poolWithDisabledAccount()
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up, CheckinHours: []int{9, 21}})

	s.RunCheckinNow()
	if got := f.checkinCalls.Load(); got != 1 {
		t.Fatalf("前置：缺省应只签 1 个，got %d", got)
	}

	s.Reconfigure(ScheduleParams{CheckinHours: []int{9, 21}, IncludeDisabledInTasks: true})
	s.RunCheckinNow()
	if got := f.checkinCalls.Load(); got != 3 {
		t.Errorf("热更新后 checkin calls=%d want 3（1 + u1 + u2）", got)
	}
}

// TestPausedAccountStillRunsKeepaliveTasks 暂停选号的账号**照常参与**保号任务
// （签到 / 保活 / 余额刷新）——这是「暂停选号」与「禁用」的核心区别，也是本功能
// 的存在理由：轮换用法下让位的号仍需养着，否则积分断档、token 过期要重新登录。
// 注意：**不开** IncludeDisabledInTasks——paused 不依赖那个全局开关。
func TestPausedAccountStillRunsKeepaliveTasks(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 700}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	if !p.Pause("u2") {
		t.Fatal("Pause 失败")
	}
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up}) // 有意不设 IncludeDisabledInTasks

	s.RunCheckinNow()
	if got := f.checkinCalls.Load(); got != 2 {
		t.Errorf("checkin calls=%d want 2（暂停号也签到，且无需全局开关）", got)
	}
	s.RunKeepaliveNow()
	if got := f.refreshCalls.Load(); got != 2 {
		t.Errorf("refresh calls=%d want 2（暂停号也续期 token）", got)
	}
	s.RunBalanceRefreshNow()
	if st, _ := p.Status("u2"); st.Credits != 700 {
		t.Errorf("暂停号 credits=%d want 700（余额刷新应覆盖）", st.Credits)
	}
	// 保号任务不得改变暂停状态（签到解冻的是冷却，不是 paused）
	if st, _ := p.Status("u2"); !st.Paused {
		t.Errorf("保号任务后暂停状态应保持: %+v", st)
	}
	// 选号侧始终排除暂停号
	if got := p.Pick(); got == nil || got.UID != "u1" {
		t.Errorf("选号应只给 u1, got %+v", got)
	}
}

// TestPausedVsDisabledTaskParticipation 固化二者对比：都退出选号，但禁用号默认
// 跳过保号（除非开 include_disabled_in_tasks），暂停号**无条件**参与。
func TestPausedVsDisabledTaskParticipation(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 700}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u3", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Pause("u2")
	p.Disable("u3", "manual disable (test)")

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up}) // 全局开关有意保持关闭

	s.RunCheckinNow()
	// u1（正常）+ u2（暂停）签到；u3（禁用）跳过 ⇒ 2 次
	if got := f.checkinCalls.Load(); got != 2 {
		t.Errorf("checkin calls=%d want 2（正常 + 暂停参与；禁用跳过）", got)
	}
}

// TestPausedStillTravels 暂停选号账号照常跑旅行：旅行是纯 RPC（状态 / 派出 / 领奖），
// 不发模型对话，与「让位防风控」不冲突。锁住这条口径——上游曾把 paused 一并跳过，
// 后在 b1a2284 撤回；本仓按修正后的口径实现。
func TestPausedStillTravels(t *testing.T) {
	f := &fakeUpstream{}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	if !p.Pause("u2") {
		t.Fatal("Pause 失败")
	}
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})

	s.RunTravelNow()
	if got := f.travelCalls.Load(); got != 2 {
		t.Errorf("travel status calls=%d want 2（u1 + 暂停号 u2 都照常旅行）", got)
	}
}

// TestMissedSlotsIsHostTimezoneIndependent 把 time.Local 换成 UTC 再跑一遍启动补跑
// 断言：排程的小时数按 CST 解释，CI runner 在 UTC，用宿主时钟取「上一小时」时
// UTC 16:00 之后那个时点在 CST 还是未来，补跑不触发（binaries #317 实测）。
// 钉住「取当前时刻必须走 cst.Now()」。
func TestMissedSlotsIsHostTimezoneIndependent(t *testing.T) {
	old := time.Local
	time.Local = time.UTC
	defer func() { time.Local = old }()
	TestRunCatchesUpMissedSlots(t)
}

// TestBalanceRefreshTieringAndManualBypass 后台轮次按分档挑号：最近服务过流量的
// 号算活跃、一个周期就到期；其余算空闲、要 3 个周期才到期。面板手动全量刷新
// （RunBalanceRefreshNow）不受分档影响——它要的是「立刻把全池刷一遍」。
func TestBalanceRefreshTieringAndManualBypass(t *testing.T) {
	// 判据：活跃号每周期到期，空闲号每 3 个周期到期。
	s := New(Config{})
	t0 := time.Now()
	base := time.Minute
	if !s.balanceDue("active", true, t0, base) {
		t.Fatal("首见账号应立即到期（新号要先拿到第一份额度）")
	}
	if s.balanceDue("active", true, t0.Add(30*time.Second), base) {
		t.Fatal("活跃号未到 1 个周期不应再刷")
	}
	if !s.balanceDue("active", true, t0.Add(base), base) {
		t.Fatal("活跃号到 1 个周期应到期")
	}
	if !s.balanceDue("idle", false, t0, base) {
		t.Fatal("首见空闲号也应立即到期")
	}
	if s.balanceDue("idle", false, t0.Add(2*base), base) {
		t.Fatal("空闲号未到 3 个周期不应再刷")
	}
	if !s.balanceDue("idle", false, t0.Add(3*base), base) {
		t.Fatal("空闲号到 3 个周期应到期")
	}
	// 活跃判定：最近成功出站在窗口内算活跃，零值（从没成功过）算空闲。
	if !balanceAccountActive(pool.Status{LastSuccessTime: time.Now().Add(-time.Minute)}, time.Now()) {
		t.Fatal("1 分钟前才成功过的号应为活跃档")
	}
	if balanceAccountActive(pool.Status{}, time.Now()) {
		t.Fatal("从没成功过的号应为空闲档")
	}

	// 集成：手动全量刷新连刷两次，两个号都必须各被查两次（不看分档）。
	var mu sync.Mutex
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls[r.Header.Get("Authorization")]++
		mu.Unlock()
		w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":500,"CycleCapacityUsed":0}]}}}}`))
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "active", AccessToken: "at-active", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "idle", AccessToken: "at-idle", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.NoteSuccess("active")

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s2 := New(Config{Pool: p, Upstream: up})
	s2.SetBalanceInterval(time.Hour)
	s2.RunBalanceRefreshNow()
	s2.RunBalanceRefreshNow()

	mu.Lock()
	activeCalls, idleCalls := calls["Bearer at-active"], calls["Bearer at-idle"]
	mu.Unlock()
	if activeCalls != 2 || idleCalls != 2 {
		t.Fatalf("手动全量两轮后 active=%d idle=%d，want 2/2", activeCalls, idleCalls)
	}
}

// TestRunBalanceRefreshDueBacksOffRealmOn429 同一 realm 连续 2 轮余额查询全 429 后
// 整域停刷 10 分钟：退避期内一次请求都不再发（上游已在限流，继续按分钟级刷只会
// 延长封锁）。连击按轮计而不是按号计——一轮里 2 个号同时 429 只算 1 次。
func TestRunBalanceRefreshDueBacksOffRealmOn429(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"code":1,"msg":"too many requests"}`, http.StatusTooManyRequests)
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at1", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at2", RefreshToken: "rt", ExpiresAt: 9999999999})

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})
	// 每轮都算到期：分档不是本用例的被测点，退避才是。
	s.SetBalanceInterval(time.Nanosecond)

	for i := 0; i < 3; i++ {
		s.runBalanceRefreshDue()
	}
	if n := calls.Load(); n != 4 {
		t.Fatalf("3 轮共 %d 次余额请求，want 4（前两轮各 2 个号，第三轮整域退避）", n)
	}
	a1 := p.AuthByUID("u1")
	if until := s.balanceLimitUntil(a1.Realm(), time.Now()); until.IsZero() {
		t.Fatalf("连续两轮 429 后 realm %s 应处于退避中", a1.Realm())
	}
}

// ── 积分到期主动提醒 ──────────────────────────────────────────────────────

// creditExpiryNow 固定「今天 09:30（CST）」：用例在凌晨跑也不会被 creditExpiryNotifyHour
// 静默跳过（那会把断言变成假绿）。
func creditExpiryNow() time.Time {
	n := cst.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), 9, 30, 0, 0, cst.Loc)
}

// creditExpiryDay 今天 +add 天的 CST 日期串。
func creditExpiryDay(now time.Time, add int) string {
	return cst.Day(now.Add(time.Duration(add) * 24 * time.Hour))
}

// creditExpiryPool 造一个带到期批次的池：buckets 为 日期 → 剩余积分。
func creditExpiryPool(t *testing.T, uid string, buckets map[string]int64) *pool.Pool {
	t.Helper()
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: uid, AccessToken: "at-" + uid, RefreshToken: "rt-" + uid,
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix()})
	list := make([]pool.ExpiryBucket, 0, len(buckets))
	for date, remain := range buckets {
		list = append(list, pool.ExpiryBucket{Date: date, Remain: remain})
	}
	pl.SetCreditsSnapshot(uid, pool.CreditsSnapshot{Remain: 100, Total: 100, ExpiryBuckets: list})
	return pl
}

// 变异判据：去掉 daysLeft > creditExpiryAdvanceDays 的判断 → 窗口外批次一起提醒，本用例红；
// 去掉 m.LastDay == today → 同一天第二次也发，本用例红。
func TestCreditExpiryReminderWindowAndSameDayDedupe(t *testing.T) {
	now := creditExpiryNow()
	pl := creditExpiryPool(t, "u1", map[string]int64{
		creditExpiryDay(now, 2): 50, // 窗口内
		creditExpiryDay(now, 5): 30, // 窗口外
	})
	var got []string
	s := schedFor(Config{Pool: pl, Notifier: func(m string) { got = append(got, m) }})

	if n := s.checkCreditExpiryReminders(now); n != 1 {
		t.Fatalf("首轮提醒批次=%d，应只提醒窗口内的 1 个", n)
	}
	if len(got) != 1 || !strings.Contains(got[0], "还剩 2 天") || !strings.Contains(got[0], "50 积分") {
		t.Fatalf("通知内容不对：%v", got)
	}
	// 余额刷新是分钟级循环：同一天再进来一次不得重复发。
	if n := s.checkCreditExpiryReminders(now.Add(2 * time.Hour)); n != 0 || len(got) != 1 {
		t.Fatalf("同一天第二次提醒批次=%d 通知条数=%d，应为 0/1", n, len(got))
	}
}

// 变异判据：去掉 m.Count >= creditExpiryMaxReminders → 会发 4 次，本用例红。
func TestCreditExpiryReminderCapsAtThreePerBatch(t *testing.T) {
	now := creditExpiryNow()
	// 批次固定在 now+2：在 D-3…D 这四天各跑一轮，窗口内 + 不同日，只剩「最多 3 次」能拦。
	pl := creditExpiryPool(t, "u1", map[string]int64{creditExpiryDay(now, 2): 10})
	var sent int
	s := schedFor(Config{Pool: pl, Notifier: func(string) { sent++ }})
	for d := -1; d <= 2; d++ {
		s.checkCreditExpiryReminders(now.Add(time.Duration(d) * 24 * time.Hour))
	}
	if sent != 3 {
		t.Fatalf("通知条数=%d，同一批次最多 3 次，应为 3", sent)
	}
}

// 变异判据：去掉 now.Hour() < creditExpiryNotifyHour 的时间闸 → 凌晨也推，本用例红。
func TestCreditExpiryReminderWaitsUntilNine(t *testing.T) {
	now := creditExpiryNow()
	pl := creditExpiryPool(t, "u1", map[string]int64{creditExpiryDay(now, 1): 10})
	var sent int
	s := schedFor(Config{Pool: pl, Notifier: func(string) { sent++ }})

	early := time.Date(now.Year(), now.Month(), now.Day(), 8, 59, 0, 0, cst.Loc)
	if n := s.checkCreditExpiryReminders(early); n != 0 || sent != 0 {
		t.Fatalf("09:00 前提醒批次=%d 通知条数=%d，应为 0/0", n, sent)
	}
	if n := s.checkCreditExpiryReminders(now); n != 1 || sent != 1 {
		t.Fatalf("09:00 后提醒批次=%d 通知条数=%d，应为 1/1", n, sent)
	}
}

// 记账落盘后重启不重发：这是 CreditReminderFile 存在的唯一理由（余额刷新分钟级，
// 重启在白天就会在同一天再推一遍）。文件不在/坏掉时按空表处理，最多多提醒一次。
func TestCreditExpiryReminderPersistsAcrossRestart(t *testing.T) {
	now := creditExpiryNow()
	file := filepath.Join(t.TempDir(), "credit-reminders.json")
	pl := creditExpiryPool(t, "u1", map[string]int64{creditExpiryDay(now, 1): 10})

	s := schedFor(Config{Pool: pl, CreditReminderFile: file})
	if n := s.checkCreditExpiryReminders(now); n != 1 {
		t.Fatalf("首轮提醒批次=%d，应为 1", n)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("记账未落盘：%v", err)
	}

	s2 := schedFor(Config{Pool: pl, CreditReminderFile: file})
	if n := s2.checkCreditExpiryReminders(now.Add(time.Hour)); n != 0 {
		t.Fatalf("重启后同一天提醒批次=%d，应为 0（记账应已落盘）", n)
	}
}
