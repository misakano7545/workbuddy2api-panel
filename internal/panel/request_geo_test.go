package panel

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

// 只构造测试用到的 /16 网段，测试和构建都不依赖真实数据包。
func geoFixture() []byte {
	buf := make([]byte, xdb.XdbBufferMinBytes)
	le := binary.LittleEndian
	le.PutUint16(buf, xdb.Structure30)
	le.PutUint16(buf[2:], uint16(xdb.VectorIndexPolicy))
	le.PutUint16(buf[16:], xdb.IPv4VersionNo)
	le.PutUint16(buf[18:], 4)
	regions := []struct {
		prefix uint16
		name   string
	}{
		{8<<8 | 8, "United States|0|0|0|US"},
		{100<<8 | 64, "Reserved|Reserved|Reserved|0|0"},
		{114<<8 | 247, "中国|北京|北京市|联通|CN"},
		{222<<8 | 35, "中国|北京|北京市|联通|CN"},
	}
	for _, r := range regions {
		buf = append(buf, r.name...)
	}
	le.PutUint32(buf[8:], uint32(len(buf)))
	offset := uint32(xdb.XdbBufferMinBytes)
	for _, r := range regions {
		ptr := uint32(len(buf))
		le.PutUint32(buf[12:], ptr)
		idx := xdb.HeaderInfoLength + int(r.prefix)*xdb.VectorIndexSize
		le.PutUint32(buf[idx:], ptr)
		le.PutUint32(buf[idx+4:], ptr)
		start := uint32(r.prefix) << 16
		buf = le.AppendUint32(buf, start)
		buf = le.AppendUint32(buf, start|0xffff)
		buf = le.AppendUint16(buf, uint16(len(r.name)))
		buf = le.AppendUint32(buf, offset)
		offset += uint32(len(r.name))
	}
	return buf
}

func geoCall(t *testing.T, p *Panel, method, source string, want int) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"url": source})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/panel/api/request_geo", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != want {
		t.Fatalf("%s: got %d want %d: %s", method, rr.Code, want, rr.Body)
	}
	return rr.Body.String()
}

func TestRequestLogsIPLocation(t *testing.T) {
	dir := t.TempDir()
	rec := reqlog.New(reqlog.Config{Enabled: true, Dir: dir, MaxBytes: 1 << 20, RetentionDays: 7})
	base := time.Now().UTC().Truncate(time.Hour)
	ips := []string{"114.247.88.29", "192.168.1.1", "2001:4860:4860::8888", "", "114.247.88.29"}
	fixtures := make([]reqlog.Event, len(ips))
	for i, ip := range ips {
		fixtures[i] = reqlog.Event{
			Time: base.Add(time.Duration(i) * time.Second), RequestID: fmt.Sprintf("geo-%d", i),
			Path: "/v1/chat/completions", Model: "geo-test", ClientIP: ip,
			Status: http.StatusOK, OK: true, Outcome: reqlog.OutcomeSuccess,
			Context: json.RawMessage(`{"messages":[]}`),
		}
		rec.Record(fixtures[i])
	}
	rec.Close()
	files, err := filepath.Glob(filepath.Join(dir, "requests-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("archive files = %v, err = %v", files, err)
	}
	before, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(before, []byte(`"client_ip_location"`)) {
		t.Fatal("location must not be persisted")
	}

	cfg := Config{APIKey: "k", Pool: pool.New(""), RequestLog: rec, RequestGeoFile: filepath.Join(dir, "geo", "ip.xdb")}
	p := New(cfg)
	checkLog := func(want bool) {
		t.Helper()
		req := httptest.NewRequest("GET", "/panel/api/request_logs", nil)
		req.Header.Set("Authorization", "Bearer k")
		rr := httptest.NewRecorder()
		p.ServeHTTP(rr, req)
		body := rr.Body.String()
		if rr.Code != 200 || !strings.Contains(body, "114.247.88.29") || strings.Contains(body, `"client_ip_location"`) != want {
			t.Fatalf("location=%v: %s", want, body)
		}
	}
	checkLog(false)
	const mirror = "https://mirror.example/v4.xdb?sig=private"
	data := geoFixture()
	var urls []string
	p.geo.client.Transport = fakeRoundTripper(func(req *http.Request) (*http.Response, error) {
		urls = append(urls, req.URL.String())
		if req.Method != "GET" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Fatal("下载请求不应复用面板凭据")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	if !strings.Contains(geoCall(t, p, "GET", "", 200), `"installed":false`) || len(urls) != 0 {
		t.Fatal("初始状态不应自动下载")
	}
	geoCall(t, p, "POST", "", 200)
	checkLog(true)
	geoCall(t, p, "POST", mirror, 200)
	if !reflect.DeepEqual(urls, []string{requestGeoURL, mirror}) {
		t.Fatalf("下载地址不符：%v", urls)
	}
	data = []byte("invalid")
	geoCall(t, p, "POST", mirror, 502)
	checkLog(true)
	p = New(cfg)
	checkLog(true)
	for _, tt := range []struct {
		query string
		limit int
		rows  []int
	}{
		{"", 200, []int{4, 3, 2, 1, 0}},
		{"?limit=1", 1, []int{4}},
		{"?client_ip=114.247&limit=2", 2, []int{4, 0}},
		{"?client_ip=missing", 200, []int{}},
		{"?limit=9999", 1000, []int{4, 3, 2, 1, 0}},
	} {
		t.Run(tt.query, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/panel/api/request_logs"+tt.query, nil)
			req.Header.Set("Authorization", "Bearer k")
			rr := httptest.NewRecorder()
			p.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rr.Code, rr.Body)
			}
			var payload struct {
				Entries []json.RawMessage `json:"entries"`
				Limit   int               `json:"limit"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Entries == nil || len(payload.Entries) != len(tt.rows) || payload.Limit != tt.limit {
				t.Fatalf("unexpected response: %s", rr.Body)
			}
			for i, index := range tt.rows {
				var row struct {
					reqlog.Event
					ClientIPLocation string `json:"client_ip_location"`
				}
				if err := json.Unmarshal(payload.Entries[i], &row); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(row.Event, fixtures[index]) {
					t.Errorf("original event changed: got %+v, want %+v", row.Event, fixtures[index])
				}
				want := ""
				if index == 0 || index == 4 {
					want = "中国·北京市"
				}
				hasLocation := bytes.Contains(payload.Entries[i], []byte(`"client_ip_location"`))
				if row.ClientIPLocation != want || hasLocation != (want != "") {
					t.Errorf("unexpected location: %s", payload.Entries[i])
				}
			}
		})
	}
	geoCall(t, p, "DELETE", "", 200)
	checkLog(false)
	p = New(cfg)
	checkLog(false)
	after, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("reading locations must not rewrite the archive")
	}
}

func TestRequestGeoResolver(t *testing.T) {
	resolver, err := newRequestGeoResolver(geoFixture())
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		ip   string
		want string
	}{
		{"114.247.88.29", "中国·北京市"},
		{"222.35.11.141", "中国·北京市"},
		{"8.8.8.8", "United States"},
		{"100.64.0.1", ""},
		{"100.127.255.254", ""},
		{"198.18.0.1", ""},
		{"", ""},
		{"invalid", ""},
		{"127.0.0.1", ""},
		{"10.0.0.1", ""},
		{"172.16.0.1", ""},
		{"192.168.1.1", ""},
		{"169.254.1.1", ""},
		{"0.0.0.0", ""},
		{"224.0.0.1", ""},
		{"255.255.255.255", ""},
		{"::1", ""},
		{"2001:4860:4860::8888", ""},
		{"::ffff:114.247.88.29", ""},
	} {
		t.Run(tt.ip, func(t *testing.T) {
			got, err := resolver.resolve(tt.ip)
			if err != nil || got != tt.want {
				t.Fatalf("resolve(%q) = %q, %v; want %q", tt.ip, got, err, tt.want)
			}
		})
	}
}

func TestRequestGeoResolverConcurrent(t *testing.T) {
	resolver, err := newRequestGeoResolver(geoFixture())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 16 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			for range 50 {
				got, err := resolver.resolve("114.247.88.29")
				if err != nil || got != "中国·北京市" {
					t.Fatalf("concurrent lookup = %q, %v", got, err)
				}
			}
		})
	}
}

func TestRequestGeoResolverRejectsInvalidData(t *testing.T) {
	bad := geoFixture()
	binary.LittleEndian.PutUint32(bad[xdb.HeaderInfoLength:], 1)
	for _, data := range [][]byte{nil, make([]byte, 256), geoFixture()[:256], bad, geoFixture()[:xdb.XdbBufferMinBytes+1]} {
		if _, err := newRequestGeoResolver(data); err == nil {
			t.Fatalf("accepted invalid database of %d bytes", len(data))
		}
	}
}

func TestFormatRequestIPLocation(t *testing.T) {
	for _, tt := range []struct {
		raw  string
		want string
	}{
		{"中国|北京|北京市|联通|CN", "中国·北京市"},
		{"中国|北京|0|联通|CN", "中国"},
		{"中国|北京||联通|CN", "中国"},
		{"0|北京|北京市|联通|CN", ""},
		{"|北京|北京市|联通|CN", ""},
		{"Reserved|Reserved|Reserved|0|0", ""},
		{"", ""},
		{"invalid", ""},
	} {
		if got := formatRequestIPLocation(tt.raw); got != tt.want {
			t.Errorf("format(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestRequestGeoDownloadTimeouts(t *testing.T) {
	client := newRequestGeoStore("").client
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatal("下载必须使用带地址校验的拨号器")
	}
	if tr.TLSHandshakeTimeout != 10*time.Second || tr.ResponseHeaderTimeout != 30*time.Second || client.Timeout != 3*time.Minute {
		t.Fatalf("下载超时不符：TLS=%v 响应头=%v 总计=%v", tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout, client.Timeout)
	}
}

func TestRequestGeoDownloadDiagnostics(t *testing.T) {
	p := New(Config{APIKey: "k", RequestGeoFile: filepath.Join(t.TempDir(), "ip.xdb")})
	const source = "https://mirror.example/db?sig=secret-signature"
	private := checkGeoAddress("tcp", "127.0.0.1:443", nil)
	failure := errors.New("secret-detail")
	response := func(code int, n int64, body io.Reader) *http.Response {
		return &http.Response{StatusCode: code, ContentLength: n, Body: io.NopCloser(body)}
	}
	for _, tc := range []struct {
		want string
		err  error
		resp *http.Response
	}{
		{"公网地址", &net.OpError{Op: "dial", Err: private}, nil},
		{"DNS", &net.DNSError{Err: "secret-detail", Name: "mirror.example"}, nil},
		{"证书", &tls.CertificateVerificationError{Err: failure}, nil},
		{"超时", context.DeadlineExceeded, nil},
		{"网络连接", failure, nil},
		{"HTTP 403", nil, response(403, -1, strings.NewReader("secret-body"))},
		{"超过 64 MiB", nil, response(200, requestGeoMax+1, http.NoBody)},
		{"读取中断", nil, response(200, -1, iotest.ErrReader(failure))},
		{"超时", nil, response(200, -1, iotest.ErrReader(context.DeadlineExceeded))},
		{"XDB 校验失败", nil, response(200, -1, strings.NewReader("secret-body"))},
	} {
		t.Run(tc.want, func(t *testing.T) {
			p.geo.client.Transport = fakeRoundTripper(func(*http.Request) (*http.Response, error) {
				return tc.resp, tc.err
			})
			var logs bytes.Buffer
			body := func() string {
				defer log.SetOutput(log.Writer())
				log.SetOutput(&logs)
				return geoCall(t, p, "POST", source, 502)
			}()
			for _, got := range []string{body, logs.String()} {
				if !strings.Contains(got, tc.want) || strings.Contains(got, "secret-") || strings.Contains(got, "mirror.example") {
					t.Errorf("期望脱敏分类 %q，得到 %q", tc.want, got)
				}
			}
			if tc.resp != nil && !strings.Contains(logs.String(), fmt.Sprintf("status=%d content_length=%d", tc.resp.StatusCode, tc.resp.ContentLength)) {
				t.Errorf("缺少下载响应状态或长度：%s", logs.String())
			}
		})
	}
}

func TestRequestGeoDownloadGuard(t *testing.T) {
	p := New(Config{APIKey: "k", RequestGeoFile: filepath.Join(t.TempDir(), "ip.xdb")})
	for _, method := range []string{"GET", "POST", "DELETE"} {
		rr := httptest.NewRecorder()
		p.ServeHTTP(rr, httptest.NewRequest(method, "/panel/api/request_geo", nil))
		if rr.Code != 401 {
			t.Fatalf("%s: got %d", method, rr.Code)
		}
	}
	for _, addr := range []string{"127.0.0.1:443", "10.1.2.3:443", "[::1]:443", "[::ffff:192.168.1.1]:443", "169.254.169.254:443", "100.64.0.1:443"} {
		if checkGeoAddress("tcp", addr, nil) == nil {
			t.Fatalf("放行了非公网地址：%s", addr)
		}
	}
	if err := checkGeoAddress("tcp", "8.8.8.8:443", nil); err != nil {
		t.Fatal(err)
	}
	calls := 0
	p.geo.client.Transport = fakeRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		resp := &http.Response{StatusCode: 200, Body: http.NoBody, ContentLength: requestGeoMax + 1}
		if calls == 1 {
			resp.StatusCode = 302
			resp.Header = http.Header{"Location": {"https://other.example/ip.xdb"}}
		}
		return resp, nil
	})
	geoCall(t, p, "POST", "http://mirror.example/db", 400)
	geoCall(t, p, "POST", "https://user:pass@mirror.example/db", 400)
	geoCall(t, p, "POST", "", 502)
	geoCall(t, p, "POST", "", 502)
	if calls != 2 || p.geo.current.Load() != nil {
		t.Fatalf("下载次数=%d，非法数据不得启用", calls)
	}
}

func TestRequestGeoUpdateDuringRead(t *testing.T) {
	cfg := Config{APIKey: "k", RequestGeoFile: filepath.Join(t.TempDir(), "ip.xdb")}
	if err := os.WriteFile(cfg.RequestGeoFile, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(cfg)
	if p.geo.current.Load() != nil {
		t.Fatal("损坏的本地库不应启用")
	}
	data := geoFixture()
	p.geo.client.Transport = fakeRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	geoCall(t, p, "POST", "", 200)
	old := p.geo.current.Load()
	start, release := make(chan struct{}), make(chan struct{})
	p.geo.client.Transport = fakeRoundTripper(func(*http.Request) (*http.Response, error) {
		close(start)
		<-release
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	req := httptest.NewRequest("POST", "/panel/api/request_geo", strings.NewReader(`{"url":""}`))
	req.Header.Set("Authorization", "Bearer k")
	rr, done := httptest.NewRecorder(), make(chan struct{})
	go func() { defer close(done); p.ServeHTTP(rr, req) }()
	select {
	case <-start:
	case <-done:
		t.Fatalf("未发起更新：%s", rr.Body)
	}
	geoCall(t, p, "DELETE", "", 409)
	during := p.geo.current.Load()
	close(release)
	<-done
	if rr.Code != 200 || during != old || p.geo.current.Load() == old {
		t.Fatal("下载完成前应保留旧库，完成后切换")
	}
}

func TestRequestGeoUI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const js = fs.readFileSync('app.js', 'utf8');
const els = {}, calls = [];
const $ = id => els[id] || (els[id] = { value: '' });
const api = async (path, opts) => {
  assert.equal(path, 'request_geo');
  calls.push(opts);
  return { installed: opts.method === 'POST', size_bytes: 123 };
};
const ctx = { $, api, toast(){}, confirm: () => true, fmtBytes: String };
vm.runInNewContext(js.slice(js.indexOf('let geoBusy'), js.indexOf('/* ── 配置 ')), ctx);
(async () => {
  await ctx.manageRequestGeo();
  assert.equal(calls[0].method, 'GET');
  assert($('btnGeoRemove').hidden);
  $('geoSource').value = ' https://mirror.example/v4.xdb ';
  await $('btnGeoInstall').onclick();
  assert.equal(JSON.parse(calls[1].body).url, 'https://mirror.example/v4.xdb');
  assert.equal($('geoSource').value, '');
  assert(!$('btnGeoRemove').hidden);
  await $('btnGeoRemove').onclick();
  assert.equal(calls[2].method, 'DELETE');
  assert($('btnGeoRemove').hidden);
})().catch(e => { console.error(e); process.exit(1); });`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("离线 IP 库交互：%v\n%s", err, out)
	}
}
