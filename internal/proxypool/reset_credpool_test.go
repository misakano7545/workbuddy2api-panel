package proxypool

import (
	"path/filepath"
	"testing"
)

// 按凭据分池后 transports 的键变成 nodeID 或 nodeID+"\x00"+凭据键。节点改地址/
// 密码（Update 里的 reset）与删除都必须把该节点的**全部**派生池清掉，否则：
//   - 改地址对已经建过池的账号不生效（继续用旧地址的拨号器）；
//   - 删节点后这些池永远留在 map 里，泄漏 fd。
func TestResetDropsPerCredentialTransports(t *testing.T) {
	m := testManager(t, filepath.Join(t.TempDir(), "proxy-pool.json"))
	id := addProxy(t, m, "http://127.0.0.1:1")

	n := node{ID: id, URL: "http://127.0.0.1:1"}
	m.mu.Lock()
	for _, key := range []string{"", "cred-a", "cred-b"} {
		if _, err := m.transportLocked(n, key); err != nil {
			m.mu.Unlock()
			t.Fatalf("transportLocked(%q): %v", key, err)
		}
	}
	m.mu.Unlock()
	if len(m.transports) != 3 {
		t.Fatalf("应有 3 个池（基座 + 2 个凭据）, 实际 %d", len(m.transports))
	}

	if err := m.Update(id, Input{URL: "http://127.0.0.1:2"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if len(m.transports) != 0 {
		t.Fatalf("改地址后该节点的池应全部清掉, 仍剩 %d", len(m.transports))
	}

	// 重新建池后再删节点，同样不能留残。
	m.mu.Lock()
	if _, err := m.transportLocked(n, "cred-a"); err != nil {
		m.mu.Unlock()
		t.Fatalf("transportLocked: %v", err)
	}
	m.mu.Unlock()
	if err := m.Delete(id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(m.transports) != 0 {
		t.Fatalf("删节点后不应留下任何池, 仍剩 %d", len(m.transports))
	}
}
