package proxypool

import (
	"bytes"
	"context"
	"crypto/ecdh"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// WARP 节点：进程内 wireguard-go + netstack 做隧道，不起 mihomo/Xray 子进程。
// 注册流程照 3x-ui 的 WarpService（Cloudflare v0a4005 匿名设备注册），拿到接口地址与
// endpoint 后拼成 warp:// URL 当普通节点存进代理池；探测、绑定、地区分组沿用既有逻辑。
// 节点 URL 形态：warp://<分配到的 IPv4>:<WireGuard 私钥 hex>@<endpoint IP>:2408
// （私钥放 password 位，Snapshot 会自动打码成 password_set）。
const (
	warpServerPublicKey = "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo="
	warpClientVersion   = "a-6.30-3596"
	warpEndpointPort    = "2408"
)

// warpAPIBase 是 Cloudflare 注册地址；做成变量是为了测试能指向 httptest。
var warpAPIBase = "https://api.cloudflareclient.com/v0a4005"

// warpTunnel 每节点一份：同一私钥不能同时建两个 WireGuard 会话，握手会互相踢掉。
type warpTunnel struct {
	dev  *device.Device
	tnet *netstack.Net
}

func (t *warpTunnel) close() {
	if t != nil && t.dev != nil {
		t.dev.Close()
	}
}

// validateWarpUser 校验 warp URL 的固定字段语义（parseURL 与建隧道同用一把尺子）。
func validateWarpUser(u *url.URL) error {
	if u.User == nil {
		return errors.New("warp URL requires the assigned IPv4 address as username and the WireGuard private key as password")
	}
	if ip, err := netip.ParseAddr(u.User.Username()); err != nil || !ip.Is4() {
		return errors.New("warp URL requires the assigned IPv4 address as username and the WireGuard private key as password")
	}
	key, ok := u.User.Password()
	if !ok {
		return errors.New("warp URL requires the assigned IPv4 address as username and the WireGuard private key as password")
	}
	if b, err := hex.DecodeString(key); err != nil || len(b) != 32 {
		return errors.New("warp private key must be 32 bytes hex")
	}
	if _, err := netip.ParseAddr(u.Hostname()); err != nil {
		return errors.New("warp endpoint must be an IP address")
	}
	return nil
}

type warpRegistration struct {
	PrivateKey string // hex，32 字节
	AddressV4  string // 注册分配的接口地址（通常 172.16.0.2）
	Endpoint   string // <IP>:2408
}

// registerWarp 注册一个匿名 WARP 设备。不取 license、不管理设备：换出口靠删节点重加。
func registerWarp(ctx context.Context) (warpRegistration, error) {
	var reg warpRegistration
	priv, err := ecdh.X25519().GenerateKey(cryptorand.Reader)
	if err != nil {
		return reg, err
	}
	hostname, _ := os.Hostname()
	body, _ := json.Marshal(map[string]any{
		"key":   base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()),
		"tos":   time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"type":  "PC",
		"model": "workbuddy2api-panel",
		"name":  hostname,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, warpAPIBase+"/reg", bytes.NewReader(body))
	if err != nil {
		return reg, err
	}
	req.Header.Set("CF-Client-Version", warpClientVersion)
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{Timeout: 20 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return reg, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return reg, err
	}
	if resp.StatusCode != http.StatusOK {
		return reg, fmt.Errorf("warp register returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		Config struct {
			Interface struct {
				Addresses struct {
					V4 string `json:"v4"`
				} `json:"addresses"`
			} `json:"interface"`
			Peers []struct {
				Endpoint struct {
					V4 string `json:"v4"`
				} `json:"endpoint"`
			} `json:"peers"`
		} `json:"config"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return reg, errors.New("parse warp register response failed")
	}
	v4 := out.Config.Interface.Addresses.V4
	if ip, err := netip.ParseAddr(v4); err != nil || !ip.Is4() {
		return reg, errors.New("warp register returned no IPv4 address")
	}
	if len(out.Config.Peers) == 0 {
		return reg, errors.New("warp register returned no peer")
	}
	ep, err := warpEndpointAddr(ctx, out.Config.Peers[0].Endpoint.V4)
	if err != nil {
		return reg, err
	}
	return warpRegistration{PrivateKey: hex.EncodeToString(priv.Bytes()), AddressV4: v4, Endpoint: ep}, nil
}

// warpEndpointAddr 归一化注册返回的 endpoint：端口忽略（常是 :0），固定 2408；主机名则解析成 IP
// （WireGuard UAPI 只吃 IP:port）。
func warpEndpointAddr(ctx context.Context, raw string) (string, error) {
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if ip, err := netip.ParseAddr(host); err == nil {
		return net.JoinHostPort(ip.String(), warpEndpointPort), nil
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil || len(ips) == 0 {
		return "", errors.New("warp register returned invalid endpoint")
	}
	return net.JoinHostPort(ips[0].String(), warpEndpointPort), nil
}

// AddWarp 注册一个 WARP 设备并加进代理池，返回节点 ID；只负责加节点，探测交给 Run 循环。
func (m *Manager) AddWarp(ctx context.Context) (string, error) {
	reg, err := registerWarp(ctx)
	if err != nil {
		return "", err
	}
	u, err := parseURL((&url.URL{Scheme: "warp", User: url.UserPassword(reg.AddressV4, reg.PrivateKey), Host: reg.Endpoint}).String())
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.copyLocked()
	var b [16]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	d.Nodes = append(d.Nodes, node{ID: id, Name: "WARP " + u.Hostname(), URL: u.String(), Enabled: true})
	if err := m.commitLocked(d); err != nil {
		return "", err
	}
	m.generation[id] = 1
	m.requested[id] = true
	m.signal()
	return id, nil
}

// warpNetLocked 返回节点对应的 netstack（惰性建，每节点一份，reset/Close 时关）。
func (m *Manager) warpNetLocked(n node, u *url.URL) (*netstack.Net, error) {
	if t := m.warps[n.ID]; t != nil {
		return t.tnet, nil
	}
	if err := validateWarpUser(u); err != nil {
		return nil, err
	}
	v4, _ := netip.ParseAddr(u.User.Username())
	key, _ := u.User.Password()
	serverPub, err := base64.StdEncoding.DecodeString(warpServerPublicKey)
	if err != nil || len(serverPub) != 32 {
		return nil, errors.New("invalid WARP server public key")
	}
	tunDev, tnet, err := netstack.CreateNetTUN([]netip.Addr{v4}, []netip.Addr{netip.AddrFrom4([4]byte{1, 1, 1, 1})}, 1280)
	if err != nil {
		return nil, fmt.Errorf("create warp netstack: %w", err)
	}
	dev := device.NewDevice(tunDev, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, "warp: "))
	// 只下发 IPv4 allowed_ip：出站统一 tcp4（见 transportLocked 的 warp 分支），不需要 v6 路由。
	uapi := fmt.Sprintf("private_key=%s\npublic_key=%x\nendpoint=%s\nallowed_ip=0.0.0.0/0\npersistent_keepalive_interval=25\n",
		key, serverPub, u.Host)
	if err := dev.IpcSet(uapi); err != nil {
		dev.Close()
		return nil, fmt.Errorf("configure warp peer: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("start warp device: %w", err)
	}
	m.warps[n.ID] = &warpTunnel{dev: dev, tnet: tnet}
	return tnet, nil
}
