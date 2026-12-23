package cachestat

import (
	"math"
	"sort"
	"time"
)

// 默认参数（可在 config session_sticky 节覆盖）。
const (
	DefaultWindow   = 72 * time.Hour
	DefaultInterval = 6 * time.Hour
	// DefaultEvalInterval 后台评估/落盘的节拍（只做统计，不等于改参频率：
	// 改参还受 DefaultInterval 与变化阈值限制）。
	DefaultEvalInterval           = 5 * time.Minute
	DefaultMinSamples             = 20
	DefaultChangeThresholdPercent = 20
	DefaultGlobalTTL              = 30 * time.Minute
)

const (
	// marginFactor 建议值在观测有效时间上加的余量（+20%）。
	marginFactor = 1.2
	// upperSafetyFactor 有失效样本时，建议值不超过观测失效时间（P25）的 90%。
	upperSafetyFactor = 0.9
	// minInvalidSamples 启用上界所需的最少失效样本数（空闲失效样本）。
	minInvalidSamples = 5
	// idleMin 空闲样本的最小间隔：连续任务里秒级~几分钟的相邻请求命中只说明「任务
	// 期间缓存一直活着」，不能反映缓存寿命；只有间隔 ≥ idleMin 的样本才参与建议值统计。
	// 取 5 分钟：1 分钟会把任务内的短暂停顿也算进来，30 分钟又会让样本量不足 20 个。
	idleMin = 5 * time.Minute
	// minSampleTokens 参与统计的最小 prompt（hit+miss）：短 prompt 的缓存行为和大上下文
	// 完全不同（实测 172/177 token 从不缓存，1~2.5K 的小会话却能跨 22~24h 命中，而
	// 100K+ 的大会话 2~3h 就 miss）。只看 ≥10K 的长上下文才能反映真实的前缀缓存寿命。
	minSampleTokens = 10000
	// quantization 建议值取整粒度（向上/向下取整到 5 分钟）。
	quantization = 5 * time.Minute
	// minTTL / maxTTL 建议值硬边界。上限取 7 天：上游（如 DeepSeek）的上下文缓存
	// 官方说明是「数小时到数天」失效，24h 会截断多日缓存的有效期观测。
	minTTL = 5 * time.Minute
	maxTTL = 7 * 24 * time.Hour
	// maxSampleGap 超过该间隔的相邻请求不参与统计（缓存早已失效，无信息量）。
	// 与 maxTTL 同量级：否则多日缓存的有效样本会被当成过期间隔直接丢弃。
	maxSampleGap = 7 * 24 * time.Hour
	// validHitRatio 命中样本的最低命中率（hit/(hit+miss)）。
	validHitRatio = 0.5
	// 每模型样本环上限（按时间淘汰最旧）。
	validRing   = 512
	invalidRing = 256
	// maxPrevEntries 相邻请求记忆表上限（防止无界增长）。
	maxPrevEntries = 20000
)

// sample 一次观测样本：T = 本轮请求开始时间，GapMs = 与上一请求写入时刻的间隔。
type sample struct {
	T     time.Time `json:"t"`
	GapMs int64     `json:"gap_ms"`
}

func (s sample) gap() time.Duration { return time.Duration(s.GapMs) * time.Millisecond }

// modelStats 单模型统计与自动应用状态（持久化结构）。
type modelStats struct {
	Valid   []sample `json:"valid,omitempty"`
	Invalid []sample `json:"invalid,omitempty"`
	// ActiveValid 任务内短间隔（< idleMin）的命中次数，仅展示用，不参与建议值。
	ActiveValid  int64 `json:"active_valid,omitempty"`
	AutoTTLMs    int64 `json:"auto_ttl_ms,omitempty"`
	LastChangeMs int64 `json:"last_change_ms,omitempty"`
	LastEvalMs   int64 `json:"last_eval_ms,omitempty"`
}

// Estimate 一次建议值估算结果。
type Estimate struct {
	OK           bool
	Reason       string
	ValidCount   int
	InvalidCount int
	ValidP90     time.Duration
	ValidMax     time.Duration
	InvalidP25   time.Duration
	InvalidMin   time.Duration
	HasUpper     bool
	Suggestion   time.Duration
}

// estimate 计算该模型的建议值（只用间隔 ≥ idleMin 的空闲样本）。
//
//	L = max(valid)                          观测到的最长空闲命中（已知至少能活这么久）
//	cand = ceil5m(L * 1.2)                  建议值 = 有效时间 +20% 余量
//	invalidAbove = invalid 中 gap > L 的样本  只有比最长命中还晚的失效才可能是「过期」
//	U = P25(invalidAbove)（数量 >=5）        已知最迟在这之前失效（上界）
//	cand = min(cand, floor5m(U*0.9))        不超过观测失效时间（即使因此低于 L，也以上界为准）
//	cand = clamp(cand, 5m, 7d)
//
// 为什么下界用 max 而不是 P90：观测到的间隔分布被用户行为截断（大多数人几分钟就回来），
// 分位数反映的是「用户多久回来一次」，不是缓存寿命；真实日志里 deepseek 的 P90 只有
// 18 分钟，但同一账号 23.8 小时后仍然命中。只有最长的那次命中能证明缓存至少活这么久。
// 为什么上界只看 gap > L 的失效：gap <= L 的失效与已观测到的命中直接矛盾（账号切换、
// 前缀变化、上游偶发未命中），按上界处理会把建议值压到分钟级。
// 为什么上界用 P25 而不是 min：个别噪声失效不应直接压死上界。
//
// cur 是当前生效 TTL。没有失效样本（无上界）时只有下界证据：若建议值低于 cur，
// 视为证据不足、不产出建议——仅凭「还没观察到更长的命中」把 TTL 调小，会让会话
// 在缓存仍有效时提前换号，反而丢掉缓存。
func (m *modelStats) estimate(now time.Time, window time.Duration, minSamples int, cur time.Duration) Estimate {
	valid := withinIdle(m.Valid, now, window)
	invalid := withinIdle(m.Invalid, now, window)
	est := Estimate{ValidCount: len(valid), InvalidCount: len(invalid)}

	if len(valid) > 0 {
		gaps := gapsOf(valid)
		sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
		est.ValidP90 = percentile(gaps, 0.90)
		est.ValidMax = gaps[len(gaps)-1]
	}
	if len(valid) < minSamples {
		est.Reason = "有效样本不足"
		return est
	}
	// 只有比最长命中还晚的失效才提供上界信息。
	above := make([]sample, 0, len(invalid))
	for _, s := range invalid {
		if s.gap() > est.ValidMax {
			above = append(above, s)
		}
	}
	if len(above) > 0 {
		gaps := gapsOf(above)
		sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
		est.InvalidP25 = percentile(gaps, 0.25)
		est.InvalidMin = gaps[0]
	}

	// 上界只在「比最长命中还晚的失效样本足够多」时启用。
	est.HasUpper = len(above) >= minInvalidSamples && est.InvalidP25 > est.ValidMax
	cand, ok, reason := suggest(est.ValidMax, est.InvalidP25, est.HasUpper)
	if !ok {
		est.Reason = reason
		return est
	}
	if !est.HasUpper && cur > 0 && cand < cur {
		est.Reason = "尚无失效样本，建议值低于当前生效值，暂不调整"
		return est
	}
	est.Suggestion = cand
	est.OK = true
	return est
}

// suggest 由下界 L 与可选上界 U 计算建议值。
func suggest(L, U time.Duration, hasUpper bool) (time.Duration, bool, string) {
	if L <= 0 {
		return 0, false, "有效样本不足"
	}
	cand := ceilTo(time.Duration(float64(L)*marginFactor), quantization)
	if hasUpper {
		if U <= L {
			return 0, false, "有效/失效区间矛盾"
		}
		capU := floorTo(time.Duration(float64(U)*upperSafetyFactor), quantization)
		if capU < cand {
			cand = capU
		}
	}
	return clampDuration(cand, minTTL, maxTTL), true, ""
}

// significant 新建议值相对当前生效值是否值得改动：差值 >= max(5m, 当前值×pct%)。
func significant(next, cur time.Duration, pct int) bool {
	if cur <= 0 {
		return next > 0
	}
	diff := next - cur
	if diff < 0 {
		diff = -diff
	}
	threshold := cur * time.Duration(pct) / 100
	if threshold < quantization {
		threshold = quantization
	}
	return diff >= threshold
}

// within 返回窗口内的样本（不修改入参）。
func within(in []sample, now time.Time, window time.Duration) []sample {
	if len(in) == 0 {
		return nil
	}
	out := make([]sample, 0, len(in))
	for _, s := range in {
		if now.Sub(s.T) <= window {
			out = append(out, s)
		}
	}
	return out
}

// withinIdle 返回窗口内且间隔 ≥ idleMin 的空闲样本（旧持久化文件里可能混有短间隔样本）。
func withinIdle(in []sample, now time.Time, window time.Duration) []sample {
	if len(in) == 0 {
		return nil
	}
	out := make([]sample, 0, len(in))
	for _, s := range in {
		if s.gap() < idleMin || now.Sub(s.T) > window {
			continue
		}
		out = append(out, s)
	}
	return out
}

// pruneSamples 丢弃窗口外样本（原地切片）。
func pruneSamples(in []sample, now time.Time, window time.Duration) []sample {
	out := in[:0]
	for _, s := range in {
		if now.Sub(s.T) <= window {
			out = append(out, s)
		}
	}
	return out
}

func gapsOf(in []sample) []time.Duration {
	out := make([]time.Duration, len(in))
	for i, s := range in {
		out[i] = s.gap()
	}
	return out
}

// percentile 最近秩百分位：sorted[ceil(p*n)-1]。
func percentile(sorted []time.Duration, p float64) time.Duration {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

func ceilTo(d, q time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return ((d + q - 1) / q) * q
}

func floorTo(d, q time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return (d / q) * q
}

func clampDuration(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}

func appendSample(list []sample, s sample, cap int) []sample {
	list = append(list, s)
	if len(list) > cap {
		list = list[len(list)-cap:]
	}
	return list
}
