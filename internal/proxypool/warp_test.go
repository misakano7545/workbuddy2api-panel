package proxypool

import (
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWarpParseURL(t *testing.T) {
	key := strings.Repeat("ab", 32)
	u, err := parseURL("warp://172.16.0.2:" + key + "@162.159.192.6:2408")
	if err != nil || u.Scheme != "warp" || u.Host != "162.159.192.6:2408" {
		t.Fatalf("valid warp URL: %v %v", u, err)
	}
	u, err = parseURL("warp://172.16.0.2:" + key + "@162.159.192.6")
	if err != nil || u.Host != "162.159.192.6:2408" {
		t.Fatalf("warp default port: %v %v", u, err)
	}
	for _, raw := range []string{
		"warp://162.159.192.6:2408",                                // 无用户名/私钥
		"warp://172.16.0.2@162.159.192.6:2408",                     // 缺私钥
		"warp://172.16.0.2:" + key[:62] + "@162.159.192.6:2408",    // 私钥长度不对
		"warp://172.16.0.2:TOPSECRET@162.159.192.6:2408",           // 非 hex
		"warp://10.0.0.1:" + key + "@engage.cloudflareclient:2408", // 主机名不是 IP
		"warp://2001:db8::1:" + key + "@162.159.192.6:2408",        // 用户名不是 IPv4
		"warp://172.16.0.2:" + key + "@162.159.192.6:2408/x",       // 路径
	} {
		_, err := parseURL(raw)
		if err == nil || strings.Contains(err.Error(), "TOPSECRET") {
			t.Fatalf("%q: %v", raw, err)
		}
	}
}

func fakeWarpAPI(t *testing.T, status int, seenKey *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/reg" || r.Method != http.MethodPost {
			t.Errorf("warp register request: %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("CF-Client-Version"); got != warpClientVersion {
			t.Errorf("CF-Client-Version = %q", got)
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if seenKey != nil {
			*seenKey = body["key"]
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"config":{"interface":{"addresses":{"v4":"172.16.0.2"}},` +
			`"peers":[{"endpoint":{"v4":"162.159.192.6:0"}}]}}`))
	}))
	old := warpAPIBase
	warpAPIBase = srv.URL
	t.Cleanup(func() {
		warpAPIBase = old
		srv.Close()
	})
	return srv
}

func TestWarpRegisterAndAdd(t *testing.T) {
	var gotKey string
	fakeWarpAPI(t, http.StatusOK, &gotKey)
	reg, err := registerWarp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if reg.AddressV4 != "172.16.0.2" || reg.Endpoint != "162.159.192.6:2408" || len(reg.PrivateKey) != 64 {
		t.Fatalf("registration = %+v", reg)
	}
	rawKey, err := hex.DecodeString(reg.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := ecdh.X25519().NewPrivateKey(rawKey)
	if err != nil {
		t.Fatal(err)
	}
	if want := base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()); gotKey != want {
		t.Fatalf("registered public key does not match returned private key")
	}

	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	m := testManager(t, path)
	id, err := m.AddWarp(context.Background())
	if err != nil || id == "" {
		t.Fatalf("AddWarp: %q %v", id, err)
	}
	snap := m.Snapshot()
	if len(snap.Proxies) != 1 || snap.Proxies[0].Protocol != "warp" || !snap.Proxies[0].PasswordSet {
		t.Fatalf("snapshot = %+v", snap)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var diskPool struct {
		Proxies []struct {
			URL string `json:"url"`
		} `json:"proxies"`
	}
	if err := json.Unmarshal(stored, &diskPool); err != nil || len(diskPool.Proxies) != 1 {
		t.Fatalf("stored pool = %s (%v)", stored, err)
	}
	u, err := parseURL(diskPool.Proxies[0].URL)
	if err != nil {
		t.Fatalf("stored warp URL: %v", err)
	}
	key, _ := u.User.Password()
	if strings.Contains(snap.Proxies[0].URL, key) {
		t.Fatalf("snapshot leaked warp private key: %s", snap.Proxies[0].URL)
	}
	if rawKey, err := hex.DecodeString(key); err != nil {
		t.Fatalf("stored warp key is not hex: %v", err)
	} else if priv, err := ecdh.X25519().NewPrivateKey(rawKey); err != nil {
		t.Fatal(err)
	} else if want := base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()); gotKey != want {
		t.Fatal("stored private key does not match the registered public key")
	}
	reloaded := testManager(t, path)
	if s := reloaded.Snapshot(); len(s.Proxies) != 1 || s.Proxies[0].Protocol != "warp" {
		t.Fatalf("reload = %+v", s)
	}
}

func TestWarpRegisterHTTPError(t *testing.T) {
	fakeWarpAPI(t, http.StatusForbidden, nil)
	if _, err := registerWarp(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("register error = %v", err)
	}
}

func TestWarpTransportSharesTunnelPerNode(t *testing.T) {
	key := strings.Repeat("11", 32)
	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	seed := `{"proxies":[{"id":"warp1","name":"WARP","url":"warp://172.16.0.2:` + key + `@127.0.0.1:2409","enabled":true}],` +
		`"health":{"url":"http://health.invalid/","interval_seconds":60,"timeout_seconds":30,"failure_threshold":3,"success_threshold":2}}`
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	m := testManager(t, path)
	id := "warp1"

	m.mu.Lock()
	n := m.data.Nodes[0]
	tr, err := m.transportLocked(n, "")
	if err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	if tr.DialContext == nil || tr.DialTLSContext == nil || m.warps[id] == nil {
		m.mu.Unlock()
		t.Fatal("warp transport not wired to tunnel")
	}
	trAgain, err := m.transportLocked(n, "")
	trOther, err2 := m.transportLocked(n, "acct-key")
	tunnels := len(m.warps)
	m.mu.Unlock()
	if err != nil || err2 != nil || trAgain != tr || trOther == tr {
		t.Fatalf("transport cache: %v %v", err, err2)
	}
	if tunnels != 1 {
		t.Fatalf("one private key must own exactly one device, got %d", tunnels)
	}
	if err := m.Delete(id); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.warps) != 0 || len(m.transports) != 0 {
		t.Fatalf("delete left warp state: %d warps, %d transports", len(m.warps), len(m.transports))
	}
}
