package panel

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
)

const (
	requestGeoURL = "https://raw.githubusercontent.com/lionsoul2014/ip2region/master/data/ip2region_v4.xdb"
	requestGeoMax = 64 << 20
)

var (
	errGeoNonPublic = errors.New("下载源必须指向公网地址")
	errGeoTooLarge  = errors.New("IP 库超过 64 MiB")
	errGeoRead      = errors.New("读取 IP 库失败")
)

type requestGeoStore struct {
	path    string
	client  *http.Client
	mu      sync.Mutex // 只串行化安装和移除；下载期间日志仍读旧库。
	current atomic.Pointer[requestGeoResolver]
}

func newRequestGeoStore(path string) *requestGeoStore {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: checkGeoAddress}
	g := &requestGeoStore{path: path, client: &http.Client{
		Timeout: 3 * time.Minute,
		Transport: &http.Transport{
			DialContext:           dialer.DialContext,
			DisableKeepAlives:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if path == "" {
		return g
	}
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		var resolver *requestGeoResolver
		_, resolver, err = readRequestGeo(f)
		if err == nil {
			g.current.Store(resolver)
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("读取离线 IP 库失败，仅显示原始 IP：%v", err)
	}
	return g
}

// 在连接前检查 DNS 最终选中的地址，不二次解析，不经代理转发自定义地址。
func checkGeoAddress(_, address string, _ syscall.RawConn) error {
	dst, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := dst.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return errGeoNonPublic
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return errGeoNonPublic
	}
	for _, block := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "168.63.129.16/32", "192.0.0.0/24",
		"192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32",
		"2002::/16", "3fff::/20",
	} {
		if netip.MustParsePrefix(block).Contains(ip) {
			return errGeoNonPublic
		}
	}
	return nil
}

func readRequestGeo(r io.Reader) ([]byte, *requestGeoResolver, error) {
	data, err := io.ReadAll(io.LimitReader(r, requestGeoMax+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%w：%w", errGeoRead, err)
	}
	if len(data) > requestGeoMax {
		return nil, nil, errGeoTooLarge
	}
	resolver, err := newRequestGeoResolver(data)
	return data, resolver, err
}

func (g *requestGeoStore) status(w http.ResponseWriter, _ *http.Request) {
	resolver := g.current.Load()
	size := 0
	if resolver != nil {
		size = resolver.size
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"installed": resolver != nil, "size_bytes": size})
}

func (g *requestGeoStore) change(w http.ResponseWriter, r *http.Request) {
	if g.path == "" {
		writeErr(w, http.StatusNotImplemented, "未设置离线 IP 库目录")
		return
	}
	if !g.mu.TryLock() {
		writeErr(w, http.StatusConflict, "离线 IP 库正在操作，请稍后重试")
		return
	}
	defer g.mu.Unlock()
	if r.Method == http.MethodDelete {
		if err := os.Remove(g.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("移除离线 IP 库失败：%v", err)
			writeErr(w, http.StatusInternalServerError, "无法移除离线 IP 库，请检查目录权限")
			return
		}
		g.current.Store(nil)
	} else if !g.install(w, r) {
		return
	}
	g.status(w, r)
}

// 原始错误即使解包也可能含签名链接或上游响应头，只输出固定分类和数字。
func rejectGeoDownload(w http.ResponseWriter, resp *http.Response, err error) bool {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var netErr net.Error
	var reason string
	switch {
	case errors.Is(err, errGeoNonPublic):
		reason = errGeoNonPublic.Error()
	case errors.As(err, &dns):
		reason = "下载源 DNS 解析失败，请检查域名"
	case errors.As(err, &cert):
		reason = "下载源 TLS 证书校验失败"
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		reason = "下载超时，请稍后重试或更换下载源"
	case resp == nil:
		reason = "无法连接下载源，请检查网络连接"
	case resp.StatusCode != http.StatusOK:
		reason = fmt.Sprintf("下载源返回 HTTP %d，请使用直接返回 200 的 XDB 链接", resp.StatusCode)
	case resp.ContentLength > requestGeoMax || errors.Is(err, errGeoTooLarge):
		reason = errGeoTooLarge.Error()
	case errors.Is(err, errGeoRead):
		reason = "下载内容读取中断，请重试"
	default:
		reason = "XDB 校验失败，请检查是否为完整的 ip2region IPv4 数据库"
	}
	if resp == nil {
		log.Printf("离线 IP 库下载失败：%s", reason)
	} else {
		log.Printf("离线 IP 库下载失败：%s status=%d content_length=%d", reason, resp.StatusCode, resp.ContentLength)
	}
	writeErr(w, http.StatusBadGateway, reason)
	return false
}

func (g *requestGeoStore) install(w http.ResponseWriter, r *http.Request) bool {
	var in struct {
		URL *string `json:"url"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil || json.Unmarshal(body, &in) != nil || in.URL == nil {
		writeErr(w, http.StatusBadRequest, "请提供下载地址，留空使用官方源")
		return false
	}
	source := strings.TrimSpace(*in.URL)
	if source == "" {
		source = requestGeoURL
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, source, nil)
	if err != nil || req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil || req.URL.Fragment != "" {
		writeErr(w, http.StatusBadRequest, "请输入不含账号密码或片段的 HTTPS 直链")
		return false
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return rejectGeoDownload(w, nil, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > requestGeoMax {
		return rejectGeoDownload(w, resp, nil)
	}
	data, resolver, err := readRequestGeo(resp.Body)
	if err != nil {
		return rejectGeoDownload(w, resp, err)
	}
	if err = os.MkdirAll(filepath.Dir(g.path), 0o700); err == nil {
		err = safefile.Write(g.path, data, 0o600)
	}
	if err != nil {
		log.Printf("保存离线 IP 库失败：%v", err)
		writeErr(w, http.StatusInternalServerError, "保存失败，请检查数据目录权限和可用空间")
		return false
	}
	g.current.Store(resolver)
	return true
}
