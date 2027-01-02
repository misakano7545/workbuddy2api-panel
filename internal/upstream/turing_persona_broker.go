// turing_persona_broker.go 纯协议按账号设备令牌供给器（device_token_persona_broker）。
//
// 移植自 NandaNg314/free-llm-router 的 src/server/turing-persona-broker.ts（MIT）。三层
// 生命周期：
//
//	L1 K28 设备身份：服务端 TTL 4h，剩余不足 20min 才重申领（8117），落盘 persona 状态文件；
//	L2 tokenB / fKey：只驻内存，剩余不足 240s 才重换（8123）；
//	L3 出站 v3 令牌：每 180s 本地用新时间戳重签（零网络），原子写 <outDir>/<uid>.txt。
//
// 与既有来源的关系：专属令牌按号优先于 device_token_file / 全局推送 / 静态配置；账号一旦
// 成功拿到过专属令牌即进入严格隔离——专属令牌缺失时宁可不发该头，也不回落到共享来源，
// 避免多个账号共用同一设备身份被上游关联。未纳管账号沿用原有解析链不变。
package upstream

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	personaStateVersion      = 1
	personaRefreshDefault    = 180 * time.Second
	personaK28RenewBefore    = 20 * time.Minute
	personaTokenRenewBefore  = 4 * time.Minute
	personaHTTPMinGap        = 3500 * time.Millisecond
	personaHTTPJitterMs      = 600
	personaTokenFileStaleMs  = 10 * time.Minute
	personaUIDMaxLen         = 64
	personaStateSaltLenBytes = 16
)

// personaState persona 状态文件（0600）：每账号的虚拟设备档案 + 派生盐。
type personaState struct {
	Version  int                       `json:"version"`
	Salt     string                    `json:"salt"`
	Personas map[string]*devicePersona `json:"personas"`
}

type cachedTuringToken struct {
	tokenB     string
	fKey       string
	obtainedAt time.Time
	expire     time.Duration
}

// personaTokenResult 单账号一轮刷新的结果（不含令牌正文）。
type personaTokenResult struct {
	UID           string    `json:"uid"`
	OK            bool      `json:"ok"`
	Action        string    `json:"action"` // renewed / reminted / error
	TokenLen      int       `json:"token_len,omitempty"`
	TokenBExpires time.Time `json:"-"`
	K28Prefix     string    `json:"k28_prefix,omitempty"`
	Err           string    `json:"error,omitempty"`
}

// deviceTokenPersona Client 上的供给器配置与最近一轮状态（见 RunDeviceTokenPersona）。
type deviceTokenPersona struct {
	mu      sync.Mutex
	enabled bool
	broker  *turingPersonaBroker
	uids    func() []string
	next    time.Time
	lastErr string
	logged  bool
}

// turingPersonaBroker 按账号纯协议供给器（一个进程一个实例）。
type turingPersonaBroker struct {
	mu        sync.Mutex
	stateFile string
	outDir    string
	salt      string
	channel   string
	refresh   time.Duration
	k28Renew  time.Duration
	tokRenew  time.Duration
	serverURL string
	http      *http.Client
	now       func() time.Time
	lastHTTP  time.Time
	httpGap   time.Duration // 两次图灵 HTTP 的最小间隔（测试可置 0）
	jitterMs  int64         // 间隔随机抖动上限（毫秒）

	state     personaState
	loaded    bool
	sessions  map[string]*cachedTuringToken
	last      map[string]personaTokenResult
	ready     map[string]bool // 已成功拿到过专属令牌的账号 → 严格隔离
	running   bool
	lastErr   string
	lastRound time.Time
	lastOK    bool
}

func newTuringPersonaBroker(stateFile, outDir string) *turingPersonaBroker {
	return &turingPersonaBroker{
		stateFile: stateFile,
		outDir:    outDir,
		channel:   turingChannelDefault,
		refresh:   personaRefreshDefault,
		k28Renew:  personaK28RenewBefore,
		tokRenew:  personaTokenRenewBefore,
		serverURL: turingServerURL,
		http:      &http.Client{Timeout: turingSessionTimeout},
		now:       time.Now,
		httpGap:   personaHTTPMinGap,
		jitterMs:  personaHTTPJitterMs,
		sessions:  map[string]*cachedTuringToken{},
		last:      map[string]personaTokenResult{},
		ready:     map[string]bool{},
	}
}

// normalizePersonaUID 账号 uid 归一化（去空白与前缀），并校验可安全拼进文件名。
func normalizePersonaUID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "workbuddy:")
	s = strings.TrimPrefix(s, "buddy:")
	if s == "" || len(s) > personaUIDMaxLen {
		return ""
	}
	if sanitizeDeviceTokenUID(s) == "" {
		return ""
	}
	return s
}

func randHexBytes(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(randIntCrypto(256))
	}
	return hex.EncodeToString(b)
}

// loadLocked 读状态文件；不存在则初始化（含随机盐）。文件损坏返回错误、不覆盖旧文件。
func (b *turingPersonaBroker) loadLocked() error {
	if b.loaded {
		return nil
	}
	if b.stateFile == "" {
		return errors.New("persona 状态文件路径为空")
	}
	data, err := os.ReadFile(b.stateFile)
	switch {
	case err == nil:
		var st personaState
		if jerr := json.Unmarshal(data, &st); jerr != nil || st.Version != personaStateVersion || st.Personas == nil {
			return fmt.Errorf("persona 状态文件格式非法: %s", b.stateFile)
		}
		b.state = st
	default:
		if !os.IsNotExist(err) {
			return err
		}
		b.state = personaState{Version: personaStateVersion, Salt: randHexBytes(personaStateSaltLenBytes), Personas: map[string]*devicePersona{}}
	}
	b.loaded = true
	return nil
}

func (b *turingPersonaBroker) saveStateLocked() error {
	if b.stateFile == "" {
		return errors.New("persona 状态文件路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(b.stateFile), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(b.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.stateFile + ".tmp-" + randHexBytes(8)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp)
		if werr != nil {
			return werr
		}
		return cerr
	}
	if err := os.Rename(tmp, b.stateFile); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// mergeDiskLocked 每轮刷新前从磁盘合并最新 persona，避免多实例后写盘者覆盖新申领的 K28。
func (b *turingPersonaBroker) mergeDiskLocked() {
	if b.stateFile == "" {
		return
	}
	data, err := os.ReadFile(b.stateFile)
	if err != nil {
		return
	}
	var disk personaState
	if json.Unmarshal(data, &disk) != nil || disk.Version != personaStateVersion || disk.Personas == nil {
		return
	}
	for k, v := range disk.Personas {
		if v != nil {
			b.state.Personas[k] = v
		}
	}
	if disk.Salt != "" {
		b.state.Salt = disk.Salt
	}
}

// ensurePersonaLocked 取（或首次创建）账号的虚拟设备档案并落盘。
func (b *turingPersonaBroker) ensurePersonaLocked(bare string) (devicePersona, error) {
	if p, ok := b.state.Personas[bare]; ok && p != nil {
		return *p, nil
	}
	if b.state.Personas == nil {
		b.state.Personas = map[string]*devicePersona{}
	}
	salt := b.state.Salt
	if salt == "" {
		salt = "flr-persona-default-salt"
	}
	p, err := createPersonaForUID(bare, salt, "", b.now().UnixMilli(), turingGTemplateB64)
	if err != nil {
		return devicePersona{}, err
	}
	b.state.Personas[bare] = &p
	if err := b.saveStateLocked(); err != nil {
		return devicePersona{}, err
	}
	return p, nil
}

// throttle 对图灵 HTTP 请求的统一步进限速（8117 与 8123 共用）。
func (b *turingPersonaBroker) throttle(ctx context.Context) error {
	b.mu.Lock()
	last := b.lastHTTP
	b.mu.Unlock()
	if !last.IsZero() && b.httpGap > 0 {
		gap := b.httpGap + time.Duration(randIntCrypto(b.jitterMs))*time.Millisecond
		if d := gap - b.now().Sub(last); d > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
			}
		}
	}
	b.mu.Lock()
	b.lastHTTP = b.now()
	b.mu.Unlock()
	return nil
}

func (b *turingPersonaBroker) newSession(guid string) (*turingSession, error) {
	s, err := newTuringSession(guid, b.http)
	if err != nil {
		return nil, err
	}
	s.url = b.serverURL
	return s, nil
}

// ensureDeviceID 确保 persona 持有有效的专属 K28（不足 20min 时调 8117 重申领并落盘）。
// 返回持有最新 K28 的 persona 副本（Go 值语义：调用方必须用返回值继续后续步骤）。
func (b *turingPersonaBroker) ensureDeviceID(ctx context.Context, p devicePersona) (devicePersona, error) {
	nowMs := b.now().UnixMilli()
	if p.DeviceID101 != "" && p.DeviceID101ExpiresAt > nowMs+b.k28Renew.Milliseconds() {
		return p, nil
	}
	if err := b.throttle(ctx); err != nil {
		return p, err
	}
	g, err := buildGForPersona(p, nowMs, b.channel)
	if err != nil {
		return p, err
	}
	envMap, err := extractEnvMapFromG(g)
	if err != nil {
		return p, err
	}
	// 未持有专属 K28 时不把占位值发给 8117
	if p.DeviceID101 == "" {
		delete(envMap, 28)
	}
	inner := buildDeviceIDRequestInner(envMap, nowMs, b.channel)
	sess, err := b.newSession(p.GUID)
	if err != nil {
		return p, err
	}
	id, ttl, _, err := sess.requestDeviceID(inner)
	if err == nil {
		p.DeviceID101 = id
		p.DeviceID101ExpiresAt = b.now().Add(time.Duration(ttl) * time.Second).UnixMilli()
		b.mu.Lock()
		b.state.Personas[p.BoundUID] = &p
		serr := b.saveStateLocked()
		delete(b.sessions, p.BoundUID) // 换了设备身份，旧 tokenB 会话作废
		b.mu.Unlock()
		return p, serr
	}
	// 申领失败时旧 K28 未硬过期则临时沿用
	if p.DeviceID101 != "" && p.DeviceID101ExpiresAt > nowMs+30000 {
		return p, nil
	}
	return p, err
}

// renewTokenSession 调 8123 换 tokenB / fKey（只驻内存）。
func (b *turingPersonaBroker) renewTokenSession(ctx context.Context, p devicePersona) (*cachedTuringToken, error) {
	if err := b.throttle(ctx); err != nil {
		return nil, err
	}
	nowMs := b.now().UnixMilli()
	g, err := buildGForPersona(p, nowMs, b.channel)
	if err != nil {
		return nil, err
	}
	sess, err := b.newSession(p.GUID)
	if err != nil {
		return nil, err
	}
	tokenB, fKey, expireSec, err := sess.requestTokenB(g)
	if err != nil {
		return nil, err
	}
	cached := &cachedTuringToken{
		tokenB:     tokenB,
		fKey:       fKey,
		obtainedAt: b.now(),
		expire:     time.Duration(expireSec) * time.Second,
	}
	b.mu.Lock()
	b.sessions[p.BoundUID] = cached
	b.mu.Unlock()
	return cached, nil
}

// mintWithSession 本地拼装 v3 令牌并自校验，写按号文件。
func (b *turingPersonaBroker) mintWithSession(p devicePersona, sess *cachedTuringToken, now time.Time, action string) personaTokenResult {
	res := personaTokenResult{UID: p.BoundUID, Action: "error"}
	nowMs := now.UnixMilli()
	mb := buildMBytes(p.Model, p.Brand, b.channel, officialWBPackage, nowMs, sess.tokenB)
	profile := buildProfileForPersona(p, nowMs, officialWBPackage, b.channel)
	tok, err := buildV3Token(mb, nowMs, sess.fKey, profile)
	if err != nil {
		res.Err = "本地封装失败: " + err.Error()
		return res
	}
	if _, err := verifyTokenSelf(tok, sess.fKey, sess.tokenB); err != nil {
		res.Err = "本地令牌自校验失败: " + err.Error()
		return res
	}
	if err := b.writeTokenFile(p.BoundUID, tok); err != nil {
		res.Err = "写按号令牌文件失败: " + err.Error()
		return res
	}
	if len(p.DeviceID101) >= 10 {
		res.K28Prefix = p.DeviceID101[:10]
	}
	res.OK = true
	res.Action = action
	res.TokenLen = len(tok)
	res.TokenBExpires = sess.obtainedAt.Add(sess.expire)
	return res
}

func (b *turingPersonaBroker) writeTokenFile(uid, token string) error {
	if b.outDir == "" {
		return errors.New("persona 输出目录未配置")
	}
	if sanitizeDeviceTokenUID(uid) != uid {
		return errPersonaInvalidUID
	}
	if err := os.MkdirAll(b.outDir, 0o700); err != nil {
		return err
	}
	target := filepath.Join(b.outDir, uid+".txt")
	tmp := target + ".tmp-" + randHexBytes(8)
	if err := os.WriteFile(tmp, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return err
	}
	invalidateDeviceTokenFileCache() // 新令牌立即生效，不等 5 秒文件缓存
	return nil
}

// tokenFileFresh 按号令牌文件已生成且未超过新鲜期（重启后据此恢复严格隔离）。
func (b *turingPersonaBroker) tokenFileFresh(uid string, now time.Time) bool {
	if b.outDir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(b.outDir, uid+".txt"))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	mt := info.ModTime()
	return mt.Before(now.Add(time.Minute)) && now.Sub(mt) <= personaTokenFileStaleMs
}

// isReady 该账号是否已进入严格隔离（拿到过专属令牌）。
func (b *turingPersonaBroker) isReady(uid string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ready[uid]
}

// ensureTokens 串行跑一轮：逐账号确保 K28 / tokenB 有效并本地重签按号文件。
func (b *turingPersonaBroker) ensureTokens(ctx context.Context, uids []string) ([]personaTokenResult, error) {
	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
		return nil, errors.New("上一轮 ensureTokens 尚未完成，拒绝并发重入")
	}
	b.running = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.running = false
		b.mu.Unlock()
	}()

	b.mu.Lock()
	if err := b.loadLocked(); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	b.mergeDiskLocked()
	b.mu.Unlock()

	now := b.now()
	var out []personaTokenResult
	for _, raw := range uids {
		if ctx.Err() != nil {
			break
		}
		bare := normalizePersonaUID(raw)
		if bare == "" {
			out = append(out, personaTokenResult{UID: raw, Action: "error", Err: "账号 uid 非法"})
			continue
		}
		res := b.ensureOne(ctx, bare, now)
		out = append(out, res)
		b.record(res)
	}
	b.mu.Lock()
	b.lastRound = b.now()
	b.lastOK = len(out) > 0
	if len(out) > 0 && out[len(out)-1].Err != "" {
		b.lastErr = out[len(out)-1].Err
	}
	b.mu.Unlock()
	return out, nil
}

func (b *turingPersonaBroker) record(res personaTokenResult) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.last[res.UID] = res
	if res.OK {
		b.ready[res.UID] = true
		b.lastErr = ""
	} else if res.Err != "" {
		b.lastErr = res.Err
	}
}

func (b *turingPersonaBroker) ensureOne(ctx context.Context, bare string, now time.Time) personaTokenResult {
	b.mu.Lock()
	if b.tokenFileFresh(bare, now) {
		b.ready[bare] = true
	}
	p, err := b.ensurePersonaLocked(bare)
	b.mu.Unlock()
	if err != nil {
		return personaTokenResult{UID: bare, Action: "error", Err: conciseText(err.Error(), 200)}
	}
	// L1：专属 K28（返回值是带新 K28 的副本，后续 g 必须用它）
	var err2 error
	if p, err2 = b.ensureDeviceID(ctx, p); err2 != nil {
		return personaTokenResult{UID: bare, Action: "error", Err: "申领专属设备标识 101(K28) 失败，保留旧文件不覆盖: " + conciseText(err2.Error(), 200)}
	}
	if ctx.Err() != nil {
		return personaTokenResult{UID: bare, Action: "error", Err: "刷新已取消"}
	}
	// L2：tokenB / fKey 会话缓存
	now = b.now()
	b.mu.Lock()
	sess := b.sessions[bare]
	b.mu.Unlock()
	if sess != nil && now.Before(sess.obtainedAt.Add(sess.expire-b.tokRenew)) {
		return b.mintWithSession(p, sess, now, "reminted")
	}
	renewed, err := b.renewTokenSession(ctx, p)
	if err != nil {
		return personaTokenResult{UID: bare, Action: "error", Err: "图灵会话 token_b 获取失败，保留旧文件不覆盖: " + conciseText(err.Error(), 200)}
	}
	if ctx.Err() != nil {
		return personaTokenResult{UID: bare, Action: "error", Err: "刷新已取消"}
	}
	// L3：本地重签
	return b.mintWithSession(p, renewed, b.now(), "renewed")
}

// 下面三个方法挂在 upstream.Client 上（配置、循环、解析链接入）。

// ConfigureDeviceTokenPersona 配置纯协议按号供给器：enabled=false 即关闭（不删已有文件）。
// stateFile 存 persona 档案（含专属 K28），outDir 写 <uid>.txt 专属令牌；uids 取当前 CN 账号。
func (c *Client) ConfigureDeviceTokenPersona(enabled bool, stateFile, outDir string, uids func() []string) {
	if c == nil {
		return
	}
	c.dtPers.mu.Lock()
	defer c.dtPers.mu.Unlock()
	if !enabled {
		c.dtPers.enabled = false
		c.dtPers.broker = nil
		c.dtPers.next = time.Time{}
		c.dtPers.lastErr = ""
		return
	}
	changed := c.dtPers.broker == nil || c.dtPers.broker.stateFile != stateFile || c.dtPers.broker.outDir != outDir
	if changed {
		c.dtPers.broker = newTuringPersonaBroker(stateFile, outDir)
	}
	if !c.dtPers.enabled || changed {
		c.dtPers.next = time.Time{} // 配置变化立即安排一轮
	}
	c.dtPers.enabled = true
	c.dtPers.uids = uids
	c.dtPers.lastErr = ""
}

// RunDeviceTokenPersona 后台循环：启用时按 L3 周期跑一轮，ctx 结束即退。
func (c *Client) RunDeviceTokenPersona(ctx context.Context) {
	if c == nil {
		return
	}
	t := time.NewTicker(deviceTokenFeederPoll)
	defer t.Stop()
	for {
		c.deviceTokenPersonaTick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (c *Client) deviceTokenPersonaTick(ctx context.Context, now time.Time) {
	c.dtPers.mu.Lock()
	if !c.dtPers.enabled || c.dtPers.broker == nil || now.Before(c.dtPers.next) {
		c.dtPers.mu.Unlock()
		return
	}
	b, uidsFn := c.dtPers.broker, c.dtPers.uids
	c.dtPers.next = now.Add(deviceTokenFeederRetry) // 先占位：失败默认 1 分钟后重试
	c.dtPers.mu.Unlock()

	var uids []string
	if uidsFn != nil {
		uids = uidsFn()
	}
	results, err := b.ensureTokens(ctx, uids)
	if ctx.Err() != nil {
		return
	}

	c.dtPers.mu.Lock()
	defer c.dtPers.mu.Unlock()
	if err != nil {
		if msg := conciseText(err.Error(), 300); msg != c.dtPers.lastErr {
			log.Printf("[设备令牌] 纯协议供给器本轮失败（%s 后重试）: %s", deviceTokenFeederRetry, msg)
			c.dtPers.lastErr = msg
		}
		return
	}
	failed := 0
	var firstErr string
	for _, r := range results {
		if !r.OK {
			failed++
			if firstErr == "" && r.Err != "" {
				firstErr = r.Err
			}
		}
	}
	c.dtPers.lastErr = firstErr
	next := b.refresh
	if len(results) > 0 && failed == len(results) {
		next = deviceTokenFeederRetry
	}
	c.dtPers.next = time.Now().Add(next)
	if !c.dtPers.logged || failed > 0 {
		log.Printf("[设备令牌] 纯协议供给器完成一轮：%d 个账号，失败 %d（%s 后下一轮）", len(results), failed, next)
		c.dtPers.logged = true
	}
}

// personaDeviceToken 按号专属令牌（persona 供给器写入 <outDir>/<uid>.txt）。
// strict=true 表示该号已进入严格隔离：专属文件缺失时不回落其它来源。
func (c *Client) personaDeviceToken(uid string) (tok string, strict bool) {
	if c == nil || uid == "" {
		return "", false
	}
	c.dtPers.mu.Lock()
	b := c.dtPers.broker
	enabled := c.dtPers.enabled
	c.dtPers.mu.Unlock()
	if !enabled || b == nil {
		return "", false
	}
	if !b.isReady(uid) {
		return "", false
	}
	if t := readDeviceTokenFile(filepath.Join(b.outDir, uid+".txt")); t != "" {
		return t, true
	}
	return "", true
}

// DeviceTokenPersonaStatus 纯协议按号供给器脱敏状态。
type DeviceTokenPersonaStatus struct {
	Enabled      bool   `json:"enabled"`
	OutDir       string `json:"out_dir,omitempty"`
	ReadyAccount int    `json:"ready_accounts"`
	LastRoundAt  string `json:"last_round_at,omitempty"`
	LastError    string `json:"last_error,omitempty"`
}

func (c *Client) deviceTokenPersonaStatus() *DeviceTokenPersonaStatus {
	if c == nil {
		return nil
	}
	c.dtPers.mu.Lock()
	defer c.dtPers.mu.Unlock()
	if !c.dtPers.enabled && c.dtPers.broker == nil && c.dtPers.lastErr == "" {
		return nil
	}
	st := &DeviceTokenPersonaStatus{Enabled: c.dtPers.enabled, LastError: c.dtPers.lastErr}
	if b := c.dtPers.broker; b != nil {
		st.OutDir = b.outDir
		b.mu.Lock()
		st.ReadyAccount = len(b.ready)
		if !b.lastRound.IsZero() {
			st.LastRoundAt = b.lastRound.UTC().Format(time.RFC3339)
		}
		if b.lastErr != "" {
			st.LastError = b.lastErr
		}
		b.mu.Unlock()
	}
	return st
}
