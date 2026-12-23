package panel

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
)

// 窗口聚合：本窗口计数/首次/最近/分布桶、上一窗口计数、活跃判定、稳定 key 与问题域。
func TestAggregateErrorsRangeWindow(t *testing.T) {
	now := time.Date(2026, 12, 23, 16, 0, 0, 0, cst.Loc)
	from, to := now.Add(-24*time.Hour), now
	prevFrom, prevTo := from.Add(-24*time.Hour), from
	line := func(ts time.Time, msg string) LogLine {
		return LogLine{Text: msg, TS: ts}
	}
	up := `WARN: [upstream] chat_stream acct=示例号(00000002): upstream 429 soft_rate body={"code":6004}`
	rows := AggregateErrorsRange([]LogLine{
		line(now.Add(-30*time.Minute), up),
		line(now.Add(-2*time.Minute), up),
		line(now.Add(-25*time.Hour), up), // 上一窗口
		line(now.Add(-50*time.Hour), up), // 更早：不统计
		line(now.Add(-1*time.Minute), `WARN: [toolonly] acct=示例号(00000002) 说一句就停`),
	}, ErrRange{From: from, To: to, PrevFrom: prevFrom, PrevTo: prevTo})
	if len(rows) != 2 {
		t.Fatalf("行数=%d want 2：%+v", len(rows), rows)
	}
	r := rows[0]
	if r.Kind != "模型限流(6004)" || r.Count != 2 || r.PrevCount != 1 {
		t.Fatalf("计数不对：%+v", r)
	}
	if r.First != formatErrTime(now.Add(-30*time.Minute)) || r.Last != formatErrTime(now.Add(-2*time.Minute)) {
		t.Errorf("首次/最近时刻不对：%+v", r)
	}
	if len(r.Buckets) != errBuckets {
		t.Fatalf("分布桶数=%d want %d", len(r.Buckets), errBuckets)
	}
	sum := 0
	for _, n := range r.Buckets {
		sum += n
	}
	if sum != r.Count {
		t.Errorf("分布桶之和=%d want %d", sum, r.Count)
	}
	if !r.Active {
		t.Errorf("10 分钟前还在发生应判活跃：%+v", r)
	}
	if r.Scope != scopeModel {
		t.Errorf("scope=%q want %q", r.Scope, scopeModel)
	}
	// 昵称变了确认键也不变：key 用 uid8 而不是昵称。
	if r.Key != "00000002\x1f模型限流(6004)\x1f" {
		t.Errorf("key=%q 不含 uid8 前缀", r.Key)
	}
	if rows[1].Sev != sevInfo || rows[1].Scope != scopeGateway {
		t.Errorf("续写救援应归 info/网关：%+v", rows[1])
	}
}

// 窗口边界：From/To 闭区间；PrevTo 之前（不含）算上一窗口；只出现在上一窗口的行不进结果。
func TestAggregateErrorsRangeBoundary(t *testing.T) {
	now := time.Date(2026, 12, 23, 16, 0, 0, 0, cst.Loc)
	from, to := now.Add(-time.Hour), now
	prevFrom, prevTo := from.Add(-time.Hour), from
	msg := `WARN: [upstream] chat_stream acct=a(1): upstream 429 soft_rate body={"code":6004}`
	rows := AggregateErrorsRange([]LogLine{
		{Text: msg, TS: from},                       // 正好 From：本窗口
		{Text: msg, TS: to},                         // 正好 To：本窗口
		{Text: msg, TS: prevFrom},                   // 上一窗口
		{Text: msg, TS: from.Add(-1 * time.Second)}, // 上一窗口（PrevTo 前）
	}, ErrRange{From: from, To: to, PrevFrom: prevFrom, PrevTo: prevTo})
	if len(rows) != 1 {
		t.Fatalf("行数=%d want 1：%+v", len(rows), rows)
	}
	if rows[0].Count != 2 || rows[0].PrevCount != 2 {
		t.Errorf("count=%d prev=%d want 2/2", rows[0].Count, rows[0].PrevCount)
	}
	// 只有上一窗口的行：不进本窗口结果。
	only := AggregateErrorsRange([]LogLine{{Text: msg, TS: prevFrom.Add(time.Minute)}},
		ErrRange{From: from, To: to, PrevFrom: prevFrom, PrevTo: prevTo})
	if len(only) != 0 {
		t.Errorf("只有上一窗口的行不应出现：%+v", only)
	}
}

// 按类型分组 + 概览计数：跨账号/模型合并、去重计数、未确认数。
func TestGroupErrorsAndTotals(t *testing.T) {
	now := time.Now()
	rows := AggregateErrorsRange([]LogLine{
		{Text: `WARN: [upstream] chat_stream acct=a(1) model=m1: upstream 429 soft_rate body={"code":6004}`, TS: now},
		{Text: `WARN: [upstream] chat_stream acct=b(2) model=m1: upstream 429 soft_rate body={"code":6004}`, TS: now},
		{Text: `WARN: [upstream] chat_stream acct=a(1) model=m2: upstream 429 soft_rate body={"code":6004}`, TS: now},
		{Text: `WARN: [upstream] chat_stream acct=a(1): transport error: boom`, TS: now},
	}, ErrRange{From: now.Add(-time.Hour), To: now})
	for i := range rows {
		if rows[i].Account == "a(1)" && rows[i].Model == "m1" {
			rows[i].Acked = true
		}
	}
	groups := GroupErrors(rows)
	if len(groups) != 2 {
		t.Fatalf("分组数=%d want 2：%+v", len(groups), groups)
	}
	g := groups[0]
	if g.Kind != "模型限流(6004)" || g.Count != 3 || g.Accounts != 2 || g.Models != 2 || g.Rows != 3 {
		t.Fatalf("分组汇总不对：%+v", g)
	}
	if g.Unacked != 2 {
		t.Errorf("未确认明细行数=%d want 2", g.Unacked)
	}
	if !g.Active {
		t.Errorf("刚刚发生应判活跃：%+v", g)
	}
	tot := SumErrTotals(rows)
	if tot.Bad != 4 || tot.Unacked != 3 || tot.Rows != 4 || tot.Active != 4 {
		t.Errorf("totals=%+v", tot)
	}
}

// 端点：窗口参数校验 + 响应结构 + 确认状态实时合并（缓存不影响确认生效）。
func TestErrorSummaryWindowAndAck(t *testing.T) {
	ackPath := filepath.Join(t.TempDir(), "panel-error-acks.json")
	p := New(Config{ErrorAckFile: ackPath})
	p.Logs().Write([]byte("WARN: [upstream] chat_stream acct=a(1): upstream 429 soft_rate body={\"code\":6004}\n"))

	// 非法窗口 → 400。
	rec := httptest.NewRecorder()
	p.errorSummary(rec, httptest.NewRequest("GET", "/panel/api/error_summary?window=99h", nil))
	if rec.Code != 400 {
		t.Fatalf("非法窗口状态码=%d want 400", rec.Code)
	}

	type summary struct {
		Window   string     `json:"window"`
		Source   string     `json:"source"`
		Scanned  int        `json:"scanned"`
		Rows     []ErrStat  `json:"rows"`
		Groups   []ErrGroup `json:"groups"`
		Totals   ErrTotals  `json:"totals"`
		PrevOK   bool       `json:"prev_available"`
		FromAt   string     `json:"from_at"`
		ToAt     string     `json:"to_at"`
		AckError string     `json:"ack_error"`
	}
	get := func(q string) summary {
		rec := httptest.NewRecorder()
		p.errorSummary(rec, httptest.NewRequest("GET", "/panel/api/error_summary"+q, nil))
		if rec.Code != 200 {
			t.Fatalf("summary %s 状态码=%d body=%s", q, rec.Code, rec.Body.String())
		}
		var out summary
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应不是 JSON：%v", err)
		}
		return out
	}
	s := get("?window=1h")
	if s.Window != "1h" || s.Source != "ring" || s.Scanned != 1 || len(s.Rows) != 1 || len(s.Groups) != 1 {
		t.Fatalf("窗口 1h 响应不对：%+v", s)
	}
	if s.FromAt == "" || s.ToAt == "" || s.Totals.Unacked != 1 {
		t.Errorf("缺窗口信息或概览不对：%+v", s)
	}
	key := s.Rows[0].Key
	if key == "" || s.Rows[0].Acked {
		t.Fatalf("未确认行应带 key 且 acked=false：%+v", s.Rows[0])
	}

	// 确认 → 同一秒内再查（走缓存）也应看到 acked=true。
	bodyBytes, _ := json.Marshal(map[string]any{"action": "ack", "keys": []string{key}})
	rec = httptest.NewRecorder()
	p.errorAck(rec, httptest.NewRequest("POST", "/panel/api/error_ack", strings.NewReader(string(bodyBytes))))
	if rec.Code != 200 {
		t.Fatalf("ack 状态码=%d body=%s", rec.Code, rec.Body.String())
	}
	s = get("?window=1h")
	if !s.Rows[0].Acked || s.Rows[0].AckedAt == "" {
		t.Fatalf("确认后应 acked=true：%+v", s.Rows[0])
	}
	if s.Totals.Unacked != 0 {
		t.Errorf("确认后 unacked=%d want 0", s.Totals.Unacked)
	}
	if s.Groups[0].Unacked != 0 {
		t.Errorf("确认后分组 unacked=%d want 0", s.Groups[0].Unacked)
	}

	// 取消确认。
	unackBytes, _ := json.Marshal(map[string]any{"action": "unack", "keys": []string{key}})
	rec = httptest.NewRecorder()
	p.errorAck(rec, httptest.NewRequest("POST", "/panel/api/error_ack",
		strings.NewReader(string(unackBytes))))
	if rec.Code != 200 {
		t.Fatalf("unack 状态码=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := get("?window=1h"); got.Rows[0].Acked {
		t.Fatalf("取消确认后仍 acked=true：%+v", got.Rows[0])
	}

	// 空 keys / 未知 action → 400。
	for _, b := range []string{`{"action":"ack","keys":[]}`, `{"action":"mute","keys":["k"]}`} {
		rec = httptest.NewRecorder()
		p.errorAck(rec, httptest.NewRequest("POST", "/panel/api/error_ack", strings.NewReader(b)))
		if rec.Code != 400 {
			t.Errorf("body=%s 状态码=%d want 400", b, rec.Code)
		}
	}
}

// 落盘日志的窗口扫描：跨天跳文件、行内 TS 过滤、坏行跳过。
func TestLogStoreScanRange(t *testing.T) {
	dir := t.TempDir()
	s := NewLogStore(dir, 7, 1)
	if s == nil {
		t.Fatal("LogStore 创建失败")
	}
	defer s.Close()
	d1 := time.Date(2026, 12, 22, 10, 0, 0, 0, cst.Loc)
	d2 := time.Date(2026, 12, 23, 10, 0, 0, 0, cst.Loc)
	s.Append(LogEntry{TS: d1, Text: "WARN: old day", Ch: ChSys})
	s.Append(LogEntry{TS: d2, Text: "WARN: new day", Ch: ChSys})
	var got []string
	n := s.ScanRange(d2.Add(-time.Hour), d2.Add(time.Hour), func(e LogEntry) { got = append(got, e.Text) })
	if n != 1 || len(got) != 1 || got[0] != "WARN: new day" {
		t.Fatalf("扫描结果不对：n=%d got=%v", n, got)
	}
	if day, ok := s.OldestDay(); !ok || day.Format("2006-01-02") != "2026-12-22" {
		t.Fatalf("OldestDay=%v ok=%v", day, ok)
	}
	// 损坏行不影响其它行。
	bad := filepath.Join(dir, "panel-2026-12-23.2.jsonl")
	if err := os.WriteFile(bad, []byte("{broken\n"+`{"ts":"2026-12-23T10:30:00+08:00","text":"WARN: after bad","ch":"sys"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got = nil
	n = s.ScanRange(d2, d2.Add(2*time.Hour), func(e LogEntry) { got = append(got, e.Text) })
	if n != 2 || len(got) != 2 {
		t.Fatalf("损坏行后仍应读到两行：n=%d got=%v", n, got)
	}
}

// 确认状态存储：持久化、重载、取消、过期清理、坏文件容错。
func TestErrorAckStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel-error-acks.json")
	s := NewErrorAckStore(path)
	now := time.Now()
	if err := s.Ack([]string{"k1", "k2"}, now); err != nil {
		t.Fatalf("Ack 失败：%v", err)
	}
	if s.Get("k1") != now.Unix() || s.Count() != 2 {
		t.Fatalf("内存状态不对：get=%d count=%d", s.Get("k1"), s.Count())
	}
	// 重新加载：状态持久化。
	s2 := NewErrorAckStore(path)
	if s2.Get("k1") != now.Unix() || s2.Get("k2") != now.Unix() {
		t.Fatalf("重载后确认状态丢失：k1=%d k2=%d", s2.Get("k1"), s2.Get("k2"))
	}
	if err := s2.Unack([]string{"k1"}); err != nil {
		t.Fatalf("Unack 失败：%v", err)
	}
	if s2.Get("k1") != 0 || s2.Get("k2") == 0 {
		t.Fatalf("取消确认不对：k1=%d k2=%d", s2.Get("k1"), s2.Get("k2"))
	}
	// 超过 30 天的条目在写盘时清理。
	s3 := NewErrorAckStore("")
	if err := s3.Ack([]string{"old"}, now.Add(-40*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s3.Ack([]string{"new"}, now); err != nil {
		t.Fatal(err)
	}
	if s3.Get("old") != 0 || s3.Get("new") == 0 {
		t.Fatalf("过期清理不对：old=%d new=%d", s3.Get("old"), s3.Get("new"))
	}
	// 坏文件：从空表开始并记录错误，不 panic。
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	s4 := NewErrorAckStore(bad)
	if s4.Count() != 0 || s4.Error() == "" {
		t.Fatalf("坏文件应从空表开始并报错：count=%d err=%q", s4.Count(), s4.Error())
	}
	// 空路径 = 仅内存，写盘不报错。
	s5 := NewErrorAckStore("")
	if err := s5.Ack([]string{"x"}, now); err != nil || s5.Get("x") == 0 {
		t.Fatalf("内存模式失败：%v", err)
	}
}
