package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestConfigExampleIsValid 守卫仓库根目录的 config.example.json 是合法 JSON、
// 且能被 Config 结构解析（键名拼错/漏逗号都不会被编译期发现）。
//
// 来由：PR #55 加 features.sanitize_brand_scope 时漏了上一行的逗号，
// 文件变成非法 JSON 而 CI 全绿——因为它只在运行时被 `cp config.example.json
// config.json` 的人读到，报错现场离提交很远。这个测试把现场挪回 CI。
func TestConfigExampleIsValid(t *testing.T) {
	path := filepath.Join("..", "..", "config.example.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读不到 %s: %v", path, err)
	}
	if !json.Valid(raw) {
		t.Fatalf("%s 不是合法 JSON", path)
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("%s 无法解析为 Config: %v", path, err)
	}
	// 新增的对外配置项必须在示例里可见，否则用户只能从 README 反推。
	if c.Features.SanitizeBrandScope != "identity" {
		t.Errorf("features.sanitize_brand_scope 示例值应为 identity，得到 %q", c.Features.SanitizeBrandScope)
	}
	if !c.Features.SanitizeBlacklistFingerprints {
		t.Error("features.sanitize_blacklist_fingerprints 示例值应为 true")
	}
	// features.redact_enabled（issue #378）：默认关闭，示例必须可见（键缺失时无法与零值区分）。
	if c.Features.RedactEnabled || !strings.Contains(string(raw), `"redact_enabled"`) ||
		!strings.Contains(string(raw), `"redact_words"`) || !strings.Contains(string(raw), `"redact_allow"`) {
		t.Error("features.redact_enabled / redact_words / redact_allow 示例应存在且默认关闭")
	}
	if c.Pool.ModelFallback == nil {
		t.Error("pool.model_fallback 示例应存在（空对象即可），否则用户不知道有这张表")
	}
	// models.allowed（issue #68）：示例必须是存在的数组（仿上方各项的「示例可见」
	// 口径）。空数组解析为非 nil 空切片；nil = 键缺失，用户无从发现白名单配置。
	if c.Models.Allowed == nil {
		t.Error("models.allowed 示例应存在（空数组即可），否则用户不知道有白名单")
	}
	// models.bare_realm（issue #320）：示例可见 + 默认值留空（= 现状，零变化）。
	if c.Models.BareRealm != "" {
		t.Errorf("models.bare_realm 示例值应为空串（默认固定 cn），得到 %q", c.Models.BareRealm)
	}
	// models.merge_aliases_in_usage：默认关，示例必须看得见（键缺失也要报出来，
	// 布尔零值与「没写」在解析结果上分不开，所以查原文）。
	if c.Models.MergeAliasesInUsage || !strings.Contains(string(raw), `"merge_aliases_in_usage"`) {
		t.Error("models.merge_aliases_in_usage 示例应存在且为 false（默认关闭）")
	}
	// 6020/6021 排队等待的默认值也要在示例里可见（PR #217）。
	if !c.Features.BusyRetry || c.Features.BusyWaitSeconds != 60 {
		t.Errorf("features.busy_retry / busy_wait_seconds 示例应为 true / 60: %+v", c.Features)
	}
	// 预告式收尾救援默认开（issue #245 靠它），但 agent 客户端可以关（issue #273）——
	// 示例必须让用户看得到这个开关。
	if !c.Features.NarrationEnabled {
		t.Error("features.narration_enabled 示例值应为 true（默认开启）")
	}
	// 托管 web_search（issue #396）：默认开，示例里必须看得见这个开关。
	if !c.Features.HostedWebSearchEnabled {
		t.Error("features.hosted_web_search_enabled 示例值应为 true（默认开启）")
	}
	if !c.Features.ToolOnlyEnabled {
		t.Error("features.toolonly_enabled 示例值应为 true（默认开启）")
	}
	// 加号绑定号池出口默认开：示例里必须看得见，否则用户不知道登录本身也走代理池。
	if !c.Features.LoginBindProxy {
		t.Error("features.login_bind_proxy 示例值应为 true（默认开启）")
	}
	// features.three_d_enabled / three_d_temp_tokens / three_d_auto_token：3D 默认关闭，
	// 凭证表必须可见（空对象即可），否则用户既不知道有开关、也不知道凭证配在哪；
	// 自动签发默认 true，示例必须显式体现（缺省行为要让用户看得到）。
	if c.Features.ThreeDEnabled {
		t.Error("features.three_d_enabled 示例值应为 false（默认关闭）")
	}
	if c.Features.ThreeDTempTokens == nil {
		t.Error("features.three_d_temp_tokens 示例应存在（空对象即可）")
	}
	if !c.Features.ThreeDAutoToken {
		t.Error("features.three_d_auto_token 示例值应为 true（自动签发默认开启）")
	}
	// security.ip_blacklist（issue #244）：示例必须是存在的数组，否则用户不知道
	// 网关能在入口封 IP（标题是「功能升级」，但配置项根本看不见就等于没有）。
	if c.Security.IPBlacklist == nil {
		t.Error("security.ip_blacklist 示例应存在（空数组即可）")
	}
	// session_sticky.history_depth / max_messages（#321 / PR #322）：两个旋钮都会改变
	// 会话粘性的行为（候选深度、超长不钉），示例里必须看得见默认值。
	if c.SessionSticky.HistoryDepth != 3 || c.SessionSticky.MaxMessages != 0 {
		t.Errorf("session_sticky 示例应为 history_depth=3 / max_messages=0: %+v", c.SessionSticky)
	}
	// conn_pool_*（PR #324）与 quota_scan_*（PR #327）：都是新增对外旋钮，
	// 一个改连接层身份隔离，一个是真计费的主动扫描，示例里必须看得见默认值。
	if c.Upstream.ConnPoolPerCredential == nil || !*c.Upstream.ConnPoolPerCredential {
		t.Error("upstream.conn_pool_per_credential 示例应为 true（身份隔离默认开）")
	}
	if c.Upstream.ConnPoolMaxIdentities != 512 || c.Upstream.ConnPoolIdleSeconds != 300 {
		t.Errorf("upstream.conn_pool_* 示例应为 512 / 300: %d / %d",
			c.Upstream.ConnPoolMaxIdentities, c.Upstream.ConnPoolIdleSeconds)
	}
	if c.Pool.QuotaScanEnabled {
		t.Error("pool.quota_scan_enabled 示例应为 false（真计费，必须显式 opt-in）")
	}
	if c.Pool.QuotaScanIntervalMinutes != 360 || c.Pool.QuotaScanBatch != 4 || c.Pool.QuotaScanMaxFails != 3 {
		t.Errorf("pool.quota_scan_* 示例应为 360 / 4 / 3: %d / %d / %d",
			c.Pool.QuotaScanIntervalMinutes, c.Pool.QuotaScanBatch, c.Pool.QuotaScanMaxFails)
	}
	// 额度池使用率告警（issue #400）：默认关闭，两个键必须在示例里看得见。
	if c.Alerting.PoolPctThreshold != 0 || !strings.Contains(string(raw), `"pool_pct_threshold"`) ||
		!strings.Contains(string(raw), `"pool_pct_models"`) {
		t.Error("alerting.pool_pct_threshold / pool_pct_models 示例应存在且阈值默认 0（关闭）")
	}
}

// TestConfigExampleCoversAllConfigKeys 示例必须把 Config 默认序列化出的每个键都写出来
// （值不同没关系，键缺失才是问题：用户从示例建配置时看不到这项，只有读代码才知道有它）。
// 只查「Config 有而示例缺」，示例里多出的注释键（_comment 等）不参与比较。
func TestConfigExampleCoversAllConfigKeys(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ex map[string]any
	if err := json.Unmarshal(raw, &ex); err != nil {
		t.Fatal(err)
	}
	def, err := ParseConfig([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	var full map[string]any
	if err := json.Unmarshal(b, &full); err != nil {
		t.Fatal(err)
	}
	exKeys, allKeys := map[string]bool{}, map[string]bool{}
	flattenConfigKeys("", ex, exKeys)
	flattenConfigKeys("", full, allKeys)
	var missing []string
	for k := range allKeys {
		if !exKeys[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("config.example.json 缺少 Config 字段（%d 项）: %v", len(missing), missing)
	}
}

func flattenConfigKeys(prefix string, v any, out map[string]bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	for k, val := range m {
		if strings.HasPrefix(k, "_") {
			continue
		}
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		out[key] = true
		flattenConfigKeys(key, val, out)
	}
}
