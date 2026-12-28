// Package proxypool manages persistent account routes and independently probed proxies.
package proxypool

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
)

var (
	ErrNotFound = errors.New("proxy not found")
	ErrBound    = errors.New("proxy is bound to accounts; remove bindings first")
)

// Error identifies a route failure without exposing proxy credentials.
type Error struct {
	ProxyID string
	Reason  string
	cause   error
}

func (e *Error) Error() string { return "proxy route: " + e.Reason }
func (e *Error) Unwrap() error { return e.cause }

func IsError(err error) bool {
	var e *Error
	return errors.As(err, &e)
}

type Settings struct {
	URL              string `json:"url"`
	IntervalSeconds  int    `json:"interval_seconds"`
	TimeoutSeconds   int    `json:"timeout_seconds"`
	FailureThreshold int    `json:"failure_threshold"`
	SuccessThreshold int    `json:"success_threshold"`
	// MaxBindingsPerProxy 每个代理最多绑定几个账号（0 = 不限）。只约束按地区自动分配；
	// 显式指定节点不设上限，调低上限也不会挪走已经绑着的号。
	MaxBindingsPerProxy int `json:"max_bindings_per_proxy"`
	// RebindMinutes 代理连续不可用超过多少分钟后，把自动分配的账号改绑到同地区
	// 绑号最少的可用代理（0 = 关闭，默认关）。手工指定的固定绑定不参与改绑。
	RebindMinutes int `json:"rebind_minutes"`
}

func DefaultSettings() Settings {
	// timeout 30s：hub#63 同款教训——探测预算必须大于资源最坏情况，否则测出来的是
	// 「我们没耐心」而不是「节点坏了」。默认 10s 对跨境 TLS 握手 + TTFB 太紧，
	// 慢节点会因探测超时连续 3 次被误判 unhealthy 出轮转。
	return Settings{URL: "https://www.workbuddy.cn/", IntervalSeconds: 60, TimeoutSeconds: 30,
		FailureThreshold: 3, SuccessThreshold: 2}
}

func (s Settings) validate() error {
	u, err := url.Parse(s.URL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return errors.New("health URL must be an HTTP(S) URL without credentials or fragment")
	}
	if s.IntervalSeconds < 1 || s.IntervalSeconds > 86400 || s.TimeoutSeconds < 1 || s.TimeoutSeconds > 300 ||
		s.FailureThreshold < 1 || s.FailureThreshold > 100 || s.SuccessThreshold < 1 || s.SuccessThreshold > 100 {
		return errors.New("health interval must be 1-86400s, timeout 1-300s, thresholds 1-100")
	}
	if s.MaxBindingsPerProxy < 0 || s.MaxBindingsPerProxy > 1000 {
		return errors.New("max_bindings_per_proxy must be 0-1000 (0 = unlimited)")
	}
	if s.RebindMinutes < 0 || s.RebindMinutes > 10080 {
		return errors.New("rebind_minutes must be 0-10080 (0 = disabled)")
	}
	return nil
}

type Binding struct {
	Mode    string `json:"mode"`
	ProxyID string `json:"proxy_id,omitempty"`
	// Auto 是自动挑选/按地区自动分配出来的绑定：旧式 fixed+auto 会在开启
	// settings.rebind_minutes 时被改绑；region 模式始终带 Auto。
	Auto bool `json:"auto,omitempty"`
	// Region 是「固定地区」绑定的地区键（如 HK、CN|广东）。region 模式下持久化，
	// ProxyID 记录当前节点；节点不健康时只在本地区内换节点，不跨地区。
	Region string `json:"region,omitempty"`
}

// realmKey 把 realm 归一化成配置键；只有 cn / global 合法，其余返回空（= 不匹配）。
func realmKey(realm string) string {
	if realm == "cn" || realm == "global" {
		return realm
	}
	return ""
}

type node struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	Enabled bool   `json:"enabled"`
}

type disk struct {
	Nodes    []node             `json:"proxies"`
	Bindings map[string]Binding `json:"bindings"`
	// Realms realm 级默认出口（issue #39 P3）：cn/global → 绑定，账号没有显式
	// 绑定时取它。cn/global 的上游域名与网络环境不同，运维通常要两个出口。
	Realms   map[string]Binding `json:"realms,omitempty"`
	Settings Settings           `json:"health"`
}

type health struct {
	status      string
	failures    int
	successes   int
	checkedAt   time.Time
	attemptedAt time.Time
	latencyMS   int64
	lastError   string
	// downSince 连续不可用的起点（首次失败时记下，成功清零）。只在开启
	// settings.rebind_minutes 时用于自动改绑的时间判据。
	downSince time.Time
}

type View struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	URL         string    `json:"url"`
	Protocol    string    `json:"protocol"`
	PasswordSet bool      `json:"password_set"`
	Enabled     bool      `json:"enabled"`
	Status      string    `json:"status"`
	Checking    bool      `json:"checking"`
	LatencyMS   int64     `json:"latency_ms"`
	CheckedAt   time.Time `json:"checked_at"`
	LastError   string    `json:"last_error"`
	Failures    int       `json:"failures"`
	Successes   int       `json:"successes"`
	BoundCount  int       `json:"bound_count"`
	// Exit 出口画像（国家 / 住宅或机房 / ISP / ASN）。空字段 = 不知道，不是「没问题」。
	Exit ExitInfo `json:"exit"`
	// RegionKey / RegionLabel 由 Exit 推导的自动分组键与显示名；空键归「未知地区」。
	RegionKey   string `json:"region_key"`
	RegionLabel string `json:"region_label"`
}

type Snapshot struct {
	Proxies  []View             `json:"proxies"`
	Bindings map[string]Binding `json:"bindings"`
	Realms   map[string]Binding `json:"realms"`
	Health   Settings           `json:"health"`
}

type Input struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Password string `json:"password"`
	Enabled  *bool  `json:"enabled"`
}

type ImportResult struct {
	Line   int    `json:"line"`
	Status string `json:"status"`
	ID     string `json:"id,omitempty"`
	Error  string `json:"error,omitempty"`
	// Name 订阅里给这个节点的名字（Clash 的 name / URI 的 #fragment）。仅作展示：
	// 面板据此告诉用户「这条被跳过的是哪个节点」，比只报行号有用得多。
	Name string `json:"name,omitempty"`
}

type Manager struct {
	mu         sync.Mutex
	path       string
	data       disk
	health     map[string]health
	generation map[string]uint64
	checking   map[string]bool
	requested  map[string]bool
	transports map[string]*http.Transport
	// warps 每节点一份 WARP 隧道（见 warp.go），惰性创建，reset/Close 时关设备。
	warps   map[string]*warpTunnel
	base    *http.Transport
	dialer  *net.Dialer
	tlsOver TLSOverFunc // 经代理的 HTTPS 用它在隧道上握手（SetTLSOver）；nil = net/http 原生握手
	closed  bool
	wake    chan struct{}
	// Shared by periodic and manual probes, including concurrent HTTP handlers.
	slots chan struct{}
	// exit 每个节点的出口画像（ip / 国家 / 住宅或机房 / ISP），见 intel.go。
	// 持久化不必要：重启后第一次探测会重新取。
	exit map[string]ExitInfo
	// exitLookupOn 是否在健康探测时查出口画像；缺省关闭（见 SetExitLookup）。
	exitLookupOn bool
	// firstProbe 首轮 CheckAll 结束时关闭；probeStarted/probeDone 记它的起止（issue #340）。
	// 重启头几秒全池都还没探过，经代理的出站必须等这一轮，否则「进程刚起」会被当成
	// 「没有可用线路」直接 503。只有 CheckAll 真的跑过才等——测试里从不探测的池不等。
	firstProbe   chan struct{}
	probeStarted bool
	probeDone    bool
}

func New(path string, base *http.Transport, dialer *net.Dialer) (*Manager, error) {
	if base == nil {
		base = http.DefaultTransport.(*http.Transport)
	}
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}
	}
	m := &Manager{
		path: path, base: base.Clone(), dialer: dialer,
		data:   disk{Nodes: []node{}, Bindings: map[string]Binding{}, Realms: map[string]Binding{}, Settings: DefaultSettings()},
		health: map[string]health{}, generation: map[string]uint64{}, checking: map[string]bool{}, requested: map[string]bool{},
		transports: map[string]*http.Transport{}, warps: map[string]*warpTunnel{}, wake: make(chan struct{}, 1), slots: make(chan struct{}, 8),
		exit: map[string]ExitInfo{}, firstProbe: make(chan struct{}),
	}
	if path != "" {
		raw, err := safefile.Read(path, nil)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err == nil {
			if err := json.Unmarshal(raw, &m.data); err != nil {
				return nil, fmt.Errorf("parse proxy pool: %w", err)
			}
		}
	}
	if err := m.data.Settings.validate(); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i := range m.data.Nodes {
		n := &m.data.Nodes[i]
		u, err := parseURL(n.URL)
		if err != nil || n.ID == "" || m.generation[n.ID] != 0 || seen[uString(u)] {
			return nil, errors.New("invalid or duplicate proxy in stored pool")
		}
		n.URL = u.String()
		seen[n.URL] = true
		m.generation[n.ID] = 1
	}
	if m.data.Bindings == nil {
		m.data.Bindings = map[string]Binding{}
	}
	for _, b := range m.data.Bindings {
		if err := m.validateBindingLocked(b); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func uString(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}

func parseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil {
		return nil, errors.New("invalid proxy URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	defaultPort := map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080", "warp": warpEndpointPort}[u.Scheme]
	if defaultPort == "" || u.Hostname() == "" || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || (u.User != nil && u.User.Username() == "") {
		return nil, errors.New("proxy URL requires http/https/socks5/socks5h/warp, host and optional credentials; paths and queries are unsupported")
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, errors.New("proxy port must be 1-65535")
	}
	u.Host = net.JoinHostPort(strings.ToLower(u.Hostname()), strconv.Itoa(n))
	u.Path, u.RawPath = "", ""
	if u.Scheme == "warp" {
		if err := validateWarpUser(u); err != nil {
			return nil, err
		}
	}
	return u, nil
}

func (m *Manager) copyLocked() disk {
	d := m.data
	d.Nodes = append([]node{}, d.Nodes...)
	d.Bindings = make(map[string]Binding, len(m.data.Bindings))
	for k, v := range m.data.Bindings {
		d.Bindings[k] = v
	}
	return d
}

func (m *Manager) commitLocked(d disk) error {
	if m.closed {
		return errors.New("proxy pool is closed")
	}
	if m.path != "" {
		raw, err := json.MarshalIndent(d, "", "  ")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
			return err
		}
		if err := safefile.WriteKeep(m.path, raw, 0o600); err != nil {
			return err
		}
	}
	m.data = d
	m.signal()
	return nil
}

func (m *Manager) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.copyLocked()
	s := Snapshot{Proxies: []View{}, Bindings: d.Bindings, Realms: d.Realms, Health: d.Settings}
	counts := map[string]int{}
	for _, b := range d.Bindings {
		if b.Mode == "fixed" || b.Mode == "region" {
			counts[b.ProxyID]++
		}
	}
	for _, n := range d.Nodes {
		h := m.health[n.ID]
		status := h.status
		if status == "" {
			status = "pending"
		}
		if !n.Enabled {
			status = "disabled"
		}
		u, _ := parseURL(n.URL)
		passwordSet := false
		if u.User != nil {
			_, passwordSet = u.User.Password()
			u.User = url.User(u.User.Username())
		}
		s.Proxies = append(s.Proxies, View{
			ID: n.ID, Name: n.Name, URL: u.String(), Protocol: u.Scheme, PasswordSet: passwordSet,
			Enabled: n.Enabled, Status: status, Checking: m.checking[n.ID], LatencyMS: h.latencyMS,
			CheckedAt: h.checkedAt, LastError: h.lastError, Failures: h.failures, Successes: h.successes, BoundCount: counts[n.ID],
			Exit: m.exit[n.ID], RegionKey: m.exit[n.ID].RegionKey(), RegionLabel: m.exit[n.ID].RegionLabel(),
		})
	}
	return s
}

func (m *Manager) Import(text string) ([]ImportResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.copyLocked()
	seen := map[string]string{}
	for _, n := range d.Nodes {
		seen[n.URL] = n.ID
	}
	results := []ImportResult{}
	var added []string
	// 订阅归一化（subscription.go）：明文 URI / 整段 base64 / Clash YAML 三种形态
	// 都在这里变成「一行一个受支持的 URL」。认不出的条目带 Reason 回来，按
	// unsupported / invalid 逐条报账——**不静默丢弃**，否则用户粘了 200 个节点
	// 只进来 3 个却不知道为什么。
	entries, err := ParseSubscription(text)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		r := ImportResult{Line: entry.Line, Name: entry.Name}
		if entry.URL == "" {
			// 认得出来但协议不支持 → unsupported（面板不计入「无效」，也不把整段
			// 订阅原样回填到输入框：那对用户没有意义）。真认不出的 → invalid。
			r.Status = "invalid"
			if entry.Unsupported {
				r.Status = "unsupported"
			}
			r.Error = entry.Reason
			results = append(results, r)
			continue
		}
		r.Status = "invalid"
		u, err := parseURL(entry.URL)
		if err != nil {
			r.Error = err.Error()
		} else if id := seen[u.String()]; id != "" {
			r.Status, r.ID = "duplicate", id
		} else {
			var b [16]byte
			if _, err := cryptorand.Read(b[:]); err != nil {
				return nil, err
			}
			id := hex.EncodeToString(b[:])
			d.Nodes = append(d.Nodes, node{ID: id, Name: nodeName(u.Host, entry.Name), URL: u.String(), Enabled: true})
			seen[u.String()] = id
			added = append(added, id)
			r.Status, r.ID = "added", id
		}
		results = append(results, r)
	}
	if len(added) > 0 {
		if err := m.commitLocked(d); err != nil {
			return nil, err
		}
		for _, id := range added {
			m.generation[id] = 1
		}
	}
	return results, nil
}

// nodeName 节点显示名：订阅给了名字就用它（最多 128 字节，与 Update 的长度上限
// 一致），否则沿用 host。截断按字节做而不是按 rune——上限本来就是字节语义
// （Update 里 len(in.Name) > 128），两个入口必须同一把尺子。
func nodeName(host, want string) string {
	name := strings.TrimSpace(want)
	if name == "" {
		return host
	}
	if len(name) > 128 {
		name = name[:128]
	}
	return name
}

func (m *Manager) Update(id string, in Input) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.copyLocked()
	for i, n := range d.Nodes {
		if n.ID != id {
			continue
		}
		u, _ := parseURL(n.URL)
		if in.URL != "" {
			var err error
			u, err = parseURL(in.URL)
			if err != nil {
				return err
			}
			if u.User != nil {
				old, _ := parseURL(n.URL)
				_, supplied := u.User.Password()
				if !supplied && old.User != nil {
					if password, ok := old.User.Password(); ok {
						u.User = url.UserPassword(u.User.Username(), password)
					}
				}
			}
		}
		if in.Password != "" {
			if u.User == nil {
				return errors.New("password requires a username in the proxy URL")
			}
			u.User = url.UserPassword(u.User.Username(), in.Password)
		}
		for _, other := range d.Nodes {
			if other.ID != id && other.URL == u.String() {
				return errors.New("duplicate proxy URL")
			}
		}
		if in.Name != "" {
			if len(in.Name) > 128 {
				return errors.New("proxy name must not exceed 128 bytes")
			}
			d.Nodes[i].Name = strings.TrimSpace(in.Name)
		}
		d.Nodes[i].URL = u.String()
		if in.Enabled != nil {
			d.Nodes[i].Enabled = *in.Enabled
		}
		reset := d.Nodes[i].URL != n.URL || d.Nodes[i].Enabled != n.Enabled
		if err := m.commitLocked(d); err != nil {
			return err
		}
		if reset {
			m.resetLocked(id)
		}
		return nil
	}
	return ErrNotFound
}

func (m *Manager) resetLocked(id string) {
	m.generation[id]++
	delete(m.health, id)
	delete(m.exit, id) // 换了地址就是换了出口，旧画像不能留着
	// 按前缀清：transports 的键是 nodeID 或 nodeID+"\x00"+凭据键（见 transportKey）。
	// 只删裸 id 会把按账号分出来的池留在 map 里——它们还指着旧地址的拨号器，
	// 节点改地址/密码后对已用过的账号不生效，删节点则永远泄漏。
	for k, tr := range m.transports {
		if k == id || strings.HasPrefix(k, id+"\x00") {
			tr.CloseIdleConnections()
			delete(m.transports, k)
		}
	}
	if t := m.warps[id]; t != nil {
		t.close()
		delete(m.warps, id)
	}
}

func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range m.data.Bindings {
		if (b.Mode == "fixed" || b.Mode == "region") && b.ProxyID == id {
			return ErrBound
		}
	}
	for _, b := range m.data.Realms {
		if b.Mode == "fixed" && b.ProxyID == id {
			return ErrBound
		}
	}
	d := m.copyLocked()
	for i, n := range d.Nodes {
		if n.ID == id {
			d.Nodes = append(d.Nodes[:i], d.Nodes[i+1:]...)
			if err := m.commitLocked(d); err != nil {
				return err
			}
			m.resetLocked(id)
			return nil
		}
	}
	return ErrNotFound
}

func (m *Manager) validateBindingLocked(b Binding) error {
	switch b.Mode {
	case "random", "direct":
		if b.ProxyID != "" || b.Region != "" || b.Auto {
			return errors.New("proxy_id is only valid in fixed mode")
		}
	case "fixed":
		if b.Region != "" {
			return errors.New("region is only valid in region mode")
		}
		for _, n := range m.data.Nodes {
			if n.ID == b.ProxyID {
				return nil
			}
		}
		return ErrNotFound
	case "region":
		if !b.Auto {
			return errors.New("region mode requires auto")
		}
		if strings.TrimSpace(b.Region) == "" {
			return errors.New("region is required")
		}
		if b.ProxyID == "" {
			return errors.New("proxy_id is required for region mode")
		}
		for _, n := range m.data.Nodes {
			if n.ID == b.ProxyID {
				if region := m.exit[b.ProxyID].RegionKey(); region != "" && region != b.Region {
					return errors.New("proxy does not belong to region")
				}
				return nil
			}
		}
		return ErrNotFound
	default:
		return errors.New("proxy mode must be random, direct, fixed or region")
	}
	return nil
}

func (m *Manager) Bind(uid string, b Binding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b.Auto = false // 手工绑定不参与自动改绑；自动分配走 BindAutoByRegion
	if err := m.validateBindingLocked(b); err != nil {
		return err
	}
	d := m.copyLocked()
	if b.Mode == "random" {
		delete(d.Bindings, uid)
	} else {
		d.Bindings[uid] = b
	}
	return m.commitLocked(d)
}

func (m *Manager) Unbind(uid string) error { return m.Bind(uid, Binding{Mode: "random"}) }

// BindRealm 设置 realm 级默认出口（issue #39 P3）。random = 恢复「随机池」，
// 等价于删掉这条默认；direct = 该域直连。账号级绑定优先于它。
func (m *Manager) BindRealm(realm string, b Binding) error {
	if realmKey(realm) == "" {
		return errors.New("realm must be cn or global")
	}
	if b.Mode == "region" {
		return errors.New("realm does not support region mode")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b.Auto = false
	if err := m.validateBindingLocked(b); err != nil {
		return err
	}
	d := m.copyLocked()
	if d.Realms == nil {
		d.Realms = map[string]Binding{}
	}
	if b.Mode == "random" {
		delete(d.Realms, realmKey(realm))
	} else {
		d.Realms[realmKey(realm)] = b
	}
	return m.commitLocked(d)
}

// RequestCheck queues probes on the service lifecycle, independent of browser disconnects.
// An empty ID requests all nodes, including manually disabled nodes.
func (m *Manager) RequestCheck(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := id == ""
	for _, n := range m.data.Nodes {
		if id == "" || n.ID == id {
			m.requested[n.ID] = true
			found = true
		}
	}
	if !found {
		return ErrNotFound
	}
	m.signal()
	return nil
}

func (m *Manager) Configure(s Settings) error {
	if err := s.validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.copyLocked()
	if d.Settings == s {
		return nil
	}
	d.Settings = s
	if err := m.commitLocked(d); err != nil {
		return err
	}
	for _, n := range d.Nodes {
		m.resetLocked(n.ID)
	}
	return nil
}

// unprobedLocked 是否还有启用中的节点一次都没探过（重启头几秒全池都是这种）。
func (m *Manager) unprobedLocked() bool {
	for _, n := range m.data.Nodes {
		if n.Enabled && m.health[n.ID].status == "" {
			return true
		}
	}
	return false
}

func (m *Manager) selectLocked(uid, realm string) (node, bool, error) {
	if m.closed {
		return node{}, false, &Error{Reason: "pool closed"}
	}
	b := m.data.Bindings[uid]
	// 账号没有显式绑定时取 realm 默认出口（issue #39 P3）：查表顺序
	// 账号绑定 > realm 默认 > 随机池 > 直连。显式 direct 依旧赢过 realm 默认。
	if _, bound := m.data.Bindings[uid]; !bound {
		if rb, ok := m.data.Realms[realmKey(realm)]; ok {
			b = rb
		}
	}
	// 随机绑定下「一条启用中的代理都没有」= 直连：原来只看节点条数，代理全部被手工
	// 停用时仍进抽签、count==0，于是每个请求都 503「no healthy proxy available」
	// （issue #150）。停用即关闭，与「一条代理都没配」同义。
	// 只对非 fixed 生效：显式钉住的代理不可用时静默直连，等于把本机 IP 暴露给上游。
	if b.Mode == "direct" {
		return node{}, false, nil
	}
	if b.Mode == "region" {
		if strings.TrimSpace(b.Region) == "" {
			return node{}, false, &Error{ProxyID: b.ProxyID, Reason: "region is required"}
		}
		var current *node
		for _, n := range m.data.Nodes {
			if n.ID == b.ProxyID {
				copy := n
				current = &copy
				break
			}
		}
		if current != nil && current.Enabled && m.health[current.ID].status != "unhealthy" {
			return *current, true, nil
		}
		d := m.copyLocked()
		counts := bindingCounts(d)
		if current != nil && counts[current.ID] > 0 {
			counts[current.ID]--
		}
		repl, err := m.pickRegionNodeLocked(b.Region, counts, d.Nodes)
		if err != nil {
			return node{}, false, &Error{ProxyID: b.ProxyID, Reason: err.Error()}
		}
		if repl.ID != b.ProxyID {
			if _, ok := d.Bindings[uid]; ok {
				b.ProxyID = repl.ID
				d.Bindings[uid] = b
				if err := m.commitLocked(d); err != nil {
					return node{}, false, &Error{ProxyID: repl.ID, Reason: "save region binding: " + err.Error()}
				}
			}
		}
		return repl, true, nil
	}
	if b.Mode != "fixed" {
		anyEnabled := false
		for _, n := range m.data.Nodes {
			if n.Enabled {
				anyEnabled = true
				break
			}
		}
		if !anyEnabled {
			return node{}, false, nil
		}
	}
	var selected node
	count := 0
	for _, n := range m.data.Nodes {
		if b.Mode == "fixed" && b.ProxyID != n.ID {
			continue
		}
		if n.Enabled && m.health[n.ID].status == "healthy" {
			count++
			if rand.IntN(count) == 0 {
				selected = n
			}
		}
	}
	if count == 0 {
		// 说清是哪种「没有可用」：全禁用 / 全部被判不健康 / 还没探过。此前只有一句
		// no healthy proxy available，运维只能去猜线路是不是坏了（issue #317）。
		var disabled, unhealthy, unknown int
		for _, n := range m.data.Nodes {
			switch {
			case !n.Enabled:
				disabled++
			case m.health[n.ID].status == "healthy":
			case m.health[n.ID].status == "unhealthy":
				unhealthy++
			default:
				unknown++
			}
		}
		return node{}, false, &Error{ProxyID: b.ProxyID, Reason: fmt.Sprintf(
			"no healthy proxy available (%d node(s): %d unhealthy, %d disabled, %d not probed yet)",
			len(m.data.Nodes), unhealthy, disabled, unknown)}
	}
	return selected, true, nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for _, tr := range m.transports {
		tr.CloseIdleConnections()
	}
	for id, t := range m.warps {
		t.close()
		delete(m.warps, id)
	}
}
