package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// missingCodeFake 假上游：任务列表只下发 codes 里的 code，其余请求一律 200 空信封。
// 记录所有请求的 path+body，供断言「没有为不存在的任务打上游」。
type missingCodeFake struct {
	codes   []string
	mpCodes []string // mp 口径单独下发的 code；nil = 与 codes 相同（多数用例两路一致）
	accept  string   // 列表响应下发的 accept_status；空 = 不带该字段（进度未知）
	mu      sync.Mutex
	seen    []string
	mpErr   bool // true = mp 口径任务列表回 500（列表拿不到 → 不筛选）
}

func (f *missingCodeFake) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 小程序口径按**取值**认（tasks.go 发的是 "miniprogram"），不能按「有这个头」认：
		// 5.11.3 桌面端的新一轮出站头里，普通 RPC 请求也会带 X-Client-Platform: windows
		// （issue #257，真机抓包 155/155 条全带），按有无判定会把桌面请求误判成 mp。
		isMP := r.Header.Get("X-Client-Platform") == "miniprogram"
		var buf strings.Builder
		buf.WriteString(r.URL.Path)
		if isMP {
			buf.WriteString(" mp")
		}
		if b, _ := readAllBody(r); len(b) > 0 {
			buf.WriteString(" ")
			buf.Write(b)
		}
		f.mu.Lock()
		f.seen = append(f.seen, buf.String())
		mp, mpErr := isMP, f.mpErr
		codes := f.codes
		if mp && len(f.mpCodes) > 0 {
			codes = f.mpCodes
		}
		accept := f.accept
		f.mu.Unlock()

		if strings.Contains(r.URL.Path, "/growth/tasks") {
			if mp && mpErr {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			tasks := make([]any, 0, len(codes))
			for _, c := range codes {
				t := map[string]any{"task_code": c, "current": 0, "target": 1}
				if accept != "" {
					t["accept_status"] = accept
					t["current"], t["target"] = 1, 1
				}
				tasks = append(tasks, t)
			}
			body, _ := json.Marshal(map[string]any{"code": 0, "msg": "OK", "data": map[string]any{"tasks": tasks}})
			_, _ = w.Write(body)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"OK","data":{}}`))
	}
}

func readAllBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	return io.ReadAll(r.Body)
}

// missingCodePanel 装配指向 fake 上游的面板。接受 *missingCodeFake 或其扩展
// （如 claimedFake，经 asMissing 接口解引用回内嵌基座）。
type fakeProvider interface{ handler() http.HandlerFunc }

func missingCodePanel(t *testing.T, f fakeProvider) (*Panel, *auth.Auth) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL}
	a := &auth.Auth{UID: "cn-1", Nickname: "cn", AccessToken: "at"}
	pl := pool.New("")
	pl.Add(a)
	return New(Config{Pool: pl, Upstream: up}), a
}

// TestRunAutoAllSkipsCodesAccountDoesNotHave 账号任务列表里没有的 code 不再打上游
// （线上 26 个 CN 号每轮为 4 个已下线的任务白打 104 次调用），但结果行照旧是 skipped。
func TestRunAutoAllSkipsCodesAccountDoesNotHave(t *testing.T) {
	old := reportGap
	reportGap = 0
	t.Cleanup(func() { reportGap = old })

	f := &missingCodeFake{codes: []string{"chat_5"}}
	p, a := missingCodePanel(t, f)
	res := p.runAutoAllObserved(nil, a, nil)

	var sawSkipped bool
	for _, r := range res {
		if r["task_code"] == "template_5" {
			sawSkipped = r["status"] == "skipped" && r["message"] == "该账号没有此任务"
		}
	}
	if !sawSkipped {
		t.Errorf("template_5 应输出 skipped 行，实际结果 %+v", res)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.seen {
		if strings.Contains(req, "template_5") {
			t.Fatalf("不该为账号没有的任务打上游: %s", req)
		}
	}
}

// TestRunAutoAllNoFilterWhenListFails 列表读失败时不能筛选：一次读失败不该把所有任务跳过。
func TestRunAutoAllNoFilterWhenListFails(t *testing.T) {
	old := reportGap
	reportGap = 0
	t.Cleanup(func() { reportGap = old })

	f := &missingCodeFake{codes: []string{"chat_5"}, mpErr: true}
	p, a := missingCodePanel(t, f)
	res := p.runAutoAllObserved(nil, a, nil)
	if len(res) == 0 {
		t.Fatal("列表失败时仍应逐项执行并输出结果")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var sawNonList bool
	for _, req := range f.seen {
		if !strings.Contains(req, "/growth/tasks") {
			sawNonList = true
		}
	}
	if !sawNonList {
		t.Error("列表失败时应照旧执行动作，不能只顾跳过")
	}
}

// TestRunAutoAllSnapshotSkipsClaimed 阶段 0 快照已确认「已领奖」的任务不再逐项重拉
// 列表（issue #149）：整轮列表查询次数应停在阶段 0 的两次（默认 + mp），而不是
// 每个已领任务各多打一次。fake 的列表响应把所有 code 都标成 claimed。
func TestRunAutoAllSnapshotSkipsClaimed(t *testing.T) {
	old := reportGap
	reportGap = 0
	t.Cleanup(func() { reportGap = old })

	f := &claimedFake{missingCodeFake: missingCodeFake{codes: []string{"chat_5", "template_5", "Sequential_Tasks_1"}, accept: "claimed"}}
	p, a := missingCodePanel(t, f)
	res := p.runAutoAllObserved(nil, a, nil)

	var skipped int
	for _, r := range res {
		if r["status"] == "skipped" {
			skipped++
		}
	}
	if skipped == 0 {
		t.Fatalf("已领奖任务应输出 skipped 行: %+v", res)
	}
	if got := f.listCalls(); got != 2 {
		t.Fatalf("列表查询 %d 次，want 2（阶段 0 默认+mp 各一次，逐项不再拉）", got)
	}
}

// TestRunAutoAllUniformGapBetweenItems 每项之间统一留 reportGap：原来只在「执行了
// 动作」后等，查询类（进度未满、这一项没动作可跑）的项零间隔背靠背打上游，是
// issue #149 里 429 的来源。快照跳过项不打上游，不占 gap。
func TestRunAutoAllUniformGapBetweenItems(t *testing.T) {
	old := reportGap
	reportGap = 150 * time.Millisecond
	t.Cleanup(func() { reportGap = old })

	// 三个任务进度都已达标但没领奖：逐项都会查上游 + 领奖，但跑不出动作
	// （ActionRun=false），正好落在旧逻辑「只在 ActionRun 后等」的空档里。
	f := &missingCodeFake{codes: []string{"chat_5", "template_5", "Buddy_App"}, accept: "accepted"}
	p, a := missingCodePanel(t, f)
	start := time.Now()
	_ = p.runAutoAllObserved(nil, a, nil)
	// 旧逻辑（只在 ActionRun 后等）这三项之间零间隔，整轮远小于 3×gap。
	if elapsed := time.Since(start); elapsed < 3*reportGap {
		t.Fatalf("整轮耗时 %s < 3×gap，查询类项之间没有统一节流", elapsed.Round(time.Millisecond))
	}
}

// claimedFake 列表把全部任务下发为 claimed（已领奖）的 fake，并数列表查询次数。
type claimedFake struct {
	missingCodeFake
	mu2   sync.Mutex
	lists int
}

// Handler 覆写：只统计列表查询次数，列表内容由 missingCodeFake.accept 决定。
func (f *claimedFake) handler() http.HandlerFunc {
	inner := f.missingCodeFake.handler()
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/growth/tasks") {
			f.mu2.Lock()
			f.lists++
			f.mu2.Unlock()
		}
		inner(w, r)
	}
}

func (f *claimedFake) listCalls() int {
	f.mu2.Lock()
	defer f.mu2.Unlock()
	return f.lists
}

// TestRunAutoAllMergesBothTaskLists 默认与 mp 两份列表不一致时必须合并：上游任务中心
// 改版后 mp 口径不再是默认口径的超集，只拿 mp 列表会把默认列表里的任务判成「该账号
// 没有此任务」，一项都不做（issue #243 的 Library_read）。
func TestRunAutoAllMergesBothTaskLists(t *testing.T) {
	oldGap, oldPoll := reportGap, claimPollGap
	reportGap, claimPollGap = 0, 0
	t.Cleanup(func() { reportGap, claimPollGap = oldGap, oldPoll })

	f := &missingCodeFake{codes: []string{"Library_read"}, mpCodes: []string{"Sequential_Tasks_1"}}
	p, a := missingCodePanel(t, f)
	res := p.runAutoAllObserved(nil, a, nil)

	for _, r := range res {
		if r["task_code"] == "Library_read" && r["message"] == "该账号没有此任务" {
			t.Fatalf("只在默认列表下发的任务被当成不存在（两路列表没有合并）: %+v", res)
		}
	}
}

// TestTaskByCodeFallsBackToMPList 回读单个任务时默认列表未命中要再问 mp 口径：
// 常规任务也可能只在 mp 列表下发，不回落会把存在且未完成的任务判成「没有此任务」。
func TestTaskByCodeFallsBackToMPList(t *testing.T) {
	f := &missingCodeFake{codes: []string{"chat_5"}, mpCodes: []string{"Library_read"}}
	p, a := missingCodePanel(t, f)

	got, err := p.taskByCode(a, "Library_read")
	if err != nil {
		t.Fatalf("taskByCode: %v", err)
	}
	if got == nil {
		t.Fatal("默认列表未命中时应回落 mp 口径找到该任务")
	}
}

// TestRestoredTaskActionsRegistered 补回的四个任务必须有可跑的 run：
// 表项存在但 run 为 nil 会掉进「补领：无自动动作」，任务永远停在 0/N。
// 名单只钉「表项在且 run 非 nil」，不钉具体实现（Buddy_App_QQ 与 Buddy_App 共用
// runBuddyApp 是刻意的：同一组事件同时满足两个判据）。
func TestRestoredTaskActionsRegistered(t *testing.T) {
	for _, code := range []string{"Model_chat_GLM5.2", "Buddy_App_QQ", "create_canvas", "black_cat"} {
		act := autoActionFor(code)
		if act == nil {
			t.Errorf("%s 不在 autoActions 里：任务中心点了没有动作", code)
			continue
		}
		if act.run == nil {
			t.Errorf("%s 表项存在但 run 为 nil：执行器只会补领，永远做不动进度", code)
		}
	}
}
