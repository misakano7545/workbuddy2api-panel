package panel

import (
	_ "embed"
	"fmt"
	"log"
	"net/netip"
	"strings"
	"sync"

	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

//go:embed geodata/ip2region_v4.xdb
var requestGeoData []byte

// 归属地只用于面板响应，不写回 Event 或 JSONL 归档。
type requestLogEntry struct {
	reqlog.Event
	ClientIPLocation string `json:"client_ip_location,omitempty"`
}

type requestGeoResolver struct {
	mu       sync.Mutex
	searcher *xdb.Searcher
}

var getRequestGeoResolver = sync.OnceValue(func() *requestGeoResolver {
	resolver, err := newRequestGeoResolver(requestGeoData)
	if err != nil {
		log.Printf("初始化请求日志 IP 归属地失败，保留原始 IP 展示: %v", err)
		return nil
	}
	return resolver
})

func newRequestGeoResolver(data []byte) (*requestGeoResolver, error) {
	header, err := xdb.LoadHeaderFromBuff(data)
	if err != nil {
		return nil, fmt.Errorf("read request geo header: %w", err)
	}
	version, err := xdb.VersionFromHeader(header)
	if err != nil {
		return nil, fmt.Errorf("read request geo version: %w", err)
	}
	if version.Id != xdb.IPv4VersionNo || header.IndexPolicy != xdb.VectorIndexPolicy ||
		(header.Version == xdb.Structure30 && header.RuntimePtrBytes != 4) {
		return nil, fmt.Errorf("unsupported request geo database: %s", header)
	}
	searcher, err := xdb.NewWithBuffer(version, data)
	if err != nil {
		return nil, fmt.Errorf("create request geo searcher: %w", err)
	}
	return &requestGeoResolver{searcher: searcher}, nil
}

func (r *requestGeoResolver) resolve(ip string) (string, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() ||
		addr.IsPrivate() || addr.IsLinkLocalUnicast() {
		return "", nil
	}

	// 内存查询仍会修改 Searcher.ioCount，必须串行访问共享实例。
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, err := r.searcher.Search(addr.AsSlice())
	if err != nil {
		return "", fmt.Errorf("lookup request geo: %w", err)
	}
	return formatRequestIPLocation(raw), nil
}

func formatRequestIPLocation(raw string) string {
	parts := strings.Split(raw, "|")
	if len(parts) < 3 || parts[0] == "" || parts[0] == "0" || parts[0] == "Reserved" {
		return ""
	}
	if parts[2] == "" || parts[2] == "0" {
		return parts[0]
	}
	return parts[0] + "·" + parts[2]
}

func enrichRequestLogLocations(rows []reqlog.Event) []requestLogEntry {
	entries := make([]requestLogEntry, len(rows))
	for i, row := range rows {
		entries[i].Event = row
	}
	if len(entries) == 0 {
		return entries
	}
	resolver := getRequestGeoResolver()
	if resolver == nil {
		return entries
	}

	locations := make(map[string]string, len(entries))
	var lookupErr error
	for i := range entries {
		ip := entries[i].ClientIP
		location, ok := locations[ip]
		if !ok {
			var err error
			location, err = resolver.resolve(ip)
			if err != nil {
				lookupErr = err
			}
			locations[ip] = location
		}
		entries[i].ClientIPLocation = location
	}
	if lookupErr != nil {
		log.Printf("本次请求日志响应部分 IP 归属地解析失败，保留原始 IP 展示: %v", lookupErr)
	}
	return entries
}
