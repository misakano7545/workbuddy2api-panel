// errorack.go 错误汇总「确认」状态的持久化存储。
//
// 为什么放服务端而不是 localStorage：
//   - 换浏览器/清缓存确认状态就丢；
//   - 全局时间戳只能整表确认，没法单行确认、也没法取消确认。
//
// 语义：确认 = 我已知晓，直到这条错误再次发生前不再提醒。key → 确认时刻（unix 秒），
// 明细行 last_unix <= acked_unix 即已确认；新的一次发生 last_unix 更大，自动回到未确认。
// 文件格式 {"<key>": <acked_unix>}，原子写（tmp+rename，0600）。
package panel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// errorAckRetention 确认条目的保留期：超过后清理，避免文件无界增长。
const errorAckRetention = 30 * 24 * time.Hour

// ErrorAckStore 错误汇总确认状态（并发安全，读多写少）。
type ErrorAckStore struct {
	mu   sync.Mutex
	path string
	m    map[string]int64
	err  string
}

// NewErrorAckStore 读取确认状态文件（不存在/损坏 = 从空表开始，不报错）；path 为空 = 仅内存。
func NewErrorAckStore(path string) *ErrorAckStore {
	s := &ErrorAckStore{path: path, m: map[string]int64{}}
	if path == "" {
		return s
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			s.err = err.Error()
		}
		return s
	}
	var m map[string]int64
	if err := json.Unmarshal(raw, &m); err != nil {
		s.err = "确认状态文件损坏，已从空表开始: " + err.Error()
		return s
	}
	if m != nil {
		s.m = m
	}
	return s
}

// Ack 把 keys 记为「现在已确认」。写盘失败时内存态仍生效并记录 err。
func (s *ErrorAckStore) Ack(keys []string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := at.Unix()
	for _, k := range keys {
		if k != "" {
			s.m[k] = ts
		}
	}
	return s.saveLocked(at)
}

// Unack 取消确认。
func (s *ErrorAckStore) Unack(keys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		delete(s.m, k)
	}
	return s.saveLocked(time.Now())
}

// Get 返回 key 的确认时刻（unix 秒；0 = 未确认）。
func (s *ErrorAckStore) Get(key string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[key]
}

// Count 当前已确认条目数（面板展示）。
func (s *ErrorAckStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// Error 最近一次读/写失败原因（空 = 正常）。
func (s *ErrorAckStore) Error() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// saveLocked 清理过期条目并原子写盘。调用方必须持 s.mu。
func (s *ErrorAckStore) saveLocked(now time.Time) error {
	cutoff := now.Add(-errorAckRetention).Unix()
	for k, at := range s.m {
		if at < cutoff {
			delete(s.m, k)
		}
	}
	if s.path == "" {
		s.err = ""
		return nil
	}
	raw, err := json.Marshal(s.m)
	if err != nil {
		s.err = err.Error()
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		s.err = err.Error()
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		s.err = err.Error()
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		s.err = err.Error()
		return err
	}
	s.err = ""
	return nil
}
