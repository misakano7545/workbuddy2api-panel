package apikey

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newStore(t *testing.T) (*Store, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	s := New(filepath.Join(t.TempDir(), "api-keys.json"))
	s.Clock(func() time.Time { return now })
	return s, now
}

// TestCreateAndAuthenticate 签发后明文可校验、摘要不落明文、列表不含摘要。
func TestCreateAndAuthenticate(t *testing.T) {
	s, _ := newStore(t)
	view, token, err := s.Create("客户端A", 0, 0, 0, "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasPrefix(token, tokenPrefix) || len(token) != len(tokenPrefix)+48 {
		t.Fatalf("token 形态不对: %q", token)
	}
	if view.Name != "客户端A" || view.Status != StatusActive || !view.Alive {
		t.Errorf("view=%+v", view)
	}
	if !strings.HasPrefix(view.Prefix, tokenPrefix) || strings.Contains(token, view.Prefix[len(tokenPrefix):]+"x") {
		t.Errorf("前缀应为 token 开头一段: prefix=%q token=%q", view.Prefix, token)
	}

	k, err := s.Authenticate(token)
	if err != nil || k == nil || k.ID != view.ID {
		t.Fatalf("认证失败: k=%v err=%v", k, err)
	}
	if k.LastUsed == nil {
		t.Error("认证成功应刷新 last_used_at")
	}
	if _, err := s.Authenticate(token + "x"); err != ErrNotFound {
		t.Errorf("错 token 应为 ErrNotFound，得到 %v", err)
	}
	if _, err := s.Authenticate(""); err != ErrNotFound {
		t.Errorf("空 token 应为 ErrNotFound，得到 %v", err)
	}
}

// TestStatusExpireDelete 停用/过期/软删三条路径都必须拒绝，且原因可区分。
func TestStatusExpireDelete(t *testing.T) {
	s, now := newStore(t)
	view, token, _ := s.Create("k1", 1, 0, 0, "") // 1 天后到期

	if _, err := s.SetStatus(view.ID, StatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, err := s.Authenticate(token); err != ErrDisabled {
		t.Errorf("停用后应为 ErrDisabled，得到 %v", err)
	}
	if _, err := s.SetStatus(view.ID, StatusActive); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if _, err := s.Authenticate(token); err != nil {
		t.Errorf("重新启用后应可用，得到 %v", err)
	}

	// 推进到到期之后（时钟注入，不 sleep）。
	s.Clock(func() time.Time { return now.Add(25 * time.Hour) })
	if _, err := s.Authenticate(token); err != ErrExpired {
		t.Errorf("过期后应为 ErrExpired，得到 %v", err)
	}

	// 软删：立即失效，但列表里仍能查到（历史用量要对得上）。
	if err := s.Delete(view.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.Authenticate(token); err != ErrNotFound {
		t.Errorf("删除后应为 ErrNotFound，得到 %v", err)
	}
	got, ok := s.Get(view.ID)
	if !ok || got.DeletedAt == nil || got.Alive {
		t.Errorf("软删后仍应可查且不可用: %+v", got)
	}
}

// TestQuotaAndRPM 配额按积分封顶、RPM 按最近 60 秒滑动窗口判定。
func TestQuotaAndRPM(t *testing.T) {
	s, now := newStore(t)
	view, _, _ := s.Create("k2", 0, 5, 2, "") // 5 积分上限、每分钟 2 次

	if s.QuotaExceeded(view.ID) {
		t.Error("刚签发不该判定超额")
	}
	s.Record(view.ID, 3, 1000)
	if s.QuotaExceeded(view.ID) {
		t.Error("3/5 还不该超额")
	}
	s.Record(view.ID, 2.5, 500)
	if !s.QuotaExceeded(view.ID) {
		t.Error("5.5/5 应判定超额")
	}

	if !s.AllowRPM(view.ID) || !s.AllowRPM(view.ID) {
		t.Fatal("前两次应在每分钟上限内")
	}
	if s.AllowRPM(view.ID) {
		t.Error("第三次应被 RPM 拦下")
	}
	// 61 秒之后窗口滑过去，重新放行。
	s.Clock(func() time.Time { return now.Add(61 * time.Second) })
	if !s.AllowRPM(view.ID) {
		t.Error("滑过 60 秒后应重新放行")
	}
}

// TestRotateReset 换 token：旧 token 立刻失效、新 token 可用；清用量后配额恢复。
func TestRotateReset(t *testing.T) {
	s, _ := newStore(t)
	view, old, _ := s.Create("k3", 0, 1, 0, "")
	s.Record(view.ID, 1, 10)
	if !s.QuotaExceeded(view.ID) {
		t.Fatal("1/1 应已超额")
	}
	if err := s.ResetUsage(view.ID); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if s.QuotaExceeded(view.ID) {
		t.Error("清用量后不该再超额")
	}

	newTok, err := s.Rotate(view.ID)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if newTok == old {
		t.Fatal("换出的 token 不该与旧的相同")
	}
	if _, err := s.Authenticate(old); err != ErrNotFound {
		t.Errorf("旧 token 应立刻失效，得到 %v", err)
	}
	if _, err := s.Authenticate(newTok); err != nil {
		t.Errorf("新 token 应可用，得到 %v", err)
	}
}

// TestPersistRoundTrip 落盘再加载：密钥、用量、状态都还在，明文不回写。
func TestPersistRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api-keys.json")
	s := New(path)
	s.Clock(func() time.Time { return time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local) })
	view, token, _ := s.Create("持久化", 0, 10, 5, "备注")
	s.Record(view.ID, 2.5, 4321)
	if _, err := s.SetStatus(view.ID, StatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}
	s.Save()

	raw := readFile(t, path)
	// 2026-12-08 起明文与摘要一起存：面板要能「显示 / 复制」已签发的 key，
	// 只给一次的设计把成本转嫁给运维（丢了就得轮换）。文件权限 0600，面板要主密钥才能读。
	if !strings.Contains(raw, token) {
		t.Error("落盘文件应保存明文 token（面板显示/复制依赖它）")
	}
	if !strings.Contains(raw, hashToken(token)) {
		t.Error("落盘文件应同时保存 sha256（查找用）")
	}

	again := New(path)
	got, ok := again.Get(view.ID)
	if !ok {
		t.Fatal("重新加载后密钥应还在")
	}
	if got.Name != "持久化" || got.Note != "备注" || got.Status != StatusDisabled || got.Alive {
		t.Errorf("重新加载后字段不对: %+v", got)
	}
	if got.Usage.Requests != 1 || got.Usage.Credits != 2.5 || got.Usage.Tokens != 4321 {
		t.Errorf("重新加载后用量不对: %+v", got.Usage)
	}
	if _, err := again.Authenticate(token); err != ErrDisabled {
		t.Errorf("重新加载后停用状态应生效，得到 %v", err)
	}
}

// TestCorruptFileStartsEmpty 坏文件（掉电半截/手改坏）按空表启动，不让网关起不来。
func TestCorruptFileStartsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-keys.json")
	writeFile(t, path, "{ not json")
	s := New(path)
	if total, active := s.Count(); total != 0 || active != 0 {
		t.Errorf("坏文件应退回空表，得到 total=%d active=%d", total, active)
	}
	if _, _, err := s.Create("k", 0, 0, 0, ""); err != nil {
		t.Errorf("坏文件之后仍应能签发新密钥: %v", err)
	}
}

// 小工具：只读写临时文件，不值得为它再封一层。

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
