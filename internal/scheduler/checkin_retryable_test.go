package scheduler

import (
	"errors"
	"net/http"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// TestCheckinRetryable 补签判据：计费类瞬时错误与 429 软限流都要排补签。
//
// 2026-12-08 线上实案：09:00 准点齐发 36 个号，第 2 个号被上游回
// 429 {"error_msg":"Too Many Requests"}（ErrSoftRate）。旧判据只认
// IsTransientBilling，而它明确把真·限流算作「不可重试」——那个号当天就漏签了，
// 要等 12 小时后的 21:00。补签只有 10m/40m 两轮、每轮单次写调用，代价可以忽略。
func TestCheckinRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"429 软限流（线上实案）", &upstream.Error{Kind: upstream.ErrSoftRate, Status: http.StatusTooManyRequests}, true},
		{"5xx 瞬时", &upstream.Error{Kind: upstream.ErrServer, Status: http.StatusInternalServerError}, true},
		{"网络层错误（非 *Error）", errors.New("dial tcp: connection refused"), true},
		{"业务拒绝（企业号不支持，客户端错误）", &upstream.Error{Kind: upstream.ErrClient, Status: http.StatusBadRequest}, false},
		{"模型无权限（11158，与签到无关但同类：不重试）", &upstream.Error{Kind: upstream.ErrModelBlocked, Status: http.StatusForbidden}, false},
	}
	for _, c := range cases {
		if got := checkinRetryable(c.err); got != c.want {
			t.Errorf("%s: checkinRetryable=%v want %v", c.name, got, c.want)
		}
	}
}
