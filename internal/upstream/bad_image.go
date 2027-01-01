// bad_image.go 上游因单张坏图（典型：1x1 占位 PNG / unsupported_image_format）
// 拒绝整条 chat 请求时，按错误体给出的 messages[i].content[j] 索引剥离该图片块，
// 让同号同会话重试，而不是把整轮对话以 400 判死。
//
// 背景：客户端（如 DSH）会把无法解码的图片序列化成 1x1 PNG 占位符随历史一起发来，
// 上游解析该块报 400 + unsupported_image_format；同一 body 换任何账号都失败，
// 正确修法是删掉这一个坏块并重试，其余消息与图片完整保留。
//
// 字节级最小修改：只重写目标 content 数组与所在的 message/messages 元素，
// 顶层其它字段和非目标消息的字节原样保留，避免破坏账号级前缀缓存。
package upstream

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

const badImageMarker = "unsupported_image_format"

var badImageParamRe = regexp.MustCompile(`messages\[(\d+)\]\.content\[(\d+)\]`)

// unwrapErrorMessage 把嵌套的 {"error":{"message":"<json string>"}} 剥到最里层字符串，
// 最多 3 层，与上游多层错误信封兼容。
func unwrapErrorMessage(raw string) string {
	text := raw
	for i := 0; i < 3; i++ {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &obj); err != nil {
			break
		}
		em, ok := obj["error"]
		if !ok {
			break
		}
		var errObj map[string]json.RawMessage
		if err := json.Unmarshal(em, &errObj); err != nil {
			break
		}
		msgRaw, ok := errObj["message"]
		if !ok {
			break
		}
		var msg string
		if err := json.Unmarshal(msgRaw, &msg); err != nil {
			break
		}
		text = msg
	}
	return text
}

// IsBadImageFormat 判定上游 400 错误体是否由坏图块引起。
func IsBadImageFormat(body string) bool {
	if body == "" {
		return false
	}
	if strings.Contains(body, badImageMarker) {
		return true
	}
	return strings.Contains(unwrapErrorMessage(body), badImageMarker)
}

// BadImageParam 从错误体中提取 messages[N].content[M] 索引（原样数字字符串）。
func BadImageParam(body string) (msgIdx, partIdx int, ok bool) {
	re := badImageParamRe.FindStringSubmatch(body)
	if re == nil {
		re = badImageParamRe.FindStringSubmatch(unwrapErrorMessage(body))
	}
	if re == nil {
		return 0, 0, false
	}
	m, err1 := strconv.Atoi(re[1])
	c, err2 := strconv.Atoi(re[2])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return m, c, true
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	return i
}

// scanJSONString 返回 JSON 字符串值（含引号）的起止位置。
func scanJSONString(b []byte, i int) (int, int, bool) {
	if i >= len(b) || b[i] != '"' {
		return 0, 0, false
	}
	start := i
	i++
	for i < len(b) {
		switch b[i] {
		case '\\':
			i += 2
		case '"':
			return start, i + 1, true
		default:
			i++
		}
	}
	return 0, 0, false
}

// scanJSONValue 返回从 i 开始的一个完整 JSON 值的结束位置（不含尾随空格）。
func scanJSONValue(b []byte, i int) (int, bool) {
	i = skipJSONSpace(b, i)
	if i >= len(b) {
		return 0, false
	}
	switch b[i] {
	case '"':
		_, end, ok := scanJSONString(b, i)
		return end, ok
	case '{', '[':
		open := b[i]
		close := byte('}')
		if open == '[' {
			close = ']'
		}
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				_, end, ok := scanJSONString(b, j)
				if !ok {
					return 0, false
				}
				j = end - 1
			case open:
				depth++
			case close:
				depth--
				if depth == 0 {
					return j + 1, true
				}
			}
		}
		return 0, false
	default:
		j := i
		for j < len(b) && !strings.ContainsRune(" \t\r\n,]}", rune(b[j])) {
			j++
		}
		return j, j > i
	}
}

// jsonObjectField 定位 JSON 对象顶层键 key 的值区间 [start, end)。
func jsonObjectField(b []byte, key string) (int, int, bool) {
	b = bytes.TrimSpace(b)
	if len(b) < 2 || b[0] != '{' {
		return 0, 0, false
	}
	i := skipJSONSpace(b, 1)
	for i < len(b) {
		if b[i] == '}' {
			return 0, 0, false
		}
		ks, ke, ok := scanJSONString(b, i)
		if !ok {
			return 0, 0, false
		}
		var k string
		if err := json.Unmarshal(b[ks:ke], &k); err != nil {
			return 0, 0, false
		}
		i = skipJSONSpace(b, ke)
		if i >= len(b) || b[i] != ':' {
			return 0, 0, false
		}
		vs := skipJSONSpace(b, i+1)
		ve, ok := scanJSONValue(b, i+1)
		if !ok {
			return 0, 0, false
		}
		if k == key {
			return vs, ve, true
		}
		i = skipJSONSpace(b, ve)
		if i < len(b) && b[i] == ',' {
			i = skipJSONSpace(b, i+1)
		} else {
			break
		}
	}
	return 0, 0, false
}

// jsonArrayElems 返回 JSON 数组各元素的原始字节区间。
func jsonArrayElems(b []byte) ([][2]int, bool) {
	b = bytes.TrimSpace(b)
	if len(b) < 2 || b[0] != '[' {
		return nil, false
	}
	var out [][2]int
	i := skipJSONSpace(b, 1)
	for i < len(b) && b[i] != ']' {
		end, ok := scanJSONValue(b, i)
		if !ok {
			return nil, false
		}
		out = append(out, [2]int{i, end})
		i = skipJSONSpace(b, end)
		if i < len(b) && b[i] == ',' {
			i = skipJSONSpace(b, i+1)
		} else {
			break
		}
	}
	return out, true
}

// spliceJSONArray 把数组 raw 的第 idx 个元素替换为 replacement（空则删除）；
// 其它元素保持原始字节不变。
func spliceJSONArray(raw []byte, idx int, replacement []byte) ([]byte, bool) {
	elems, ok := jsonArrayElems(raw)
	if !ok || idx < 0 || idx >= len(elems) {
		return nil, false
	}
	parts := make([][]byte, 0, len(elems))
	for k, e := range elems {
		if k == idx {
			if len(replacement) == 0 {
				continue
			}
			parts = append(parts, replacement)
		} else {
			parts = append(parts, raw[e[0]:e[1]])
		}
	}
	out := append([]byte{'['}, bytes.Join(parts, []byte{','})...)
	out = append(out, ']')
	return out, json.Valid(out)
}

// replaceSubspan 把 raw[s:e] 替换为 repl，保持两侧字节不变。
func replaceSubspan(raw []byte, s, e int, repl []byte) []byte {
	out := make([]byte, 0, len(raw)-(e-s)+len(repl))
	out = append(out, raw[:s]...)
	out = append(out, repl...)
	out = append(out, raw[e:]...)
	return out
}

// isImageContentPart 判定 content 块是否为图片（type 字段含 "image"）。
func isImageContentPart(raw []byte) bool {
	s, e, ok := jsonObjectField(raw, "type")
	if !ok {
		return false
	}
	var typ string
	if err := json.Unmarshal(raw[s:e], &typ); err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(typ), "image")
}

// stripImageFromReq 从请求体删除指定 message/part（0-based）中的图片块。
// 只接受目标确实是图片块，避免误删文本；删除后若 content 为空则补一段占位文本
// （上游拒绝空 content 数组）。
func stripImageFromReq(req []byte, mi, ci int) ([]byte, bool) {
	ms, me, ok := jsonObjectField(req, "messages")
	if !ok {
		return nil, false
	}
	msgs, ok := jsonArrayElems(req[ms:me])
	if !ok || mi < 0 || mi >= len(msgs) {
		return nil, false
	}
	msgRaw := req[ms+msgs[mi][0] : ms+msgs[mi][1]]
	cs, ce, ok := jsonObjectField(msgRaw, "content")
	if !ok {
		return nil, false
	}
	parts, ok := jsonArrayElems(msgRaw[cs:ce])
	if !ok || ci < 0 || ci >= len(parts) {
		return nil, false
	}
	partRaw := msgRaw[cs+parts[ci][0] : cs+parts[ci][1]]
	if !isImageContentPart(partRaw) {
		return nil, false
	}
	var repl []byte
	if len(parts) == 1 {
		repl = []byte(`[{"type":"text","text":"(image removed)"}]`)
	} else {
		var ok bool
		repl, ok = spliceJSONArray(msgRaw[cs:ce], ci, nil)
		if !ok {
			return nil, false
		}
	}
	newMsg := replaceSubspan(msgRaw, cs, ce, repl)
	newMsgs, ok := spliceJSONArray(req[ms:me], mi, newMsg)
	if !ok {
		return nil, false
	}
	out := replaceSubspan(req, ms, me, newMsgs)
	if !json.Valid(out) {
		return nil, false
	}
	return out, true
}

// stripFirstImage 兜底：删请求体中第一个图片块（错误体没给出可用索引时）。
func stripFirstImage(req []byte) ([]byte, bool) {
	ms, me, ok := jsonObjectField(req, "messages")
	if !ok {
		return nil, false
	}
	msgs, ok := jsonArrayElems(req[ms:me])
	if !ok {
		return nil, false
	}
	for mi := range msgs {
		msgRaw := req[ms+msgs[mi][0] : ms+msgs[mi][1]]
		cs, ce, ok := jsonObjectField(msgRaw, "content")
		if !ok {
			continue
		}
		parts, ok := jsonArrayElems(msgRaw[cs:ce])
		if !ok {
			continue
		}
		for ci := range parts {
			if isImageContentPart(msgRaw[cs+parts[ci][0] : cs+parts[ci][1]]) {
				return stripImageFromReq(req, mi, ci)
			}
		}
	}
	return nil, false
}

// StripBadImagePart 按上游错误体剥离坏图块，返回修复后的请求体。
//
// 索引兼容两种约定：先按 0-based 试，再按 1-based 试（错误文案的编号在不同
// 上游版本里不一致）；两者都指不到图片块时兜底删第一张图。这样既精准又不会
// 把正常文本段删掉。
func StripBadImagePart(req []byte, errBody string) ([]byte, bool) {
	if !IsBadImageFormat(errBody) || !json.Valid(req) {
		return nil, false
	}
	if m, c, ok := BadImageParam(errBody); ok {
		if out, ok := stripImageFromReq(req, m, c); ok {
			return out, true
		}
		if m > 0 && c > 0 {
			if out, ok := stripImageFromReq(req, m-1, c-1); ok {
				return out, true
			}
		}
	}
	return stripFirstImage(req)
}
