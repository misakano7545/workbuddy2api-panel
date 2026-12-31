// inboundlimiter.go 可选的入站 chat 令牌桶 + 在途并发闸。
//
// 为什么需要：账号池内部的冷却/熔断/预算闸都作用在「出站选号」侧；当某个客户端
// 以固定高并发（如 6~8 worker）持续打 /v1/chat/completions 时，池子尚未判定任何
// 账号故障，请求就已经被放大到上游，既容易触发上游 401/session 风控，也会让
// 低并发客户端在 in_flight 满时吃 503。
//
// 默认全 0 = 关闭，不改变现有吞吐。开启后超限回 429 + Retry-After，让客户端
// 退避重试而不是把健康号打到风控；热重载即时生效。
package server

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// InboundChatLimitConfig 入站 chat 限流配置；三项全为 0 表示关闭。
type InboundChatLimitConfig struct {
	PerMin        int `json:"per_min"`        // 每分钟放行请求数；<=0 不限速率
	Burst         int `json:"burst"`          // 令牌桶容量；<=0 按 PerMin 取至少 1
	MaxConcurrent int `json:"max_concurrent"` // 最大在途 chat 请求数；<=0 不限并发
}

type inboundChatLimiter struct {
	mu       sync.Mutex
	perMin   int
	burst    float64
	maxConc  int
	tokens   float64
	last     time.Time
	inflight int
}

// newInboundChatLimiter 返回 nil 表示关闭（三项均 <=0）。
func newInboundChatLimiter(c InboundChatLimitConfig) *inboundChatLimiter {
	if c.PerMin <= 0 && c.MaxConcurrent <= 0 && c.Burst <= 0 {
		return nil
	}
	perMin := max(c.PerMin, 0)
	burst := float64(c.Burst)
	if burst <= 0 {
		burst = float64(max(perMin, 1))
	}
	return &inboundChatLimiter{
		perMin:  perMin,
		burst:   burst,
		maxConc: max(c.MaxConcurrent, 0),
		tokens:  burst,
		last:    time.Now(),
	}
}

// Acquire 尝试占用一个入站槽位。返回 release（必须调用）与建议退避秒数。
func (l *inboundChatLimiter) Acquire() (release func(), retryAfter int, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.perMin > 0 {
		l.tokens = math.Min(l.burst, l.tokens+now.Sub(l.last).Seconds()*float64(l.perMin)/60.0)
	}
	l.last = now
	if l.maxConc > 0 && l.inflight >= l.maxConc {
		return nil, 2, false
	}
	if l.perMin > 0 {
		if l.tokens < 1.0 {
			wait := (1.0 - l.tokens) * 60.0 / float64(l.perMin)
			return nil, max(1, int(math.Ceil(wait))), false
		}
		l.tokens -= 1.0
	}
	l.inflight++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.inflight = max(0, l.inflight-1)
			l.mu.Unlock()
		})
	}, 0, true
}

// admitInboundChat 在 chatCompletions 入口调用；返回 release 供 defer，429 时 ok=false。
func (h *Handler) admitInboundChat(w http.ResponseWriter) (func(), bool) {
	lim := h.inboundLimiter.Load()
	if lim == nil {
		return func() {}, true
	}
	release, retryAfter, ok := lim.Acquire()
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded",
			"chat request rate limited; retry after "+strconv.Itoa(retryAfter)+"s")
		return nil, false
	}
	return release, true
}

// SetInboundChatLimit 热更新入站限流（全 0 关闭 nil）。
func (h *Handler) SetInboundChatLimit(c InboundChatLimitConfig) {
	h.inboundLimiter.Store(newInboundChatLimiter(c))
}
