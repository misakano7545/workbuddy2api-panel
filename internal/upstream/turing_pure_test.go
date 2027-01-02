package upstream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func TestXXTEARoundTrip(t *testing.T) {
	key := append([]byte(nil), turingV3KeyPrefix...)
	key = append(key, 1, 2, 3, 4, 5, 6, 7, 8)
	for _, n := range []int{1, 3, 4, 7, 8, 100, 1001} {
		plain := make([]byte, n)
		for i := range plain {
			plain[i] = byte(i*7 + 3)
		}
		enc := xxteaEncrypt(plain, key)
		dec, ok := xxteaDecrypt(enc, key)
		if !ok || string(dec) != string(plain) {
			t.Fatalf("len=%d roundtrip mismatch ok=%v", n, ok)
		}
	}
}

func TestMakeTuringGUID(t *testing.T) {
	g := makeTuringGUID(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC).UnixMilli(), func(n int64) int64 { return 12345 })
	if len(g) != 32 {
		t.Fatalf("guid length = %d (%q)", len(g), g)
	}
	for i := 0; i < len(g); i++ {
		if g[i] < '0' || g[i] > '9' {
			t.Fatalf("guid 非纯数字: %q", g)
		}
	}
	// 重算 Luhn：末位是校验位
	body := g[:len(g)-1]
	sb := make([]int, len(body))
	for i := 0; i < len(body); i++ {
		sb[i] = int(body[len(body)-1-i] - '0')
	}
	for i := 1; i < len(sb); i += 2 {
		sb[i] *= 2
	}
	s := 0
	for _, v := range sb {
		s += (v % 10) + v/10
	}
	if want := (10 - s%10) % 10; g[len(g)-1]-'0' != byte(want) {
		t.Fatalf("Luhn 校验位 = %c want %d", g[len(g)-1], want)
	}
}

func TestJceLosslessTemplateRoundTrip(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString(turingGTemplateB64)
	if err != nil {
		t.Fatalf("模板 base64 解码失败: %v", err)
	}
	seq, _, err := lParseSeq(raw, 0, 0)
	if err != nil {
		t.Fatalf("模板 JCE 解析失败: %v", err)
	}
	if len(seq) == 0 {
		t.Fatal("模板顶层字段为空")
	}
	// 无损回写再解析：字段总数与 tag 序列不变
	again, _, err := lParseSeq(lEncodeSeq(seq), 0, 0)
	if err != nil || len(again) != len(seq) {
		t.Fatalf("无损回写后字段数变化: %d → %d (%v)", len(seq), len(again), err)
	}
	patchTopMapStringValues(seq, 2, map[string]string{"48": "0011223344556677"})
	kv, err := templateKV(base64.StdEncoding.EncodeToString(lEncodeSeq(seq)))
	if err != nil {
		t.Fatal(err)
	}
	if kv["48"] != "0011223344556677" {
		t.Fatalf("tag2[48] 改写失败: %q", kv["48"])
	}
	if kv["107"] == "" {
		t.Fatal("tag2[107]（包名+证书 MD5）被破坏")
	}
}

func TestV3TokenBuildAndSelfVerify(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	mb := buildMBytes("2509FPN0BC", "Xiaomi", turingChannelDefault, officialWBPackage, nowMs, "TOKENB-TEST")
	profile := map[string]string{"1": "popsicle", "2": "2509FPN0BC", "10": "Mozilla/5.0 (Linux; Android 16)", "48": "a/b"}
	tok, err := buildV3Token(mb, nowMs, "fkey-test", profile)
	if err != nil {
		t.Fatalf("buildV3Token: %v", err)
	}
	if !strings.HasPrefix(tok, "v3:") || !strings.Contains(tok, "#0#") {
		t.Fatalf("令牌格式不对: %q", tok[:min(len(tok), 40)])
	}
	if !ValidDeviceToken(tok) {
		t.Fatal("生成的令牌不能通过可见 ASCII 校验")
	}
	v, err := verifyTokenSelf(tok, "fkey-test", "TOKENB-TEST")
	if err != nil {
		t.Fatalf("自校验失败: %v", err)
	}
	if v.MMap["2"] != "2509FPN0BC" || v.Profile["48"] != "a/b" {
		t.Fatalf("反解内容不符: %+v %+v", v.MMap, v.Profile)
	}
	if _, err := verifyTokenSelf(tok, "fkey-test", "OTHER"); err == nil {
		t.Fatal("tokenB 不匹配时应报错")
	}
}

func TestPersonaDeterministicAndBuildG(t *testing.T) {
	p1, err := createPersonaForUID("uid-alpha", "salt-x", "", time.Now().UnixMilli(), turingGTemplateB64)
	if err != nil {
		t.Fatalf("createPersonaForUID: %v", err)
	}
	p2, err := createPersonaForUID("uid-alpha", "salt-x", p1.GUID, time.Now().UnixMilli(), turingGTemplateB64)
	if err != nil {
		t.Fatal(err)
	}
	if p1.AndroidID != p2.AndroidID || p1.CacheID45 != p2.CacheID45 || p1.TemplateRawBase64 == "" || p1.GUID == "" {
		t.Fatalf("同 uid+salt 派生不确定: %+v vs %+v", p1, p2)
	}
	if len(p1.AndroidID) != 16 || !isHexString(p1.AndroidID) {
		t.Fatalf("androidId 形态不对: %q", p1.AndroidID)
	}
	g, err := buildGForPersona(p1, time.Now().UnixMilli(), turingChannelDefault)
	if err != nil {
		t.Fatalf("buildGForPersona: %v", err)
	}
	env, err := extractEnvMapFromG(g)
	if err != nil {
		t.Fatal(err)
	}
	if env[48] != p1.AndroidID {
		t.Fatalf("g 的 androidId 未注入: %q", env[48])
	}
	if env[107] == "" {
		t.Fatal("g 的 tag2[107] 丢失")
	}
	if strings.Trim(env[28], "0") != "" {
		t.Fatalf("未领 K28 时应保留模板占位（全 0）: %q", env[28])
	}
	p1.DeviceID101 = "ab12cd34ef567890ab12cd34ef567890ab12cd34ef567890ab12cd34ef567890ab12cd34ef567890ab12cd34ef567890"
	g2, err := buildGForPersona(p1, time.Now().UnixMilli(), turingChannelDefault)
	if err != nil {
		t.Fatal(err)
	}
	env2, _ := extractEnvMapFromG(g2)
	if env2[28] != p1.DeviceID101 {
		t.Fatalf("K28 未注入 tag2[28]: %q", env2[28])
	}
	profile := buildProfileForPersona(p1, time.Now().UnixMilli(), officialWBPackage, turingChannelDefault)
	if profile["2"] != p1.Model || profile["6"] != p1.AndroidID || profile["15"] != officialWBPackage {
		t.Fatalf("profile 画像不自洽: %+v", profile)
	}
	if _, err := json.Marshal(profile); err != nil {
		t.Fatal(err)
	}
}

// fakeTuringResponse 构造图灵响应：flags=3（明文、不压缩），外层 struct 0 + 字节字段 2。
func fakeTuringResponse(items map[int32][]byte) []byte {
	// 内层 body：字段 2 = struct 列表
	list := &jceWriter{}
	list.head(9, 2) // list
	list.wInt(int32(len(items)), 0)
	for sub, inner := range items {
		it := &jceWriter{}
		it.wStructBegin(0)
		it.wInt(sub, 0)
		it.wInt(0, 3)
		it.wInt(0, 4)
		it.wBytes(inner, 5)
		it.wStructEnd()
		list.b = append(list.b, it.b...)
	}
	outer := &jceWriter{}
	outer.wStructBegin(0)
	outer.wInt(3, 0) // flags: bit0 不压缩 + bit1 不 XXTEA
	outer.wInt(0, 1) // status
	outer.wStructEnd()
	outer.wBytes(list.b, 2)
	return outer.b
}

func fakeInner(ret int, id string, ttl int, tokenB, fKey string, expires int) []byte {
	w := &jceWriter{}
	w.wInt(int32(ret), 0)
	if tokenB != "" {
		w.wStr(tokenB, 1)
		w.wInt(int32(expires), 3)
		w.wStr(fKey, 5)
	} else {
		w.wStr(id, 1)
		w.wInt(int32(ttl), 6)
	}
	return w.b
}

func TestTuringSessionParseResponse(t *testing.T) {
	inner := []byte("inner-payload")
	buf := fakeTuringResponse(map[int32][]byte{18123: inner})
	s, err := newTuringSession("", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, re, err := s.parseResponse(buf, 18123)
	if err != nil || re || string(got) != string(inner) {
		t.Fatalf("parseResponse: got=%q re=%v err=%v", got, re, err)
	}
	s2, _ := newTuringSession("", nil)
	if _, re, err := s2.parseResponse(fakeTuringResponse(map[int32][]byte{18117: inner}), 18123); err == nil && !re {
		t.Fatal("缺少匹配子命令时应报错")
	}
}

func TestPersonaBrokerRoundAndResolve(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id101 := strings.Repeat("ab", 44)
		resp := fakeTuringResponse(map[int32][]byte{
			18117: fakeInner(0, id101, 14400, "", "", 0),
			18123: fakeInner(0, "", 0, "TOKENB-FAKE", "FKEY-FAKE", 600),
		})
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(resp)
	}))
	defer srv.Close()

	dir := t.TempDir()
	stateFile := filepath.Join(dir, "persona-broker-state.json")
	outDir := filepath.Join(dir, "persona-device-tokens")
	c := &Client{}
	c.ConfigureDeviceTokenPersona(true, stateFile, outDir, func() []string { return []string{"uidA"} })
	b := c.dtPers.broker
	if b == nil {
		t.Fatal("broker 未装配")
	}
	b.serverURL = srv.URL
	b.httpGap = 0
	b.http = srv.Client()

	// 未纳管账号不受影响
	if tok := c.resolveDeviceToken(&auth.Auth{UID: "uidOther"}); tok != "" {
		t.Fatalf("未纳管账号不应有 persona 令牌: %q", tok)
	}

	c.deviceTokenPersonaTick(context.Background(), time.Now())
	tok := c.resolveDeviceToken(&auth.Auth{UID: "uidA"})
	if !strings.HasPrefix(tok, "v3:") {
		t.Fatalf("纳管账号没拿到专属令牌: %q", tok)
	}
	v, err := verifyTokenSelf(tok, "FKEY-FAKE", "TOKENB-FAKE")
	if err != nil {
		t.Fatalf("按号令牌自校验失败: %v", err)
	}
	if v.MMap["2"] == "" {
		t.Fatal("令牌 m 结构缺 model")
	}
	// 落盘：状态文件 0600 且含 K28；按号文件存在
	info, err := os.Stat(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("状态文件权限 = %o", info.Mode().Perm())
	}
	stRaw, _ := os.ReadFile(stateFile)
	if !strings.Contains(string(stRaw), strings.Repeat("ab", 44)) {
		t.Fatal("状态文件未持久化 K28")
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "uidA.txt")); err != nil || !strings.HasPrefix(string(b), "v3:") {
		t.Fatalf("按号令牌文件缺失或格式不对: %v", err)
	}
	// 严格隔离：删掉按号文件但账号已 ready → 不回落，返回空
	if err := os.Remove(filepath.Join(outDir, "uidA.txt")); err != nil {
		t.Fatal(err)
	}
	invalidateDeviceTokenFileCache()
	if tok := c.resolveDeviceToken(&auth.Auth{UID: "uidA", DeviceToken: "static-cred"}); tok != "" {
		t.Fatalf("严格隔离账号缺失专属令牌时应返回空，实际 %q", tok)
	}
	// 状态脱敏
	ps := c.deviceTokenPersonaStatus()
	if ps == nil || !ps.Enabled || ps.ReadyAccount != 1 || strings.Contains(mustJSONString(ps), strings.Repeat("ab", 44)) {
		t.Fatalf("persona 状态不对: %+v", ps)
	}
	// 第二轮命中 tokenB 会话缓存：不再换 tokenB（仅本地重签）
	c.dtPers.mu.Lock()
	c.dtPers.next = time.Time{}
	c.dtPers.mu.Unlock()
	c.deviceTokenPersonaTick(context.Background(), time.Now())
	if tok := c.resolveDeviceToken(&auth.Auth{UID: "uidA"}); !strings.HasPrefix(tok, "v3:") {
		t.Fatalf("第二轮未重签按号令牌: %q", tok)
	}
	// 关闭后解析链回到原有来源
	c.ConfigureDeviceTokenPersona(false, "", "", nil)
	if tok := c.resolveDeviceToken(&auth.Auth{UID: "uidA", DeviceToken: "static-cred"}); tok != "static-cred" {
		t.Fatalf("关闭后应回落账号凭证，实际 %q", tok)
	}
}

func mustJSONString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestTuringPersonaLive 真连 tdid.m.qq.com 申领一轮（默认跳过；需 WB2A_TEST_TURING_LIVE=1）。
func TestTuringPersonaLive(t *testing.T) {
	if os.Getenv("WB2A_TEST_TURING_LIVE") != "1" {
		t.Skip("设 WB2A_TEST_TURING_LIVE=1 才真连图灵盾")
	}
	dir := t.TempDir()
	b := newTuringPersonaBroker(filepath.Join(dir, "state.json"), filepath.Join(dir, "tokens"))
	b.httpGap = 0
	results, err := b.ensureTokens(context.Background(), []string{"live-smoke-uid"})
	if err != nil {
		t.Fatalf("live 一轮失败: %v", err)
	}
	res := results[0]
	if !res.OK {
		t.Fatalf("live 申领失败: %s", res.Err)
	}
	t.Logf("live 申领成功：action=%s token_len=%d k28=%s…", res.Action, res.TokenLen, res.K28Prefix)
	info, stErr := os.Stat(filepath.Join(b.outDir, "live-smoke-uid.txt"))
	if stErr != nil || info.Size() < 100 {
		t.Fatalf("live 令牌文件异常: %v", stErr)
	}
	raw, rErr := os.ReadFile(filepath.Join(b.outDir, "live-smoke-uid.txt"))
	if rErr != nil || !strings.HasPrefix(string(raw), "v3:") {
		t.Fatalf("live 令牌文件不是 v3: %v", rErr)
	}
	b.mu.Lock()
	hasSess := b.sessions["live-smoke-uid"] != nil
	b.mu.Unlock()
	if !hasSess {
		t.Fatal("live 会话未缓存")
	}
}
