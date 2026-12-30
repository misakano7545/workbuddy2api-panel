// persist.go 会话粘性绑定的本地 JSON 落盘（重启不丢粘性）。
//
// 为什么需要：没配 Upstash 时 redisstore 是 Noop，绑定只在内存；进程一重启
// （升级/手动重启）所有粘性清零，重启后每段会话第一轮重新按权重选号——
// 上游 prompt cache 按账号隔离，整段前缀直接 miss。这里用本地 JSON 兜底：
//   - 文件：由 main 注入 PersistPath（<数据目录>/session-sticky.json）；
//   - 写：绑定变化后按 persistDelay 去抖合并落盘（不按请求写盘）+ StopGC 时冲一次；
//     原子写（.tmp + rename），失败只记日志、不影响路由；
//   - 读：启动时 LoadFromFile（应在 SetTTLFor 之后调，过期条目按模型 TTL 丢弃）；
//   - 只存 key → 候选 uid 列表 / lastActive / model；不含任何请求内容。
package session

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const persistVersion = 1

// persistDelay 去抖窗口：连续绑定变化合并为一次落盘（Bind/touch 几乎每请求都会触发）。
// 包级变量而不是常量：测试可改小加速。
var persistDelay = 2 * time.Second

type persistEntry struct {
	UIDs       []string  `json:"uids"`
	LastActive time.Time `json:"last_active"`
	Model      string    `json:"model,omitempty"`
}

type persistFile struct {
	Version int                     `json:"version"`
	SavedAt time.Time               `json:"saved_at"`
	Entries map[string]persistEntry `json:"entries"`
}

// LoadFromFile 启动时恢复本地落盘的绑定。返回载入条数。
// 过期 / 损坏 / 空 uids 条目丢弃；不合法 JSON 按空处理（绝不阻断启动）。
// 应在 SetTTLFor 之后调用：过期判定用按模型 TTL（未设时退回全局 TTL）。
func (r *Router) LoadFromFile() int {
	path := r.cfg.PersistPath
	if path == "" {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("WARN: [session] 读本地粘性绑定失败 %s: %v", path, err)
		}
		return 0
	}
	var f persistFile
	if err := json.Unmarshal(raw, &f); err != nil || f.Version != persistVersion {
		log.Printf("WARN: [session] 本地粘性绑定文件不可用（版本/格式不符），忽略: %s", path)
		return 0
	}
	now := time.Now()
	r.mu.Lock()
	loaded, dropped := 0, 0
	for key, pe := range f.Entries {
		if key == "" {
			continue
		}
		uids := make([]string, 0, len(pe.UIDs))
		seen := make(map[string]bool, len(pe.UIDs))
		for _, u := range pe.UIDs {
			u = strings.TrimSpace(u)
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			uids = append(uids, u)
		}
		if len(uids) == 0 {
			dropped++
			continue
		}
		e := entry{uids: r.clampDepth(uids), lastActive: pe.LastActive, model: pe.Model}
		if pe.LastActive.IsZero() || expired(e, now, r.effectiveTTL(e.model)) {
			dropped++
			continue
		}
		if _, exists := r.entries[key]; exists {
			continue // 已有（如 Redis 恢复/热重载）以现有为准
		}
		r.entries[key] = e
		loaded++
	}
	r.rebuildByUIDLocked()
	r.mu.Unlock()
	if loaded > 0 || dropped > 0 {
		log.Printf("[session] 从本地文件恢复 %d 条粘性会话绑定（丢弃过期/无效 %d 条）: %s", loaded, dropped, path)
	}
	return loaded
}

// schedulePersistLocked 排一次去抖落盘。调用方须持有 r.mu。
func (r *Router) schedulePersistLocked() {
	if r.cfg.PersistPath == "" || r.persistTimer != nil {
		return
	}
	r.persistTimer = time.AfterFunc(persistDelay, r.flushPersist)
}

// schedulePersist 锁外便捷版。
func (r *Router) schedulePersist() {
	r.mu.Lock()
	r.schedulePersistLocked()
	r.mu.Unlock()
}

// flushPersist 把当前未过期的绑定写盘（.tmp + rename 原子替换）。
func (r *Router) flushPersist() {
	path := r.cfg.PersistPath
	if path == "" {
		return
	}
	r.mu.Lock()
	r.persistTimer = nil
	now := time.Now()
	out := persistFile{Version: persistVersion, SavedAt: now, Entries: map[string]persistEntry{}}
	for key, e := range r.entries {
		if expired(e, now, r.ttlForModel(e.model)) {
			continue
		}
		out.Entries[key] = persistEntry{
			UIDs:       append([]string(nil), e.uids...),
			LastActive: e.lastActive,
			Model:      e.model,
		}
	}
	r.mu.Unlock()

	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("WARN: [session] 粘性绑定落盘 mkdir %s: %v", dir, err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("WARN: [session] 粘性绑定落盘写 %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("WARN: [session] 粘性绑定落盘替换 %s: %v", path, err)
	}
}
