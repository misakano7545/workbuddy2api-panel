package cachestat

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

func baseSettings() Settings {
	return Settings{
		SmartTTL:               true,
		GlobalTTL:              30 * time.Minute,
		AutoInterval:           6 * time.Hour,
		SampleWindow:           72 * time.Hour,
		MinSamples:             20,
		ChangeThresholdPercent: 20,
	}
}

func newTestTuner(t *testing.T, settings *Settings, path string, now *time.Time) *Tuner {
	t.Helper()
	return New(Config{
		Path: path,
		Settings: func() Settings {
			return *settings
		},
		Now: func() time.Time { return *now },
	})
}

func ev(at time.Time, hit, miss int64, conv string) reqlog.Event {
	return reqlog.Event{
		Time:            at,
		Model:           "m1",
		ModelEff:        "m1",
		Realm:           "cn",
		Account:         "甲(uid00001)",
		ConversationKey: conv,
		PromptTokens:    hit + miss,
		CacheHitTokens:  hit,
		CacheMissTokens: miss,
		TTFBMs:          1000,
		DurationMs:      2000,
		OK:              true,
		Outcome:         reqlog.OutcomeSuccess,
	}
}

func TestObserveValidAndInvalid(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)

	t0 := now
	tn.Observe(ev(t0, 0, 20000, "c1")) // 首轮只建立基线
	tn.Observe(ev(t0.Add(10*time.Minute), 18000, 2000, "c1"))
	tn.Observe(ev(t0.Add(20*time.Minute), 0, 20000, "c1"))

	tn.mu.Lock()
	ms := tn.models["cn:m1"]
	if ms == nil {
		tn.mu.Unlock()
		t.Fatal("未建立 cn:m1 的统计")
	}
	valid := append([]sample(nil), ms.Valid...)
	invalid := append([]sample(nil), ms.Invalid...)
	tn.mu.Unlock()

	if len(valid) != 1 || len(invalid) != 1 {
		t.Fatalf("valid=%d invalid=%d, want 1/1", len(valid), len(invalid))
	}
	// 间隔 = 10m − 上一轮 TTFB(1s) = 9m59s。
	if got := valid[0].gap(); got != 10*time.Minute-time.Second {
		t.Errorf("valid gap = %s, want 9m59s", got)
	}
	if got := invalid[0].gap(); got != 10*time.Minute-time.Second {
		t.Errorf("invalid gap = %s, want 9m59s", got)
	}
}

func TestObserveFiltersNonSuccessAndNonContinuation(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)
	t0 := now

	bad := ev(t0, 0, 20000, "c1")
	bad.OK = false
	tn.Observe(bad)

	tn.Observe(ev(t0, 0, 20000, "c1"))
	// 上下文被裁剪（prompt 变小）：只重置基线，不产出样本。
	tn.Observe(ev(t0.Add(5*time.Minute), 100, 100, "c1"))
	// 超过 7 天（maxSampleGap）的间隔无信息量。
	tn.Observe(ev(t0.Add(8*24*time.Hour), 0, 20000, "c1"))

	tn.mu.Lock()
	defer tn.mu.Unlock()
	if ms := tn.models["cn:m1"]; ms != nil && (len(ms.Valid) > 0 || len(ms.Invalid) > 0) {
		t.Fatalf("不应产出样本: valid=%d invalid=%d", len(ms.Valid), len(ms.Invalid))
	}
}

func TestObserveIsolatesConversations(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)
	t0 := now

	tn.Observe(ev(t0, 0, 20000, "c1"))
	tn.Observe(ev(t0.Add(2*time.Minute), 0, 20000, "c2"))
	tn.Observe(ev(t0.Add(10*time.Minute), 18000, 2000, "c1"))

	tn.mu.Lock()
	ms := tn.models["cn:m1"]
	if ms == nil || len(ms.Valid) != 1 {
		tn.mu.Unlock()
		t.Fatalf("want 1 valid sample, got %+v", ms)
	}
	gap := ms.Valid[0].gap()
	tn.mu.Unlock()
	if gap != 10*time.Minute-time.Second {
		t.Errorf("gap = %s, want 9m59s（按会话独立计时）", gap)
	}
}

// 多日缓存（如 DeepSeek 官方「数小时到数天」）的有效样本不能被 24h 上限截断。
func TestObserveAcceptsMultiDayGap(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)
	t0 := now

	tn.Observe(ev(t0, 0, 20000, "c1"))
	tn.Observe(ev(t0.Add(50*time.Hour), 18000, 2000, "c1"))

	tn.mu.Lock()
	ms := tn.models["cn:m1"]
	if ms == nil || len(ms.Valid) != 1 {
		tn.mu.Unlock()
		t.Fatalf("50h 的命中应记为有效样本, got %+v", ms)
	}
	gap := ms.Valid[0].gap()
	tn.mu.Unlock()
	if gap != 50*time.Hour-time.Second {
		t.Errorf("gap = %s, want 49h59m59s", gap)
	}
}

// <1k token 的短 prompt 上游基本不缓存（命中恒为 0），不能计入失效样本。
func TestObserveIgnoresSmallPrompts(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)
	t0 := now

	tn.Observe(ev(t0, 0, 172, "c1"))
	tn.Observe(ev(t0.Add(2*time.Hour), 0, 172, "c1"))
	tn.Observe(ev(t0.Add(4*time.Hour), 0, 177, "c1"))

	tn.mu.Lock()
	defer tn.mu.Unlock()
	if ms := tn.models["cn:m1"]; ms != nil && (len(ms.Valid) > 0 || len(ms.Invalid) > 0) {
		t.Fatalf("短 prompt 不应产出样本: valid=%d invalid=%d", len(ms.Valid), len(ms.Invalid))
	}
}

// 会话换号后那个号的前缀已经落后，必然 miss：不是缓存过期，不计入失效样本。
func TestObserveIgnoresAccountSwitchMiss(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)
	t0 := now

	a := ev(t0, 0, 20000, "c1")
	b := ev(t0.Add(2*time.Hour), 0, 20000, "c1")
	b.Account = "乙(uid00002)"
	tn.Observe(a)
	tn.Observe(b)

	tn.mu.Lock()
	ms := tn.models["cn:m1"]
	if ms == nil || len(ms.Invalid) != 0 {
		tn.mu.Unlock()
		t.Fatalf("换号 miss 不应计入失效样本: %+v", ms)
	}
	tn.mu.Unlock()

	// 换号后的命中仍然算数（命中就是缓存确实活着）。
	hit := ev(t0.Add(4*time.Hour), 18000, 2000, "c1")
	hit.Account = "乙(uid00002)"
	tn.Observe(hit)
	tn.mu.Lock()
	defer tn.mu.Unlock()
	if len(ms.Valid) != 1 {
		t.Fatalf("换号后的命中应记为有效样本, got %d", len(ms.Valid))
	}
}

func TestSuggest(t *testing.T) {
	cases := []struct {
		name     string
		L, U     time.Duration
		hasUpper bool
		want     time.Duration
		ok       bool
	}{
		{"无上界 +20% 上取整", 10 * time.Minute, 0, false, 15 * time.Minute, true},
		{"上界更紧时取上界 90%", 10 * time.Minute, 12 * time.Minute, true, 10 * time.Minute, true},
		{"上界封顶低于 L 也以上界为准", 10 * time.Minute, 11 * time.Minute, true, 5 * time.Minute, true},
		{"下界 5m", 3 * time.Minute, 0, false, 5 * time.Minute, true},
		{"多日缓存不被 24h 截断", 30 * time.Hour, 0, false, 36 * time.Hour, true},
		{"超过 7 天上限封顶", 6 * 24 * time.Hour, 0, false, 7 * 24 * time.Hour, true},
		{"区间矛盾", 10 * time.Minute, 8 * time.Minute, true, 0, false},
		{"L 为 0", 0, 0, false, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, _ := suggest(tc.L, tc.U, tc.hasUpper)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("suggest(%s,%s,%v) = %s,%v want %s,%v", tc.L, tc.U, tc.hasUpper, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestEstimateMinSamplesAndWindow(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	mk := func(n int, gap time.Duration, at time.Time) *modelStats {
		ms := &modelStats{}
		for i := 0; i < n; i++ {
			ms.Valid = append(ms.Valid, sample{T: at.Add(-time.Duration(i) * time.Minute), GapMs: gap.Milliseconds()})
		}
		return ms
	}

	if est := mk(19, 40*time.Minute, now).estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute); est.OK {
		t.Fatalf("19 个有效样本不应出建议: %+v", est)
	}
	est := mk(20, 40*time.Minute, now).estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute)
	if !est.OK || est.Suggestion != 50*time.Minute {
		t.Fatalf("20 个 40m 样本应给出 50m，got ok=%v %s", est.OK, est.Suggestion)
	}
	// 窗口外样本不计入。
	old := mk(20, 40*time.Minute, now.Add(-100*time.Hour))
	if est := old.estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute); est.OK {
		t.Fatalf("窗口外样本不应参与统计: %+v", est)
	}
}

// 下界取最长空闲命中：观测间隔分布被用户行为截断，分位数反映的是「用户多久回来」。
func TestEstimateUsesMaxValidGap(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ms := &modelStats{}
	for i := 0; i < 19; i++ {
		ms.Valid = append(ms.Valid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (10 * time.Minute).Milliseconds()})
	}
	ms.Valid = append(ms.Valid, sample{T: now, GapMs: (2 * time.Hour).Milliseconds()})
	est := ms.estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute)
	if !est.OK || est.Suggestion != 145*time.Minute {
		t.Fatalf("最长命中 2h 应给出 2h25m，got ok=%v suggestion=%s (p90=%s max=%s)",
			est.OK, est.Suggestion, est.ValidP90, est.ValidMax)
	}
}

// 比最长命中还早的失效样本与命中矛盾（换号 / 前缀变化），不能当上界。
func TestEstimateIgnoresFailuresBelowLongestHit(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ms := &modelStats{}
	for i := 0; i < 19; i++ {
		ms.Valid = append(ms.Valid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (10 * time.Minute).Milliseconds()})
	}
	ms.Valid = append(ms.Valid, sample{T: now, GapMs: (2 * time.Hour).Milliseconds()})
	for i := 0; i < 8; i++ {
		ms.Invalid = append(ms.Invalid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (30 * time.Minute).Milliseconds()})
	}
	est := ms.estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute)
	if est.HasUpper || !est.OK || est.Suggestion != 145*time.Minute {
		t.Fatalf("30m 失效不应压低 2h 最长命中的建议值: %+v", est)
	}
}

// 比最长命中还晚的失效样本 ≥5 个才启用上界。
func TestEstimateUpperBoundFromFailuresBeyondLongestHit(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ms := &modelStats{}
	for i := 0; i < 20; i++ {
		ms.Valid = append(ms.Valid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (20 * time.Hour).Milliseconds()})
	}
	for i := 0; i < 5; i++ {
		ms.Invalid = append(ms.Invalid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (25 * time.Hour).Milliseconds()})
	}
	est := ms.estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute)
	if !est.HasUpper || !est.OK || est.Suggestion != 22*time.Hour+30*time.Minute {
		t.Fatalf("20h 命中 + 25h 失效应封顶到 22h30m（25h×0.9=22.5h），got %+v", est)
	}
}

// 任务内短间隔（< idleMin=5m）的命中不计入建议值样本。
func TestEstimateIgnoresShortGaps(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ms := &modelStats{}
	for i := 0; i < 20; i++ {
		ms.Valid = append(ms.Valid, sample{T: now.Add(-time.Duration(i+1) * time.Second), GapMs: (10 * time.Second).Milliseconds()})
	}
	est := ms.estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute)
	if est.OK || est.ValidCount != 0 {
		t.Fatalf("短间隔命中不应计入有效样本: %+v", est)
	}
}

// 没有失效样本时只有下界证据：建议值低于当前生效值不调整。
func TestEstimateNoLoweringWithoutUpperBound(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ms := &modelStats{}
	for i := 0; i < 20; i++ {
		ms.Valid = append(ms.Valid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (5 * time.Minute).Milliseconds()})
	}
	est := ms.estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute)
	if est.OK || est.Reason == "" {
		t.Fatalf("仅 5m 命中、当前 30m 时应视为证据不足不调整: %+v", est)
	}
	// 同样样本若当前生效值很低（5m），则允许给出建议。
	est = ms.estimate(now, DefaultWindow, DefaultMinSamples, 5*time.Minute)
	if !est.OK || est.Suggestion != 10*time.Minute {
		t.Fatalf("当前 5m 时 5m 命中可给出 10m 建议（5m×1.2 取整）: %+v", est)
	}
}

// 有失效上界时允许下调（缓存确实会提前失效）。
func TestEstimateWithUpperBoundCanLower(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ms := &modelStats{}
	for i := 0; i < 20; i++ {
		ms.Valid = append(ms.Valid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (10 * time.Minute).Milliseconds()})
	}
	for i := 0; i < 5; i++ {
		ms.Invalid = append(ms.Invalid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (15 * time.Minute).Milliseconds()})
	}
	est := ms.estimate(now, DefaultWindow, DefaultMinSamples, 30*time.Minute)
	if !est.OK || est.Suggestion != 10*time.Minute {
		t.Fatalf("10m 命中 + 15m 失效应给出 10m（U*0.9=13.5m 取整 10m），got ok=%v %s",
			est.OK, est.Suggestion)
	}
}

func TestEvaluateThrottleSignificanceAndManual(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)

	fill := func(gap time.Duration, n int) {
		tn.mu.Lock()
		ms := tn.models["cn:m1"]
		if ms == nil {
			ms = &modelStats{}
			tn.models["cn:m1"] = ms
		}
		ms.Valid = ms.Valid[:0]
		for i := 0; i < n; i++ {
			ms.Valid = append(ms.Valid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: gap.Milliseconds()})
		}
		tn.mu.Unlock()
	}

	// 第一次：40m → 建议 50m，与全局 30m 差 20m 达到阈值 → 应用。
	fill(40*time.Minute, 20)
	tn.evaluate(now)
	if got := tn.TTLFor("cn:m1"); got != 50*time.Minute {
		t.Fatalf("首次应用 TTL = %s, want 50m", got)
	}
	firstChange := tn.models["cn:m1"].LastChangeMs
	if firstChange == 0 {
		t.Fatal("LastChangeMs 未记录")
	}

	// 间隔未到：样本变了也不改。
	now = now.Add(2 * time.Hour)
	fill(60*time.Minute, 20)
	tn.evaluate(now)
	if got := tn.TTLFor("cn:m1"); got != 50*time.Minute {
		t.Fatalf("间隔未到不应改动，got %s", got)
	}

	// 间隔已到但建议与当前一致：不改（LastChange 不动）。
	now = now.Add(5 * time.Hour)
	fill(40*time.Minute, 20)
	tn.evaluate(now)
	if got := tn.models["cn:m1"].LastChangeMs; got != firstChange {
		t.Fatalf("建议未变不应刷新 LastChange，%d != %d", got, firstChange)
	}

	// 间隔已到且变化 50m → 75m（+50%）达到阈值：改。
	now = now.Add(7 * time.Hour)
	fill(60*time.Minute, 20)
	tn.evaluate(now)
	if got := tn.TTLFor("cn:m1"); got != 75*time.Minute {
		t.Fatalf("第二次应用 TTL = %s, want 75m", got)
	}

	// 手动覆盖优先，且自动评估跳过该模型。
	settings.ModelTTL = map[string]time.Duration{"cn:m1": 15 * time.Minute}
	now = now.Add(10 * time.Hour)
	fill(90*time.Minute, 20)
	tn.evaluate(now)
	if got := tn.TTLFor("cn:m1"); got != 15*time.Minute {
		t.Fatalf("手动值应优先，got %s", got)
	}
	tn.mu.Lock()
	auto := tn.models["cn:m1"].AutoTTLMs
	tn.mu.Unlock()
	if auto != (75 * time.Minute).Milliseconds() {
		t.Fatalf("手动覆盖期间自动值不应变化，got %d", auto)
	}

	// 关闭智能开关：自动值冻结仍生效。
	settings.ModelTTL = nil
	settings.SmartTTL = false
	if got := tn.TTLFor("cn:m1"); got != 75*time.Minute {
		t.Fatalf("关闭智能开关后应沿用上一次生效值，got %s", got)
	}
	now = now.Add(10 * time.Hour)
	fill(120*time.Minute, 20)
	tn.evaluate(now)
	if got := tn.TTLFor("cn:m1"); got != 75*time.Minute {
		t.Fatalf("关闭智能开关后不应自动更新，got %s", got)
	}
}

func TestTTLForFallbacks(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)

	if got := tn.TTLFor("cn:m1"); got != 30*time.Minute {
		t.Fatalf("无任何配置应回落全局 30m，got %s", got)
	}
	settings.ModelTTL = map[string]time.Duration{"cn:m1": 15 * time.Minute}
	if got := tn.TTLFor("m1"); got != 15*time.Minute {
		t.Fatalf("裸名应解析到 cn 手动值，got %s", got)
	}
	if got := tn.TTLFor("global:m1"); got != 30*time.Minute {
		t.Fatalf("global 域未配置应回落全局，got %s", got)
	}
}

func TestPersistenceRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "cache-stats.json")
	settings := baseSettings()
	tn := newTestTuner(t, &settings, path, &now)

	tn.mu.Lock()
	tn.models["cn:m1"] = &modelStats{
		Valid:        []sample{{T: now, GapMs: (40 * time.Minute).Milliseconds()}},
		AutoTTLMs:    (50 * time.Minute).Milliseconds(),
		LastChangeMs: now.UnixMilli(),
	}
	tn.dirty = true
	tn.rebuildAuto()
	tn.mu.Unlock()
	tn.flush(true)

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("统计文件未落盘: %v", err)
	}

	tn2 := newTestTuner(t, &settings, path, &now)
	if got := tn2.TTLFor("cn:m1"); got != 50*time.Minute {
		t.Fatalf("重启后应恢复自动值 50m，got %s", got)
	}
	snap := tn2.Snapshot()
	if len(snap.Models) != 1 || snap.Models[0].ValidSamples != 1 {
		t.Fatalf("重启后快照不对: %+v", snap.Models)
	}
}

func TestSnapshotModelView(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := baseSettings()
	tn := newTestTuner(t, &settings, "", &now)

	ms := &modelStats{}
	for i := 0; i < 20; i++ {
		ms.Valid = append(ms.Valid, sample{T: now.Add(-time.Duration(i+1) * time.Minute), GapMs: (40 * time.Minute).Milliseconds()})
	}
	tn.mu.Lock()
	tn.models["cn:m1"] = ms
	tn.mu.Unlock()

	snap := tn.Snapshot()
	if len(snap.Models) != 1 {
		t.Fatalf("want 1 model, got %d", len(snap.Models))
	}
	v := snap.Models[0]
	if v.Model != "cn:m1" || v.ValidSamples != 20 || v.SuggestionMs != (50*time.Minute).Milliseconds() {
		t.Fatalf("unexpected view: %+v", v)
	}
	if v.LastValid == "" {
		t.Fatalf("应记录最近有效样本时间: %+v", v)
	}
	if v.Source != "global" || v.EffectiveMs != (30*time.Minute).Milliseconds() {
		t.Fatalf("未应用前应为全局值: %+v", v)
	}

	settings.ModelTTL = map[string]time.Duration{"cn:m1": 15 * time.Minute}
	v = tn.Snapshot().Models[0]
	if v.Source != "manual" || v.EffectiveMs != (15*time.Minute).Milliseconds() {
		t.Fatalf("手动覆盖视图不对: %+v", v)
	}
}
