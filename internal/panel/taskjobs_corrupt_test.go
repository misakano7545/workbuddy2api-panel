package panel

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// 任务状态文件损坏不应让整个服务起不来：降级为空表，原文件留给下次落盘另存 .bad。
func TestStartTaskJobsSurvivesCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "task-jobs.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(Config{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := p.StartTaskJobs(ctx, path); err != nil {
		t.Fatalf("StartTaskJobs on corrupt file: %v", err)
	}
	defer p.StopTaskJobs()
	if _, ok := p.taskJobs.jobs["u1"]; ok {
		t.Fatal("unexpected job from corrupt file")
	}
}
