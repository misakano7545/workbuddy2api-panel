package server

import (
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

// TestEventArchiveUsesLogicalStatusAfterCommitted200 issue #440：SSE 在选号/等首帧
// 期间已提交 200 保活，之后失败（如 no_healthy_account 503）改不了外层状态码；
// 归档必须记请求统计里的逻辑状态，不能留下「status 200 + ok false」这种自相矛盾行。
func TestEventArchiveUsesLogicalStatusAfterCommitted200(t *testing.T) {
	tr := &requestTrace{
		id: "req-1", path: "/v1/responses", start: time.Now(),
		stat: &chatStat{status: 503, outcome: reqlog.OutcomeHTTPError},
	}
	e := tr.event(200) // responseObserver 看到的是已提交的 200
	if e.Status != 503 || e.OK || e.Outcome != reqlog.OutcomeHTTPError {
		t.Fatalf("已提交 200 后的失败归档 = status %d ok %v outcome %q，want 503 false http_error", e.Status, e.OK, e.Outcome)
	}
}

func TestEventArchiveKeepsLogicalStatusAndFallback(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name      string
		stat      *chatStat
		observed  int
		wantStat  int
		wantOK    bool
		wantOutcm string
	}{
		{"success", &chatStat{status: 200, outcome: reqlog.OutcomeSuccess}, 200, 200, true, reqlog.OutcomeSuccess},
		{"stream_error_committed_200", &chatStat{status: 502, outcome: reqlog.OutcomeStreamError}, 200, 502, false, reqlog.OutcomeStreamError},
		{"no_stat_ok", nil, 200, 200, true, reqlog.OutcomeSuccess},
		{"no_stat_error", nil, 401, 401, false, reqlog.OutcomeHTTPError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &requestTrace{id: "req", path: "/v1/chat/completions", start: now, stat: tc.stat}
			e := tr.event(tc.observed)
			if e.Status != tc.wantStat || e.OK != tc.wantOK || e.Outcome != tc.wantOutcm {
				t.Errorf("event = status %d ok %v outcome %q, want %d %v %q",
					e.Status, e.OK, e.Outcome, tc.wantStat, tc.wantOK, tc.wantOutcm)
			}
		})
	}
}
