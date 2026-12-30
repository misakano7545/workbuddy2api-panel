// restrict_media_test.go 出图 / 出视频的 11140 连坐保护（#467）：命中即停手、暂停期内
// 快速失败、派发占在途名额——与 chat 同口径（restrict_test.go 是 chat 侧的同一组用例）。
package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

func globalImagePool() *pool.Pool {
	return testPoolWith(
		&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"},
		&auth.Auth{UID: "g2", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"},
		&auth.Auth{UID: "g3", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"},
	)
}

func postGlobalImage(t *testing.T, h *Handler) *httptest.ResponseRecorder {
	t.Helper()
	return postImage(t, h, `{"model":"global:hy-image-3.5","prompt":"a cat"}`)
}

// 出图命中 11140：只打一次上游，第二个被限制的号把 global 域推进暂停，之后该域直接 503。
// 修复前每个请求按 imageAttempts 连换 3 个号，一条 restriction wave 也没有。
func TestImagesStopsRotationOnRestrictedAccount(t *testing.T) {
	f := &imageFake{status: 403, body: restrictBody}
	p := globalImagePool()
	h := NewHandler(Config{Pool: p, Upstream: f.client(), RestrictionHold: 30 * time.Minute})

	postGlobalImage(t, h)
	if len(f.paths) != 1 {
		t.Fatalf("calls=%d want 1（命中 11140 不许换号继续打）", len(f.paths))
	}
	postGlobalImage(t, h)
	if len(f.paths) != 2 {
		t.Fatalf("calls=%d want 2（每个请求各打一次）", len(f.paths))
	}
	if _, _, _, n, _ := p.CountsDetailed(); n != 2 {
		t.Fatalf("被限制的号应禁用, disabled=%d", n)
	}
	rec := postGlobalImage(t, h)
	if len(f.paths) != 2 || rec.Code != 503 ||
		!strings.Contains(rec.Body.String(), "account_restricted_hold") ||
		rec.Header().Get("Retry-After") == "" {
		t.Fatalf("暂停期内应 503 + Retry-After 且不打上游: calls=%d code=%d body=%s",
			len(f.paths), rec.Code, rec.Body)
	}
	if d := h.restrict.remaining("cn"); d != 0 {
		t.Fatalf("global 的暂停不该波及 cn, remaining=%v", d)
	}
}

// 普通上游故障（裸 500）照旧换号：别把现有轮转改坏。
func TestImagesKeepsRotatingOnServerError(t *testing.T) {
	f := &imageFake{status: 500, body: `{"code":500,"msg":"internal"}`}
	p := globalImagePool()
	h := NewHandler(Config{Pool: p, Upstream: f.client(), RestrictionHold: 30 * time.Minute})

	postGlobalImage(t, h)
	if len(f.paths) != imageAttempts {
		t.Fatalf("calls=%d want %d（非 11140 应照常换号）", len(f.paths), imageAttempts)
	}
	if d := h.restrict.remaining("global"); d != 0 {
		t.Fatalf("非 11140 不该凑成连坐暂停, remaining=%v", d)
	}
}

// 出图派发要占在途名额，否则 pool.max_in_flight* 对出图完全不生效（#467 报告人实测峰值在途 108）。
func TestImagesHoldsInFlightSlot(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"})
	p.SetMaxInFlightGlobal(2)
	inFlight := -1
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if s, ok := p.Status("g1"); ok {
				inFlight = s.InFlight
			}
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(imageOK)),
			}, nil
		})},
		ChatBaseGlobal: "https://global.example",
		GlobalEnabled:  true,
	}
	h := NewHandler(Config{Pool: p, Upstream: up})

	if rec := postGlobalImage(t, h); rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if inFlight != 1 {
		t.Fatalf("出图期间该账号 in_flight=%d want 1（不占名额 = 在途上限对出图无效）", inFlight)
	}
	if s, _ := p.Status("g1"); s.InFlight != 0 {
		t.Fatalf("请求结束后应释放名额, in_flight=%d", s.InFlight)
	}
}

// 出视频提交命中 11140：同样只打一次上游，第二个号把 cn 域推进暂停。
func TestVideosStopsRotationOnRestrictedAccount(t *testing.T) {
	f := &videoFake{on: func(videoCall) (int, string) { return 403, restrictBody }}
	p := testPoolWith(
		&auth.Auth{UID: "c1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
		&auth.Auth{UID: "c2", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
		&auth.Auth{UID: "c3", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
	)
	h := NewHandler(Config{Pool: p, Upstream: f.client(), RestrictionHold: 30 * time.Minute})
	body := `{"model":"cn:minimax-video-h3","prompt":"一只猫在草地上奔跑","seconds":4}`

	postVideo(t, h, body)
	if n := len(f.snapshot()); n != 1 {
		t.Fatalf("calls=%d want 1（命中 11140 不许换号继续打）", n)
	}
	postVideo(t, h, body)
	if n := len(f.snapshot()); n != 2 {
		t.Fatalf("calls=%d want 2（每个请求各打一次）", n)
	}
	rec := postVideo(t, h, body)
	if n := len(f.snapshot()); n != 2 || rec.Code != 503 ||
		!strings.Contains(rec.Body.String(), "account_restricted_hold") ||
		rec.Header().Get("Retry-After") == "" {
		t.Fatalf("暂停期内应 503 + Retry-After 且不打上游: calls=%d code=%d body=%s",
			n, rec.Code, rec.Body)
	}
}

// 出视频提交同样占在途名额（提交是账号级上游调用；出片后的轮询不占）。
func TestVideosHoldInFlightSlotOnSubmit(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "c1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"})
	inFlight := -1
	f := &videoFake{on: func(videoCall) (int, string) {
		if s, ok := p.Status("c1"); ok {
			inFlight = s.InFlight
		}
		return 200, videoSubmitOK
	}}
	h := NewHandler(Config{Pool: p, Upstream: f.client()})

	if rec := postVideo(t, h, `{"model":"cn:minimax-video-h3","prompt":"一只猫","seconds":4}`); rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if inFlight != 1 {
		t.Fatalf("提交期间该账号 in_flight=%d want 1", inFlight)
	}
	if s, _ := p.Status("c1"); s.InFlight != 0 {
		t.Fatalf("提交结束后应释放名额, in_flight=%d", s.InFlight)
	}
}

// 名额占满是「池子忙」，不是「池子空」（判审复现的现场）：一个 global 号、
// max_in_flight_global=1、名额已被占住 → 出图必须报在途占满（429 pool_busy +
// Retry-After），而不是「没有可用的 global 账号」。后者会让下游按「服务不可用」
// 盲目重试，把名额压得更满（chat 侧同一结论，issue #316）。
// busyWaitCap 在 TestMain 里为 0：这里验的是等过之后仍占满的末端出口。
func TestImagesReportsInFlightFullNotNoAccount(t *testing.T) {
	f := &imageFake{status: 200, body: imageOK}
	p := testPoolWith(&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"})
	p.SetMaxInFlightGlobal(1)
	if !p.Acquire("g1") {
		t.Fatal("预置在途名额失败")
	}
	h := NewHandler(Config{Pool: p, Upstream: f.client()})

	rec := postGlobalImage(t, h)
	if len(f.paths) != 0 {
		t.Fatalf("选不到号不该打上游, calls=%d", len(f.paths))
	}
	if strings.Contains(rec.Body.String(), "没有可用的 global 账号") {
		t.Fatalf("在途占满被报成「池子没号」: code=%d body=%s", rec.Code, rec.Body)
	}
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "pool_busy") {
		t.Fatalf("want 429 pool_busy, got code=%d body=%s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Error("缺 Retry-After：客户端无从知道等多久")
	}
}

// 同一判据下的反面：号真的不可用（禁用）时仍报「没有可用的 global 账号」，
// 别把两种成因混成一句。
func TestImagesStillReportsNoAccountWhenPoolEmpty(t *testing.T) {
	f := &imageFake{status: 200, body: imageOK}
	p := testPoolWith(&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"})
	p.Disable("g1", "test")
	h := NewHandler(Config{Pool: p, Upstream: f.client()})

	rec := postGlobalImage(t, h)
	if rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), "没有可用的 global 账号") {
		t.Fatalf("want 503 没有可用的 global 账号, got code=%d body=%s", rec.Code, rec.Body)
	}
}

// 名额在等待上限内腾出来就该出图成功（issue #467 要的「排队/换号」）：
// 媒体自本次起占名额，若不等一手，并发出图会在几百毫秒的高峰里直接失败。
func TestImagesWaitsForInFlightSlot(t *testing.T) {
	old := busyWaitCap
	busyWaitCap = 3 * time.Second
	t.Cleanup(func() { busyWaitCap = old })

	f := &imageFake{status: 200, body: imageOK}
	p := testPoolWith(&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"})
	p.SetMaxInFlightGlobal(1)
	if !p.Acquire("g1") {
		t.Fatal("预置在途名额失败")
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		p.Release("g1") // 在途的那个请求收尾
	}()
	h := NewHandler(Config{Pool: p, Upstream: f.client()})

	start := time.Now()
	rec := postGlobalImage(t, h)
	if rec.Code != 200 || len(f.paths) != 1 {
		t.Fatalf("名额释放后应出图成功: code=%d calls=%d body=%s", rec.Code, len(f.paths), rec.Body)
	}
	if d := time.Since(start); d < 100*time.Millisecond {
		t.Errorf("没有真的等名额（%v）", d)
	}
	if s, _ := p.Status("g1"); s.InFlight != 0 {
		t.Errorf("结束后应释放名额, in_flight=%d", s.InFlight)
	}
}

// 出视频提交同一口径：在途占满报 429 pool_busy，不报「没有可用的 cn 账号」。
func TestVideosReportsInFlightFullNotNoAccount(t *testing.T) {
	f := &videoFake{on: func(videoCall) (int, string) { return 200, videoSubmitOK }}
	p := testPoolWith(&auth.Auth{UID: "c1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"})
	p.SetMaxInFlight(1)
	if !p.Acquire("c1") {
		t.Fatal("预置在途名额失败")
	}
	h := NewHandler(Config{Pool: p, Upstream: f.client()})

	rec := postVideo(t, h, `{"model":"cn:minimax-video-h3","prompt":"一只猫","seconds":4}`)
	if n := len(f.snapshot()); n != 0 {
		t.Fatalf("选不到号不该打上游, calls=%d", n)
	}
	if strings.Contains(rec.Body.String(), "没有可用的 cn 账号") {
		t.Fatalf("在途占满被报成「池子没号」: code=%d body=%s", rec.Code, rec.Body)
	}
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "pool_busy") ||
		rec.Header().Get("Retry-After") == "" {
		t.Fatalf("want 429 pool_busy + Retry-After, got code=%d body=%s", rec.Code, rec.Body)
	}
}
