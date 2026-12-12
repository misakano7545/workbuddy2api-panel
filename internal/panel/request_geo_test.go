package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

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

	p := New(Config{Version: "test", APIKey: "k", Pool: pool.New(""), RequestLog: rec})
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
	after, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("reading locations must not rewrite the archive")
	}
}

func TestRequestGeoResolver(t *testing.T) {
	resolver, err := newRequestGeoResolver(requestGeoData)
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
	for i := range 16 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			resolver := getRequestGeoResolver()
			if resolver == nil {
				t.Fatal("resolver unavailable")
			}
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
	for _, data := range [][]byte{nil, make([]byte, 256), requestGeoData[:256]} {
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
