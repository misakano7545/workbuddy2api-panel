package proxypool

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setTestExit(t *testing.T, m *Manager, id, cc, country, region string) {
	t.Helper()
	m.mu.Lock()
	m.exit[id] = ExitInfo{
		IP: "203.0.113.1", Country: country, CountryCode: cc, Region: region,
		Kind: "residential", At: time.Now(),
	}
	m.mu.Unlock()
}

func setTestHealth(t *testing.T, m *Manager, id, status string) {
	t.Helper()
	m.mu.Lock()
	h := m.health[id]
	h.status = status
	m.health[id] = h
	m.mu.Unlock()
}

func setTestPoolSettings(t *testing.T, m *Manager, maxBindings, rebindMinutes int) {
	t.Helper()
	m.mu.Lock()
	m.data.Settings.MaxBindingsPerProxy = maxBindings
	m.data.Settings.RebindMinutes = rebindMinutes
	m.mu.Unlock()
}

func TestExitInfoRegionKeyAndLabel(t *testing.T) {
	cases := []struct {
		name  string
		info  ExitInfo
		key   string
		label string
	}{
		{"国家码加省", ExitInfo{Country: "中国", CountryCode: "cn", Region: "广东"}, "CN|广东", "中国 广东"},
		{"缺国家码回退国家名", ExitInfo{Country: "中国", Region: "广东"}, "中国|广东", "中国 广东"},
		{"只有国家", ExitInfo{Country: "日本", CountryCode: "jp"}, "JP", "日本"},
		{"只有国家码", ExitInfo{CountryCode: "de"}, "DE", "DE"},
		{"香港按地区级分组", ExitInfo{Country: "香港", CountryCode: "hk", Region: "Tsuen Wan District"}, "HK", "香港"},
		{"台湾按地区级分组并统一国家名", ExitInfo{Country: "中華民國", CountryCode: "tw", Region: "臺灣省 or 台灣省"}, "TW", "台湾"},
		{"新加坡按地区级分组", ExitInfo{Country: "Singapore", CountryCode: "SG", Region: "Singapore"}, "SG", "新加坡"},
		{"全空", ExitInfo{}, "", "未知地区"},
	}
	for _, c := range cases {
		if got := c.info.RegionKey(); got != c.key {
			t.Errorf("%s: RegionKey=%q want %q", c.name, got, c.key)
		}
		if got := c.info.RegionLabel(); got != c.label {
			t.Errorf("%s: RegionLabel=%q want %q", c.name, got, c.label)
		}
	}
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	got := classifyExit([]byte(`{"status":"success","query":"203.0.113.7","country":"中国","countryCode":"cn","regionName":"广东","city":"深圳","isp":"Example","hosting":false}`), now)
	if got.Region != "广东" || got.City != "深圳" || got.RegionKey() != "CN|广东" {
		t.Fatalf("classifyExit 没有保留省市: %+v", got)
	}
	tw := classifyExit([]byte(`{"status":"success","query":"203.0.113.8","country":"中華民國","countryCode":"tw","regionName":"臺灣省 or 台灣省","city":"臺北市","hosting":false}`), now)
	if tw.Country != "台湾" || tw.RegionKey() != "TW" || tw.RegionLabel() != "台湾" {
		t.Fatalf("classifyExit 台湾应按地区级分组并统一国家名: %+v", tw)
	}
}

// TestBindAutoByRegionLeastBoundAndCap 按地区分组内取绑号最少的节点，到上限后拒绝；
// 手工绑定不参与自动改绑的语义在 rebind 测试里钉住。
func TestBindAutoByRegionLeastBoundAndCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	m := testManager(t, path)
	a := addProxy(t, m, "http://127.0.0.1:10081")
	b := addProxy(t, m, "http://127.0.0.1:10082")
	c := addProxy(t, m, "http://127.0.0.1:10083")
	setTestExit(t, m, a, "CN", "中国", "广东")
	setTestExit(t, m, b, "CN", "中国", "广东")
	setTestExit(t, m, c, "CN", "中国", "浙江")
	for _, id := range []string{a, b, c} {
		setTestHealth(t, m, id, "healthy")
	}
	setTestPoolSettings(t, m, 1, 0)

	id1, err := m.BindAutoByRegion("u1", "CN|广东")
	if err != nil {
		t.Fatalf("first bind: %v", err)
	}
	id2, err := m.BindAutoByRegion("u2", "CN|广东")
	if err != nil {
		t.Fatalf("second bind: %v", err)
	}
	if id1 == id2 || (id1 != a && id1 != b) || (id2 != a && id2 != b) {
		t.Fatalf("应把两个账号分到广东的两条不同代理: %q %q (a=%s b=%s)", id1, id2, a, b)
	}
	// 同一个账号重新按地区分配时，不能把自己当前的绑定算成额外占用（上限=1 也能留在原代理）。
	if again, err := m.BindAutoByRegion("u1", "CN|广东"); err != nil || again != id1 {
		t.Fatalf("重新分配同一账号应留在最少绑号的 %s: got %q err=%v", id1, again, err)
	}
	if _, err := m.BindAutoByRegion("u3", "CN|广东"); err == nil ||
		!strings.Contains(err.Error(), "no available proxy") {
		t.Fatalf("达到每代理上限后应拒绝分配: %v", err)
	}
	if _, err := m.BindAutoByRegion("u3", "CN|江苏"); err == nil ||
		!strings.Contains(err.Error(), "no proxy in region") {
		t.Fatalf("地区不存在应明确报错: %v", err)
	}

	snap := m.Snapshot()
	for _, uid := range []string{"u1", "u2"} {
		b := snap.Bindings[uid]
		if b.Mode != "region" || b.Region != "CN|广东" || !b.Auto {
			t.Fatalf("%s 绑定应为 region + CN|广东 + auto: %+v", uid, b)
		}
	}

	reloaded := testManager(t, path)
	if b := reloaded.Snapshot().Bindings["u1"]; b.Mode != "region" || b.Region != "CN|广东" || !b.Auto {
		t.Fatalf("region 绑定未持久化: %+v", b)
	}
}

// TestPickForLoginRegionSkipsUnhealthyAndRespectsCap 登录按地区选择：跳过不健康，
// 没探测完的节点可兜底，但到上限后不分配。
func TestPickForLoginRegionSkipsUnhealthyAndRespectsCap(t *testing.T) {
	m := testManager(t, filepath.Join(t.TempDir(), "proxy-pool.json"))
	a := addProxy(t, m, "http://127.0.0.1:10091")
	b := addProxy(t, m, "http://127.0.0.1:10092")
	setTestExit(t, m, a, "JP", "日本", "东京")
	setTestExit(t, m, b, "JP", "日本", "东京")
	setTestHealth(t, m, a, "unhealthy")
	setTestHealth(t, m, b, "healthy")

	id, err := m.PickForLoginRegion("JP|东京")
	if err != nil || id != b {
		t.Fatalf("应跳过不健康节点选 %s: got %q err=%v", b, id, err)
	}
	setTestHealth(t, m, a, "pending")
	setTestHealth(t, m, b, "unhealthy")
	id, err = m.PickForLoginRegion("JP|东京")
	if err != nil || id != a {
		t.Fatalf("无健康节点时应从待检测节点兜底选 %s: got %q err=%v", a, id, err)
	}
	setTestPoolSettings(t, m, 1, 0)
	if err := m.Bind("bound", Binding{Mode: "fixed", ProxyID: a}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PickForLoginRegion("JP|东京"); err == nil {
		t.Fatal("唯一可用节点达到绑号上限后应拒绝按地区分配")
	}
}

// TestRebindOnlyAutoBindingsAndDefaultOff 自动改绑：默认关闭；开启后只有连续不可用
// 超过阈值且同地区有空位时才移动 auto 绑定，手动绑定不动。
func TestRebindOnlyAutoBindingsAndDefaultOff(t *testing.T) {
	m := testManager(t, filepath.Join(t.TempDir(), "proxy-pool.json"))
	a := addProxy(t, m, "http://127.0.0.1:10101")
	b := addProxy(t, m, "http://127.0.0.1:10102")
	setTestExit(t, m, a, "CN", "中国", "广东")
	setTestExit(t, m, b, "CN", "中国", "广东")
	setTestHealth(t, m, a, "healthy")
	setTestHealth(t, m, b, "healthy")
	setTestPoolSettings(t, m, 4, 0)

	chosen, other := a, b
	if err := m.BindAutoProxy("auto-uid", chosen); err != nil {
		t.Fatal(err)
	}
	if err := m.Bind("manual-uid", Binding{Mode: "fixed", ProxyID: chosen}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	m.mu.Lock()
	h := m.health[chosen]
	h.status = "unhealthy"
	h.downSince = now.Add(-31 * time.Minute)
	m.health[chosen] = h
	m.mu.Unlock()

	// RebindMinutes=0（默认关）：即使已判不健康也不改绑。
	m.mu.Lock()
	m.rebindLocked(now)
	m.mu.Unlock()
	if got := m.Snapshot().Bindings["auto-uid"].ProxyID; got != chosen {
		t.Fatalf("改绑默认关闭时不应移动: got %s want %s", got, chosen)
	}

	setTestPoolSettings(t, m, 4, 30)
	// 还没超过阈值：不动。
	m.mu.Lock()
	h = m.health[chosen]
	h.downSince = now.Add(-10 * time.Minute)
	m.health[chosen] = h
	m.rebindLocked(now)
	m.mu.Unlock()
	if got := m.Snapshot().Bindings["auto-uid"].ProxyID; got != chosen {
		t.Fatalf("未超过连续不可用阈值不应改绑: got %s want %s", got, chosen)
	}
	// 超过阈值：auto 绑定改到同地区空闲节点，手动绑定保持不动。
	m.mu.Lock()
	h = m.health[chosen]
	h.downSince = now.Add(-31 * time.Minute)
	m.health[chosen] = h
	m.rebindLocked(now)
	m.mu.Unlock()
	snap := m.Snapshot()
	if got := snap.Bindings["auto-uid"]; got.ProxyID != other || !got.Auto {
		t.Fatalf("auto 绑定应改到同地区 %s: %+v", other, got)
	}
	if got := snap.Bindings["manual-uid"]; got.ProxyID != chosen {
		t.Fatalf("手动绑定不应被改绑: %+v", got)
	}
}

// TestRegionBindingFailoverWithinRegion 固定地区绑定在节点判不健康后立即在同地区
// 换节点；同地区没有可用节点时保持原绑定，绝不跨地区。
func TestRegionBindingFailoverWithinRegion(t *testing.T) {
	m := testManager(t, filepath.Join(t.TempDir(), "proxy-pool.json"))
	a := addProxy(t, m, "http://127.0.0.1:10201")
	b := addProxy(t, m, "http://127.0.0.1:10202")
	c := addProxy(t, m, "http://127.0.0.1:10203")
	setTestExit(t, m, a, "CN", "中国", "广东")
	setTestExit(t, m, b, "CN", "中国", "广东")
	setTestExit(t, m, c, "US", "美国", "犹他州")
	for _, id := range []string{a, b, c} {
		setTestHealth(t, m, id, "healthy")
	}
	setTestPoolSettings(t, m, 0, 0)

	chosen, err := m.BindAutoByRegion("u1", "CN|广东")
	if err != nil {
		t.Fatal(err)
	}
	other := a
	if chosen == a {
		other = b
	}
	setTestHealth(t, m, chosen, "unhealthy")
	m.mu.Lock()
	m.rebindLocked(time.Now())
	m.mu.Unlock()
	got := m.Snapshot().Bindings["u1"]
	if got.Mode != "region" || got.Region != "CN|广东" || got.ProxyID != other {
		t.Fatalf("应移到同地区 %s，且保留 region 约束: %+v", other, got)
	}

	// 同地区另一条也判不健康后，只剩 US 节点，不能跨地区。
	setTestHealth(t, m, other, "unhealthy")
	m.mu.Lock()
	m.rebindLocked(time.Now())
	m.mu.Unlock()
	got = m.Snapshot().Bindings["u1"]
	if got.ProxyID != other || got.Region != "CN|广东" {
		t.Fatalf("同地区无可用节点时不能跨地区，got %+v", got)
	}
}

// TestRegionBindingFailoverOnSelect 请求路径上发现当前节点不健康时也要能立即
// 切到同地区节点，并落盘当前节点，避免旧节点恢复后反复抖动。
func TestRegionBindingFailoverOnSelect(t *testing.T) {
	m := testManager(t, filepath.Join(t.TempDir(), "proxy-pool.json"))
	a := addProxy(t, m, "http://127.0.0.1:10301")
	b := addProxy(t, m, "http://127.0.0.1:10302")
	c := addProxy(t, m, "http://127.0.0.1:10303")
	setTestExit(t, m, a, "CN", "中国", "广东")
	setTestExit(t, m, b, "CN", "中国", "广东")
	setTestExit(t, m, c, "US", "美国", "犹他州")
	for _, id := range []string{a, b, c} {
		setTestHealth(t, m, id, "healthy")
	}
	setTestPoolSettings(t, m, 0, 0)
	chosen, err := m.BindAutoByRegion("u1", "CN|广东")
	if err != nil {
		t.Fatal(err)
	}
	other := a
	if chosen == a {
		other = b
	}
	setTestHealth(t, m, chosen, "unhealthy")

	m.mu.Lock()
	n, proxied, err := m.selectLocked("u1", "")
	m.mu.Unlock()
	if err != nil || !proxied || n.ID != other {
		t.Fatalf("selectLocked 应在同地区切到 %s: n=%+v proxied=%v err=%v", other, n, proxied, err)
	}
	got := m.Snapshot().Bindings["u1"]
	if got.Mode != "region" || got.Region != "CN|广东" || got.ProxyID != other {
		t.Fatalf("selectLocked 切换后应更新当前节点: %+v", got)
	}
}

// TestRegionBindingFailoverRespectsCap 多条绑定同时从故障节点迁出时，目标节点
// 的占用要实时累加，不能全挤到同一条上突破 max_bindings_per_proxy。
func TestRegionBindingFailoverRespectsCap(t *testing.T) {
	m := testManager(t, filepath.Join(t.TempDir(), "proxy-pool.json"))
	a := addProxy(t, m, "http://127.0.0.1:10401")
	b := addProxy(t, m, "http://127.0.0.1:10402")
	c := addProxy(t, m, "http://127.0.0.1:10403")
	for _, id := range []string{a, b, c} {
		setTestExit(t, m, id, "CN", "中国", "广东")
		setTestHealth(t, m, id, "healthy")
	}
	setTestPoolSettings(t, m, 1, 0)
	m.mu.Lock()
	m.data.Bindings["u1"] = Binding{Mode: "region", Region: "CN|广东", ProxyID: a, Auto: true}
	m.data.Bindings["u2"] = Binding{Mode: "region", Region: "CN|广东", ProxyID: a, Auto: true}
	m.mu.Unlock()
	setTestHealth(t, m, a, "unhealthy")

	m.mu.Lock()
	m.rebindLocked(time.Now())
	m.mu.Unlock()
	snap := m.Snapshot()
	u1, u2 := snap.Bindings["u1"], snap.Bindings["u2"]
	if u1.ProxyID == a || u2.ProxyID == a || u1.ProxyID == u2.ProxyID {
		t.Fatalf("两条绑定应分到 b/c 两条节点，不能挤在同一条: u1=%+v u2=%+v", u1, u2)
	}
	if u1.ProxyID != b && u1.ProxyID != c || u2.ProxyID != b && u2.ProxyID != c {
		t.Fatalf("目标节点必须是同地区 b/c: u1=%+v u2=%+v", u1, u2)
	}
}

// TestBindAutoRegionProxy 登录时选了固定地区，落盘后必须保留 region 约束，
// 而不是退化成只钉当前节点的 fixed 绑定。
func TestBindAutoRegionProxy(t *testing.T) {
	m := testManager(t, filepath.Join(t.TempDir(), "proxy-pool.json"))
	a := addProxy(t, m, "http://127.0.0.1:10501")
	setTestExit(t, m, a, "CN", "中国", "广东")
	setTestHealth(t, m, a, "healthy")
	if err := m.BindAutoRegionProxy("u1", "CN|广东", a); err != nil {
		t.Fatal(err)
	}
	got := m.Snapshot().Bindings["u1"]
	if got.Mode != "region" || got.Region != "CN|广东" || got.ProxyID != a || !got.Auto {
		t.Fatalf("登录固定地区绑定不正确: %+v", got)
	}
}
