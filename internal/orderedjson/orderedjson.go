// Package orderedjson 保序 JSON 序列化：对齐官方客户端 Node JSON.stringify 的形态。
//
// 背景（workbuddy 5.13.1 CLI 本地抓包，2026-12-18）：官方 chat 请求体的对象键是
// **插入序**（顶层 model/messages/temperature/max_tokens/stream/stream_options/…），
// `<` `>` `&` 原样输出；网关出站走 encoding/json 的 map[string]any → json.Marshal，
// 键被按字典序重排、HTML 字符被转义成 < 等——两处都是可判别的传输形态差异。
//
// 本包提供 Marshal(src, v)：以原始请求体 src 的键序为准输出改写后的值 v。
//   - 对象：先按 src 里的键序输出 v 里仍存在的键，src 里没有的新键追加在末尾；
//   - 数组：元素按「签名」对齐（对象取 role/type 字段值，其它按标量类型），
//     改写过长度/顺序的消息列表（裁剪历史、补 system、tool 配对重排）仍能找回
//     对应元素的原键序；
//   - 新增键的顺序：顶层走 canonicalKeyOrder（对齐 5.13.1 官方 chat body 的键序），
//     其余对象按字典序——固定规则保证同输入同输出（前缀缓存可命中）；
//   - 字符串：不转义 HTML 字符（< > &），不转义 U+2028/U+2029（Node 也不转义）；
//   - 其余（数字/布尔/null）与 encoding/json 一致；src 不可解析时退化为纯字典序。
package orderedjson

import (
	"bytes"
	"encoding/json"
	"sort"
)

// node 是 src 里一个 JSON 值的「顺序视图」：对象记键序，数组记元素节点。
type node struct {
	keys  []string
	kids  map[string]*node
	elems []*node
	sig   string // 对齐签名：对象的 role/type 字符串值；标量取类型标签
}

// 对象键序只对「带 role/type 或顶层候选键」的对象有意义；其余对象（tool 参数
// properties、嵌套数据）记一个空节点即可——节省内存与时间，输出时退回落字典序。

// 标量节点无内部结构，全包共用两个只读单例（长字符串内容不产生任何分配）。
var (
	scalarString = &node{sig: "s"}
	scalarNumber = &node{sig: "n"}
)

// Marshal 把 v 序列化为 JSON，对象键序优先跟随 src。src 为空/不可解析时退回字典序。
func Marshal(src []byte, v any) []byte {
	var buf bytes.Buffer
	if len(src) > 0 {
		buf.Grow(len(src) + 64)
	}
	writeValue(&buf, v, parse(src))
	return buf.Bytes()
}

// parse 构建 src 的顺序视图。任何语法不完整都返回 nil（调用方回落字典序）。
func parse(src []byte) *node {
	if len(src) == 0 {
		return nil
	}
	n, i, ok := parseValue(src, skipSpace(src, 0))
	if !ok {
		return nil
	}
	if skipSpace(src, i) != len(src) {
		return nil
	}
	return n
}

// parseValue 解析 b[i] 处的值，返回其顺序视图与结束偏移。标量返回的 node 只带 sig。
func parseValue(b []byte, i int) (*node, int, bool) {
	if i >= len(b) {
		return nil, i, false
	}
	switch b[i] {
	case '{':
		n := &node{kids: map[string]*node{}}
		i = skipSpace(b, i+1)
		if i < len(b) && b[i] == '}' {
			return n, i + 1, true
		}
		for {
			i = skipSpace(b, i)
			key, next, ok := readKey(b, i)
			if !ok {
				return nil, i, false
			}
			i = skipSpace(b, next)
			if i >= len(b) || b[i] != ':' {
				return nil, i, false
			}
			vstart := skipSpace(b, i+1)
			child, after, ok := parseValue(b, vstart)
			if !ok {
				return nil, after, false
			}
			n.keys = append(n.keys, key)
			n.kids[key] = child
			if n.sig == "" && (key == "role" || key == "type") && vstart < len(b) && b[vstart] == '"' {
				if s, _, ok := readStr(b, vstart); ok {
					n.sig = s
				}
			}
			i = skipSpace(b, after)
			if i >= len(b) {
				return nil, i, false
			}
			switch b[i] {
			case ',':
				i++
			case '}':
				return n, i + 1, true
			default:
				return nil, i, false
			}
		}
	case '[':
		n := &node{}
		i = skipSpace(b, i+1)
		if i < len(b) && b[i] == ']' {
			return n, i + 1, true
		}
		for {
			child, after, ok := parseValue(b, skipSpace(b, i))
			if !ok {
				return nil, after, false
			}
			n.elems = append(n.elems, child)
			i = skipSpace(b, after)
			if i >= len(b) {
				return nil, i, false
			}
			switch b[i] {
			case ',':
				i++
			case ']':
				return n, i + 1, true
			default:
				return nil, i, false
			}
		}
	case '"':
		end, ok := skipString(b, i)
		if !ok {
			return nil, end, false
		}
		return scalarString, end, true
	default:
		j := i
		for j < len(b) {
			switch b[j] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				if j == i {
					return nil, j, false
				}
				return scalarNumber, j, true
			}
			j++
		}
		if j == i {
			return nil, j, false
		}
		return scalarNumber, j, true
	}
}

func skipSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func skipString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	j := i + 1
	for j < len(b) {
		switch b[j] {
		case '\\':
			j += 2
			continue
		case '"':
			return j + 1, true
		}
		j++
	}
	return j, false
}

// readKey 读对象键并返回解码后的字符串（含转义的键走 json.Unmarshal 解转义）。
func readKey(b []byte, i int) (string, int, bool) {
	end, ok := skipString(b, i)
	if !ok {
		return "", i, false
	}
	raw := b[i+1 : end-1]
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw), end, true
	}
	var s string
	if err := json.Unmarshal(b[i:end], &s); err != nil {
		return "", end, false
	}
	return s, end, true
}

// readStr 读一个字符串值（含转义时走 json.Unmarshal）。
func readStr(b []byte, i int) (string, int, bool) {
	end, ok := skipString(b, i)
	if !ok {
		return "", i, false
	}
	raw := b[i+1 : end-1]
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw), end, true
	}
	var s string
	if err := json.Unmarshal(b[i:end], &s); err != nil {
		return "", end, false
	}
	return s, end, true
}

// canonicalKeyOrder 新增顶层字段的追加顺序（对齐 5.13.1 官方 chat body 的键序：
// model/messages/tools/temperature/max_tokens/stream/stream_options/reasoning_effort/
// verbosity/extra_vars/cache_retention/reasoning_summary）。不在表里的新键按字典序
// 排在最后——固定规则保证同输入同输出（前缀缓存可命中），也让两遍改写与单遍改写
// 的字节结果一致（TestPrepareBodyCacheKeyEquivalence）。
var canonicalKeyOrder = []string{
	"model", "messages", "tools", "temperature", "max_tokens",
	"stream", "stream_options", "reasoning_effort", "verbosity",
	"extra_vars", "cache_retention", "reasoning_summary",
	"thinking", "prompt_cache_key",
}

// keyRank 返回键在 canonicalKeyOrder 里的名次；不在表里返回 len(表)。
func keyRank(k string) int {
	for i, c := range canonicalKeyOrder {
		if c == k {
			return i
		}
	}
	return len(canonicalKeyOrder)
}

// sortExtras 把 src 里没有的键按 canonicalKeyOrder 排序（同秩字典序）。
func sortExtras(keys []string) {
	sort.Slice(keys, func(i, j int) bool {
		ri, rj := keyRank(keys[i]), keyRank(keys[j])
		if ri != rj {
			return ri < rj
		}
		return keys[i] < keys[j]
	})
}

// 无 src 顺序信息时的对象键序（对齐 5.13.1 官方抓包的消息/工具/函数形态）。
var (
	userMsgOrder = []string{"role", "content", "agent", "conversationRequestId", "startsNewUserRequest"}
	asstMsgOrder = []string{
		"role", "content", "tool_calls", "conversationRequestId", "messageId", "stepSeq",
		"model", "requestModelId", "requestModelName", "traceId", "rawUsage", "agent",
		"codebuddy.ai/toolMode", "usage", "reasoning", "reasoning_content",
	}
	toolMsgOrder = []string{
		"role", "tool_call_id", "content", "conversationRequestId", "messageId", "stepSeq",
		"agent", "model", "requestModelId", "requestModelName", "traceId",
	}
	toolOrder     = []string{"type", "function", "name", "description", "parameters", "strict"}
	functionOrder = []string{"name", "description", "parameters", "strict"}
)

// objectOrder 返回某对象（无 src 顺序信息时）的键序表；nil = 无特定顺序（按字典序）。
func objectOrder(m map[string]any) []string {
	if role, ok := m["role"].(string); ok {
		switch role {
		case "user":
			return userMsgOrder
		case "assistant":
			return asstMsgOrder
		case "tool":
			return toolMsgOrder
		default:
			return userMsgOrder
		}
	}
	if _, hasFn := m["function"]; hasFn {
		return toolOrder
	}
	if _, hasName := m["name"]; hasName {
		if _, hasDesc := m["description"]; hasDesc {
			return functionOrder
		}
	}
	if _, hasModel := m["model"]; hasModel {
		return canonicalKeyOrder
	}
	return nil
}

// sortKeysForObject 按 objectOrder 排序无 src 顺序信息的对象键（未列入的按字典序排后）。
func sortKeysForObject(m map[string]any, keys []string) {
	order := objectOrder(m)
	if order == nil {
		sort.Strings(keys)
		return
	}
	rank := func(k string) int {
		for i, o := range order {
			if o == k {
				return i
			}
		}
		return len(order)
	}
	sort.Slice(keys, func(i, j int) bool {
		ri, rj := rank(keys[i]), rank(keys[j])
		if ri != rj {
			return ri < rj
		}
		return keys[i] < keys[j]
	})
}

func writeValue(buf *bytes.Buffer, v any, n *node) {
	switch x := v.(type) {
	case map[string]any:
		writeObject(buf, x, n)
	case map[string]json.RawMessage:
		writeRawObject(buf, x, n)
	case []any:
		writeArray(buf, x, n)
	case []map[string]any:
		elems := make([]any, len(x))
		for i := range x {
			elems[i] = x[i]
		}
		writeArray(buf, elems, n)
	case []string:
		elems := make([]any, len(x))
		for i := range x {
			elems[i] = x[i]
		}
		writeArray(buf, elems, n)
	case json.RawMessage:
		writeRaw(buf, x)
	case string:
		writeString(buf, x)
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	default:
		// 数字（float64 / int64 / json.Number…）与其余类型交给 encoding/json，
		// 数字格式与 ES6 对齐（Go 的 encoding/json 已按该口径输出）。
		b, err := json.Marshal(x)
		if err != nil {
			buf.WriteString("null")
			return
		}
		buf.Write(b)
	}
}

func writeObject(buf *bytes.Buffer, m map[string]any, n *node) {
	if len(m) == 0 {
		buf.WriteString("{}")
		return
	}
	buf.WriteByte('{')
	first := true
	written := 0
	var seen map[string]bool
	if n != nil && len(n.keys) > 0 {
		seen = make(map[string]bool, len(m))
		for _, k := range n.keys {
			v, ok := m[k]
			if !ok || seen[k] {
				continue
			}
			seen[k] = true
			writeMember(buf, k, v, n.kids[k], first)
			first = false
			written++
		}
	}
	if written < len(m) {
		rest := make([]string, 0, len(m)-written)
		for k := range m {
			if !seen[k] {
				rest = append(rest, k)
			}
		}
		if seen == nil {
			sortKeysForObject(m, rest)
		} else {
			sortExtras(rest)
		}
		for _, k := range rest {
			writeMember(buf, k, m[k], nil, first)
			first = false
		}
	}
	buf.WriteByte('}')
}

func writeRawObject(buf *bytes.Buffer, m map[string]json.RawMessage, n *node) {
	if len(m) == 0 {
		buf.WriteString("{}")
		return
	}
	buf.WriteByte('{')
	first := true
	written := 0
	var seen map[string]bool
	if n != nil && len(n.keys) > 0 {
		seen = make(map[string]bool, len(m))
		for _, k := range n.keys {
			v, ok := m[k]
			if !ok || seen[k] {
				continue
			}
			seen[k] = true
			writeMember(buf, k, v, n.kids[k], first)
			first = false
			written++
		}
	}
	if written < len(m) {
		rest := make([]string, 0, len(m)-written)
		for k := range m {
			if !seen[k] {
				rest = append(rest, k)
			}
		}
		sortExtras(rest)
		for _, k := range rest {
			writeMember(buf, k, m[k], nil, first)
			first = false
		}
	}
	buf.WriteByte('}')
}

func writeMember(buf *bytes.Buffer, k string, v any, child *node, first bool) {
	if !first {
		buf.WriteByte(',')
	}
	writeString(buf, k)
	buf.WriteByte(':')
	writeValue(buf, v, child)
}

// writeArray 输出数组。元素与 src 的对应按「签名」做游标匹配：长度一致时按下标，
// 长度/顺序变过（裁剪历史、补 system、tool 配对重排）时从游标起找下一个同签名
// 的 src 元素——消息对象签名 = role，工具对象签名 = type。找不到则无顺序信息。
func writeArray(buf *bytes.Buffer, a []any, n *node) {
	buf.WriteByte('[')
	var srcElems []*node
	if n != nil {
		srcElems = n.elems
	}
	cursor := 0
	for i, el := range a {
		if i > 0 {
			buf.WriteByte(',')
		}
		var child *node
		if srcElems != nil {
			sig := valueSig(el)
			if sig == "" {
				if i < len(srcElems) {
					child = srcElems[i]
				}
			} else {
				for j := cursor; j < len(srcElems); j++ {
					if srcElems[j] != nil && srcElems[j].sig == sig {
						child = srcElems[j]
						cursor = j + 1
						break
					}
				}
			}
		}
		writeValue(buf, el, child)
	}
	buf.WriteByte(']')
}

// valueSig 计算输出值用于对齐的签名，与 parseValue 里 node.sig 的口径一致：
// 对象取 role/type 字符串值，字符串取 "s"，其它标量取 "n"，容器取 ""（不参与）。
func valueSig(v any) string {
	switch x := v.(type) {
	case map[string]any:
		if s, ok := x["role"].(string); ok {
			return s
		}
		if s, ok := x["type"].(string); ok {
			return s
		}
		return ""
	case map[string]json.RawMessage:
		return ""
	case string:
		return "s"
	case nil, bool, float64, float32, int, int64, int32, json.Number:
		return "n"
	default:
		return ""
	}
}

func writeRaw(buf *bytes.Buffer, raw json.RawMessage) {
	if len(raw) == 0 {
		buf.WriteString("null")
		return
	}
	buf.Write(raw)
}

// writeString 输出一个 JSON 字符串：编码沿用 encoding/json，但把 Go 默认的 HTML 转义
// （< > &）与 U+2028/U+2029 还原成原字符——Node JSON.stringify 不做这些转义。
// 扫描按转义对（\\）成对前进，所以字面量 `<`（编码为 <）不会被误替换。
func writeString(buf *bytes.Buffer, s string) {
	b, err := json.Marshal(s)
	if err != nil {
		buf.WriteString(`""`)
		return
	}
	for i := 0; i < len(b); {
		if b[i] == '\\' && i+1 < len(b) {
			if b[i+1] == 'u' && i+6 <= len(b) {
				switch string(b[i+2 : i+6]) {
				case "003c":
					buf.WriteByte('<')
					i += 6
					continue
				case "003e":
					buf.WriteByte('>')
					i += 6
					continue
				case "0026":
					buf.WriteByte('&')
					i += 6
					continue
				case "2028":
					buf.WriteString(" ")
					i += 6
					continue
				case "2029":
					buf.WriteString(" ")
					i += 6
					continue
				}
			}
			buf.Write(b[i : i+2])
			i += 2
			continue
		}
		buf.WriteByte(b[i])
		i++
	}
}
