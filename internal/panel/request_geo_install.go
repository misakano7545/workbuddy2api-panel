package panel

import (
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

type requestGeoStore struct {
	path    string
	client  *http.Client
	mu      sync.Mutex // 只串行化安装和移除；下载期间日志仍读旧库。
	current atomic.Pointer[requestGeoResolver]
}

func newRequestGeoStore(path string) *requestGeoStore {
	dialer := &net.Dialer{Control: checkGeoAddress}
	g := &requestGeoStore{path: path, client: &http.Client{
		Timeout:       3 * time.Minute,
		Transport:     &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true},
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
	denied := errors.New("下载源必须指向公网地址")
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return denied
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return denied
	}
	for _, block := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "168.63.129.16/32", "192.0.0.0/24",
		"192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32",
		"2002::/16", "3fff::/20",
	} {
		if netip.MustParsePrefix(block).Contains(ip) {
			return denied
		}
	}
	return nil
}

func readRequestGeo(r io.Reader) ([]byte, *requestGeoResolver, error) {
	data, err := io.ReadAll(io.LimitReader(r, requestGeoMax+1))
	if err != nil {
		return nil, nil, fmt.Errorf("读取 IP 库失败：%w", err)
	}
	if len(data) > requestGeoMax {
		return nil, nil, errors.New("IP 库超过 64 MiB")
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
		// url.Error 含完整地址，签名链接不能进入日志或响应。
		writeErr(w, http.StatusBadGateway, "下载失败，请检查公网地址、证书和网络连接")
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > requestGeoMax {
		writeErr(w, http.StatusBadGateway, "需要直接返回 200 的 XDB 文件，最大 64 MiB，不支持跳转")
		return false
	}
	data, resolver, err := readRequestGeo(resp.Body)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "下载内容无效，请检查文件是否为完整的 ip2region IPv4 XDB（最大 64 MiB）")
		return false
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
