// modeltests_store.go 单模型测试结果的持久化（data/model-tests.json）。
//
// 为什么不只放前端内存：一刷新 / 点「重新获取」/ 重开面板，之前测出的「哪些模型
// 不通」就没了——那本来就是要跨刷新看的运维状态。这里按模型 ID 只保留最近一次结果，
// 超过 modelTestRetention 或条数上限时淘汰最旧；写盘失败只记日志、不影响测试本身。
package panel

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	modelTestRetention = 30 * 24 * time.Hour
	modelTestMaxItems  = 512
)

// ModelTestRecord 一次单模型测试的结果（前端渲染与持久化同形）。
type ModelTestRecord struct {
	OK            bool   `json:"ok"`
	Limited       bool   `json:"limited"`
	ElapsedMS     int64  `json:"elapsed_ms"`
	Detail        string `json:"detail,omitempty"`
	ResetAt       string `json:"reset_at,omitempty"`
	UID           string `json:"uid,omitempty"`
	Account       string `json:"account,omitempty"`
	Auto          bool   `json:"auto,omitempty"`
	AccountRealm  string `json:"account_realm,omitempty"`
	Realm         string `json:"realm,omitempty"`
	RealmMismatch bool   `json:"realm_mismatch,omitempty"`
	// Credit/CreditKnown 本次探测实扣积分（上游 usage.credit）；未知时不显示。
	Credit      float64 `json:"credit,omitempty"`
	CreditKnown bool    `json:"credit_known,omitempty"`
	// TPS 调用参考速度（tok/s）；0 = 不可算。
	TPS float64   `json:"tps,omitempty"`
	At  time.Time `json:"at"`
}

// ModelTestStore 「模型 → 最近一次测试结果」的持久化仓库。
type ModelTestStore struct {
	mu     sync.Mutex
	path   string
	items  map[string]ModelTestRecord
	loaded bool
}

func NewModelTestStore(path string) *ModelTestStore {
	return &ModelTestStore{path: path, items: map[string]ModelTestRecord{}}
}

// loadLocked 首次访问时读盘（文件缺失/损坏都按空集处理，不打断面板）。
func (s *ModelTestStore) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var m map[string]ModelTestRecord
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return
	}
	s.items = m
}

// Record 写入/覆盖某模型的最近一次测试结果并落盘。
func (s *ModelTestStore) Record(id string, rec ModelTestRecord) {
	if s == nil || id == "" {
		return
	}
	now := time.Now()
	if rec.At.IsZero() {
		rec.At = now
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	s.items[id] = rec
	s.pruneLocked(now)
	s.saveLocked()
}

func (s *ModelTestStore) pruneLocked(now time.Time) {
	for id, rec := range s.items {
		if !rec.At.IsZero() && now.Sub(rec.At) > modelTestRetention {
			delete(s.items, id)
		}
	}
	if len(s.items) <= modelTestMaxItems {
		return
	}
	type pair struct {
		id string
		at time.Time
	}
	all := make([]pair, 0, len(s.items))
	for id, rec := range s.items {
		all = append(all, pair{id, rec.At})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, p := range all[:len(all)-modelTestMaxItems] {
		delete(s.items, p.id)
	}
}

func (s *ModelTestStore) saveLocked() {
	if s.path == "" {
		return
	}
	raw, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil {
		return
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("WARN: [modeltest] mkdir %s: %v", dir, err)
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("WARN: [modeltest] write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, s.path); err != nil {
		log.Printf("WARN: [modeltest] rename %s: %v", s.path, err)
	}
}

// Snapshot 返回当前结果副本（面板 GET 用）。
func (s *ModelTestStore) Snapshot() map[string]ModelTestRecord {
	if s == nil {
		return map[string]ModelTestRecord{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	out := make(map[string]ModelTestRecord, len(s.items))
	for k, v := range s.items {
		out[k] = v
	}
	return out
}
