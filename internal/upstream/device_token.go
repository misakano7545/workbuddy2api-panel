// device_token.go X-Device-Token 外部来源读取与内存推送（不内置、不伪造官方 Turing SDK）。
//
// 令牌由外部供给器（官方桌面端自带的 native/turing-sdk + Node / Wine）或用面板 API
// 推送。解析优先级（高 → 低，同社区口径）：
//  1. 按号内存推送（PUT /panel/api/accounts/{uid}/device_token）
//  2. upstream.device_token_file：目录模式按 <dir>/<uid>.txt → <dir>/<uid>（缺号严格
//     不回退）；单文件模式非空即用；登录发起（uid 空）目录模式查 default.txt
//  3. 全局内存推送（PUT /panel/api/device_token）
//  4. 账号凭证 device_token
//  5. upstream.device_token 静态全局兜底（按号推送生效且无全局推送时，已知 uid 不回退）
//
// 国际版（realm=global）默认不发该头（避免多号共用同一设备令牌被关联），
// upstream.device_token_intl=true 才发。product=cli 身份本仓未建模，不在此处理。
package upstream

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

var (
	errDeviceTokenTooLarge = errors.New("device token too large (exceeds DeviceTokenMaxLen)")
	errDeviceTokenInvalid  = errors.New("device token must be single-line visible ASCII")
)

// deviceTokenFileTTL 外部文件热读缓存：社区口径 5 秒（供给器 3–4 分钟刷新一次）。
const deviceTokenFileTTL = 5 * time.Second

const defaultDeviceTokenMaxLen = 65536

// DeviceTokenMaxLen 令牌最大字节数（默认 64KiB）。真机 5.13.x v3 令牌实测 22–30KB
// （随软件清单体量增长，1.2KB 为干净机器口径），旧 4096 上限会误拒真令牌（issue #441）。
// 可经 SetDeviceTokenMaxLen / config device_token_max_len / env WB2A_DEVICE_TOKEN_MAX_LEN 覆盖。
var DeviceTokenMaxLen = defaultDeviceTokenMaxLen

// SetDeviceTokenMaxLen 运行时覆盖令牌长度上限（config/env 接线入口）。n<=0 恢复内置默认。
// DeviceTokenMaxLen 是包级全局态（cleanDeviceToken 等共用），方法只为统一 up.* 接线入口。
func (c *Client) SetDeviceTokenMaxLen(n int) {
	if n <= 0 {
		n = defaultDeviceTokenMaxLen
	}
	DeviceTokenMaxLen = n
}

const (
	deviceTokenStaleAfter    = 5 * time.Minute
	deviceTokenMaxPushTTL    = 24 * time.Hour
	deviceTokenMaxPushedUIDs = 2048
)

// dtFileEntry 单个文件路径的读取缓存。
type dtFileEntry struct {
	token  string
	readAt time.Time
}

var dtFileCache = struct {
	mu      sync.Mutex
	entries map[string]dtFileEntry
}{entries: map[string]dtFileEntry{}}

// readDeviceTokenFile 读取并缓存 device token 文件；5 秒内复用上次结果。
// 返回空串表示无可用 token（读失败 / 过长 / 非可见 ASCII / 空白）。
func readDeviceTokenFile(path string) string {
	if path == "" {
		return ""
	}
	now := time.Now()
	dtFileCache.mu.Lock()
	defer dtFileCache.mu.Unlock()
	if e, ok := dtFileCache.entries[path]; ok && now.Sub(e.readAt) < deviceTokenFileTTL {
		return e.token
	}
	tok, err := readTrimmedFile(path, DeviceTokenMaxLen)
	if err != nil {
		tok = ""
	}
	dtFileCache.entries[path] = dtFileEntry{token: tok, readAt: now}
	return tok
}

// invalidateDeviceTokenFileCache 立即失效全部文件读取缓存（手动刷新 / 配置变更）。
func invalidateDeviceTokenFileCache() {
	dtFileCache.mu.Lock()
	dtFileCache.entries = map[string]dtFileEntry{}
	dtFileCache.mu.Unlock()
}

// sanitizeDeviceTokenUID 校验账号 UID 可安全拼进按号目录文件名：1..128 位 [A-Za-z0-9_-]。
func sanitizeDeviceTokenUID(uid string) string {
	if uid == "" || len(uid) > 128 {
		return ""
	}
	for i := 0; i < len(uid); i++ {
		c := uid[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return ""
	}
	return uid
}

// ValidDeviceToken 校验设备令牌可作为 HTTP 头值：仅可见 ASCII、无控制字符/空白/换行。
func ValidDeviceToken(tok string) bool {
	if tok == "" {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < 0x21 || tok[i] > 0x7e {
			return false
		}
	}
	return true
}

// cleanDeviceToken 归一化并校验令牌文本（trim 首尾空白后判长度与可见 ASCII）。
func cleanDeviceToken(raw string) (string, error) {
	tok := strings.TrimSpace(raw)
	if len(tok) > DeviceTokenMaxLen {
		return "", errDeviceTokenTooLarge
	}
	if !ValidDeviceToken(tok) {
		return "", errDeviceTokenInvalid
	}
	return tok, nil
}

// readTrimmedFile 读文件并 trim 首尾空白，超过 maxLen 或含非法字符返回错误。
func readTrimmedFile(path string, maxLen int) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errors.New("device token path is a directory")
	}
	// 留 64B 余量给尾部换行/空白，trim 后再按 token 长度判上限。
	if info.Size() > int64(maxLen)+64 {
		return "", errDeviceTokenTooLarge
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(raw))
	if len(tok) > maxLen {
		return "", errDeviceTokenTooLarge
	}
	if !ValidDeviceToken(tok) {
		return "", errDeviceTokenInvalid
	}
	return tok, nil
}

// readDeviceTokenSource 解析 upstream.device_token_file：
//   - 目录：uid 非空只查 <dir>/<uid>.txt → <dir>/<uid>，缺文件返回空（严格不回退）；
//     uid 为空（登录发起）查 default.txt；
//   - 普通文件：直接热读。
//
// isDir 让调用方区分「目录模式缺号」与「未配置文件」。
func readDeviceTokenSource(path, uid string) (tok string, isDir bool) {
	info, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	if !info.IsDir() {
		return readDeviceTokenFile(path), false
	}
	name := "default"
	if uid != "" {
		name = sanitizeDeviceTokenUID(uid)
		if name == "" {
			return "", true
		}
	}
	for _, cand := range []string{filepath.Join(path, name+".txt"), filepath.Join(path, name)} {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return readDeviceTokenFile(cand), true
		}
	}
	return "", true
}

// pushedDeviceToken 一条内存推送令牌（仅驻留进程内存，绝不落盘）。
type pushedDeviceToken struct {
	token     string
	updatedAt time.Time
	expiresAt time.Time // 零值 = 不设硬过期
	auto      bool      // 由内置 SDK 供给器生成（仅状态展示用，解析优先级同全局推送）
}

func (p *pushedDeviceToken) expired(now time.Time) bool {
	return p != nil && !p.expiresAt.IsZero() && !now.Before(p.expiresAt)
}

// pushedSnapshot 解析所需的推送态快照（持锁一次取齐）。
type pushedSnapshot struct {
	perUID     string
	global     string
	globalAt   time.Time
	globalExp  time.Time
	globalSet  bool
	globalAuto bool
	count      int
	perUIDOnly bool // 启用了按号推送且无全局推送
}

// snapshotPushed 加锁读取推送态并顺带清理过期条目。
func (c *Client) snapshotPushed(uid string, now time.Time) pushedSnapshot {
	var s pushedSnapshot
	if c == nil {
		return s
	}
	c.dtPushMu.Lock()
	defer c.dtPushMu.Unlock()
	for k, v := range c.dtPushByUID {
		if v == nil || v.expired(now) {
			delete(c.dtPushByUID, k)
		}
	}
	if c.dtPushGlobal.expired(now) {
		c.dtPushGlobal = nil
	}
	if uid != "" {
		if v := c.dtPushByUID[uid]; v != nil {
			s.perUID = v.token
		}
	}
	if g := c.dtPushGlobal; g != nil {
		s.global = g.token
		s.globalAt = g.updatedAt
		s.globalExp = g.expiresAt
		s.globalSet = true
		s.globalAuto = g.auto
	}
	s.count = len(c.dtPushByUID)
	s.perUIDOnly = s.count > 0 && !s.globalSet
	return s
}

// SetDeviceTokenConfig 原子替换设备令牌配置（启动装配 + 面板配置热生效）。
func (c *Client) SetDeviceTokenConfig(token, file string, intl bool) {
	if c == nil {
		return
	}
	c.dtCfgMu.Lock()
	c.DeviceToken = token
	c.DeviceTokenFile = file
	c.DeviceTokenIntl = intl
	c.dtCfgMu.Unlock()
}

// deviceTokenConfig 读取当前生效的设备令牌配置。
func (c *Client) deviceTokenConfig() (token, file string, intl bool) {
	if c == nil {
		return "", "", false
	}
	c.dtCfgMu.RLock()
	defer c.dtCfgMu.RUnlock()
	return c.DeviceToken, c.DeviceTokenFile, c.DeviceTokenIntl
}

// DeviceTokenIntlEnabled 报告国际版账号是否允许发送 X-Device-Token。
func (c *Client) DeviceTokenIntlEnabled() bool {
	_, _, intl := c.deviceTokenConfig()
	return intl
}

// resolveDeviceToken 解析本次请求的 X-Device-Token 取值；空串 = 不注入该头。
func (c *Client) resolveDeviceToken(a *auth.Auth) string {
	if c == nil {
		return ""
	}
	cfgTok, cfgFile, intl := c.deviceTokenConfig()
	if a != nil && a.IsGlobal() && !intl {
		return ""
	}
	uid := ""
	if a != nil {
		uid = a.UID
	}
	snap := c.snapshotPushed(uid, time.Now())
	// 1) 按号推送
	if snap.perUID != "" {
		return snap.perUID
	}
	// 1.5) 纯协议按号专属令牌（device_token_persona_broker）；已隔离账号缺失时不回落任何其它来源
	if tok, strict := c.personaDeviceToken(uid); tok != "" {
		return tok
	} else if strict {
		return ""
	}
	// 2) 外部文件 / 按号目录
	if cfgFile != "" {
		if tok, isDir := readDeviceTokenSource(cfgFile, uid); tok != "" {
			return tok
		} else if isDir && uid != "" {
			return "" // 目录模式缺号：严格不回退，避免跨号共用令牌
		}
	}
	// 3) 全局推送
	if snap.global != "" {
		return snap.global
	}
	// 按号推送生效且无全局推送：已知 uid 不回退静态兜底（防串用）。
	if uid != "" && snap.perUIDOnly {
		return ""
	}
	// 4) 账号凭证
	if a != nil && a.DeviceToken != "" {
		return a.DeviceToken
	}
	// 5) 配置静态全局
	return cfgTok
}

// LoginDeviceToken 登录链路（auth/state、auth/token）使用的设备令牌。
// 不受 realm 闸门约束（由面板按登录站点决定是否发送）；uid 视为空（目录模式查 default.txt）。
func (c *Client) LoginDeviceToken() string {
	if c == nil {
		return ""
	}
	cfgTok, cfgFile, _ := c.deviceTokenConfig()
	snap := c.snapshotPushed("", time.Now())
	if cfgFile != "" {
		if tok, _ := readDeviceTokenSource(cfgFile, ""); tok != "" {
			return tok
		}
	}
	if snap.global != "" {
		return snap.global
	}
	return cfgTok
}

// SetPushedDeviceToken 写入一条内存推送令牌（uid 空 = 全局）。ttl=0 不设硬过期。
func (c *Client) SetPushedDeviceToken(uid, token string, ttl time.Duration) (DeviceTokenStatus, error) {
	if err := c.putPushedDeviceToken(uid, token, ttl, false); err != nil {
		var zero DeviceTokenStatus
		return zero, err
	}
	return c.DeviceTokenStatus(), nil
}

// putPushedDeviceToken 校验并写入内存推送令牌；auto 只标记来源（内置 SDK 供给器）。
func (c *Client) putPushedDeviceToken(uid, token string, ttl time.Duration, auto bool) error {
	if c == nil {
		return errors.New("upstream client unavailable")
	}
	tok, err := cleanDeviceToken(token)
	if err != nil {
		return err
	}
	if uid != "" && sanitizeDeviceTokenUID(uid) == "" {
		return errors.New("invalid uid")
	}
	if ttl < 0 || ttl > deviceTokenMaxPushTTL {
		return errors.New("ttl_seconds out of range (0..86400)")
	}
	now := time.Now()
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}
	entry := &pushedDeviceToken{token: tok, updatedAt: now, expiresAt: exp, auto: auto}
	c.dtPushMu.Lock()
	defer c.dtPushMu.Unlock()
	if uid == "" {
		c.dtPushGlobal = entry
		return nil
	}
	if c.dtPushByUID == nil {
		c.dtPushByUID = map[string]*pushedDeviceToken{}
	}
	if _, exists := c.dtPushByUID[uid]; !exists && len(c.dtPushByUID) >= deviceTokenMaxPushedUIDs {
		return errors.New("too many pushed accounts (max 2048)")
	}
	c.dtPushByUID[uid] = entry
	return nil
}

// ClearPushedDeviceToken 清除一条推送令牌（uid 空 = 全局）。
func (c *Client) ClearPushedDeviceToken(uid string) {
	if c == nil {
		return
	}
	c.dtPushMu.Lock()
	if uid == "" {
		c.dtPushGlobal = nil
	} else {
		delete(c.dtPushByUID, uid)
	}
	c.dtPushMu.Unlock()
}

// ClearAllPushedDeviceTokens 清除全部内存推送令牌（全局 + 按号）。
func (c *Client) ClearAllPushedDeviceTokens() {
	if c == nil {
		return
	}
	c.dtPushMu.Lock()
	c.dtPushGlobal = nil
	c.dtPushByUID = nil
	c.dtPushMu.Unlock()
}

// InvalidateDeviceTokenCaches 立即清空文件读取缓存并淘汰过期推送条目。
func (c *Client) InvalidateDeviceTokenCaches() {
	invalidateDeviceTokenFileCache()
	if c == nil {
		return
	}
	c.snapshotPushed("", time.Now())
}

// DeviceTokenStatus 设备令牌脱敏状态（绝不返回完整令牌正文）。
type DeviceTokenStatus struct {
	Mode           string `json:"mode"`   // push_global / push_per_account / dir / file / config / none
	Source         string `json:"source"` // push / file / config / none
	Ready          bool   `json:"ready"`
	Stale          bool   `json:"stale"`
	TokenPrefix    string `json:"token_prefix,omitempty"`
	TokenLen       int    `json:"token_len"`
	UpdatedAt      string `json:"updated_at,omitempty"`
	ExpiresAt      string `json:"expires_at,omitempty"`
	PushedAccounts int    `json:"pushed_accounts"`
	// Auto 内置 SDK 供给器状态（仅配置了 upstream.device_token_sdk_dir 时出现）。
	Auto *DeviceTokenAutoStatus `json:"auto,omitempty"`
	// Persona 纯协议按号供给器状态（仅开启 upstream.device_token_persona_broker 时出现）。
	Persona *DeviceTokenPersonaStatus `json:"persona,omitempty"`
}

// maskDeviceToken 只保留前 4 个字符（短令牌直接省略）。
func maskDeviceToken(tok string) string {
	if tok == "" {
		return ""
	}
	if len(tok) <= 4 {
		return "…"
	}
	return tok[:4] + "…"
}

// DeviceTokenStatus 返回当前显式配置来源（全局视角，不含按号推送的令牌正文）的脱敏状态。
func (c *Client) DeviceTokenStatus() DeviceTokenStatus {
	var st DeviceTokenStatus
	if c == nil {
		return st
	}
	now := time.Now()
	cfgTok, cfgFile, _ := c.deviceTokenConfig()
	snap := c.snapshotPushed("", now)
	st.PushedAccounts = snap.count
	var tok string
	var at time.Time
	var exp time.Time
	switch {
	case snap.globalSet:
		st.Mode, st.Source, st.Ready = "push_global", "push", true
		if snap.globalAuto {
			st.Mode, st.Source = "auto", "auto"
		}
		tok, at, exp = snap.global, snap.globalAt, snap.globalExp
	case snap.count > 0:
		st.Mode, st.Source, st.Ready = "push_per_account", "push", true
	case cfgFile != "":
		info, err := os.Stat(cfgFile)
		switch {
		case err == nil && info.IsDir():
			st.Mode, st.Source = "dir", "file"
			at = info.ModTime()
			if t, _ := readDeviceTokenSource(cfgFile, ""); t != "" {
				st.Ready, tok = true, t
			} else if entries, derr := os.ReadDir(cfgFile); derr == nil {
				for _, e := range entries {
					if !e.IsDir() && isDeviceTokenFilename(e.Name()) {
						st.Ready = true
						if fi, ferr := e.Info(); ferr == nil && fi.ModTime().After(at) {
							at = fi.ModTime()
						}
					}
				}
			}
		case err == nil:
			st.Mode, st.Source = "file", "file"
			at = info.ModTime()
			if t := readDeviceTokenFile(cfgFile); t != "" {
				st.Ready, tok = true, t
			}
		default:
			st.Mode, st.Source = "file", "none"
		}
	case cfgTok != "":
		st.Mode, st.Source, st.Ready, tok = "config", "config", true, cfgTok
	default:
		st.Mode, st.Source = "none", "none"
	}
	if tok != "" {
		st.TokenPrefix = maskDeviceToken(tok)
		st.TokenLen = len(tok)
	}
	if (st.Source == "push" || st.Source == "auto" || st.Source == "file") && !at.IsZero() && now.Sub(at) > deviceTokenStaleAfter {
		st.Stale = true
	}
	if !at.IsZero() {
		st.UpdatedAt = at.UTC().Format(time.RFC3339)
	}
	if !exp.IsZero() {
		st.ExpiresAt = exp.UTC().Format(time.RFC3339)
	}
	st.Auto = c.deviceTokenAutoStatus()
	st.Persona = c.deviceTokenPersonaStatus()
	return st
}

// isDeviceTokenFilename 按号目录里的有效令牌文件名（过滤临时文件 / README / default.txt）。
func isDeviceTokenFilename(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") || name == "README" || name == "README.md" {
		return false
	}
	base := strings.TrimSuffix(name, ".txt")
	if base == "default" {
		return false
	}
	return sanitizeDeviceTokenUID(base) != ""
}
