// turing_pure.go 纯协议级图灵盾 v3 设备令牌（零第三方依赖）。
//
// 移植自 NandaNg314/free-llm-router 的 src/server/turing-pure.ts（MIT）：
//  1. 向 https://tdid.m.qq.com/tmf 发 JCE + XXTEA + RSA 会话请求（cmd 8123 / subcmd 18123），
//     换服务端下发的 tokenB 与会话密钥 fKey；zlib + XXTEA 加密、RSA 包裹随机密钥；
//  2. tokenB 有效期内本地拼 m 结构（XXTEA，密钥 = 常量前缀 + 时间戳），后缀用
//     SHA256(fKey) AES-256-CBC 加密设备画像，拼成 v3:<b64>#0#<b64>（纯本地计算）；
//  3. cmd 8117 / subcmd 18117 按账号申领设备标识 K28（SP "101"），TTL 服务端下发。
//
// 安全纪律：令牌明文 / tokenB / fKey 绝不写日志。
package upstream

import (
	"bytes"
	"compress/zlib"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	turingServerURL         = "https://tdid.m.qq.com/tmf"
	turingChannelDefault    = "109144"
	turingSDKVersionCode    = 209312
	turingAppIDLabel        = "EP_TuringMM"
	turingMaxInflateBytes   = 256 * 1024
	turingMaxResponseBytes  = 256 * 1024
	turingMaxJCEDepth       = 32
	turingMaxJCECollection  = 65536
	turingSessionTimeout    = 20 * time.Second
	turingKeyVersionStr     = "v2.93.12"
	turingKeyVersionHmacKey = "DBCED5407B6C91FB"
)

// 图灵 RSA 公钥（SPKI DER，base64），仅用于加密会话随机密钥（公开非秘密）。
const turingRSAPubKeyB64 = "MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAtAg68zSoKYYQn13AFxhZO0a010h83/sa/u8r7do4u8E4FtBZq1HL5sQK6tM5eO6x/" +
	"wjMDLSQWy1tZmfnmGUVLBBH9Ofsq387Nm2sL3IusyH47pO2o6AEsXjJNVkq0jXwuLTBFe117btxtXdZosOt9Tlimknwbk6T1g6qCqlguIGMf6/" +
	"iAS020FPcSneCP2uCeAi60+Yykld+wU+dK4uaPRUQWWUfOnI/Nh5D5afrjKg26xDNVkWPWqTnzcxHXvlHeI78vt4z4NUdIS+DzJKPSeXg+/vjozg" +
	"9i48r/V/GERAzEWq65+o3R/50690/9+49s4Yb5e4zgLdS1gMY4y4epQIDAQAB"

// v3 外层 XXTEA 24 字节密钥前缀（原生 f2.F 常量）。
var turingV3KeyPrefix = []byte{72, 116, 73, 115, 33, 111, 77, 42, 52, 100, 52, 122, 99, 68, 102, 94}

const randAlnumChars = "0123456789abcdefghijklmnopqrstUVwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

func randAlnum(n int) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(randAlnumChars)))
	for i := range b {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			b[i] = randAlnumChars[0]
			continue
		}
		b[i] = randAlnumChars[v.Int64()]
	}
	return string(b)
}

// ---------------- XXTEA ----------------

func xxteaKeyWords(key []byte) []uint32 {
	k := key
	if len(key) > 16 {
		h := md5.Sum(key)
		k = h[:]
	}
	n := len(k) / 4
	if len(k)%4 != 0 {
		n++
	}
	if n < 4 {
		n = 4
	}
	buf := make([]byte, n*4)
	copy(buf, k)
	out := make([]uint32, n)
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(buf[i*4:])
	}
	return out
}

func xxteaMX(z, y, sum, k uint32) uint32 {
	a := (z>>5 ^ y<<2) + (y>>3 ^ z<<4)
	b := (sum ^ y) + (k ^ z)
	return a ^ b
}

func xxteaEncrypt(data, key []byte) []byte {
	n := len(data)/4 + 2
	if len(data)%4 == 0 {
		n = len(data)/4 + 1
	}
	buf := make([]byte, n*4)
	copy(buf, data)
	binary.LittleEndian.PutUint32(buf[(n-1)*4:], uint32(len(data)))
	v := make([]uint32, n)
	for i := range v {
		v[i] = binary.LittleEndian.Uint32(buf[i*4:])
	}
	k := xxteaKeyWords(key)
	z := v[n-1]
	var sum uint32
	for rounds := 52/n + 6; rounds > 0; rounds-- {
		sum += 0x9E3779B9
		e := (sum >> 2) & 3
		for p := 0; p < n-1; p++ {
			y := v[p+1]
			v[p] += xxteaMX(z, y, sum, k[(uint32(p)&3)^e])
			z = v[p]
		}
		y := v[0]
		v[n-1] += xxteaMX(z, y, sum, k[(uint32(n-1)&3)^e])
		z = v[n-1]
	}
	out := make([]byte, n*4)
	for i := range v {
		binary.LittleEndian.PutUint32(out[i*4:], v[i])
	}
	return out
}

func xxteaDecrypt(data, key []byte) ([]byte, bool) {
	if len(data) < 8 || len(data)%4 != 0 {
		return nil, false
	}
	n := len(data) / 4
	v := make([]uint32, n)
	for i := range v {
		v[i] = binary.LittleEndian.Uint32(data[i*4:])
	}
	k := xxteaKeyWords(key)
	length := n - 1
	y := v[0]
	rounds := 52/n + 6
	sum := uint32(rounds) * 0x9E3779B9
	for r := 0; r < rounds; r++ {
		e := (sum >> 2) & 3
		for p := length; p > 0; p-- {
			z := v[p-1]
			v[p] -= xxteaMX(z, y, sum, k[(uint32(p)&3)^e])
			y = v[p]
		}
		z := v[length]
		v[0] -= xxteaMX(z, y, sum, k[e])
		y = v[0]
		sum -= 0x9E3779B9
	}
	i15 := v[length]
	if i15 > uint32(length*4) {
		return nil, false
	}
	out := make([]byte, length*4)
	for i := 0; i < length; i++ {
		binary.LittleEndian.PutUint32(out[i*4:], v[i])
	}
	return out[:i15], true
}

// ---------------- JCE 编码 ----------------

type jceWriter struct{ b []byte }

func (w *jceWriter) head(typ, tag int) {
	if tag < 15 {
		w.b = append(w.b, byte(((tag&0xF)<<4)|(typ&0xF)))
		return
	}
	w.b = append(w.b, byte(0xF0|(typ&0xF)), byte(tag&0xFF))
}

func (w *jceWriter) wByte(v int, tag int) {
	if v == 0 {
		w.head(12, tag)
		return
	}
	w.head(0, tag)
	w.b = append(w.b, byte(int8(v)))
}

func (w *jceWriter) wShort(v int, tag int) {
	if v >= -128 && v <= 127 {
		w.wByte(v, tag)
		return
	}
	w.head(1, tag)
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], uint16(int16(v)))
	w.b = append(w.b, b[:]...)
}

func (w *jceWriter) wInt(v int32, tag int) {
	if v >= -128 && v <= 127 {
		w.wByte(int(v), tag)
		return
	}
	if v >= -32768 && v <= 32767 {
		w.wShort(int(v), tag)
		return
	}
	w.head(2, tag)
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(v))
	w.b = append(w.b, b[:]...)
}

func (w *jceWriter) wLong(v int64, tag int) {
	if v >= -128 && v <= 127 {
		w.wByte(int(v), tag)
		return
	}
	if v >= -32768 && v <= 32767 {
		w.wShort(int(v), tag)
		return
	}
	if v >= -2147483648 && v <= 2147483647 {
		w.wInt(int32(v), tag)
		return
	}
	w.head(3, tag)
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	w.b = append(w.b, b[:]...)
}

func (w *jceWriter) wStr(s string, tag int) {
	b := []byte(s)
	if len(b) < 256 {
		w.head(6, tag)
		w.b = append(w.b, byte(len(b)))
	} else {
		w.head(7, tag)
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(b)))
		w.b = append(w.b, l[:]...)
	}
	w.b = append(w.b, b...)
}

func (w *jceWriter) wBytes(data []byte, tag int) {
	if data == nil {
		return
	}
	w.head(13, tag)
	w.head(0, 0)
	w.wInt(int32(len(data)), 0)
	w.b = append(w.b, data...)
}

func (w *jceWriter) wStructBegin(tag int) { w.head(10, tag) }
func (w *jceWriter) wStructEnd()          { w.head(11, 0) }
func (w *jceWriter) wMapBegin(tag int)    { w.head(8, tag) }

// ---------------- JCE 解码 ----------------

// jcePair 一张 JCE map 的键值对。
type jcePair struct {
	K, V any
}

type jceReader struct {
	b []byte
	p int
}

func (r *jceReader) ensure(n int) error {
	if n < 0 || r.p+n > len(r.b) {
		return fmt.Errorf("jce out of bounds: pos=%d need=%d len=%d", r.p, n, len(r.b))
	}
	return nil
}

func (r *jceReader) readHead() (typ, tag int, err error) {
	if err = r.ensure(1); err != nil {
		return 0, 0, err
	}
	h := r.b[r.p]
	r.p++
	tag = int(h>>4) & 0xF
	typ = int(h) & 0xF
	if tag == 15 {
		if err = r.ensure(1); err != nil {
			return 0, 0, err
		}
		tag = int(r.b[r.p])
		r.p++
	}
	return typ, tag, nil
}

func (r *jceReader) readIntVal(typ int) (int64, error) {
	switch typ {
	case 0:
		if err := r.ensure(1); err != nil {
			return 0, err
		}
		v := int64(int8(r.b[r.p]))
		r.p++
		return v, nil
	case 1:
		if err := r.ensure(2); err != nil {
			return 0, err
		}
		v := int64(int16(binary.BigEndian.Uint16(r.b[r.p:])))
		r.p += 2
		return v, nil
	case 2:
		if err := r.ensure(4); err != nil {
			return 0, err
		}
		v := int64(int32(binary.BigEndian.Uint32(r.b[r.p:])))
		r.p += 4
		return v, nil
	case 3:
		if err := r.ensure(8); err != nil {
			return 0, err
		}
		v := int64(binary.BigEndian.Uint64(r.b[r.p:]))
		r.p += 8
		return v, nil
	case 12:
		return 0, nil
	}
	return 0, fmt.Errorf("expected int type %d", typ)
}

func (r *jceReader) readBody(typ, depth int) (any, error) {
	if depth > turingMaxJCEDepth {
		return nil, errors.New("jce max nesting depth exceeded")
	}
	switch typ {
	case 0, 1, 2, 3, 12:
		return r.readIntVal(typ)
	case 4:
		if err := r.ensure(4); err != nil {
			return nil, err
		}
		v := binary.BigEndian.Uint32(r.b[r.p:])
		r.p += 4
		return v, nil
	case 5:
		if err := r.ensure(8); err != nil {
			return nil, err
		}
		v := binary.BigEndian.Uint64(r.b[r.p:])
		r.p += 8
		return v, nil
	case 6, 7:
		var n int
		if typ == 6 {
			if err := r.ensure(1); err != nil {
				return nil, err
			}
			n = int(r.b[r.p])
			r.p++
		} else {
			if err := r.ensure(4); err != nil {
				return nil, err
			}
			n = int(binary.BigEndian.Uint32(r.b[r.p:]))
			r.p += 4
		}
		if err := r.ensure(n); err != nil {
			return nil, err
		}
		s := string(r.b[r.p : r.p+n])
		r.p += n
		return s, nil
	case 13:
		if _, _, err := r.readHead(); err != nil {
			return nil, err
		}
		t1, _, err := r.readHead()
		if err != nil {
			return nil, err
		}
		size, err := r.readIntVal(t1)
		if err != nil {
			return nil, err
		}
		if size < 0 {
			return nil, fmt.Errorf("invalid jce bytes length %d", size)
		}
		if err := r.ensure(int(size)); err != nil {
			return nil, err
		}
		d := append([]byte(nil), r.b[r.p:r.p+int(size)]...)
		r.p += int(size)
		return d, nil
	case 10:
		f, err := r.readFields(true, depth+1)
		if err != nil {
			return nil, err
		}
		return f, nil
	case 9:
		t1, _, err := r.readHead()
		if err != nil {
			return nil, err
		}
		size, err := r.readIntVal(t1)
		if err != nil {
			return nil, err
		}
		if size < 0 || size > turingMaxJCECollection {
			return nil, fmt.Errorf("invalid jce list length %d", size)
		}
		items := make([]any, 0, size)
		for i := int64(0); i < size; i++ {
			before := r.p
			it, _, err := r.readHead()
			if err != nil {
				return nil, err
			}
			v, err := r.readBody(it, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, v)
			if r.p <= before {
				return nil, errors.New("jce list cursor did not advance")
			}
		}
		return items, nil
	case 8:
		t1, _, err := r.readHead()
		if err != nil {
			return nil, err
		}
		size, err := r.readIntVal(t1)
		if err != nil {
			return nil, err
		}
		if size < 0 || size > turingMaxJCECollection {
			return nil, fmt.Errorf("invalid jce map length %d", size)
		}
		out := make([]jcePair, 0, size)
		for i := int64(0); i < size; i++ {
			before := r.p
			tk, _, err := r.readHead()
			if err != nil {
				return nil, err
			}
			k, err := r.readBody(tk, depth+1)
			if err != nil {
				return nil, err
			}
			tv, _, err := r.readHead()
			if err != nil {
				return nil, err
			}
			v, err := r.readBody(tv, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, jcePair{K: k, V: v})
			if r.p <= before {
				return nil, errors.New("jce map cursor did not advance")
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("unsupported jce typ %d", typ)
}

func (r *jceReader) readFields(inStruct bool, depth int) (map[int]any, error) {
	if depth > turingMaxJCEDepth {
		return nil, errors.New("jce max nesting depth exceeded")
	}
	fields := map[int]any{}
	for r.p < len(r.b) {
		before := r.p
		typ, tag, err := r.readHead()
		if err != nil {
			return nil, err
		}
		if typ == 11 {
			if inStruct {
				return fields, nil
			}
			continue
		}
		v, err := r.readBody(typ, depth)
		if err != nil {
			return nil, err
		}
		fields[tag] = v
		if r.p <= before {
			return nil, errors.New("jce struct cursor did not advance")
		}
	}
	return fields, nil
}

func jceDecodeFields(data []byte) (map[int]any, error) {
	r := &jceReader{b: data}
	return r.readFields(false, 0)
}

// asInt64 jce 解码得到的整数取值（不存在时为 def）。
func asInt64(v any, def int64) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case uint32:
		return int64(x)
	case uint64:
		return int64(x)
	case nil:
		return def
	}
	return def
}

// ---------------- 无损 JCE（对原生模板做字段替换，不破坏其余字节） ----------------

// jceField 无损 JCE 节点：typ 决定 val 的类型
// （0..3/12: int64；6/7/13/4/5: []byte；8: []jceMapPair；9/10: []jceField）。
type jceField struct {
	tag int
	typ int
	val any
}

// jceMapPair 一张 JCE map 的无损键值对（各自保留原 tag 与顺序）。
type jceMapPair struct {
	k, v jceField
}

var jceIntSizes = map[int]int{0: 1, 1: 2, 2: 4, 3: 8}

func lEnsure(b []byte, pos, need int) error {
	if need < 0 || pos < 0 || pos+need > len(b) {
		return fmt.Errorf("lossless jce out of bounds: pos=%d need=%d len=%d", pos, need, len(b))
	}
	return nil
}

func lReadHead(b []byte, pos int) (typ, tag, pos2 int, err error) {
	if err = lEnsure(b, pos, 1); err != nil {
		return 0, 0, 0, err
	}
	h := b[pos]
	pos++
	tag = int(h>>4) & 0xF
	typ = int(h) & 0xF
	if tag == 15 {
		if err = lEnsure(b, pos, 1); err != nil {
			return 0, 0, 0, err
		}
		tag = int(b[pos])
		pos++
	}
	return typ, tag, pos, nil
}

func lHeadBytes(typ, tag int) []byte {
	if tag < 15 {
		return []byte{byte((tag << 4) | typ)}
	}
	return []byte{byte(0xF0 | typ), byte(tag)}
}

func lReadSize(b []byte, pos int) (int, int, error) {
	typ, _, p2, err := lReadHead(b, pos)
	if err != nil {
		return 0, 0, err
	}
	if typ == 12 {
		return 0, p2, nil
	}
	width, ok := jceIntSizes[typ]
	if !ok {
		return 0, 0, fmt.Errorf("invalid lossless jce size typ %d", typ)
	}
	if err := lEnsure(b, p2, width); err != nil {
		return 0, 0, err
	}
	var sz int64
	switch width {
	case 1:
		sz = int64(int8(b[p2]))
	case 2:
		sz = int64(int16(binary.BigEndian.Uint16(b[p2:])))
	case 4:
		sz = int64(int32(binary.BigEndian.Uint32(b[p2:])))
	case 8:
		sz = int64(binary.BigEndian.Uint64(b[p2:]))
	}
	if sz < 0 {
		return 0, 0, fmt.Errorf("invalid lossless jce size %d", sz)
	}
	return int(sz), p2 + width, nil
}

func lParseSeq(b []byte, pos, depth int) ([]jceField, int, error) {
	if depth > turingMaxJCEDepth {
		return nil, 0, errors.New("lossless jce max nesting depth exceeded")
	}
	var out []jceField
	for pos < len(b) {
		if b[pos]&0xF == 11 {
			_, _, p2, err := lReadHead(b, pos)
			if err != nil {
				return nil, 0, err
			}
			return out, p2, nil
		}
		item, p2, err := lReadOne(b, pos, depth)
		if err != nil {
			return nil, 0, err
		}
		if p2 <= pos {
			return nil, 0, errors.New("lossless jce seq cursor did not advance")
		}
		out = append(out, item)
		pos = p2
	}
	return out, pos, nil
}

func lReadOne(b []byte, pos, depth int) (jceField, int, error) {
	if depth > turingMaxJCEDepth {
		return jceField{}, 0, errors.New("lossless jce max nesting depth exceeded")
	}
	typ, tag, p0, err := lReadHead(b, pos)
	if err != nil {
		return jceField{}, 0, err
	}
	if width, ok := jceIntSizes[typ]; ok {
		if err := lEnsure(b, p0, width); err != nil {
			return jceField{}, 0, err
		}
		var v int64
		switch width {
		case 1:
			v = int64(int8(b[p0]))
		case 2:
			v = int64(int16(binary.BigEndian.Uint16(b[p0:])))
		case 4:
			v = int64(int32(binary.BigEndian.Uint32(b[p0:])))
		case 8:
			v = int64(binary.BigEndian.Uint64(b[p0:]))
		}
		return jceField{tag: tag, typ: typ, val: v}, p0 + width, nil
	}
	switch typ {
	case 12:
		return jceField{tag: tag, typ: typ, val: int64(0)}, p0, nil
	case 6:
		if err := lEnsure(b, p0, 1); err != nil {
			return jceField{}, 0, err
		}
		n := int(b[p0])
		if err := lEnsure(b, p0+1, n); err != nil {
			return jceField{}, 0, err
		}
		return jceField{tag: tag, typ: typ, val: append([]byte(nil), b[p0+1:p0+1+n]...)}, p0 + 1 + n, nil
	case 7:
		if err := lEnsure(b, p0, 4); err != nil {
			return jceField{}, 0, err
		}
		n := int(binary.BigEndian.Uint32(b[p0:]))
		if err := lEnsure(b, p0+4, n); err != nil {
			return jceField{}, 0, err
		}
		return jceField{tag: tag, typ: typ, val: append([]byte(nil), b[p0+4:p0+4+n]...)}, p0 + 4 + n, nil
	case 8, 9:
		sz, start, err := lReadSize(b, p0)
		if err != nil {
			return jceField{}, 0, err
		}
		if sz > turingMaxJCECollection {
			return jceField{}, 0, fmt.Errorf("invalid lossless jce collection size %d", sz)
		}
		p := start
		if typ == 8 {
			items := make([]jceMapPair, 0, sz)
			for i := 0; i < sz; i++ {
				before := p
				a, p2, err := lReadOne(b, p, depth+1)
				if err != nil {
					return jceField{}, 0, err
				}
				p = p2
				c, p3, err := lReadOne(b, p, depth+1)
				if err != nil {
					return jceField{}, 0, err
				}
				p = p3
				items = append(items, jceMapPair{k: a, v: c})
				if p <= before {
					return jceField{}, 0, errors.New("lossless jce collection cursor did not advance")
				}
			}
			return jceField{tag: tag, typ: typ, val: items}, p, nil
		}
		items := make([]jceField, 0, sz)
		for i := 0; i < sz; i++ {
			before := p
			a, p2, err := lReadOne(b, p, depth+1)
			if err != nil {
				return jceField{}, 0, err
			}
			p = p2
			items = append(items, a)
			if p <= before {
				return jceField{}, 0, errors.New("lossless jce collection cursor did not advance")
			}
		}
		return jceField{tag: tag, typ: typ, val: items}, p, nil
	case 10:
		sub, p, err := lParseSeq(b, p0, depth+1)
		if err != nil {
			return jceField{}, 0, err
		}
		return jceField{tag: tag, typ: typ, val: sub}, p, nil
	case 13:
		_, _, p1, err := lReadHead(b, p0)
		if err != nil {
			return jceField{}, 0, err
		}
		sz, p2, err := lReadSize(b, p1)
		if err != nil {
			return jceField{}, 0, err
		}
		if err := lEnsure(b, p2, sz); err != nil {
			return jceField{}, 0, err
		}
		return jceField{tag: tag, typ: typ, val: append([]byte(nil), b[p2:p2+sz]...)}, p2 + sz, nil
	case 4, 5:
		sz := 4
		if typ == 5 {
			sz = 8
		}
		if err := lEnsure(b, p0, sz); err != nil {
			return jceField{}, 0, err
		}
		return jceField{tag: tag, typ: typ, val: append([]byte(nil), b[p0:p0+sz]...)}, p0 + sz, nil
	}
	return jceField{}, 0, fmt.Errorf("bad lossless jce typ %d tag %d", typ, tag)
}

func lEncSize(n int) []byte {
	t := 12
	switch {
	case n == 0:
		t = 12
	case n <= 127:
		t = 0
	case n <= 32767:
		t = 1
	default:
		t = 2
	}
	return lEncodeOne(jceField{tag: 0, typ: t, val: int64(n)})
}

func lEncodeOne(f jceField) []byte {
	var parts []byte
	parts = append(parts, lHeadBytes(f.typ, f.tag)...)
	switch f.typ {
	case 0, 1, 2, 3:
		width := jceIntSizes[f.typ]
		v := f.val.(int64)
		var b [8]byte
		switch width {
		case 1:
			b[0] = byte(int8(v))
		case 2:
			binary.BigEndian.PutUint16(b[:], uint16(int16(v)))
		case 4:
			binary.BigEndian.PutUint32(b[:], uint32(int32(v)))
		case 8:
			binary.BigEndian.PutUint64(b[:], uint64(v))
		}
		parts = append(parts, b[:width]...)
	case 12:
		// 无 body
	case 6, 7:
		data, _ := f.val.([]byte)
		if f.typ == 6 {
			parts = append(parts, byte(len(data)))
		} else {
			var l [4]byte
			binary.BigEndian.PutUint32(l[:], uint32(len(data)))
			parts = append(parts, l[:]...)
		}
		parts = append(parts, data...)
	case 8:
		pairs, _ := f.val.([]jceMapPair)
		parts = append(parts, lEncSize(len(pairs))...)
		for _, p := range pairs {
			parts = append(parts, lEncodeOne(p.k)...)
			parts = append(parts, lEncodeOne(p.v)...)
		}
	case 9:
		items, _ := f.val.([]jceField)
		parts = append(parts, lEncSize(len(items))...)
		for _, it := range items {
			parts = append(parts, lEncodeOne(it)...)
		}
	case 10:
		seq, _ := f.val.([]jceField)
		parts = append(parts, lEncodeSeq(seq)...)
		parts = append(parts, 0x0b)
	case 13:
		data, _ := f.val.([]byte)
		parts = append(parts, 0)
		parts = append(parts, lEncSize(len(data))...)
		parts = append(parts, data...)
	case 4, 5:
		data, _ := f.val.([]byte)
		parts = append(parts, data...)
	}
	return parts
}

func lEncodeSeq(seq []jceField) []byte {
	var out []byte
	for _, f := range seq {
		out = append(out, lEncodeOne(f)...)
	}
	return out
}

// patchTopMapStringValues 改写顶层某 map tag 中指定键的字符串值（保留原 key 与顺序）。
func patchTopMapStringValues(seq []jceField, mapTag int, updates map[string]string) {
	for i := range seq {
		f := &seq[i]
		if f.tag != mapTag || f.typ != 8 {
			continue
		}
		pairs, ok := f.val.([]jceMapPair)
		if !ok {
			continue
		}
		next := make([]jceMapPair, len(pairs))
		for j, p := range pairs {
			kb, _ := p.k.val.([]byte)
			ks := string(kb)
			if p.k.typ != 6 && p.k.typ != 7 {
				ks = strconv.FormatInt(asInt64(p.k.val, 0), 10)
			}
			val, hit := updates[ks]
			if !hit {
				next[j] = p
				continue
			}
			buf := []byte(val)
			valTyp := 6
			if len(buf) >= 256 {
				valTyp = 7
			}
			next[j] = jceMapPair{k: p.k, v: jceField{tag: p.v.tag, typ: valTyp, val: buf}}
		}
		f.val = next
	}
}

// makeTuringGUID 生成带 Luhn 校验位的图灵 guid（32 位数字，含当前 UTC+8 时间）。
func makeTuringGUID(nowMs int64, randomInt func(n int64) int64) string {
	d8 := time.UnixMilli(nowMs + 8*3600*1000).UTC()
	ymd := fmt.Sprintf("%02d%02d%02d%02d%02d%02d", d8.Year()%100, int(d8.Month()), d8.Day(), d8.Hour(), d8.Minute(), d8.Second())
	rnd := randomInt(10000000000)
	body := "030292" + ymd + "00" + fmt.Sprintf("%010d", rnd) + "0"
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
	return body + strconv.Itoa((10-s%10)%10)
}

func randIntCrypto(n int64) int64 {
	if n <= 0 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return 0
	}
	return v.Int64()
}

// ---------------- m 结构与 v3 拼装 / 自校验 ----------------

func buildMInnerStruct() []byte {
	w := &jceWriter{}
	w.wInt(0, 0)
	w.wStructBegin(1)
	w.wInt(0, 0)
	w.wStr("", 1)
	w.wStr("", 2)
	w.wStr("", 3)
	w.wInt(0, 4)
	w.wStructEnd()
	w.wMapBegin(2)
	w.wInt(0, 0)
	w.wStructBegin(3)
	w.wStr("", 0)
	w.wStr("", 1)
	w.wStructEnd()
	w.wStructBegin(8)
	w.wStr("", 0)
	w.wStr("", 2)
	w.wInt(0, 3)
	w.wStr("", 4)
	w.wStr("", 5)
	w.wStructEnd()
	return w.b
}

func buildMBytes(model, brand, channel, packageName string, tsMs int64, serverTokenB string) []byte {
	w := &jceWriter{}
	w.wMapBegin(0)
	entries := []struct {
		k int
		v string
	}{{2, model}, {1, brand}, {3, channel}, {4, packageName}}
	w.wInt(int32(len(entries)), 0)
	for _, e := range entries {
		w.wByte(e.k, 0)
		w.wStr(e.v, 1)
	}
	w.wLong(tsMs, 1)
	if serverTokenB != "" {
		w.wStr(serverTokenB, 3)
	}
	w.wStructBegin(4)
	w.b = append(w.b, buildMInnerStruct()...)
	w.wStructEnd()
	return w.b
}

func zlibDeflate(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func zlibInflate(data []byte, maxBytes int) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(out) > maxBytes {
		return nil, errors.New("inflate output exceeds limit")
	}
	return out, nil
}

func wrapV3Core(mBytes []byte, tsMs int64) (string, error) {
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(tsMs))
	key24 := append(append([]byte(nil), turingV3KeyPrefix...), tsBuf[:]...)
	payload := append([]byte{2}, mBytes...)
	comp, err := zlibDeflate(payload)
	if err != nil {
		return "", err
	}
	enc := xxteaEncrypt(comp, key24)
	out := append([]byte{0}, tsBuf[:]...)
	out = append(out, enc...)
	return "v3:" + base64.StdEncoding.EncodeToString(out), nil
}

// jsonStringJS 等价 JS JSON.stringify(string)：转义 " \ 与控制字符，不转义 HTML。
func jsonStringJS(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if c < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// orderedProfileJSON 按数字键升序拼 profile JSON（JS 整数键序），`/` 转义为 `\/`。
func orderedProfileJSON(profile map[string]string) string {
	keys := make([]int, 0, len(profile))
	for k := range profile {
		n, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		keys = append(keys, n)
	}
	sort.Ints(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, n := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		k := strconv.Itoa(n)
		b.WriteString(jsonStringJS(k))
		b.WriteByte(':')
		b.WriteString(jsonStringJS(profile[k]))
	}
	b.WriteByte('}')
	// JS: JSON.stringify(ordered).replace(/\//g, '\\/') —— 序列化之后再转义斜杠
	return strings.ReplaceAll(b.String(), "/", `\/`)
}

func buildV3Token(mBytes []byte, tsMs int64, sessionFKey string, profile map[string]string) (string, error) {
	v3Part, err := wrapV3Core(mBytes, tsMs)
	if err != nil {
		return "", err
	}
	comp, err := zlibDeflate([]byte(orderedProfileJSON(profile)))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(sessionFKey))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return "", err
	}
	iv := []byte(randAlnum(16))
	pad := aes.BlockSize - len(comp)%aes.BlockSize
	pt := append(append([]byte(nil), comp...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	ct := make([]byte, len(pt))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, pt)
	return v3Part + "#0#" + base64.StdEncoding.EncodeToString(append(iv, ct...)), nil
}

// v3VerifyResult 自校验结果（用于断言本地拼装的令牌能被反解回同一 tokenB）。
type v3VerifyResult struct {
	TSMs    int64
	MMap    map[string]string
	Profile map[string]string
}

// verifyTokenSelf 反向解开 v3 令牌两段密文，核对 tokenB 一致性（tokenB 空 = 不核对）。
func verifyTokenSelf(tok, expectedFKey, expectedTokenB string) (v3VerifyResult, error) {
	var res v3VerifyResult
	if !strings.HasPrefix(tok, "v3:") || !strings.Contains(tok, "#0#") {
		return res, errors.New("缺少 v3: 前缀或 #0# 后缀")
	}
	parts := strings.SplitN(strings.TrimPrefix(tok, "v3:"), "#0#", 2)
	raw, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		return res, err
	}
	if len(raw) < 12 || raw[0] != 0 {
		return res, errors.New("v3 外层标记非法")
	}
	tsMs := int64(binary.BigEndian.Uint64(raw[1:9]))
	res.TSMs = tsMs
	key24 := append(append([]byte(nil), turingV3KeyPrefix...), raw[1:9]...)
	dec, ok := xxteaDecrypt(raw[9:], key24)
	if !ok {
		return res, errors.New("XXTEA 解密失败")
	}
	plain, err := zlibInflate(dec, turingMaxInflateBytes)
	if err != nil {
		return res, err
	}
	if len(plain) == 0 || plain[0] != 2 {
		return res, errors.New("m 版本前缀非法")
	}
	mf, err := jceDecodeFields(plain[1:])
	if err != nil {
		return res, err
	}
	res.MMap = map[string]string{}
	if pairs, ok := mf[0].([]jcePair); ok {
		for _, p := range pairs {
			res.MMap[strconv.FormatInt(asInt64(p.K, 0), 10)] = stringifyJCEValue(p.V)
		}
	}
	if expectedTokenB != "" {
		if s, _ := mf[3].(string); s != expectedTokenB {
			return res, errors.New("tokenB 不匹配")
		}
	}
	sraw, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return res, err
	}
	if len(sraw) < 16 {
		return res, errors.New("后缀密文过短")
	}
	sum := sha256.Sum256([]byte(expectedFKey))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return res, err
	}
	ct := sraw[16:]
	if len(ct)%aes.BlockSize != 0 || len(ct) == 0 {
		return res, errors.New("AES 密文长度非法")
	}
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, sraw[:16]).CryptBlocks(pt, ct)
	unp := int(pt[len(pt)-1])
	if unp <= 0 || unp > aes.BlockSize || unp > len(pt) {
		return res, errors.New("PKCS7 填充非法")
	}
	pt = pt[:len(pt)-unp]
	prof, err := zlibInflate(pt, turingMaxInflateBytes)
	if err != nil {
		return res, err
	}
	res.Profile = map[string]string{}
	if err := json.Unmarshal(prof, &res.Profile); err != nil {
		return res, err
	}
	return res, nil
}

func stringifyJCEValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

// ---------------- 图灵盾会话（cmd 8123 / 8117） ----------------

type turingSession struct {
	url       string
	client    *http.Client
	guid      string
	randomKey []byte
	m2Bytes   []byte
	sessionID string
	bCounter  int32
	cCounter  int32
}

func newTuringSession(guid string, client *http.Client) (*turingSession, error) {
	if client == nil {
		client = &http.Client{Timeout: turingSessionTimeout}
	}
	s := &turingSession{url: turingServerURL, client: client, guid: guid, bCounter: 1, cCounter: 1}
	if s.guid == "" {
		s.guid = makeTuringGUID(time.Now().UnixMilli(), randIntCrypto)
	}
	if err := s.resetKey(); err != nil {
		return nil, err
	}
	return s, nil
}

// resetKey 换会话随机密钥并用图灵 RSA 公钥加密（PKCS#1 v1.5），作为外层字段发走。
func (s *turingSession) resetKey() error {
	s.randomKey = []byte(randAlnum(16))
	der, err := base64.StdEncoding.DecodeString(turingRSAPubKeyB64)
	if err != nil {
		return err
	}
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return err
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return errors.New("turing rsa 公钥类型非法")
	}
	enc, err := rsa.EncryptPKCS1v15(rand.Reader, pub, s.randomKey)
	if err != nil {
		return err
	}
	w := &jceWriter{}
	w.wInt(1, 0)
	w.wBytes(enc, 1)
	w.wStr(turingAppIDLabel, 2)
	s.m2Bytes = w.b
	s.sessionID = ""
	return nil
}

func (s *turingSession) buildPacket(innerReq []byte, cmd int32) []byte {
	if s.bCounter >= 2147483647 {
		s.bCounter = 1
	} else {
		s.bCounter++
	}
	gw := &jceWriter{}
	gw.wInt(cmd, 0)
	gw.wInt(s.bCounter, 1)
	gw.wBytes(innerReq, 3)

	if s.cCounter >= 2147483647 {
		s.cCounter = 1
	} else {
		s.cCounter++
	}
	mw := &jceWriter{}
	mw.wInt(2, 0)
	mw.wInt(0, 1)
	mw.wStr(s.guid, 2)
	mw.wStr("", 3)
	if s.sessionID != "" {
		mw.wStr(s.sessionID, 4)
	}
	mw.wInt(turingSDKVersionCode, 5)
	mw.wStr("", 9)

	sw := &jceWriter{}
	sw.wInt(s.cCounter, 0)
	sw.wStructBegin(2)
	sw.b = append(sw.b, mw.b...)
	sw.wStructEnd()
	sw.head(9, 3)
	sw.wInt(1, 0)
	sw.wStructBegin(0)
	sw.b = append(sw.b, gw.b...)
	sw.wStructEnd()

	rawBody := sw.b
	compFlag := 1
	payload := rawBody
	if len(rawBody) > 50 {
		if comp, err := zlibDeflate(rawBody); err == nil && len(comp) < len(rawBody) {
			compFlag = 0
			payload = comp
		}
	}
	enc := xxteaEncrypt(payload, s.randomKey)
	ow := &jceWriter{}
	ow.wStructBegin(0)
	if s.sessionID != "" {
		ow.wStr(s.sessionID, 1)
	}
	if compFlag != 0 {
		ow.wInt(int32(compFlag), 2)
	}
	ow.wStr(s.guid, 3)
	ow.wInt(1, 4)
	ow.wInt(s.cCounter, 5)
	ow.wStructEnd()
	ow.wBytes(s.m2Bytes, 1)
	ow.wBytes(enc, 2)
	return ow.b
}

// parseResponse 解包单次图灵响应：返回内层业务载荷字节，或标记需重握手（status=2）。
func (s *turingSession) parseResponse(buf []byte, subcmd int64) (inner []byte, needRehandshake bool, err error) {
	outer, err := jceDecodeFields(buf)
	if err != nil {
		return nil, false, err
	}
	st, ok := outer[0].(map[int]any)
	if !ok {
		return nil, false, errors.New("外层响应缺少 struct 0")
	}
	flags := asInt64(st[0], 0)
	status := asInt64(st[1], 0)
	if status == 2 {
		return nil, true, nil
	}
	if status != 0 {
		return nil, false, fmt.Errorf("外层状态码非零: %d", status)
	}
	if sessUpd, ok := outer[1].([]byte); ok && len(sessUpd) > 0 {
		if u0, err := jceDecodeFields(sessUpd); err == nil {
			if sid, ok := u0[0].(string); ok && sid != "" {
				s.sessionID = sid
				s.m2Bytes = nil
			}
		}
	}
	encBody, ok := outer[2].([]byte)
	if !ok || len(encBody) == 0 {
		return nil, false, errors.New("外层响应缺少加密体")
	}
	bodyDec := encBody
	if flags&2 == 0 {
		dec, ok := xxteaDecrypt(bodyDec, s.randomKey)
		if !ok || len(dec) == 0 {
			return nil, false, errors.New("XXTEA 解密响应体失败")
		}
		bodyDec = dec
	}
	if flags&1 == 0 {
		inf, err := zlibInflate(bodyDec, turingMaxInflateBytes)
		if err != nil {
			return nil, false, err
		}
		bodyDec = inf
	}
	v0, err := jceDecodeFields(bodyDec)
	if err != nil {
		return nil, false, err
	}
	items, _ := v0[2].([]any)
	var found map[int]any
	for _, it := range items {
		m, ok := it.(map[int]any)
		if !ok {
			continue
		}
		if asInt64(m[0], -1) == subcmd {
			found = m
			break
		}
	}
	if found == nil {
		return nil, false, fmt.Errorf("未找到匹配的子命令响应 %d", subcmd)
	}
	if asInt64(found[3], 0) != 0 || asInt64(found[4], 0) != 0 {
		return nil, false, fmt.Errorf("子命令错误码: %d, %d", asInt64(found[3], 0), asInt64(found[4], 0))
	}
	payload, ok := found[5].([]byte)
	if !ok {
		return nil, false, errors.New("子命令响应缺少内部载荷")
	}
	return payload, false, nil
}

// requestRaw 发一次内层请求，返回匹配 subcmd 且业务通道成功的内层载荷。
func (s *turingSession) requestRaw(innerReq []byte, cmd, subcmd int32, maxAttempts int) ([]byte, error) {
	lastErr := "未知错误"
	for attempt := 0; attempt < maxAttempts; attempt++ {
		packet := s.buildPacket(innerReq, cmd)
		resp, err := s.postPacket(packet)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		inner, rehandshake, err := s.parseResponse(resp, int64(subcmd))
		if rehandshake {
			if rerr := s.resetKey(); rerr != nil {
				return nil, rerr
			}
			lastErr = "服务端要求重握手(status=2)"
			continue
		}
		if err != nil {
			lastErr = err.Error()
			break
		}
		if len(inner) == 0 {
			lastErr = "空响应"
			break
		}
		return inner, nil
	}
	return nil, errors.New(lastErr)
}

func (s *turingSession) postPacket(packet []byte) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, s.url, bytes.NewReader(packet))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("User-Agent", "Turing")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Charset", "utf-8")
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if cl := strings.TrimSpace(resp.Header.Get("Content-Length")); cl != "" {
		if n, err := strconv.Atoi(cl); err == nil && n > turingMaxResponseBytes {
			return nil, fmt.Errorf("响应体超过上限 (%d B)", turingMaxResponseBytes)
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(turingMaxResponseBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > turingMaxResponseBytes {
		return nil, fmt.Errorf("响应体超过上限 (%d B)", turingMaxResponseBytes)
	}
	return body, nil
}

// buildDeviceIDRequestInner 按原生 a209312 的 JCE schema 构造 cmd=8117 内层请求。
func buildDeviceIDRequestInner(envMap map[int]string, tsMs int64, channel string) []byte {
	w := &jceWriter{}
	w.wLong(tsMs, 0)
	keys := make([]int, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	w.wMapBegin(1)
	w.wInt(int32(len(keys)), 0)
	for _, k := range keys {
		w.wInt(int32(k), 0)
		w.wStr(envMap[k], 1)
	}
	w.head(12, 2)
	w.wStructBegin(3)
	w.wInt(turingSDKVersionCode, 0)
	w.wStr(turingKeyVersionStr, 1)
	w.wStr(turingKeyVersionHmacKey, 2)
	w.wStr(channel, 3)
	w.wByte(2, 4)
	w.wStructEnd()
	w.wStructBegin(4)
	w.wStr("0", 0)
	w.wStr("", 1)
	w.wStructEnd()
	w.wStructBegin(5)
	w.wStr("", 0)
	w.wStr("", 2)
	w.head(12, 3)
	w.wStr("", 4)
	w.wStr("", 5)
	w.wStructEnd()
	w.wMapBegin(6)
	w.wInt(0, 0)
	w.wMapBegin(7)
	w.wInt(0, 0)
	return w.b
}

// requestDeviceID 向图灵申领设备标识缓存 "101"（K28），返回 id、TTL 秒与扩展缓存项。
func (s *turingSession) requestDeviceID(innerReq []byte) (id101 string, ttlSeconds int, extra map[string]string, err error) {
	raw, err := s.requestRaw(innerReq, 8117, 18117, 2)
	if err != nil {
		return "", 0, nil, err
	}
	f, err := jceDecodeFields(raw)
	if err != nil {
		return "", 0, nil, fmt.Errorf("8117 响应解析失败: %w", err)
	}
	bizRet := asInt64(f[0], -1)
	if bizRet < 0 {
		return "", 0, nil, fmt.Errorf("8117 下发设备标识业务失败 ret=%d", bizRet)
	}
	id101 = strings.TrimSpace(stringifyJCEValue(f[1]))
	if len(id101) < 32 || !isHexString(id101) {
		return "", 0, nil, fmt.Errorf("8117 返回的设备标识格式非法（长度 %d）", len(id101))
	}
	extra = map[string]string{}
	if pairs, ok := f[8].([]jcePair); ok {
		keyToSP := map[int64]string{6: "104", 7: "105", 8: "106", 10: "110"}
		for _, p := range pairs {
			if sp, ok := keyToSP[asInt64(p.K, -1)]; ok {
				if v, ok := p.V.(string); ok && v != "" {
					extra[sp] = v
				}
			}
		}
	}
	ttlSeconds = int(asInt64(f[6], 14400))
	if ttlSeconds <= 0 {
		ttlSeconds = 14400
	}
	return id101, ttlSeconds, extra, nil
}

// requestTokenB 换会话级 tokenB 与 fKey（cmd 8123 / subcmd 18123）。
func (s *turingSession) requestTokenB(gBytes []byte) (tokenB, fKey string, expireSeconds int, err error) {
	raw, err := s.requestRaw(gBytes, 8123, 18123, 3)
	if err != nil {
		return "", "", 0, err
	}
	f, err := jceDecodeFields(raw)
	if err != nil {
		return "", "", 0, fmt.Errorf("内层响应解析失败: %w", err)
	}
	ret := asInt64(f[0], -1)
	if ret != 0 {
		return "", "", 0, fmt.Errorf("图灵业务 ret=%d（对应 SDK 错误码 %d）", ret, -2000-ret)
	}
	tokenB, _ = f[1].(string)
	fKey, _ = f[5].(string)
	if tokenB == "" || fKey == "" {
		return "", "", 0, errors.New("图灵返回的 tokenB 或会话密钥为空")
	}
	expireSeconds = int(asInt64(f[3], 600))
	if expireSeconds <= 0 {
		expireSeconds = 600
	}
	return tokenB, fKey, expireSeconds, nil
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return true
}
