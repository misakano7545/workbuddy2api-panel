package scheduler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// flakyCheckinUpstream 前 failFirst 次签到返回线上实测的失败形态
// （HTTP 500 + code 10001「签到失败，请稍后重试」），之后返回成功。
type flakyCheckinUpstream struct {
	failFirst  int32
	checkinNew atomic.Int32 // 总调用次数（含 DailyCheckin 的内联重试）
	activityOK atomic.Bool  // 活动状态查询是否可用（置 false 模拟 500）
}

func (f *flakyCheckinUpstream) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			n := f.checkinNew.Add(1)
			if n <= f.failFirst {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"code":10001,"msg":"签到失败，请稍后重试","requestId":"test"}`))
				return
			}
			w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case strings.HasSuffix(r.URL.Path, "/checkin-activity-status"):
			// 返回「活动生效且今天未签」，让流程走真正的签到写调用。
			w.Write([]byte(`{"code":0,"data":{"active":true,"todayCheckedIn":false,"streakDays":1,"endTime":"2026-12-31"}}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource"):
			w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":500,"CycleCapacityUsed":0}]}}}}`))
		default:
			http.Error(w, "not found", 404)
		}
	}))
}

func newCheckinTestScheduler(t *testing.T, f *flakyCheckinUpstream) (*Scheduler, *pool.Pool, *httptest.Server) {
	t.Helper()
	srv := f.server()
	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999, Nickname: "测试号"}
	p.Add(a)
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up, CheckinHours: []int{9, 21}, KeepaliveHours: []int{22}})
	return s, p, srv
}

// shrinkRetryDelays 把补签节奏压到毫秒级（生产 10m/40m）。
func shrinkRetryDelays(t *testing.T, ds ...time.Duration) {
	t.Helper()
	old, oldGap := checkinRetryDelays, checkinRetryMinGap
	checkinRetryDelays, checkinRetryMinGap = ds, 0
	t.Cleanup(func() { checkinRetryDelays, checkinRetryMinGap = old, oldGap })
}

// 手动与排程签到各自排了补签：同一个号只补一次；同一轮里的多个号按间隔摊开，不在同一秒打上游。
func TestCheckinRetryDedupesAndStaggers(t *testing.T) {
	shrinkRetryDelays(t, 10*time.Millisecond)
	checkinRetryMinGap = time.Second
	var mu sync.Mutex
	var at []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			mu.Lock()
			at = append(at, time.Now())
			mu.Unlock()
			w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case strings.HasSuffix(r.URL.Path, "/checkin-activity-status"):
			w.Write([]byte(`{"code":0,"data":{"active":true,"todayCheckedIn":false}}`))
		default:
			http.Error(w, "not found", 404)
		}
	}))
	defer srv.Close()
	p := pool.New("")
	for _, uid := range []string{"u1", "u2"} {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	}
	s := New(Config{Pool: p, Upstream: &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}})
	ctx := t.Context()
	s.startCheckinRetry(ctx, []string{"u1", "u2"}) // 排程那一批
	s.startCheckinRetry(ctx, []string{"u1"})       // 手动那一批：u1 已在补签队列
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) && !(p.CheckinDoneToday("u1") && p.CheckinDoneToday("u2")) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(at) != 2 {
		t.Fatalf("daily-checkin calls = %d, want 2 (one per account)", len(at))
	}
	if d := at[1].Sub(at[0]); d < 900*time.Millisecond {
		t.Fatalf("two accounts retried %v apart, want >= the 1s min gap", d)
	}
}

// 瞬时失败（500 + 10001「请稍后重试」）→ 主批失败后自动补签，补签成功落 checkin_done。
//
// 线上现场：2026-11-11 09:00 两个 CN 账号各撞一次该形态，内联的 2s/4s 三次重试全败，
// 之后要等 21:00 才有下一次机会；手动在 09:20 重签立刻成功并 +100 积分——正是补签要覆盖的窗口。
func TestCheckinDeferredRetrySucceeds(t *testing.T) {
	shrinkRetryDelays(t, 30*time.Millisecond, 60*time.Millisecond)
	f := &flakyCheckinUpstream{failFirst: 3} // 主批 3 次调用全失败（首次 + 2 次内联重试）
	s, p, srv := newCheckinTestScheduler(t, f)
	defer srv.Close()

	s.RunCheckinNow()
	if p.CheckinDoneToday("u1") {
		t.Fatal("主批三次全败，此刻不该记为已签到（前提失败）")
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if p.CheckinDoneToday("u1") {
			if calls := f.checkinNew.Load(); calls < 4 {
				t.Fatalf("补签调用数=%d，期望主批 3 次 + 补签至少 1 次", calls)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("补签窗口内没有签成（调用 %d 次）", f.checkinNew.Load())
}

// 已经签成的账号不再补签（用户在手机上签了、或上一轮补签成功）。
func TestCheckinRetrySkipsAlreadyDone(t *testing.T) {
	shrinkRetryDelays(t, 20*time.Millisecond)
	f := &flakyCheckinUpstream{failFirst: 0}
	_, p, srv := newCheckinTestScheduler(t, f)
	defer srv.Close()
	p.NoteCheckinDone("u1")

	s := New(Config{Pool: p, Upstream: &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}})
	before := f.checkinNew.Load()
	s.checkinRetryLoop(context.Background(), []string{"u1"}, checkinRetryDelays, checkinRetryMinGap)
	time.Sleep(120 * time.Millisecond)
	if got := f.checkinNew.Load() - before; got != 0 {
		t.Fatalf("已签账号被补签打了 %d 次上游", got)
	}
}

// ctx 取消 → 补签 goroutine 立刻退出，不再打上游。
//
// 等待窗口刻意远大于取消期限（5s 对 1s）：否则「不可取消的 sleep」也能在 2s 后返回、
// 与 t.Fatal 的计时器赛跑，变异跑不出来。
func TestCheckinRetryStopsOnContextCancel(t *testing.T) {
	shrinkRetryDelays(t, 5*time.Second)
	f := &flakyCheckinUpstream{failFirst: 0}
	_, p, srv := newCheckinTestScheduler(t, f)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	s := New(Config{Pool: p, Upstream: &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}})
	done := make(chan struct{})
	delays := checkinRetryDelays
	go func() { s.checkinRetryLoop(ctx, []string{"u1"}, delays, 0); close(done) }()
	time.Sleep(20 * time.Millisecond) // 让 goroutine 进到等待里
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ctx 取消后补签没有退出（会拖住优雅停机）")
	}
	time.Sleep(100 * time.Millisecond)
	if f.checkinNew.Load() != 0 {
		t.Fatalf("取消后仍打了上游 %d 次", f.checkinNew.Load())
	}
}

// 非瞬时的业务拒绝不该进补签队列：重试不会有不同结果，只是每天多打几轮无效请求。
func TestCheckinNonTransientErrorNotQueued(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"500 稍后重试", &upstream.Error{Kind: upstream.ErrServer, Status: 500, Msg: `{"code":10001,"msg":"签到失败，请稍后重试"}`}, true},
		{"500 code 10000", &upstream.Error{Kind: upstream.ErrServer, Status: 500, Msg: "API request failed with status code: 500"}, true},
		{"429 请求处理中", &upstream.Error{Kind: upstream.ErrSoftRate, Status: 429, Msg: "请求处理中"}, true},
		{"400 参数错", &upstream.Error{Kind: upstream.ErrBadParams, Status: 400, Msg: `{"code":11101,"msg":"bad"}`}, false},
		{"400 企业号不支持", &upstream.Error{Kind: upstream.ErrBadParams, Status: 400, Msg: `{"code":10001,"msg":"企业账号不支持该操作"}`}, false},
	}
	for _, c := range cases {
		if got := upstream.IsTransientBilling(c.err); got != c.want {
			t.Errorf("%s: IsTransientBilling=%v want %v", c.name, got, c.want)
		}
	}
}

// CN 签到只在「活动可证明已结束」时停手：active=false 且 end_time 已过 → 一个写
// 请求都不发（每天对着已结束的活动盲发必得 10001，补签跨过截止还会再撞一次）。
// 其余含混情形（end_time 为空/在未来/解析不了、状态查询失败）必须维持 fail-open。
func TestCheckinSkipsClosedActivity(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		activity string
		want     int32
	}{
		{"活动已结束", 200, `{"code":0,"data":{"active":false,"today_checked_in":false,"end_time":"2026-01-01 00:00:00"}}`, 0},
		{"纯日期截止且已过", 200, `{"code":0,"data":{"active":false,"end_time":"2026-01-01"}}`, 0},
		{"active=false 但截止在未来", 200, `{"code":0,"data":{"active":false,"end_time":"2099-01-01 00:00:00"}}`, 1},
		{"end_time 缺失（老上游）", 200, `{"code":0,"data":{"active":false}}`, 1},
		{"end_time 解析不了", 200, `{"code":0,"data":{"active":false,"end_time":"下个月"}}`, 1},
		{"active=true 不参与判断", 200, `{"code":0,"data":{"active":true,"end_time":"2026-01-01 00:00:00"}}`, 1},
		{"状态查询失败仍照常签到", 500, ``, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
					calls.Add(1)
					w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
				case strings.HasSuffix(r.URL.Path, "/checkin-activity-status"):
					if c.status != http.StatusOK {
						w.WriteHeader(c.status)
						w.Write([]byte(`{"code":500,"msg":"boom"}`))
						return
					}
					w.Write([]byte(c.activity))
				default:
					http.Error(w, "not found", 404)
				}
			}))
			defer srv.Close()
			p := pool.New("")
			a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
			p.Add(a)
			s := New(Config{Pool: p, Upstream: &upstream.Client{
				HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
			}})
			_, err := s.checkinOne(a, "u1")
			if got := calls.Load(); got != c.want {
				t.Fatalf("daily-checkin 调用 %d 次，want %d", got, c.want)
			}
			if c.want == 0 {
				// 跳过：哨兵错误 + 不能把账号记成今日已签（记了就不会再补签/巡检）。
				if !errors.Is(err, errCheckinActivityClosed) {
					t.Fatalf("活动已结束时应返回 errCheckinActivityClosed，实际 %v", err)
				}
				if p.CheckinDoneToday("u1") {
					t.Fatal("跳过时不该把账号记成今日已签")
				}
			}
		})
	}
}

// 补签跨过活动截止：第二轮不能再对着已结束的活动发写请求，队列应当直接清空。
func TestCheckinRetryStopsWhenActivityClosed(t *testing.T) {
	shrinkRetryDelays(t, 10*time.Millisecond, 20*time.Millisecond)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			calls.Add(1)
			w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case strings.HasSuffix(r.URL.Path, "/checkin-activity-status"):
			w.Write([]byte(`{"code":0,"data":{"active":false,"today_checked_in":false,"end_time":"2026-01-01 00:00:00"}}`))
		default:
			http.Error(w, "not found", 404)
		}
	}))
	defer srv.Close()
	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
	p.Add(a)
	s := New(Config{Pool: p, Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
	}})
	s.checkinRetryLoop(t.Context(), []string{"u1"}, checkinRetryDelays, 0)
	if got := calls.Load(); got != 0 {
		t.Fatalf("活动结束后仍打了 %d 次上游", got)
	}
	s.retryMu.Lock()
	pending := len(s.retryPending)
	s.retryMu.Unlock()
	if pending != 0 {
		t.Fatalf("补签队列未清空，仍有 %d 个号", pending)
	}
}
