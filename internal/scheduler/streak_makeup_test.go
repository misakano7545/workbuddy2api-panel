package scheduler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// makeupCell 一条 heatmap 单元格（date→score）。
type makeupCell struct {
	date  string
	score int
}

// makeupStub 模拟补签链路三个端点：heatmap / streak / makeup-cards/use。
// today 由响应给出（不依赖宿主机时钟），窗口判定因此可确定性断言。
type makeupStub struct {
	today      string // heatmap 的 today.date，缺省 2026-10-11
	cells      []makeupCell
	balance    int      // makeup_cards.balance
	launch     string   // 连登的 launch_date，缺省 2026-06-17（官方活动起始日）
	madeUp     []string // streak.makeup_dates：已补登日期
	useErr     bool     // use 返回业务错误（上游拒绝）
	heatmapErr bool     // heatmap 500

	launchMissing bool // streak 响应里不带 launch_date（契约缺失）

	heatmapHits atomic.Int32
	streakHits  atomic.Int32

	mu   sync.Mutex
	used []string // 实际提交的 target_date，按提交顺序
}

func (s *makeupStub) usedDates() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.used))
	copy(out, s.used)
	return out
}

func (s *makeupStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/activity/growth/heatmap":
			s.heatmapHits.Add(1)
			if s.heatmapErr {
				w.WriteHeader(500)
				w.Write([]byte(`boom`))
				return
			}
			today := s.today
			if today == "" {
				today = "2026-10-11"
			}
			var b strings.Builder
			fmt.Fprintf(&b, `{"code":0,"data":{"today":{"date":"%s","score":2},"cells":[`, today)
			for i, c := range s.cells {
				if i > 0 {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, `{"date":"%s","score":%d}`, c.date, c.score)
			}
			b.WriteString(`]}}`)
			w.Write([]byte(b.String()))
		case "/activity/growth/streak":
			s.streakHits.Add(1)
			launch := s.launch
			if launch == "" {
				launch = "2026-06-17"
			}
			madeUp, _ := json.Marshal(s.madeUp)
			if len(madeUp) == 0 || string(madeUp) == "null" {
				madeUp = []byte("[]")
			}
			launchField := fmt.Sprintf(`"launch_date":"%s",`, launch)
			if s.launchMissing {
				launchField = ""
			}
			fmt.Fprintf(w, `{"code":0,"data":{%s"makeup_cards":{"balance":%d,"max":4},`+
				`"streak":{"days":3,"makeup_dates":%s}}}`, launchField, s.balance, madeUp)
		case "/activity/growth/makeup-cards/use":
			var body struct {
				Target string `json:"target_date"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.mu.Lock()
			s.used = append(s.used, body.Target)
			s.mu.Unlock()
			if s.useErr {
				w.WriteHeader(400)
				w.Write([]byte(`{"code":400,"msg":"date is not broken"}`))
				return
			}
			w.Write([]byte(`{"code":0,"data":{}}`))
		default:
			http.Error(w, "not found", 404)
		}
	})
}

// makeupScheduler 构造只含一个账号的调度器，指向 stub。
func makeupScheduler(t *testing.T, stub *makeupStub) (*Scheduler, *auth.Auth) {
	t.Helper()
	srv := httptest.NewServer(stub.handler())
	t.Cleanup(srv.Close)

	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
	p := pool.New("")
	p.Add(a)
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	return New(Config{Pool: p, Upstream: up}), a
}

// 本月三种格子 + 两个边界：上月活跃（不许补）、今天 0 分（未结束，不许补）。
func makeupCells() []makeupCell {
	return []makeupCell{
		{"2026-09-29", 5},
		{"2026-10-01", 2}, {"2026-10-02", 2}, {"2026-10-03", 2}, {"2026-10-04", 2},
		{"2026-10-05", 0}, {"2026-10-06", 0}, {"2026-10-07", 0},
		{"2026-10-08", 2}, {"2026-10-09", 2}, {"2026-10-10", 2},
		{"2026-10-11", 0},
	}
}

// TestMakeupMissedFillsNearestFirst 三处漏签、两张卡：只补最近两天，且从近到远。
func TestMakeupMissedFillsNearestFirst(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 2}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a)

	got := stub.usedDates()
	want := []string{"2026-10-07", "2026-10-06"}
	if len(got) != len(want) {
		t.Fatalf("补签提交=%v want %v（卡数封顶 + 只补本月漏签）", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("补签提交=%v want %v（最近的优先）", got, want)
		}
	}
}

// TestMakeupMissedNoBrokenNoWrite 本月无漏签：一个写请求都不发。
func TestMakeupMissedNoBrokenNoWrite(t *testing.T) {
	cells := makeupCells()
	for i := range cells {
		if cells[i].score == 0 {
			cells[i].score = 2
		}
	}
	stub := &makeupStub{cells: cells, balance: 2}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a)

	if got := stub.usedDates(); len(got) != 0 {
		t.Errorf("补签提交=%v want 空（无漏签）", got)
	}
}

// TestMakeupMissedNoCardNoWrite 有漏签但无补签卡：不发写请求，也不打 heatmap（先看卡）。
func TestMakeupMissedNoCardNoWrite(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 0}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a)

	if got := stub.usedDates(); len(got) != 0 {
		t.Errorf("补签提交=%v want 空（无卡）", got)
	}
	if n := stub.heatmapHits.Load(); n != 0 {
		t.Errorf("heatmap 请求=%d want 0（无卡不查日历）", n)
	}
}

// TestMakeupMissedStopsOnReject 上游拒绝（date is not broken）：立即停，不继续往前补。
// 注册前的日子同样是 0 分，无法与漏签区分，靠拒绝兜底——所以拒绝必须终止本轮。
func TestMakeupMissedStopsOnReject(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 3, useErr: true}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a)

	got := stub.usedDates()
	if len(got) != 1 || got[0] != "2026-10-07" {
		t.Errorf("补签提交=%v want [2026-10-07]（拒绝即停，最新一天先试）", got)
	}
}

// TestMakeupMissedHeatmapErrorSilent heatmap 查询失败：静默返回，不发写请求。
func TestMakeupMissedHeatmapErrorSilent(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 2, heatmapErr: true}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a) // 不应 panic

	if got := stub.usedDates(); len(got) != 0 {
		t.Errorf("补签提交=%v want 空（查询失败不猜）", got)
	}
}

// TestMakeupMissedRepeatedRunStopsAfterCardsUsed 幂等性护栏：卡用光后下一轮不再发写请求。
func TestMakeupMissedRepeatedRunStopsAfterCardsUsed(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 1}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a)
	stub.balance = 0 // 上游已扣卡
	s.makeupMissed(a)

	got := stub.usedDates()
	if len(got) != 1 || got[0] != "2026-10-07" {
		t.Errorf("两轮补签提交=%v want [2026-10-07]（第二轮无卡不发写）", got)
	}
}

// TestMakeupCardsPerRoundCapsWrites 每轮上限（schedule.makeup_cards_per_round）：
// 设 1 时一轮只补最近一天，剩下的漏签留给下一轮；0 = 不限（旧行为补到卡用光）。
//
// 为什么要有这个闸：补签是**会改账号历史**的写操作。对照实现
// （workbuddy-scheduled-tasks）的策略是「每轮最多 1 张，无卡/无断点/数据异常一律跳过」，
// 宁可分几天补齐也不一次把当月漏签全刷过去。
func TestMakeupCardsPerRoundCapsWrites(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 3}
	s, a := makeupScheduler(t, stub)

	s.SetMakeupCardsPerRound(1)
	s.makeupMissed(a)
	got := stub.usedDates()
	if len(got) != 1 || got[0] != "2026-10-07" {
		t.Fatalf("上限 1 时补签提交=%v want [2026-10-07]", got)
	}

	// 下一轮（卡还在、上游已把 10-07 标记为有分）继续补下一个最近的漏签：
	// 上限是「每轮」而不是「一次性」。
	for i := range stub.cells {
		if stub.cells[i].date == "2026-10-07" {
			stub.cells[i].score = 2
		}
	}
	s.makeupMissed(a)
	if got = stub.usedDates(); len(got) != 2 || got[1] != "2026-10-06" {
		t.Errorf("第二轮补签提交=%v want 追加 2026-10-06", got)
	}

	// 0 = 不限：按卡数补到用光。
	stub2 := &makeupStub{cells: makeupCells(), balance: 3}
	s2, a2 := makeupScheduler(t, stub2)
	s2.SetMakeupCardsPerRound(0)
	s2.makeupMissed(a2)
	if got := stub2.usedDates(); len(got) != 3 {
		t.Errorf("上限 0 时补签提交=%v want 3 条（卡数封顶，旧行为）", got)
	}
}

// TestMakeupMissedSkipsAlreadyMadeUpDates 已补登的日期不再提交（makeup_dates 是历史，不是待办）：
// 最近那个断点已补过就直接往前补，不会撞「date is not broken」把更早的断点一起挡掉。
func TestMakeupMissedSkipsAlreadyMadeUpDates(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 2, madeUp: []string{"2026-10-07"}}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a)

	got := stub.usedDates()
	want := []string{"2026-10-06", "2026-10-05"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("补签提交=%v want %v（跳过已补登的 10-07）", got, want)
	}
}

// TestMakeupMissedRespectsLaunchDate 补签下界不早于 launch_date：活动上线前的 0 分不是漏签。
func TestMakeupMissedRespectsLaunchDate(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 3, launch: "2026-10-06"}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a)

	got := stub.usedDates()
	want := []string{"2026-10-07", "2026-10-06"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("补签提交=%v want %v（10-05 在活动上线前，不补）", got, want)
	}
}

// TestMakeupMissedMissingLaunchDateDoesNotSpendCards 契约缺 launch_date：一张卡都不花，也不打 heatmap
// （先校验后请求：拿不到窗口就先别查日历，省一次只读调用）。
func TestMakeupMissedMissingLaunchDateDoesNotSpendCards(t *testing.T) {
	stub := &makeupStub{cells: makeupCells(), balance: 3, launchMissing: true}
	s, a := makeupScheduler(t, stub)

	s.makeupMissed(a)

	if got := stub.usedDates(); len(got) != 0 {
		t.Errorf("补签提交=%v want 空（launch_date 缺失不猜窗口）", got)
	}
	if n := stub.heatmapHits.Load(); n != 0 {
		t.Errorf("heatmap 请求=%d want 0（契约不全不查日历）", n)
	}
}
