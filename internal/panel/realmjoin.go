// realmjoin.go 模型页「借调国际号」开关：把单个 cn 模型增删进
// config pool.realm_pool_join 的 cn←global 规则，并经 main 注入的 SaveConfig 走
// 校验 + 落盘 + 热生效（main.saveConfig 现在会重建 pool.SetRealmJoin）。
//
// 只提交 pool.realm_pool_join 一个键：main.saveConfig 对嵌套对象做深合并，pool 的
// 兄弟键与其它配置节保持用户原样；数组由 mergeConfigMaps 整体替换（含删规则）。
package panel

import (
	"encoding/json"
	"net/http"
	"strings"
)

// realmJoinMaxShare 新建规则时的默认借调份额：与 pool 内部 defaultRealmJoinShare
// （0.15）同口径；写进配置是为了让用户在 config.json 里能直接看到并调整。
const realmJoinMaxShare = 0.15

// setRealmJoin 切换单个 cn 模型的「借调国际号」状态。
//
// 请求：POST /panel/api/realm_join  {"model":"cn:deepseek-v4.1-flash","enabled":true}
// model 可带 cn: 前缀（剥掉），也接受裸模型名；非 cn 前缀 / 空 → 400。
func (p *Panel) setRealmJoin(w http.ResponseWriter, r *http.Request) {
	if p.cfg.LoadConfig == nil || p.cfg.SaveConfig == nil {
		writeErr(w, http.StatusNotImplemented, "config api not available")
		return
	}
	var req struct {
		Model   string `json:"model"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "parse body: "+err.Error())
		return
	}
	bare, ok := parseRealmJoinModel(req.Model)
	if !ok {
		writeErr(w, http.StatusBadRequest, "model 需为 cn:模型名 或裸模型名")
		return
	}

	root, err := p.loadConfigRoot()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "load config: "+err.Error())
		return
	}
	rules := realmJoinRulesOfRoot(root)
	outRules, catchAll, reject := applyRealmJoinRules(rules, bare, req.Enabled)
	if reject {
		writeErr(w, http.StatusBadRequest,
			"已有对所有模型生效的 cn←global 规则（models 为空/缺失），请先在 config.json 里收窄 models 再关闭单模型借调")
		return
	}
	// catch-all 已覆盖时启用无需改配置；其余增删都要保存（空数组 = 热关闭）。
	if !(catchAll && req.Enabled) {
		body, err := json.Marshal(map[string]any{
			"pool": map[string]any{"realm_pool_join": outRules},
		})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "marshal config: "+err.Error())
			return
		}
		if _, err := p.cfg.SaveConfig(body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"model":     bare,
		"enabled":   req.Enabled,
		"models":    realmJoinModelsUnion(outRules),
		"catch_all": catchAll,
	})
}

// loadConfigRoot 把 LoadConfig 返回的任意配置对象转成可保留未知键的根 map
// （与 model_hidden / model_effort 同一做法：只提交本开关管理的键）。
func (p *Panel) loadConfigRoot() (map[string]any, error) {
	cfgAny, err := p.cfg.LoadConfig()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(cfgAny)
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	return root, nil
}

// parseRealmJoinModel 解析模型参数：接受裸模型名或 cn: 前缀；其它前缀/空串返回 false。
func parseRealmJoinModel(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if realm, bare, ok := strings.Cut(s, ":"); ok {
		if realm != "cn" {
			return "", false
		}
		s = strings.TrimSpace(bare)
		if s == "" {
			return "", false
		}
	}
	return s, true
}

// realmJoinRulesOfRoot 取 pool.realm_pool_join 数组（元素按 map[string]any 保留未知键）。
func realmJoinRulesOfRoot(root map[string]any) []any {
	if root == nil {
		return []any{}
	}
	poolSec, _ := root["pool"].(map[string]any)
	if poolSec == nil {
		return []any{}
	}
	arr, _ := poolSec["realm_pool_join"].([]any)
	if arr == nil {
		return []any{}
	}
	return arr
}

func realmJoinRuleMap(rule any) map[string]any {
	m, _ := rule.(map[string]any)
	return m
}
func realmJoinRuleField(rule any, key string) string {
	m := realmJoinRuleMap(rule)
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}
func isCNFromGlobalRule(rule any) bool {
	return realmJoinRuleField(rule, "to_realm") == "cn" &&
		realmJoinRuleField(rule, "from_realm") == "global"
}

// realmJoinRuleModels 取规则里的裸模型名列表（去空；兼容 []any / []string）。
func realmJoinRuleModels(rule any) []string {
	m := realmJoinRuleMap(rule)
	if m == nil {
		return nil
	}
	switch arr := m["models"].(type) {
	case []any:
		out := make([]string, 0, len(arr))
		for _, it := range arr {
			if s, ok := it.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(arr))
		for _, s := range arr {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// applyRealmJoinRules 纯函数：在规则数组上增删单个模型。
//
// 返回 out=处理后的规则切片、catchAll=是否存在 cn←global catch-all（models 空/缺失）、
// reject=是否拒绝（catch-all 存在时不能按模型关闭）。其它规则（不同域/方向/未知键或
// 非 map 元素）原样保留。enabled=true 时把模型追加到所有 cn←global 规则；enabled=false
// 时从所有 cn←global 规则删除，删空的规则整条移除。
func applyRealmJoinRules(rules []any, bare string, enabled bool) (out []any, catchAll bool, reject bool) {
	bare = strings.TrimSpace(bare)
	for _, rule := range rules {
		if isCNFromGlobalRule(rule) && len(realmJoinRuleModels(rule)) == 0 {
			catchAll = true
			break
		}
	}
	if catchAll {
		if !enabled {
			return rules, true, true
		}
		return rules, true, false
	}
	if !enabled {
		out = make([]any, 0, len(rules))
		for _, rule := range rules {
			if !isCNFromGlobalRule(rule) {
				out = append(out, rule)
				continue
			}
			m := realmJoinRuleMap(rule)
			kept := make([]any, 0)
			for _, x := range realmJoinRuleModels(rule) {
				if strings.EqualFold(x, bare) {
					continue
				}
				kept = append(kept, x)
			}
			if len(kept) == 0 {
				continue // 删空：整条规则移除
			}
			m["models"] = kept
			out = append(out, m)
		}
		return out, false, false
	}
	// enabled=true 且无 catch-all：加到每条 cn←global 规则（去重、保序）；没有则新建一条。
	hasRule := false
	out = make([]any, 0, len(rules)+1)
	for _, rule := range rules {
		if !isCNFromGlobalRule(rule) {
			out = append(out, rule)
			continue
		}
		hasRule = true
		m := realmJoinRuleMap(rule)
		seen := map[string]bool{}
		kept := make([]any, 0)
		for _, x := range realmJoinRuleModels(rule) {
			key := strings.ToLower(x)
			if seen[key] {
				continue
			}
			seen[key] = true
			kept = append(kept, x)
		}
		if !seen[strings.ToLower(bare)] {
			kept = append(kept, bare)
		}
		m["models"] = kept
		out = append(out, m)
	}
	if !hasRule {
		out = append(out, map[string]any{
			"to_realm":   "cn",
			"from_realm": "global",
			"models":     []any{bare},
			"max_share":  realmJoinMaxShare,
		})
	}
	return out, false, false
}

// realmJoinModelsUnion 当前所有 cn←global 规则里 models 的并集（去重、保序）。
func realmJoinModelsUnion(rules []any) []string {
	out := make([]string, 0)
	seen := map[string]bool{}
	for _, rule := range rules {
		if !isCNFromGlobalRule(rule) {
			continue
		}
		for _, m := range realmJoinRuleModels(rule) {
			key := strings.ToLower(m)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, m)
		}
	}
	return out
}

// realmJoinState 当前 cn←global 借调规则对单个裸模型的覆盖状态（GET /models 回显用）。
type realmJoinState struct {
	catchAll bool
	models   map[string]bool
}

func (st realmJoinState) covers(bare string) bool {
	if st.catchAll {
		return true
	}
	return st.models[strings.ToLower(strings.TrimSpace(bare))]
}

// currentRealmJoinState 每次请求现算一次（不进 modelsCache）：配置保存后立刻回显。
// LoadConfig 缺失或失败 → 全部 false，不影响模型列表返回。
func (p *Panel) currentRealmJoinState() realmJoinState {
	st := realmJoinState{models: map[string]bool{}}
	if p.cfg.LoadConfig == nil {
		return st
	}
	root, err := p.loadConfigRoot()
	if err != nil {
		return st
	}
	for _, rule := range realmJoinRulesOfRoot(root) {
		if !isCNFromGlobalRule(rule) {
			continue
		}
		ms := realmJoinRuleModels(rule)
		if len(ms) == 0 {
			st.catchAll = true
			continue
		}
		for _, m := range ms {
			st.models[strings.ToLower(m)] = true
		}
	}
	return st
}
