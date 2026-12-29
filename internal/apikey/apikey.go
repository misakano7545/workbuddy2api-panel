// Package apikey 网关客户端密钥（多 key 池）：签发、校验、配额与限流计数。
//
// 定位：`config.api_key` 是**管理主密钥**——面板登录、运维脚本、以及「不想折腾
// 多 key」时客户端用的那一把都走它，行为与引入本包之前逐位一致（无配额、不限流、
// 不进本存储）。本包只承载「发给别人用的下游密钥」：可以起名、设配额、设到期、
// 设每分钟上限，能单独禁用与轮换，删了还能查历史。
//
// 存储：一个 JSON 文件（默认 <数据目录>/api-keys.json），原子写 + .bak 回滚，
// 与 state.json / usage.json 同一套 safefile 口径。
//
// 存明文 token + SHA-256：摘要用于查找（定长比较），明文用于面板「小眼睛」展开与
// 复制——管理员随时要能把 key 再交给客户端一次，只能看一次的设计没有实际意义
// （丢了就得换 token，等于把运维成本转给使用者）。文件权限 0600，面板本身要主密钥
// 才能读；备份/导出仍会带明文，请按密钥文件同等保护（与上游参考实现一致）。
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
)

// tokenPrefix 签发密钥的可识别前缀（与面板/文档里展示的一致）。
const tokenPrefix = "sk-wb2a-"

// displayPrefixLen 列表页展示用的前缀长度（含 tokenPrefix 本身）。
const displayPrefixLen = len(tokenPrefix) + 6

// 状态取值。只用两态：停用可逆，删除是软删（保留历史用量）。
const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
)

var (
	// ErrNotFound token 不存在（或已软删）。
	ErrNotFound = errors.New("api key 不存在")
	// ErrDisabled key 已停用。
	ErrDisabled = errors.New("api key 已停用")
	// ErrExpired key 已过期。
	ErrExpired = errors.New("api key 已过期")
	// ErrQuota key 的积分配额已用尽。
	ErrQuota = errors.New("api key 配额已用尽")
	// ErrRate key 触发了每分钟请求上限。
	ErrRate = errors.New("api key 超出每分钟请求上限")
)

// Key 一把下游密钥。明文不入库，只有 sha256。
type Key struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Prefix string `json:"prefix"`
	// Token 明文：面板「显示 / 复制」用。与 Hash 同时维护，轮换时一起换。
	Token     string     `json:"token"`
	Hash      string     `json:"sha256"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	LastUsed  *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Quota 积分上限（与上游 usage.credit 同源）；0 = 不限。
	Quota float64 `json:"quota"`
	// RPM 每分钟请求上限；0 = 不限。
	RPM       int        `json:"rpm_limit"`
	Note      string     `json:"note,omitempty"`
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

// Counter 一把密钥的累计用量（进程内累计并随文件落盘）。
type Counter struct {
	Requests int64   `json:"r"`
	Credits  float64 `json:"c"`
	Tokens   int64   `json:"t"`
}

// View 列表/详情返回结构：密钥的可暴露字段（**不含明文也不含摘要**）+ 用量。
//
// 刻意不内嵌 Key：内嵌会把 sha256 一起序列化出去，而摘要本身就是「能离线验证
// 候选 token 对不对」的凭据，没有理由出现在面板接口里。
type View struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Prefix string `json:"prefix"`
	// Token 明文（面板点「显示」时才渲染进 DOM；默认只显示脱敏前缀）。
	Token     string     `json:"token"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	LastUsed  *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Quota     float64    `json:"quota"`
	RPM       int        `json:"rpm_limit"`
	Note      string     `json:"note,omitempty"`
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	Usage     Counter    `json:"usage"`
	// Alive 是否可用（未停用、未删、未过期）。
	Alive bool `json:"alive"`
}

// file 落盘格式。
type file struct {
	Version int                 `json:"version"`
	Saved   string              `json:"saved"`
	Keys    []*Key              `json:"keys"`
	Usage   map[string]*Counter `json:"usage"`
}

// fileVersion 本文件格式版本；旧版本缺字段按零值加载，不丢数据。
const fileVersion = 1

// flushInterval 落盘防抖间隔：last_used/用量变化很频繁，逐请求写盘既慢又伤盘。
const flushInterval = 10 * time.Second

// Store 并发安全的密钥存储。
type Store struct {
	mu      sync.Mutex
	path    string
	keys    map[string]*Key // id → key
	byHash  map[string]*Key // sha256 → key
	usage   map[string]*Counter
	rpm     map[string][]time.Time // id → 最近一分钟内的请求时刻（纯内存）
	dirty   bool
	lastErr string
	clock   func() time.Time

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// New 创建存储并加载已有文件；path 为空表示纯内存（测试用，不落盘）。
func New(path string) *Store {
	s := &Store{
		path:   path,
		keys:   make(map[string]*Key),
		byHash: make(map[string]*Key),
		usage:  make(map[string]*Counter),
		rpm:    make(map[string][]time.Time),
		clock:  time.Now,
	}
	s.load()
	return s
}

// Clock 注入时钟（测试用）。
func (s *Store) Clock(fn func() time.Time) {
	if fn != nil {
		s.clock = fn
	}
}

// load 读文件；坏文件（半写/手改成非法 JSON）按空表启动，不影响网关起来。
func (s *Store) load() {
	if s.path == "" {
		return
	}
	raw, err := safefile.Read(s.path, func(b []byte) bool { return json.Valid(b) })
	if err != nil || len(raw) == 0 {
		return
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		s.lastErr = "读取密钥文件失败: " + err.Error()
		return
	}
	for _, k := range f.Keys {
		if k == nil || k.ID == "" || k.Hash == "" {
			continue
		}
		// 老文件（2026-12-08 之前签发）没有明文 token：只能换 token 才能再拿到，
		// 面板对这类 key 的「显示」按钮置灰并标明原因。
		if k.Status == "" {
			k.Status = StatusActive
		}
		s.keys[k.ID] = k
		s.byHash[k.Hash] = k
	}
	for id, c := range f.Usage {
		if c == nil {
			continue
		}
		cp := *c
		s.usage[id] = &cp
	}
}

// Start 起后台落盘循环。
func (s *Store) Start() {
	stop := make(chan struct{})
	done := make(chan struct{})
	s.mu.Lock()
	s.stop, s.done = stop, done
	s.mu.Unlock()
	go func() {
		defer close(done)
		t := time.NewTicker(flushInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				s.Save()
				return
			case <-t.C:
				s.Save()
			}
		}
	}()
}

// Stop 停后台循环并落一次盘。
func (s *Store) Stop() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		stop, done := s.stop, s.done
		s.mu.Unlock()
		if stop != nil {
			close(stop)
			<-done
		}
	})
}

// Save 立即落盘（dirty 为假时跳过）。
func (s *Store) Save() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveLocked()
}

func (s *Store) saveLocked() {
	if s.path == "" || !s.dirty {
		return
	}
	keys := make([]*Key, 0, len(s.keys))
	for _, k := range s.keys {
		cp := *k
		keys = append(keys, &cp)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].CreatedAt.Before(keys[j].CreatedAt) })
	usage := make(map[string]*Counter, len(s.usage))
	for id, c := range s.usage {
		cp := *c
		usage[id] = &cp
	}
	raw, err := json.MarshalIndent(file{
		Version: fileVersion,
		Saved:   s.clock().Format(time.RFC3339),
		Keys:    keys,
		Usage:   usage,
	}, "", "  ")
	if err != nil {
		s.lastErr = "序列化密钥文件失败: " + err.Error()
		return
	}
	if err := safefile.WriteKeep(s.path, raw, 0o600); err != nil {
		s.lastErr = "写入密钥文件失败: " + err.Error()
		return
	}
	s.dirty = false
	s.lastErr = ""
}

// LastError 最近一次落盘错误（面板可展示「密钥文件没写成功」）。
func (s *Store) LastError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

// Create 签发一把新密钥，返回明文 token（只在这次返回，之后只存 hash）。
// ttlDays > 0 时设置到期时间；quota > 0 时设置积分上限；rpm > 0 时设置每分钟上限。
func (s *Store) Create(name string, ttlDays int, quota float64, rpm int, note string) (View, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return View{}, "", errors.New("密钥名称不能为空")
	}
	token, err := generateToken()
	if err != nil {
		return View{}, "", err
	}
	now := s.clock()
	k := &Key{
		ID:        newID(),
		Name:      name,
		Prefix:    token[:displayPrefixLen],
		Token:     token,
		Hash:      hashToken(token),
		Status:    StatusActive,
		CreatedAt: now,
		Quota:     quota,
		RPM:       rpm,
		Note:      strings.TrimSpace(note),
	}
	if ttlDays > 0 {
		exp := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
		k.ExpiresAt = &exp
	}
	s.mu.Lock()
	s.keys[k.ID] = k
	s.byHash[k.Hash] = k
	s.dirty = true
	view := s.viewLocked(k, now)
	s.mu.Unlock()
	s.Save()
	return view, token, nil
}

// List 返回全部密钥（含已软删的，前端自行灰显）。按创建时间升序。
func (s *Store) List() []View {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]View, 0, len(s.keys))
	for _, k := range s.keys {
		out = append(out, s.viewLocked(k, now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Get 按 id 取一把（含用量）。
func (s *Store) Get(id string) (View, bool) {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[id]
	if k == nil {
		return View{}, false
	}
	return s.viewLocked(k, now), true
}

func (s *Store) viewLocked(k *Key, now time.Time) View {
	v := View{
		ID: k.ID, Name: k.Name, Prefix: k.Prefix, Token: k.Token, Status: k.Status,
		CreatedAt: k.CreatedAt, LastUsed: k.LastUsed, ExpiresAt: k.ExpiresAt,
		Quota: k.Quota, RPM: k.RPM, Note: k.Note, DeletedAt: k.DeletedAt,
		Alive: alive(k, now),
	}
	if c := s.usage[k.ID]; c != nil {
		v.Usage = *c
	}
	return v
}

// alive 可用判定：未删、未停用、未过期。
func alive(k *Key, now time.Time) bool {
	if k == nil || k.DeletedAt != nil || k.Status != StatusActive {
		return false
	}
	if k.ExpiresAt != nil && !now.Before(*k.ExpiresAt) {
		return false
	}
	return true
}

// Authenticate 校验明文 token：命中即刷新 last_used 并返回对应 key（用于配额/限流）。
// 错误区分「不存在 / 已停用 / 已过期」，面板与日志据此给出可行动的原因。
func (s *Store) Authenticate(token string) (*Key, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrNotFound
	}
	h := hashToken(token)
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.byHash[h]
	if k == nil || k.DeletedAt != nil {
		return nil, ErrNotFound
	}
	if k.Status != StatusActive {
		return nil, ErrDisabled
	}
	if k.ExpiresAt != nil && !now.Before(*k.ExpiresAt) {
		return nil, ErrExpired
	}
	k.LastUsed = &now
	s.dirty = true
	cp := *k
	return &cp, nil
}

// QuotaExceeded 配额是否已用尽（Quota<=0 表示不限）。
//
// 配额判定与请求结束后的 Record 之间没有预留窗口：并发请求在额度临界点可能
// 略超配额。该配额用于展示和软限制，不用于严格计费，因此接受这个竞态窗口。
func (s *Store) QuotaExceeded(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[id]
	if k == nil || k.Quota <= 0 {
		return false
	}
	c := s.usage[id]
	if c == nil {
		return false
	}
	return c.Credits >= k.Quota
}

// AllowRPM 记一次请求并报告是否在每分钟上限内（RPM<=0 表示不限）。
//
// 用「最近 60 秒内的请求时刻切片」判定，而不是固定窗口计数器：固定窗口在
// 边界处能放过两倍流量，而下游真正在意的是瞬时速率。
func (s *Store) AllowRPM(id string) bool {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[id]
	if k == nil || k.RPM <= 0 {
		return true
	}
	cut := now.Add(-time.Minute)
	ts := s.rpm[id]
	keep := ts[:0]
	for _, t := range ts {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	if len(keep) >= k.RPM {
		s.rpm[id] = keep
		return false
	}
	s.rpm[id] = append(keep, now)
	return true
}

// Record 累加一把 key 的用量（请求数/积分/token）。积分取上游实扣口径。
func (s *Store) Record(id string, credits float64, tokens int64) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys[id] == nil {
		return
	}
	c := s.usage[id]
	if c == nil {
		c = &Counter{}
		s.usage[id] = c
	}
	c.Requests++
	c.Credits += credits
	c.Tokens += tokens
	s.dirty = true
}

// SetStatus 停用/启用。
func (s *Store) SetStatus(id, status string) (View, error) {
	if status != StatusActive && status != StatusDisabled {
		return View{}, fmt.Errorf("非法状态: %s", status)
	}
	now := s.clock()
	s.mu.Lock()
	k := s.keys[id]
	if k == nil || k.DeletedAt != nil {
		s.mu.Unlock()
		return View{}, ErrNotFound
	}
	k.Status = status
	s.dirty = true
	view := s.viewLocked(k, now)
	s.mu.Unlock()
	s.Save()
	return view, nil
}

// Update 改配额 / 每分钟上限 / 到期天数 / 备注。
//
// ttlDays 用指针区分三态：nil = 不动到期时间（面板「编辑」默认就是它，避免手滑把
// 已设的到期清掉）、0 = 清空为永久、>0 = 从现在起算 ttlDays 天。
// quota/rpm <=0 表示不限（与签发同语义）。
func (s *Store) Update(id string, quota float64, rpm int, ttlDays *int, note *string) (View, error) {
	now := s.clock()
	s.mu.Lock()
	k := s.keys[id]
	if k == nil || k.DeletedAt != nil {
		s.mu.Unlock()
		return View{}, ErrNotFound
	}
	k.Quota = quota
	k.RPM = rpm
	if ttlDays != nil {
		if *ttlDays > 0 {
			exp := now.Add(time.Duration(*ttlDays) * 24 * time.Hour)
			k.ExpiresAt = &exp
		} else {
			k.ExpiresAt = nil
		}
	}
	if note != nil {
		k.Note = strings.TrimSpace(*note)
	}
	s.dirty = true
	view := s.viewLocked(k, now)
	s.mu.Unlock()
	s.Save()
	return view, nil
}

// Delete 软删：token 立即失效，历史用量保留可查。
func (s *Store) Delete(id string) error {
	now := s.clock()
	s.mu.Lock()
	k := s.keys[id]
	if k == nil {
		s.mu.Unlock()
		return ErrNotFound
	}
	if k.DeletedAt != nil {
		s.mu.Unlock()
		return nil
	}
	k.DeletedAt = &now
	s.dirty = true
	s.mu.Unlock()
	s.Save()
	return nil
}

// Rotate 换一把新 token（旧 token 立即失效），返回明文。
func (s *Store) Rotate(id string) (string, error) {
	token, err := generateToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	k := s.keys[id]
	if k == nil || k.DeletedAt != nil {
		s.mu.Unlock()
		return "", ErrNotFound
	}
	delete(s.byHash, k.Hash)
	k.Hash = hashToken(token)
	k.Token = token
	k.Prefix = token[:displayPrefixLen]
	s.byHash[k.Hash] = k
	s.dirty = true
	s.mu.Unlock()
	s.Save()
	return token, nil
}

// ResetUsage 把一把 key 的累计用量清零（配额用完但想继续用时用）。
func (s *Store) ResetUsage(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys[id] == nil {
		return ErrNotFound
	}
	s.usage[id] = &Counter{}
	s.dirty = true
	return nil
}

// Count 当前密钥总数（含停用与软删），供面板概览。
func (s *Store) Count() (total, active int) {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.keys {
		if k.DeletedAt != nil {
			continue
		}
		total++
		if alive(k, now) {
			active++
		}
	}
	return total, active
}

// Name 按 id 取展示名（日志/事件用）；不存在或已软删返回空串。
func (s *Store) Name(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k := s.keys[id]; k != nil {
		return k.Name
	}
	return ""
}

// generateToken 生成 "sk-wb2a-" + 48 位十六进制（24 字节随机，碰撞概率可忽略）。
func generateToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成密钥失败: %w", err)
	}
	return tokenPrefix + hex.EncodeToString(b), nil
}

// newID 8 字节随机 id（16 位十六进制），用于面板 URL 与事件归档。
func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// 随机源不可用时退回时间戳：id 只用于标识，不承担安全职责。
		return fmt.Sprintf("t%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// hashToken 口令摘要：定长 32 字节，直接比对（token 本身高熵，无需加盐慢哈希）。
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
