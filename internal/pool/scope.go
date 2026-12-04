// scope.go 号池分区：文本号池 / 媒体号池。
//
// 动机：生图 / 生视频触发的上游风控容易连坐——同一个号被媒体请求打挂，文本侧也
// 跟着不能用。把媒体请求隔离到专用号能保住文本侧的稳定性（与 wb_fingerprint 的
// 「每账号一台设备」同源思路：让风控命中面尽量窄）。
//
// 默认关闭：所有号都能服务两类请求，与引入本特性之前逐字节一致。打开后按账号的
// PoolScope 分派，未分配（空串）的号**两类都服务**——
//
//	不做「未分配 = text」的隐式默认，是因为那会在开关打开的一瞬间让媒体池归零：
//	所有存量号都是未分配，图片 / 视频 / 3D 全 503，而文本侧毫无感觉。故障只在
//	媒体侧爆，排查成本很高。要严格隔离就把号显式标成 text。
//
// 硬约束：隔离开启后**绝不跨 scope 兜底**，包括「全部冷却」路径。跨池兜底会让
// 隔离形同虚设，而且故障会从媒体侧漏回文本侧——那正是这个特性要防的事。
package pool

import "strings"

// Scope 号池分区。零值 ScopeAny = 通用（两类都服务）。
type Scope string

const (
	// ScopeAny 通用：文本与媒体都能服务。未分配账号的默认值。
	ScopeAny Scope = ""
	// ScopeText 只服务文本模型（chat / responses / messages / 检索 / embeddings / 语音）。
	ScopeText Scope = "text"
	// ScopeMedia 只服务图片 / 视频 / 3D。
	ScopeMedia Scope = "media"
)

// normalizeScope 把外部输入收敛成三态之一。认不出的值一律回 ScopeAny。
//
// 回 Any 而不是回 Text：坏数据不该让账号从池子里消失，也不该被悄悄塞进某个
// 分区让运维看不见。回 Any 等于「这个号没被分区」，是能被观测到的最小惊讶。
func normalizeScope(v string) Scope {
	// 大小写与首尾空白都容忍：面板手填、配置文件手改、导入脚本三种来源的写法
	// 不会统一，这里收一次比在三个调用点各写一遍靠谱。
	switch Scope(strings.ToLower(strings.TrimSpace(v))) {
	case ScopeText:
		return ScopeText
	case ScopeMedia:
		return ScopeMedia
	}
	return ScopeAny
}

// String 供面板与日志展示（空值输出 "any" 而不是空串，避免日志里看不出含义）。
func (s Scope) String() string {
	if s == ScopeAny {
		return "any"
	}
	return string(s)
}

// serves 报告该账号能否服务请求的 scope。规则只有三条：
//
//	未分配（Any）  → 都能服务
//	请求 Any       → 都能服务（内部调用/模型目录）
//	其余           → 必须相等
func (s Scope) serves(req Scope) bool {
	if s == ScopeAny || req == ScopeAny {
		return true
	}
	return s == req
}
