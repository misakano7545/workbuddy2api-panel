package panel

import (
	"encoding/binary"
	"fmt"
	"log"
	"net/netip"
	"strings"
	"sync"

	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

// 归属地只用于面板响应，不写回 Event 或 JSONL 归档。
type requestLogEntry struct {
	reqlog.Event
	ClientIPLocation string `json:"client_ip_location,omitempty"`
}

type requestGeoResolver struct {
	mu       sync.Mutex
	searcher *xdb.Searcher
	size     int
}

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
	if err := checkRequestGeoIndex(data, header, searcher); err != nil {
		return nil, err
	}
	return &requestGeoResolver{searcher: searcher, size: len(data)}, nil
}

// 自定义源的文件头合法不代表索引可用。安装和重启都先检查指针，再用库内地址试查。
func checkRequestGeoIndex(data []byte, h *xdb.Header, s *xdb.Searcher) error {
	first, last := int(h.StartIndexPtr), int(h.EndIndexPtr)
	step := xdb.IPv4.SegmentIndexSize
	if first < xdb.XdbBufferMinBytes || last < first || last > len(data)-step || (last-first)%step != 0 {
		return fmt.Errorf("invalid XDB segment range")
	}
	le := binary.LittleEndian
	sample := 0
	for i := xdb.HeaderInfoLength; i < xdb.XdbBufferMinBytes; i += xdb.VectorIndexSize {
		a, b := int(le.Uint32(data[i:])), int(le.Uint32(data[i+4:]))
		if a == 0 && b == 0 {
			continue
		}
		// 官方库最后一个向量的右边界可指向末条记录之后。
		if a < first || a > last || b < a || b > last+step || (a-first)%step != 0 || (b-a)%step != 0 {
			return fmt.Errorf("invalid XDB vector at %d", i)
		}
		if sample == 0 {
			sample = a
		}
	}
	for i := first; i <= last; i += step {
		n, offset := int(le.Uint16(data[i+8:])), int(le.Uint32(data[i+10:]))
		if le.Uint32(data[i:]) > le.Uint32(data[i+4:]) || n == 0 || offset < xdb.XdbBufferMinBytes || offset > first-n {
			return fmt.Errorf("invalid XDB segment at %d", i)
		}
	}
	if sample == 0 {
		return fmt.Errorf("empty XDB vector index")
	}
	ip := binary.BigEndian.AppendUint32(nil, le.Uint32(data[sample:]))
	raw, err := s.Search(ip)
	if err != nil || strings.Count(raw, "|") < 2 {
		return fmt.Errorf("XDB lookup failed")
	}
	return nil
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

func enrichRequestLogLocations(rows []reqlog.Event, resolver *requestGeoResolver) []requestLogEntry {
	entries := make([]requestLogEntry, len(rows))
	for i, row := range rows {
		entries[i].Event = row
	}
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
