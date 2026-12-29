package reqlog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestReadSkipsVanishedFile 列举之后文件消失（prune 按保留期/体积上限删除、按天轮转）
// 不能让整页读失败。
//
// 复现方式：目录里放一个指向不存在目标的 requests-*.jsonl 软链——ReadDir 能看到它、
// Info() 也成功，Open 时却 ENOENT，正好等价于「列举后、打开前被删」的竞态窗口。
// 生产实案（2026-12-08）：面板请求事件页 500
// "open data/request-logs/requests-2026-12-08.4.jsonl: no such file or directory"。
func TestReadSkipsVanishedFile(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ev := Event{
		Time:      now,
		RequestID: "r1",
		Path:      "/v1/chat/completions",
		Status:    200,
		OK:        true,
		Outcome:   OutcomeSuccess,
		Model:     "deepseek-v4.1-flash",
	}
	writeEventLine(t, filepath.Join(dir, "requests-"+now.Format("2006-01-02")+".jsonl"), ev)
	// 悬空软链：模拟列举后消失的分片。
	gone := filepath.Join(dir, "requests-"+now.Add(-24*time.Hour).Format("2006-01-02")+".9.jsonl")
	if err := os.Symlink(filepath.Join(dir, "does-not-exist.jsonl"), gone); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	rec := New(Config{Dir: dir, Enabled: true})
	rows, err := rec.ReadArchive(10, Filter{})
	if err != nil {
		t.Fatalf("消失的分片应被跳过，不该让整次读取失败: %v", err)
	}
	if len(rows) != 1 || rows[0].RequestID != "r1" {
		t.Fatalf("应只返回存在的那条事件，得到 %+v", rows)
	}
}

// writeEventLine 往归档文件里写一条事件（与 archiveWriter 的落盘格式一致：一行一个 JSON）。
func writeEventLine(t *testing.T, path string, e Event) {
	t.Helper()
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, append(raw, byte(10)), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
