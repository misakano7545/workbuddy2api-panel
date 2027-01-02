// turing_persona.go 按账号绑定的图灵盾设备档案（devicePersona）与 g 模板无损改写。
//
// 移植自 NandaNg314/free-llm-router 的 src/server/turing-persona.ts（MIT）。服务端约束
// （上游实测记录，非本仓抓包）：随机伪造 K28 返回 ret=11、缺失返回 ret=15，故 K28 必须由
// 8117 按账号申领后持久化；tag2["107"]（官方包名+证书 MD5）绝不改动。
package upstream

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const officialWBPackage = "com.tencent.workbuddy.app"

var personaMemRegexp = regexp.MustCompile(`^\d+$`)

// devicePersona 一个国内版账号专属的虚拟设备档案（JSON 字段名与上游状态文件一致）。
type devicePersona struct {
	BoundUID             string `json:"boundUid"`
	PersonaID            string `json:"personaId"`
	GUID                 string `json:"guid"`
	Model                string `json:"model"`
	Brand                string `json:"brand"`
	Manufacturer         string `json:"manufacturer"`
	Product              string `json:"product"`
	Device               string `json:"device"`
	Board                string `json:"board"`
	AndroidRelease       string `json:"androidRelease"`
	SDK                  string `json:"sdk"`
	BuildID              string `json:"buildId"`
	BuildFingerprint     string `json:"buildFingerprint"`
	Resolution           string `json:"resolution"`
	DPI                  string `json:"dpi"`
	MemMB                string `json:"memMb"`
	BatteryMah           string `json:"batteryMah"`
	AndroidID            string `json:"androidId"`
	CacheID45            string `json:"cacheId45"`
	MD5Hex26             string `json:"md5Hex26"`
	Tag5Hex18            string `json:"tag5Hex18"`
	Tag5Hex12            string `json:"tag5Hex12"`
	Tag6ID2              string `json:"tag6Id2"`
	TemplateRawBase64    string `json:"templateRawBase64"`
	DeviceID101          string `json:"deviceId101,omitempty"`
	DeviceID101ExpiresAt int64  `json:"deviceId101ExpiresAt,omitempty"`
}

func hexFromSeed(seed string, bytes int) string {
	var out []byte
	for counter := 0; len(out) < bytes*2; counter++ {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", seed, counter)))
		out = append(out, []byte(hex.EncodeToString(h[:]))...)
	}
	return string(out[:bytes*2])
}

// templateKV 读 g 模板顶层 tag2 环境 map 的字符串键值。
func templateKV(tplB64 string) (map[string]string, error) {
	raw, err := base64.StdEncoding.DecodeString(tplB64)
	if err != nil {
		return nil, err
	}
	seq, _, err := lParseSeq(raw, 0, 0)
	if err != nil {
		return nil, err
	}
	kv := map[string]string{}
	for _, f := range seq {
		if f.tag != 2 || f.typ != 8 {
			continue
		}
		pairs, _ := f.val.([]jceMapPair)
		for _, p := range pairs {
			kv[jceValueString(p.k)] = jceValueString(p.v)
		}
	}
	return kv, nil
}

// jceValueString 无损 JCE 字段字符串值（字节串按 UTF-8，整数转十进制）。
func jceValueString(f jceField) string {
	switch v := f.val.(type) {
	case []byte:
		return string(v)
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return fmt.Sprint(f.val)
}

var fingerprintRe = regexp.MustCompile(`^([^/]+)/([^/]+)/([^:]+):([^/]+)/([^/]+)/`)

// extractHardwareFromTemplate 从 g 模板提取机型画像（使 persona 与模板自洽）。
func extractHardwareFromTemplate(tplB64 string) (devicePersona, error) {
	var p devicePersona
	kv, err := templateKV(tplB64)
	if err != nil {
		return p, err
	}
	p.Model = kv["24"]
	if p.Model == "" {
		p.Model = "2509FPN0BC"
	}
	p.Brand = kv["23"]
	if p.Brand == "" {
		p.Brand = "Xiaomi"
	}
	p.Manufacturer = kv["42"]
	if p.Manufacturer == "" {
		p.Manufacturer = p.Brand
	}
	p.AndroidRelease = kv["25"]
	if p.AndroidRelease == "" {
		p.AndroidRelease = "16"
	}
	p.BuildFingerprint = kv["8"]
	product := kv["product"]
	var device, buildID string
	if m := fingerprintRe.FindStringSubmatch(p.BuildFingerprint); m != nil {
		product, device, buildID = m[2], m[3], m[5]
	}
	if product == "" {
		if p.Model == "2509FPN0BC" {
			product = "popsicle"
		} else {
			product = "generic"
		}
	}
	if device == "" {
		device = product
	}
	if buildID == "" {
		buildID = "BP2A.250605.031.A3"
	}
	p.Product, p.Device, p.BuildID = product, device, buildID
	if p.Model == "2509FPN0BC" {
		p.Board = "canoe"
	}
	batteryRaw := strings.TrimSuffix(strDefault(kv["13"], "7500"), ".0")
	p.SDK = strDefault(kv["33"], "36")
	if p.BuildFingerprint == "" {
		p.BuildFingerprint = fmt.Sprintf("%s/%s/%s:%s/%s:user/release-keys", p.Brand, p.Product, p.Device, p.AndroidRelease, p.BuildID)
	}
	p.Resolution = strings.ReplaceAll(strDefault(kv["14"], "1200*2608"), "x", "*")
	p.DPI = strDefault(kv["163"], "480")
	if personaMemRegexp.MatchString(batteryRaw) {
		p.BatteryMah = batteryRaw
	} else {
		p.BatteryMah = "7500"
	}
	return p, nil
}

func strDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func modelMemMb(model string) string {
	if model == "2509FPN0BC" {
		return "15730"
	}
	return "12126"
}

// createPersonaForUID 为国内版账号生成确定性设备指纹（同 uid + salt + 模板 → 同参数）。
func createPersonaForUID(bareUID, salt, guid string, nowMs int64, tplB64 string) (devicePersona, error) {
	if salt == "" {
		salt = "flr-persona-default-salt"
	}
	if tplB64 == "" {
		tplB64 = turingGTemplateB64
	}
	seed := "flr-persona-v1:" + salt + ":" + bareUID
	hw, err := extractHardwareFromTemplate(tplB64)
	if err != nil {
		return devicePersona{}, err
	}
	if guid == "" {
		guid = makeTuringGUID(nowMs, randIntCrypto)
	}
	p := hw
	p.BoundUID = bareUID
	p.GUID = guid
	p.MemMB = modelMemMb(hw.Model)
	p.AndroidID = hexFromSeed(seed+":android-id", 8)
	p.CacheID45 = "00000000" + hexFromSeed(seed+":cache-45", 12)
	p.MD5Hex26 = hexFromSeed(seed+":md5-26", 16)
	p.Tag5Hex18 = "01" + hexFromSeed(seed+":tag5-10", 8)
	p.Tag5Hex12 = hexFromSeed(seed+":tag5-12", 8)
	p.Tag6ID2 = hexFromSeed(seed+":tag6-2", 8)
	p.TemplateRawBase64 = tplB64
	// personaId = 指纹参数哈希前 12 位（排除 personaId 与 guid 自身）
	bare := p
	bare.PersonaID, bare.GUID = "", ""
	bare.DeviceID101, bare.DeviceID101ExpiresAt = "", 0
	enc, err := json.Marshal(bare)
	if err != nil {
		return devicePersona{}, err
	}
	sum := sha256.Sum256(enc)
	p.PersonaID = hex.EncodeToString(sum[:])[:12]
	return p, nil
}

// parseHexPrefix 解析十六进制片段（非法返回 0）；对应 JS parseInt(slice, 16)。
func parseHexPrefix(s string) int {
	v, err := strconv.ParseInt(s, 16, 64)
	if err != nil {
		return 0
	}
	return int(v)
}

// buildGForPersona 用 persona 指纹参数改写 g 模板（保留模板原生 K28 与官方证书 MD5）。
func buildGForPersona(persona devicePersona, tsMs int64, channel string) ([]byte, error) {
	if channel == "" {
		channel = turingChannelDefault
	}
	raw, err := base64.StdEncoding.DecodeString(persona.TemplateRawBase64)
	if err != nil {
		return nil, err
	}
	seq, _, err := lParseSeq(raw, 0, 0)
	if err != nil {
		return nil, err
	}
	for i := range seq {
		f := &seq[i]
		switch {
		case f.tag == 0:
			*f = jceField{tag: 0, typ: 3, val: tsMs}
		case f.tag == 1 && f.typ == 10:
			sub, _ := f.val.([]jceField)
			next := make([]jceField, len(sub))
			for j, sf := range sub {
				if sf.tag == 3 {
					next[j] = jceField{tag: 3, typ: sf.typ, val: []byte(channel)}
				} else {
					next[j] = sf
				}
			}
			f.val = next
		}
	}
	aid := persona.AndroidID
	if len(aid) < 12 {
		aid = "0011223344556677"
	}
	o3 := 10 + parseHexPrefix(aid[0:2])%220
	o4 := 10 + parseHexPrefix(aid[2:4])%220
	lanIP := fmt.Sprintf("192.168.%d.%d", o3, o4)
	lanGW := fmt.Sprintf("192.168.%d.1", o3)
	llWlan := fmt.Sprintf("fe80::a%s:%s%%wlan0", aid[4:7], aid[7:11])
	llDummy := fmt.Sprintf("fe80::b%s:%s%%dummy0", aid[4:7], aid[7:11])
	netList129 := fmt.Sprintf("2,wlan0;4163;2;%s;%s,dummy0;195;1;%s", llWlan, lanIP, llDummy)
	activeNet146 := fmt.Sprintf("2,100000000000,wlan0,%s;%s,%s", llWlan, lanIP, lanGW)
	updates := map[string]string{
		"24": persona.Model, "23": persona.Brand, "42": persona.Manufacturer,
		"25": persona.AndroidRelease, "33": persona.SDK, "14": persona.Resolution,
		"163": persona.DPI, "8": persona.BuildFingerprint, "48": persona.AndroidID,
		"45": persona.CacheID45, "26": persona.MD5Hex26,
		"129": netList129, "146": activeNet146,
	}
	if persona.DeviceID101 != "" {
		updates["28"] = persona.DeviceID101
	}
	patchTopMapStringValues(seq, 2, updates)
	patchTopMapStringValues(seq, 5, map[string]string{"10": persona.Tag5Hex18, "12": persona.Tag5Hex12})
	patchTopMapStringValues(seq, 6, map[string]string{"2": persona.Tag6ID2})
	return lEncodeSeq(seq), nil
}

// extractEnvMapFromG 从 g 字节提取顶层 tag2 环境 map（整数键 → 字符串值），供 8117 复用。
func extractEnvMapFromG(g []byte) (map[int]string, error) {
	seq, _, err := lParseSeq(g, 0, 0)
	if err != nil {
		return nil, err
	}
	out := map[int]string{}
	for _, f := range seq {
		if f.tag != 2 || f.typ != 8 {
			continue
		}
		pairs, _ := f.val.([]jceMapPair)
		for _, p := range pairs {
			kn, ok := p.k.val.(int64)
			if !ok {
				continue
			}
			out[int(kn)] = jceValueString(p.v)
		}
	}
	return out, nil
}

// buildProfileForPersona 生成 `#0#` 后缀里的环境摘要（与 g 的机型/分辨率/Android ID 自洽）。
func buildProfileForPersona(persona devicePersona, nowMs int64, packageName, channel string) map[string]string {
	if packageName == "" {
		packageName = officialWBPackage
	}
	_ = channel
	aid := persona.AndroidID
	uptimeMs := int64(4200000 + parseHexPrefix(aid[0:4])%600000)
	set := func(m map[string]string, k, v string) { m[k] = v }
	itoa := strconv.FormatInt
	m := map[string]string{}
	set(m, "1", persona.Product)
	set(m, "2", persona.Model)
	set(m, "3", persona.Device)
	set(m, "4", persona.Brand)
	set(m, "5", persona.AndroidRelease)
	set(m, "6", persona.AndroidID)
	set(m, "10", fmt.Sprintf("Mozilla/5.0 (Linux; Android %s; %s Build/%s; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/159.0.8154.107 Mobile Safari/537.36",
		persona.AndroidRelease, persona.Model, persona.BuildID))
	set(m, "11", "GMT+08:00")
	set(m, "12", "WiFi")
	set(m, "14", "yes")
	set(m, "15", packageName)
	set(m, "16", "2.15.0")
	set(m, "17", persona.Board)
	if persona.Model == "2509FPN0BC" {
		set(m, "18", "MPSS.DE.9.0-CN-3782be04b8,MPSS.DE.9.0-CN-3782be04b8")
	} else {
		set(m, "18", "")
	}
	set(m, "19", persona.Brand)
	set(m, "20", "8")
	set(m, "21", itoa(int64(3600000-20000-parseHexPrefix(aid[4:8])%100000), 10))
	set(m, "22", "good")
	set(m, "23", persona.BatteryMah)
	set(m, "24", "discharging")
	set(m, "26", "4129")
	set(m, "27", "338")
	set(m, "28", persona.Resolution)
	set(m, "29", "38")
	set(m, "30", persona.MemMB)
	set(m, "31", "yes")
	set(m, "32", itoa(nowMs-uptimeMs, 10))
	set(m, "33", itoa(uptimeMs, 10))
	set(m, "34", "unknown")
	set(m, "35", "zh")
	set(m, "36", "unknown")
	set(m, "37", "76")
	set(m, "38", "6")
	set(m, "39", "3")
	set(m, "40", "4")
	set(m, "41", "32")
	set(m, "42", "4")
	set(m, "43", "zh")
	set(m, "44", "46000")
	set(m, "45", "46002")
	set(m, "46", itoa(nowMs, 10))
	set(m, "47", "arm64-v8a")
	set(m, "48", "type=1:name=icm4x6xx Accelerometer Non-wakeup:vendor=TDK-Invensense:resolution=0.0047884034,type=2:name=ak0991x Magnetometer Non-wakeup:vendor=akm:resolution=0.15")
	set(m, "50", persona.DPI)
	return m
}

var errPersonaInvalidUID = errors.New("非法账号 uid")
