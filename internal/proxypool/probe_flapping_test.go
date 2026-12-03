package proxypool

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 探测抖动长跑：节点在「慢到超预算」与「秒回」之间反复切换多轮，检查两件事——
//  1. 状态机在两个方向都能正确翻转（不会卡死在 unhealthy 或 healthy）
//  2. 反复 CheckAll 之后 goroutine 数不涨（探测有 8 并发槽，泄漏会累积）
//
// 背景：默认探测预算刚从 10s 提到 30s（hub#63），预算变长意味着单轮探测占用槽位更久，
// 泄漏或槽位不释放的表现会被放大，所以专门压这一条。
func TestProbeFlappingStability(t *testing.T) {
	const (
		rounds    = 6
		nodeCount = 4
		probeCost = 3 * time.Second // 比探测预算（1s）慢得多：1s vs 1s 在 CI 上是掷硬币，
		// 曾把 LastError 断言打成随机红
		threshold  = 2
		successNee = 2
	)

	var slow atomic.Bool
	slow.Store(false)
	handler := func(w http.ResponseWriter, _ *http.Request) {
		if slow.Load() {
			time.Sleep(probeCost)
		}
		w.WriteHeader(200)
	}
	// 每个节点一个独立 server：Import 按 URL 去重，同一 URL 导多次只会留一个。
	urls := make([]string, 0, nodeCount)
	for i := 0; i < nodeCount; i++ {
		srv := httptest.NewServer(http.HandlerFunc(handler))
		defer srv.Close()
		urls = append(urls, srv.URL)
	}

	m, err := New(t.TempDir()+"/p.json", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	st := DefaultSettings()
	st.URL = urls[0]
	st.IntervalSeconds = 1
	st.TimeoutSeconds = 1 // 比 probeCost 短：慢节点必然超时
	st.FailureThreshold = threshold
	st.SuccessThreshold = successNee
	if err := m.Configure(st); err != nil {
		t.Fatal(err)
	}
	for i, u := range urls {
		if res, err := m.Import(u); err != nil || len(res) != 1 || res[0].Status != "added" {
			t.Fatalf("导入节点 %d: %v %+v", i, err, res)
		}
	}
	if got := len(m.Snapshot().Proxies); got != nodeCount {
		t.Fatalf("节点数 = %d, want %d", got, nodeCount)
	}

	ctx := context.Background()
	// 判定用「轮询到状态翻转」而不是「调 N 次 CheckAll」：CheckAll 会跳过仍在探测中的
	// 节点（m.checking），连调两次在慢机器上可能只累计到 1 次失败。
	waitFor := func(want string, deadline time.Duration) error {
		end := time.Now().Add(deadline)
		for time.Now().Before(end) {
			m.CheckAll(ctx)
			all := true
			for _, p := range m.Snapshot().Proxies {
				if p.Status != want {
					all = false
					break
				}
			}
			if all {
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		return fmt.Errorf("%v 内未全部变为 %s", deadline, want)
	}

	for r := 0; r < rounds; r++ {
		// 慢：节点比 1s 探测预算慢 → 应全部变 unhealthy
		slow.Store(true)
		if err := waitFor("unhealthy", 15*time.Second); err != nil {
			t.Fatalf("第 %d 轮慢速阶段: %v（详情 %+v）", r, err, m.Snapshot().Proxies)
		}
		for _, p := range m.Snapshot().Proxies {
			if p.LastError != "health check timed out" {
				t.Fatalf("第 %d 轮：LastError=%q, want health check timed out", r, p.LastError)
			}
		}

		// 快：节点秒回 → 应全部恢复 healthy（不需要重启，这是与 hub#63 的关键差异）
		slow.Store(false)
		if err := waitFor("healthy", 15*time.Second); err != nil {
			t.Fatalf("第 %d 轮快速阶段: %v（详情 %+v）", r, err, m.Snapshot().Proxies)
		}
		for _, p := range m.Snapshot().Proxies {
			if p.LastError != "" {
				t.Fatalf("第 %d 轮恢复后 LastError 应清空，实得 %q", r, p.LastError)
			}
		}
	}

	runtime.GC()
	time.Sleep(500 * time.Millisecond)
	// 只数 proxypool 自己的 goroutine：httptest 的 accept/handler 会随空闲连接常驻，
	// 全量计数会把它们的正常增长误报成泄漏。
	if now, stacks := countProxyPoolGoroutines(); now > 0 {
		t.Fatalf("%d 轮抖动后仍有 %d 个 proxypool goroutine 常驻，疑似泄漏:\n%s", rounds, now, stacks)
	} else {
		t.Logf("goroutine: %d 轮抖动后无 proxypool 常驻 goroutine（无泄漏），全量 %d", rounds, runtime.NumGoroutine())
	}
}

// countProxyPoolGoroutines 返回「非测试代码」的 proxypool goroutine 数与栈文本。
// 必须排除含 _test.go 的栈：httptest 的 handler 闭包定义在测试文件里，栈上同样
// 带 internal/proxypool 路径，会把服务端的常驻 goroutine 当成泄漏。
func countProxyPoolGoroutines() (int, string) {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	stacks := string(buf[:n])
	count := 0
	for _, g := range strings.Split(stacks, "\n\n") {
		if strings.Contains(g, "internal/proxypool") && !strings.Contains(g, "_test.go") {
			count++
		}
	}
	return count, stacks
}
