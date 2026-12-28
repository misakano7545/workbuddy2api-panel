// cache_stats_test.go 钉住缓存命中率观测链路（issue #92 同步）：SSE 末帧的
// prompt_cache_hit/miss_tokens 采集（miss 缺失时按 prompt-hit 推导），以及
// 「曾命中却整段未命中」的 WARN 信号判据。
package server

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

func feedStatsLines(s *chatStatsReader, lines ...string) {
	for _, l := range lines {
		s.parseSSELine(l)
	}
}

// 流式末帧带 hit/miss：Cache 原样返回；只带 hit 时 miss 按 prompt-hit 推导；
// 上游完全没回缓存维度时 ok=false（不参与统计）。
func TestStatsReaderCacheTokens(t *testing.T) {
	s := newChatStatsReaderSince(strings.NewReader(""), time.Now())
	feedStatsLines(s,
		`data: {"usage":{"prompt_tokens":1000,"completion_tokens":5,"total_tokens":1005,"credit":0.1,"prompt_cache_hit_tokens":900,"prompt_cache_miss_tokens":100}}`,
	)
	if hit, miss, ok := s.Cache(); !ok || hit != 900 || miss != 100 {
		t.Fatalf("hit=%d miss=%d ok=%v, want 900/100/true", hit, miss, ok)
	}

	s2 := newChatStatsReaderSince(strings.NewReader(""), time.Now())
	feedStatsLines(s2,
		`data: {"usage":{"prompt_tokens":8500,"prompt_cache_hit_tokens":8400}}`,
	)
	if hit, miss, ok := s2.Cache(); !ok || hit != 8400 || miss != 100 {
		t.Fatalf("derived miss: hit=%d miss=%d ok=%v, want 8400/100/true", hit, miss, ok)
	}

	s3 := newChatStatsReaderSince(strings.NewReader(""), time.Now())
	feedStatsLines(s3,
		`data: {"usage":{"prompt_tokens":100,"completion_tokens":5}}`,
	)
	if _, _, ok := s3.Cache(); ok {
		t.Fatal("无缓存字段应 ok=false")
	}
}

// WARN 信号状态机：先命中、再大前缀整段未命中 → 触发一次；冷却内重复未命中
// 不再触发；从未命中的模型（首请求天然全 miss）与小前缀不触发。
func TestCacheMissSignal(t *testing.T) {
	old := cacheMissWarnEvery
	cacheMissWarnEvery = time.Hour // 拉长冷却，验证「冷却内不重复」
	t.Cleanup(func() {
		cacheMissWarnEvery = old
		cacheMissWarn = newCacheMissSignal()
	})
	cacheMissWarn = newCacheMissSignal()

	cacheMissWarn.noteCacheTokens("glm-5.3", 8500, 8000, 500, "u1", "一号(u1)", "sess-1", 30*time.Minute) // 命中 → 标记可命中
	if cacheMissWarn.last["glm-5.3"] != (time.Time{}) {
		t.Fatal("命中不应触发 WARN")
	}
	cacheMissWarn.noteCacheTokens("glm-5.3", 8500, 0, 8500, "u1", "一号(u1)", "sess-1", 30*time.Minute) // 整段未命中 → 触发
	if cacheMissWarn.last["glm-5.3"].IsZero() {
		t.Fatal("曾命中的模型整段未命中应触发 WARN 记录")
	}
	first := cacheMissWarn.last["glm-5.3"]
	cacheMissWarn.noteCacheTokens("glm-5.3", 8500, 0, 8500, "u1", "一号(u1)", "sess-1", 30*time.Minute) // 冷却内 → 不重复
	if !cacheMissWarn.last["glm-5.3"].Equal(first) {
		t.Fatal("冷却期内不应重复触发")
	}

	// 从未命中的模型（新模型首请求天然全 miss）不触发。
	cacheMissWarn.noteCacheTokens("new-model", 5000, 0, 5000, "u1", "一号(u1)", "sess-1", 30*time.Minute)
	if !cacheMissWarn.last["new-model"].IsZero() {
		t.Fatal("从未命中的模型不应触发")
	}
	// 小前缀不触发。
	cacheMissWarn.noteCacheTokens("glm-5.3", 500, 0, 500, "u1", "一号(u1)", "sess-1", 30*time.Minute)
	// miss 缺失（上游只回 hit=0、无 miss、无 prompt）不触发。
	cacheMissWarn.noteCacheTokens("glm-5.3", 0, 0, 0, "u1", "一号(u1)", "sess-1", 30*time.Minute)
	// issue #170：显式 miss 极小（3/52703 = 99.99% 命中）不算「整段未命中」。
	// 此前判据只看 hit>0，这组自相矛盾的字段（hit 缺席/为 0）会打出假告警。
	cacheMissWarn.noteCacheTokens("gpt-6-luna", 52703, 52700, 3, "u1", "一号(u1)", "sess-1", 30*time.Minute) // 先建立 everHit
	cacheMissWarn.noteCacheTokens("gpt-6-luna", 52703, 0, 3, "u1", "一号(u1)", "sess-1", 30*time.Minute)
	if !cacheMissWarn.last["gpt-6-luna"].IsZero() {
		t.Fatal("显式 miss 极小（3/52703）不应触发整段未命中告警")
	}
}

// 归因：换号 / 超过粘性 TTL / 同号 / 无历史 / 无会话键，并确认日志行带账号、会话标签与间隔。
func TestCacheMissWhy(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	prev := sessSeen{uid: "aaaaaaaa1111", at: now.Add(-10 * time.Minute)}

	cases := []struct {
		name  string
		prev  sessSeen
		has   bool
		uid   string
		sess  string
		ttl   time.Duration
		want  string
		wantG string
		wantP string
	}{
		{"无历史", sessSeen{}, false, "u1", "s", time.Hour, "nohist", "-", "-"},
		{"换号", prev, true, "bbbbbbbb2222", "s", time.Hour, "switch", "10m0s", "aaaaaaaa"},
		{"超时", sessSeen{uid: "u1", at: now.Add(-2 * time.Hour)}, true, "u1", "s", time.Hour, "ttl", "2h0m0s", "u1"},
		// 间隔超过 TTL 时绑定已过期，换号也归 ttl（不是粘性失效）。
		{"超时换号", sessSeen{uid: "u1", at: now.Add(-2 * time.Hour)}, true, "u2", "s", time.Hour, "ttl", "2h0m0s", "u1"},
		{"同号", prev, true, "aaaaaaaa1111", "s", time.Hour, "same", "10m0s", "aaaaaaaa"},
		{"无会话键", prev, true, "aaaaaaaa1111", "", time.Hour, "nosess", "10m0s", "aaaaaaaa"},
	}
	for _, c := range cases {
		why, gap, p := cacheMissWhy(c.prev, c.has, c.uid, c.sess, c.ttl, now)
		if why != c.want || gap != c.wantG || p != c.wantP {
			t.Errorf("%s: got why=%s gap=%s prev=%s, want %s/%s/%s", c.name, why, gap, p, c.want, c.wantG, c.wantP)
		}
	}
}

// 日志行必须带 acct= / why= / gap= / prev=，供错误汇总按账号分组并归因。
func TestCacheMissLogLineCarriesAttribution(t *testing.T) {
	old := cacheMissWarnEvery
	cacheMissWarnEvery = time.Hour
	oldWarn := cacheMissWarn
	cacheMissWarn = newCacheMissSignal()
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() {
		cacheMissWarnEvery = old
		cacheMissWarn = oldWarn
		log.SetOutput(oldOut)
	})

	cacheMissWarn.noteCacheTokens("m1", 8500, 8000, 500, "aaaaaaaa1111", "示例号(aaaaaaaa)", "sess-1", 30*time.Minute)
	cacheMissWarn.noteCacheTokens("m1", 8500, 0, 8500, "bbbbbbbb2222", "备用号(bbbbbbbb)", "sess-1", 30*time.Minute)
	line := buf.String()
	for _, want := range []string{"acct=备用号(bbbbbbbb)", "model=m1", "why=switch", "gap=", "prev=aaaaaaaa", "sess="} {
		if !strings.Contains(line, want) {
			t.Errorf("日志行缺少 %q: %s", want, line)
		}
	}
}
