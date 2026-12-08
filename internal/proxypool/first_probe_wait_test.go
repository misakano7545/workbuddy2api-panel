package proxypool

// 重启头几秒全池「未探测」时，经代理的出站要等首轮探测再选号，而不是立刻报
// 「没有可用线路」（issue #340：billing 启动刷新与真实入站都赶在 warm 的探测屏障之前，
// 同一秒里刷 WARN、真请求 503）。

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDoWaitsForFirstProbe(t *testing.T) {
	m := testManager(t, "")
	id := addProxy(t, m, "http://127.0.0.1:1")
	m.mu.Lock()
	m.probeStarted = true
	m.mu.Unlock()

	done := make(chan string, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, "http://example.invalid/", nil)
		_, err := m.Do(http.DefaultClient, req, "acct", "cn", "")
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		done <- msg
	}()

	// 探测回来、节点被判 healthy：等在 Do 上的请求应该醒来重选，真的去打这个节点。
	time.Sleep(150 * time.Millisecond)
	m.mu.Lock()
	m.health[id] = health{status: "healthy"}
	m.mu.Unlock()
	m.finishFirstProbe()

	select {
	case msg := <-done:
		if strings.Contains(msg, "no healthy proxy available") {
			t.Fatalf("首轮探测结束后应重选节点，实际仍报 %q", msg)
		}
		if !strings.Contains(msg, "proxy request failed") {
			t.Fatalf("应真的去连节点（127.0.0.1:1 拒连），err=%q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Do 在首轮探测结束后仍未返回")
	}
}

// 没有在跑的探测（测试池、稳态）时不能凭空等 10 秒：直接返回原始错误。
func TestDoFailsFastWithoutProbe(t *testing.T) {
	m := testManager(t, "")
	addProxy(t, m, "http://127.0.0.1:1")

	req, _ := http.NewRequest(http.MethodGet, "http://example.invalid/", nil)
	start := time.Now()
	_, err := m.Do(http.DefaultClient, req, "acct", "cn", "")
	elapsed := time.Since(start)

	if err == nil || !strings.Contains(err.Error(), "no healthy proxy available") {
		t.Fatalf("err=%v，want no healthy proxy available", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("没在探测时不该等，实际 %s", elapsed)
	}
}
