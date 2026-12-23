// intel.go 出口归属情报（借鉴 ardeyouxipianyi/workbuddy2api-hub 的 wb_ipintel.py）。
//
// 代理池原来只记「走哪个代理」，不记「这个出口是什么网络」。排查 11140 / 封禁类问题时
// 这两件事要分开：是某个号的行为触发，还是同一个机房的多个出口一起被降权——后者只能
// 从出口画像看出来（多个不同账号、不同出口、同一个 ASN/机房）。
//
// 一个请求就够：ip-api 的 hosting 标志即「住宅 / 机房」之分。它是**启发式**（宣布这段
// 地址的网络被标为机房），不是注册事实，所以 ISP/ASN 一并存下来给运维自己判。查询失败
// 记 unknown（空值），绝不猜——一个查不到归属的代理照样能跑流量。
//
// 两条约束：
//   - **经被描述的那个代理去查**：查询的意义就是「这个代理的出口是谁」，直连查到的永远是
//     网关自己的 IP（每个节点都显示同一个地址），还把网关的真实 IP 报给了第三方；
//   - 由 features.proxy_exit_lookup 控制（热生效，缺省开启）：每个节点每 6 小时一次
//     第三方请求，不想让代理节点访问 ip-api 时显式写 false。
//
// 注意 ip-api 免费档只有明文 HTTP：请求经代理发出，代理运营方能看到、也能改这份回包。
// 画像是启发式的观测数据，不参与健康判定或冷却；只有用户显式选择「按地区自动分配」
// 时才把国家/省级地区当作分池条件，查不到归属的节点归「未知地区」不参与分配。
// 港澳台新按国家/地区级分组：ip-api 对这些地方的 regionName 会给出区/县/英文名，
// 按省级拆会把同一个地区拆成多个组。
package proxypool

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// intelURL ip-api 一次查询同时给出退出 IP 与其归属（fields 只取要用的，省流量）。
// var 而非 const：包内测试指向本地 httptest 服务，不碰外网。
var intelURL = "http://ip-api.com/json/?lang=zh-CN" +
	"&fields=status,message,query,country,countryCode,regionName,city,isp,org,as,hosting"

// intelTTL 出口画像的缓存时长：出口 IP 不会天天换，但换机房/换节点是常事；太短会把
// 每次健康探测都变成两次请求，太长则换出口后一直显示旧画像。
const intelTTL = 6 * time.Hour

// ExitInfo 一个出口的画像。每个字段都可能为空，空 = 不知道，不等于「没问题」。
type ExitInfo struct {
	IP          string `json:"ip,omitempty"`
	Country     string `json:"country,omitempty"`
	CountryCode string `json:"country_code,omitempty"`
	// Region / City 省级地区与城市（ip-api 的 regionName / city），界面按「国家 + 地区」自动分组。
	Region string `json:"region,omitempty"`
	City   string `json:"city,omitempty"`
	// Kind 地址类型：residential / datacenter；空 = 上游没给 hosting 标志。
	Kind string    `json:"ip_type,omitempty"`
	ISP  string    `json:"isp,omitempty"`
	ASN  string    `json:"asn,omitempty"`
	At   time.Time `json:"at,omitempty"`
}

// regionCountryLabel 这些地区面积小、ip-api 的省级字段实际是区/县或英文名，按国家级
// 分组更稳定；同时把国家名统一成面板常用的写法。
func regionCountryLabel(cc string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(cc)) {
	case "HK":
		return "香港", true
	case "MO":
		return "澳门", true
	case "TW":
		return "台湾", true
	case "SG":
		return "新加坡", true
	default:
		return "", false
	}
}

// RegionKey 出口所属地区的分组键：国家码 + 省级地区。缺国家码时退回国家名，
// 两者都没有时退回空串（前端归为「未知地区」，不参与按地区自动分配）。
func (e ExitInfo) RegionKey() string {
	cc := strings.ToUpper(strings.TrimSpace(e.CountryCode))
	country := strings.TrimSpace(e.Country)
	region := strings.TrimSpace(e.Region)
	if _, ok := regionCountryLabel(cc); ok {
		return cc
	}
	switch {
	case cc != "" && region != "":
		return cc + "|" + region
	case cc != "":
		return cc
	case country != "" && region != "":
		return country + "|" + region
	case country != "":
		return country
	default:
		return ""
	}
}

// RegionLabel 地区显示名：「中国 广东」或「中国」；未知时为「未知地区」。
func (e ExitInfo) RegionLabel() string {
	cc := strings.ToUpper(strings.TrimSpace(e.CountryCode))
	country := strings.TrimSpace(e.Country)
	region := strings.TrimSpace(e.Region)
	if label, ok := regionCountryLabel(cc); ok {
		country = label
		region = ""
	}
	parts := make([]string, 0, 2)
	for _, s := range []string{country, region} {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		if cc != "" {
			return cc
		}
		return "未知地区"
	}
	return strings.Join(parts, " ")
}

// fresh 报告这份画像是否还在缓存期内。
func (e ExitInfo) fresh(now time.Time) bool {
	return !e.At.IsZero() && now.Sub(e.At) < intelTTL
}

// classifyExit 把一次 ip-api 回包转成出口画像。
//
// 任何不可用的形态（status 不是 success、hosting 既不是 true 也不是 false）都回空值，
// 不按「大概率是住宅」之类猜。
func classifyExit(raw []byte, now time.Time) ExitInfo {
	var p struct {
		Status      string `json:"status"`
		Query       string `json:"query"`
		Country     string `json:"country"`
		CountryCode string `json:"countryCode"`
		RegionName  string `json:"regionName"`
		City        string `json:"city"`
		ISP         string `json:"isp"`
		Org         string `json:"org"`
		AS          string `json:"as"`
		Hosting     *bool  `json:"hosting"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Status != "success" {
		return ExitInfo{}
	}
	kind := ""
	if p.Hosting != nil {
		if *p.Hosting {
			kind = "datacenter"
		} else {
			kind = "residential"
		}
	}
	isp := strings.TrimSpace(p.ISP)
	if isp == "" {
		isp = strings.TrimSpace(p.Org)
	}
	country := strings.TrimSpace(p.Country)
	cc := strings.ToUpper(strings.TrimSpace(p.CountryCode))
	if label, ok := regionCountryLabel(cc); ok {
		country = label
	}
	return ExitInfo{
		IP:          strings.TrimSpace(p.Query),
		Country:     country,
		CountryCode: cc,
		Region:      strings.TrimSpace(p.RegionName),
		City:        strings.TrimSpace(p.City),
		Kind:        kind,
		ISP:         isp,
		ASN:         strings.TrimSpace(p.AS),
		At:          now,
	}
}

// fetchExitInfo 经被描述的那个节点自己的 transport 查一次出口画像。
//
// 查询失败也写 At（空字段 + 时间戳）：否则每次健康探测都会重查一次，网络不通的部署
// 上就是每个号每个周期一次 DNS 超时。代价是一次抖动会让画像空 6 小时——画像空只影响
// 观测，不影响选号。
func fetchExitInfo(ctx context.Context, tr http.RoundTripper) ExitInfo {
	now := time.Now()
	c, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(c, http.MethodGet, intelURL, nil)
	if err != nil {
		return ExitInfo{At: now}
	}
	client := &http.Client{Transport: tr}
	resp, err := client.Do(req)
	if err != nil {
		return ExitInfo{At: now}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ExitInfo{At: now}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if err != nil {
		return ExitInfo{At: now}
	}
	info := classifyExit(body, now)
	if info.At.IsZero() {
		info.At = now // 回包说 status != success：同样是「查过了，不知道」
	}
	return info
}

// SetExitLookup 打开/关闭「健康探测时顺手查出口画像」（features.proxy_exit_lookup，热生效）。
//
// 服务器配置缺省开启；单元测试里的代理节点不会因此打到外网（测试不打开该开关）。
func (m *Manager) SetExitLookup(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exitLookupOn = on
}

// exitDueLocked 该节点是否该查画像：开关打开且画像过期。调用方持 m.mu。
func (m *Manager) exitDueLocked(id string, now time.Time) bool {
	return m.exitLookupOn && !m.exit[id].fresh(now)
}

// setExitLocked 写入新画像（调用方持 m.mu）；出口 IP 变化时打一行日志——换出口是
// 排查时的关键时间点（同一号昨天正常、今天被封，往往就是出口换了）。
func (m *Manager) setExitLocked(id string, info ExitInfo) {
	if info.At.IsZero() {
		return // 查不到：保留旧画像，不把「不知道」写成空
	}
	prev := m.exit[id]
	m.exit[id] = info
	if prev.IP != info.IP {
		kind := map[string]string{"residential": "住宅", "datacenter": "机房"}[info.Kind]
		parts := []string{info.IP}
		if info.Country != "" {
			parts = append(parts, info.Country)
		}
		if kind != "" {
			parts = append(parts, kind)
		}
		if info.ISP != "" {
			parts = append(parts, info.ISP)
		}
		log.Printf("[proxypool] 出口变更 proxy=%s %s（同机房的多个出口一起异常时先看这里）",
			id, strings.Join(parts, " · "))
	}
}
