// Package headers 构造三类上游请求头（common / chat / billing / refresh）。
// 规则来自 docs/api-reference.md §0/§4/§6。
package upstream

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
)

const (
	// defaultClientVersionCN / defaultClientVersionGlobal 出站 WorkBuddy 客户端版本段
	// （UA 的 `<brand>/<ver>` 与白名单头组的 X-IDE-Version）。
	//
	// 取值来源：官方分发包 resources/install-manifest.json（appVersion）+ cli/product.json
	// （genieVersion）+ cli/package.json（内置 @genie/agent-cli 版本，即 UA 的 CLI 段）。
	//
	//	国内版 WorkBuddy      5.13.2 / CLI 2.185.0（endpoint www.workbuddy.cn）
	//	国际版 WorkBuddy AI   5.13.4 / CLI 2.185.0（endpoint www.workbuddy.ai）
	//
	// 国内版 5.13.2 静态证据（2026-12-25 拆本机 C:/Program Files/WorkBuddy/versions/5.13.2）：
	//   install-manifest appVersion = 5.13.2；cli/product.json genieVersion = 5.13.2
	//   （commit 396a5079…、date 2026-12-16T13:08:03.995Z）；cli/package.json
	//   @genie/agent-cli = 2.185.0（与 5.13.1 同档，CLI 未升）；
	//   productName WorkBuddy / applicationName WorkBuddy。
	//
	// 国际版 5.13.4 静态证据（2026-12-25 拆本机 C:/Program Files/WorkBuddyAI/versions/5.13.4）：
	//   install-manifest appVersion = 5.13.4；cli/product.json genieVersion = 5.13.4
	//   （commit 82cc282b…、date 2026-12-24T08:45:50.150Z、applicationName workbuddy-ai、
	//   productName "WorkBuddy AI"、isOversea true、endpoint www.workbuddy.ai）；
	//   cli/package.json @genie/agent-cli = 2.185.0（5.12.5 的 2.181.0 → 2.185.0，**跟国内版并档**）。
	//   两版 main/ 与 cli/dist 的协议代码逐文件同源（client-identity.js / common.js / account.js
	//   字节相同；cli 2.185.0 两侧只有打包 hash 差异），差别只在 product.json 的 realm 字段。
	//
	// 历史（已过期，保留作形态依据）：5.13.1 / 2.185.0 与 5.12.5 / 2.181.0 曾在 2026-12-16
	// 按分发包 + 动态抓包双证；本次升级版本段并跟 5.13.x 头集（见下）。
	// 形态（2026-12-25 双版本真机抓包定下，CN 5.13.2 与 GL 5.13.4 同形，只按 realm 换
	// 产品段 X-Client-Product / X-Private-Data / X-Domain）：
	//   - chat UA     = `WorkBuddy/<ver> WorkBuddy/<ver> CLI/<cli>`（两版都已是两段驼峰）
	//   - RPC UA      = CN `WorkBuddy/<ver> WorkBuddy/<ver> CLI/<cli>`
	//                   GL `workbuddy-ai/<ver> workbuddy-ai/<ver> CLI/<cli>`（slug 只在 RPC 族）
	//   - /v3/config  = RPC UA（同上）
	//   - X-IDE-Version / X-Client-Version / X-Client-Product = <ver> / <ver> / WorkBuddy（CN）
	//     或 workbuddy-ai（GL）
	// 依据：X-Client-* 的 product 段在客户端取 product config 的 applicationName
	// （setClientIdentitySource 的 getProduct），X-Client-Version 取 electron app version。
	//
	// config upstream.client_version 可覆盖（空 = 按 realm 取内置默认）。
	//
	// issue #257（国际版口径已修）：5.11.x 桌面端比 5.9.3 多一层出站头注入
	// （app.asar 的 proxy-env2 registerOutboundHeaderProvider），对产品 endpoint
	// 追加 X-Client-Version / X-Client-Platform / X-Client-Product，以及来自 Turing SDK
	// 的 X-Device-Token。三个 X-Client-* 两侧都发、只有产品段按 realm 分叉，见
	// injectClientIdentityHeaders；X-Device-Token 也两侧都发（5.13.2/5.13.4 真机 RPC 族
	// 全量携带），只在账号/配置有 device_token 时由 injectDeviceToken 注入，取不到就跳过。
	// 抓包证据与结论见 docs/issue-257-client-identity.md。
	defaultClientVersionCN     = "5.13.2"
	defaultClientVersionGlobal = "5.13.4"
	// defaultCliVersion* 出站 UA 中 `CLI/<ver>` 段版本 = 各分发包内置的 @genie/agent-cli，
	// **随包走、不是一个全局值**：CN 5.13.2 带 2.185.0，GL 5.13.4 也带 2.185.0
	// （GL 自 5.13.x 起与国内版并档，不再落后两个小版本）。
	// config upstream.cli_version 可覆盖。
	defaultCliVersionCN     = "2.185.0"
	defaultCliVersionGlobal = "2.185.0"

	// defaultClientIdentityPlatform / defaultClientIdentityProduct 桌面端
	// X-Client-* 头里的两段固定值。真机国内版恒为 windows / WorkBuddy
	// （mac 包会是 macos；产品名取 product config 的 applicationName）。
	// 国际版产品段是打包期改写后的小写 slug `workbuddy-ai`（同 UA 第二段的由来），
	// 见 defaultClientIdentityProductGlobal。版本段不在这里，走 clientVersion（可被 config 覆盖）。
	defaultClientIdentityPlatform      = "windows"
	defaultClientIdentityProduct       = "WorkBuddy"
	defaultClientIdentityProductGlobal = "workbuddy-ai"

	// originRefererCN / originRefererGlobal 只给**web 层**（渲染器/登录页那类浏览器语义
	// 的请求）用，RPC 层不发（见 CommonHeaders 注释）。
	//
	// 2026-10-28 修正：CN 侧旧值 `https://www.codebuddy.cn` 是 CodeBuddy CLI 时代的遗留。
	// 5.9.3 桌面端真机全量扫描（661 条带 Origin/Referer 的请求）里，**没有一条**把
	// codebuddy.cn 当 Origin——一律是 `https://www.workbuddy.cn`（/console/auth/risk-context、
	// /billing/ide/trial、/billing/pay/get-order-list、/v2/report(web) 等）。
	// codebuddy.cn 只是 billing 的 **API 主机名**（BillingBaseCN），从不当 Origin。
	originRefererCN     = "https://www.workbuddy.cn"
	originRefererGlobal = "https://www.workbuddy.ai"
)

// originRefererFor 按账号 realm 返回 Origin/Referer 基础域（**仅 web 层使用**）：
// global → https://www.workbuddy.ai；cn（含全局开关未开）→ https://www.workbuddy.cn。
func originRefererFor(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return originRefererGlobal
	}
	return originRefererCN
}

// 实验性 Linux 客户端平台身份（upstream.client_platform=linux，仅 CN 号）。
// 官方 Linux 包（workbuddy-linux-x64-deb）最新仍是 5.11.8（内置 CLI 2.176.0），
// turing-sdk 只编 darwin/win32 → 官方 Linux 客户端不发 X-Device-Token，带
// X-Device-Token-Error 报错原文（app.asar sanitizeTuringHeaderValue 截 64 字符）。
// 依据：2026-12-22 真机抓包（cv-superding/WorkBuddy-Switch2api#18）。
const (
	defaultClientVersionLinux = "5.11.8"
	defaultCliVersionLinux    = "2.176.0"
	linuxDeviceTokenError     = "Turing SDK is only supported on desktop macOS and Windows (curre"
	// linuxClientSDKVersion Linux 5.11.8 内置 CLI 的 openai-node 版本（Windows 5.13.2 是 7.39.0）。
	linuxClientSDKVersion = "6.25.0"
	// codebuddy CN 协议档（默认）对齐 @tencent-ai/codebuddy-code@2.191.3 Linux CLI。
	codeBuddyCLIVersion        = "2.191.3"
	codeBuddyCLIUA             = "CLI/" + codeBuddyCLIVersion + " CodeBuddy/" + codeBuddyCLIVersion
	codeBuddyClientNodeVersion = "v24.21.0"
	codeBuddyAgentRuntime      = "other"
	codeBuddyFeatureModule     = "cli_local"
)

// codeBuddyCLIFor 是否按 CN codebuddy 协议档（默认 Linux CLI 2.191.3）出站：仅 CN 号。
func (c *Client) codeBuddyCLIFor(a *auth.Auth) bool {
	if c == nil || a == nil || a.IsGlobal() || c.CNProtocol != "codebuddy" {
		return false
	}
	return c.ClientPlatform != "workbuddy" && c.ClientPlatform != "linux"
}

// linuxClientFor 是否按实验性 Linux 客户端身份出站：仅 CN 号（国际版无 Linux 抓包，保持 Windows）。
func (c *Client) linuxClientFor(a *auth.Auth) bool {
	return c != nil && c.ClientPlatform == "linux" && a != nil && !a.IsGlobal()
}

// cliUAFor 返回 5 个变更接口的生效 User-Agent：CN codebuddy 档恒为 CLI UA，
// 其余保持显式配置或默认桌面形态。
func (c *Client) cliUAFor(a *auth.Auth) string {
	if c.codeBuddyCLIFor(a) {
		return codeBuddyCLIUA
	}
	return c.userAgent(a)
}

// acpConnectionID 官方 Linux 5.11.8 chat 带 acp-connection-id（一个 CLI 进程一条 ACP
// 连接，真机是进程级 UUIDv7）：网关进程内保持常数。
var acpConnectionID = sync.OnceValue(session.NewTimeOrderedID)

// clientVersion 生效的 WorkBuddy 客户端版本：Client.ClientVersion 非空则取之，
// 否则按 realm 取内置默认（CN 5.13.2 / global 5.13.4 / Linux CN 5.11.8）。
func (c *Client) clientVersion(a *auth.Auth) string {
	if c != nil && c.ClientVersion != "" {
		return c.ClientVersion
	}
	if c.linuxClientFor(a) {
		return defaultClientVersionLinux
	}
	if a != nil && a.IsGlobal() {
		return defaultClientVersionGlobal
	}
	return defaultClientVersionCN
}

// defaultCliVersionFor 按 realm 取内置 CLI 版本（分发包自带，两版不同档）。
func defaultCliVersionFor(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return defaultCliVersionGlobal
	}
	return defaultCliVersionCN
}

// cliVersion 生效的 CLI 版本：Client.CliVersion 非空则取之，否则按 realm 取内置默认。
func (c *Client) cliVersion(a *auth.Auth) string {
	if c != nil && c.CliVersion != "" {
		return c.CliVersion
	}
	if c.linuxClientFor(a) {
		return defaultCliVersionLinux
	}
	return defaultCliVersionFor(a)
}

// cliVersionForRealm 与 cliVersion 同口径，但按 realm 串取（prepareBody 手上只有 realm）。
// realm 可带 "cn:"/"global:" 前缀（realmKey 归一）。
func (c *Client) cliVersionForRealm(realm string) string {
	if c != nil && c.CliVersion != "" {
		return c.CliVersion
	}
	if realmKey(realm) == "global" {
		return defaultCliVersionGlobal
	}
	if c != nil && c.ClientPlatform == "linux" {
		return defaultCliVersionLinux
	}
	return defaultCliVersionCN
}

// injectClientIdentityHeaders 注入桌面端新增的 X-Client-* 三头。
//
// **两侧都发，只有产品段按 realm 分叉**：国内版 applicationName 是驼峰 `WorkBuddy`，
// 国际版是打包期改写后的小写 slug `workbuddy-ai`（与 UA 第二段同源）。
//
// 旧口径是「国际版不发这三头」，理由是「国际版停在 5.9.4，app.asar 里没有
// proxy-env2 的 registerOutboundHeaderProvider」。那条理由建立在**版本**上而不是
// realm 上，国际版升到 5.12.5 后前提消失。2026-12-02 本机国际版抓包（当时 5.12.4）
// （339 条首方 flow）实测：280 条带 X-Client-*，取值恒为 `<ver> / windows /
// workbuddy-ai`，覆盖 chat、/v3/config、/v2/report、refresh、billing、portal 等
// 全部 origin——与国内版 5.11.3 的「按 origin 注入」行为一致。
//
// 依据（国内版，2026-11-18 抓包 130 次，见 docs/issue-257-client-identity.md）：
//   - 三个头恒同现，取值固定；
//   - 覆盖范围比静态分析预期的大得多：不只 RPC 族，/v2/chat/completions 与
//     /v3/config 也带——注入点在全局 axios/undici 拦截器，按 origin 判定，不按路径；
//   - 官方客户端自身的头序三族各异（node fetch / axios / 渲染器），且 Go 的
//     net/http 落盘时按字典序写头，逐字节复刻头序不可行、也不是判别特征，故不复刻。
//
// X-Device-Token 不在 injectClientIdentityHeaders 里补（它只管 X-Client-* 三个身份头）：
// 真机确实几乎每请求都带（1038 字符），取值来自客户端 Turing SDK，网关侧只有账号/配置
// 里落盘的 device_token 这一个等价来源；由 injectDeviceToken 在 chat / RPC(CommonHeaders)
// / billing 三处调用点注入，取不到就跳过、不伪造（issue #257 未决项）。
func (c *Client) injectClientIdentityHeaders(req *http.Request, a *auth.Auth) {
	// nil 账号（匿名探测/无 realm 语义的调用）不发：没有 realm 就取不出产品段。
	// 真机侧该头由 origin 拦截器注入、与登录态无关，但网关没有匿名出站的真实样本，
	// 不在这里凭空扩面。
	if a == nil {
		return
	}
	if c.codeBuddyCLIFor(a) {
		req.Header.Set("X-Client-Version", codeBuddyCLIVersion)
		req.Header.Set("X-Client-Platform", "linux")
		req.Header.Set("X-Client-Product", "CodeBuddy")
		return
	}
	req.Header.Set("X-Client-Version", c.clientVersion(a))
	platform := defaultClientIdentityPlatform
	if c.linuxClientFor(a) {
		platform = "linux"
	}
	req.Header.Set("X-Client-Platform", platform)
	req.Header.Set("X-Client-Product", clientIdentityProductFor(a))
}

// clientIdentityProductFor X-Client-Product 取值：国际版取小写 slug，其余（含 nil
// 账号的国内默认形态）取驼峰 productName。
func clientIdentityProductFor(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return defaultClientIdentityProductGlobal
	}
	return defaultClientIdentityProduct
}

// dropClientIdentityHeaders 撤掉 injectClientIdentityHeaders 注入的三头，供**小程序口径**
// 的请求使用（tasks.go 的 growthJSONMP / ClaimRewardMP）。
//
// 为什么必须撤：这三个头来自桌面端 5.11.3 的 origin 注入，小程序那条链路根本不存在这一层。
// 这些路径都是先 BillingHeaders（CN 号会把三头打上）再覆盖 X-Client-Platform: miniprogram，
// 不撤就会发出 `5.11.3 / miniprogram / WorkBuddy` —— 桌面端不会说 miniprogram，
// 小程序也不会自报 5.11.3 与 WorkBuddy（真机小程序是 2.4.0 / mp-weixin / workbuddy-mp，
// 见 mp_events.go），是个谁都不像的第四种组合。
func (c *Client) dropClientIdentityHeaders(req *http.Request) {
	req.Header.Del("X-Client-Version")
	req.Header.Del("X-Client-Platform")
	req.Header.Del("X-Client-Product")
}

// defaultWorkBuddyUAFor 组装默认客户端出站 UA（官方 `buildUserAgent` 形态）：
// `WorkBuddy/<ver> <brand>/<ver> CLI/<cliVer>`
//
// 首段**恒为驼峰 `WorkBuddy`**；第二段 5.13.x 起两版也都是驼峰 `WorkBuddy`：
//
//	CN 5.13.2    → WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0
//	global 5.13.4 → WorkBuddy/5.13.4 WorkBuddy/5.13.4 CLI/2.185.0
//
// 2026-12-25 国际版 5.13.4 真机抓包（/v2/chat/completions main+aux 两条）实测第二段
// 已是驼峰 `WorkBuddy`，不再是 5.8.4 时代的 slug `workbuddy-ai`；同机同版的 RPC 族
// （chat/busy、report、refresh）仍是 `workbuddy-ai/5.13.4 …`。slug 只留在 RPC 族
// （v3ProbeUA / rpcUAFor / desktopUAFor），chat 族两段都是驼峰。
//
// 历史（保留警示）：2026-10-21 国际版 5.8.4 GUI 抓包时 chat 第二段还是 slug
// `workbuddy-ai/5.8.4`，旧实现据此按 realm 分叉；5.13.x 上游已统一成驼峰。
// 官方无任何 UA 随机化，故默认确定性。
func (c *Client) defaultWorkBuddyUAFor(a *auth.Auth) string {
	ver := c.clientVersion(a)
	return "WorkBuddy/" + ver + " WorkBuddy/" + ver + " CLI/" + c.cliVersion(a)
}

// uaBrandFor RPC/REST 族出站 UA 的品牌段：按 realm 取，两版形态不同（不同分发包）。
// chat 族（defaultWorkBuddyUAFor）5.13.x 起两版都是驼峰，不走这里。
//
// 2026-10-20 真机双版本抓包实测（同一台机器、同一套代理）：
//   - 国内版 5.8.3（productName `WorkBuddy`）→ `WorkBuddy/5.8.3`，**驼峰原样**，
//     业务链路 28 个路径全部如此；
//   - 国际版 5.8.4（productName `WorkBuddy AI`）→ `workbuddy-ai/5.8.4`，**小写连字符
//     slug**，业务链路 22 个路径全部如此。
//
// 为什么两版规则不同：brand 段来自 buildUserAgent() 的 applicationName/productName，
// 而 applicationName 在打包期被改写。CN 包直接沿用驼峰 productName；GL 包走了
// Electron 的 userAgentFallback 替换路径（asciiSlug：非字母数字换成 `-` 并转小写），
// 于是 `WorkBuddy AI` → `workbuddy-ai`。
//
// 反例警示：曾把 CN 也写成小写 `workbuddy`（按 GL 规则统一），与实测不符——CN 的
// 每个业务请求都是驼峰，写成 slug 反而成了最明显的非官方指纹。
func uaBrandFor(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return "workbuddy-ai"
	}
	return "WorkBuddy"
}

// defaultWorkBuddyUA 返回 CN 形态的默认 UA（默认账号形态即 CN，零回归兼容既有调用/测试）。
func (c *Client) defaultWorkBuddyUA() string {
	return c.defaultWorkBuddyUAFor(nil)
}

// v3ProbeUA /v3/config 目录探测的官方 UA（真机实测形态）。
//
// 2026-12-16 CN 5.13.1 与 GL 5.12.5 动态抓包：/v3/config 均改为 RPC 层三段式
// （CN `WorkBuddy/5.13.1 WorkBuddy/5.13.1 CLI/2.185.0`；
//  GL `workbuddy-ai/5.12.5 workbuddy-ai/5.12.5 CLI/2.181.0`），并带 X-Requested-With。
// 2026-12-25 静态拆包（CN 5.13.2 / GL 5.13.4）：同形态，版本段跟常量走
// （CN `WorkBuddy/5.13.2 … CLI/2.185.0`；GL `workbuddy-ai/5.13.4 … CLI/2.185.0`）。
//
// 历史反例（保留警示）：更早的 `CodeBuddyIDE/4.12.0 CodeBuddy/4.12.0` 与
// `CLI/2.63.2 CodeBuddy/2.63.2` 是从旧版 IDE 客户端抄的，WorkBuddy 分发包里
// 根本不存在这两个串，属于最显眼的非官方指纹。
func (c *Client) v3ProbeUA(a *auth.Auth) string {
	ver := c.clientVersion(a)
	brand := uaBrandFor(a)
	return brand + "/" + ver + " " + brand + "/" + ver + " CLI/" + c.cliVersion(a)
}

// v3ProbeUALite /v3/config 第二路探测 UA：单品牌两段式（旧形态，保留作多路探测）。
//
// 保留双路探测只是为了让 global 的既有「取并集」调用链零改动（两路同串时并集
// 退化为重复请求，无害）。**不要**据此认为存在「按 UA 分族的第三族模型」：
// 2026-10-30 实测国内 5.9.3 两族返回完全相同，global 侧两路本来就同串。
func (c *Client) v3ProbeUALite(a *auth.Auth) string {
	return "WorkBuddy/" + c.clientVersion(a) + " CLI/" + c.cliVersion(a)
}

// rpcUAFor 桌面端 **RPC/REST 层**出站 UA（不是 chat 那条 SDK 链）。
//
// 2026-10-30 双版本真机抓包（同一台机器、同一会话）实测两族并存：
//
//	chat   → WorkBuddy/<ver> <brand>/<ver> CLI/<cli>   （SDK buildUserAgent，首段恒驼峰）
//	RPC    → <brand>/<ver> <brand>/<ver> CLI/<cli>     （首段即品牌 slug）
//
// RPC 族覆盖 /v2/report、/v2/chat/busy、/console/as/*、/v2/plugin/auth/token/refresh、
// /v2/as/scheduler/tasks、/v2/user-asset/*、/portal/*：
//
//	CN 5.13.2    → WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0
//	global 5.13.4 → workbuddy-ai/5.13.4 workbuddy-ai/5.13.4 CLI/2.185.0
//
// CN 下与 userAgent() 同值（品牌段本来就是驼峰），只有 global 会分叉——旧实现让
// global 的 RPC 请求也发 `WorkBuddy/…` 首段，与真机不符。
func (c *Client) rpcUAFor(a *auth.Auth) string {
	if c.codeBuddyCLIFor(a) {
		return codeBuddyCLIUA
	}
	if c != nil && c.UserAgent != "" {
		return c.UserAgent
	}
	ver := c.clientVersion(a)
	brand := uaBrandFor(a)
	return brand + "/" + ver + " " + brand + "/" + ver + " CLI/" + c.cliVersion(a)
}

// userAgent 返回当前出站 UA（客户端出站路径：chat/refresh/FetchModels）。
// 优先级：Client.UserAgent（config user_agent）显式覆盖 > 按账号 realm 的默认 WorkBuddy 三段式。
// 显式覆盖兼容既有覆盖逻辑：用户配了即以用户值为准（自定义品牌/版本），
// 未配则走官方桌面端默认形态（global 换 `WorkBuddy AI` 平台段）。
func (c *Client) userAgent(a *auth.Auth) string {
	if c != nil && c.UserAgent != "" {
		return c.UserAgent
	}
	return c.defaultWorkBuddyUAFor(a)
}

// billingUA 白名单类（billing/checkin/banner）出站 UA：**恒为 axios 默认串**。
//
// 2026-10-20 双版本真机抓包实测：两版 billing 层（summary / paid-packages /
// free-packages / checkin-activity-status / ambassador status）发的都是
// `axios/1.16.1`，与客户端自身 UA 完全不同——billing 域的 RestOperations 走
// axios 实例而非 SDK 客户端，所以不带任何品牌段。
//
// 此前 CN 侧发 `WorkBuddy/<ver>`：那是「按客户端 UA 推理」的产物，实测不符。
// 显式 client_name="SaaS" 时仍不设 UA（保留既有逃生开关，还原 Go 默认 UA）。
func (c *Client) billingUA(a *auth.Auth) string {
	if c == nil || c.attributionClientName() == "SaaS" {
		return ""
	}
	return "axios/1.16.1"
}

// isCheckinPath 签到族（每日签到 / 签到活动状态）两条 billing 路径。
func isCheckinPath(p string) bool {
	return strings.HasSuffix(p, "/billing/meter/daily-checkin") ||
		strings.HasSuffix(p, "/billing/meter/checkin-activity-status")
}

// checkinUA 签到族的出站 UA；空串表示沿用 billingUA。
//
// 5.12.0 起客户端只给这两条路径换 UA：`resolveCheckinClientUserAgent` 按版本门限
// （≥5.12.0）取 `app.userAgentFallback`（Chromium + WorkBuddy/<ver> + Chrome/Electron），
// 其余 billing 调用仍是 axios 实例。2026-12-16 动态抓包实测（checkin-activity-status）：
//
//	CN: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) WorkBuddy/5.13.1 Chrome/138.0.7204.251 Electron/37.10.3 Safari/537.36
//	GL: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) WorkBuddyAI/5.12.5 workbuddy-ai/5.12.5 Chrome/138.0.7204.251 Electron/37.10.3 Safari/537.36
//
// 版本段跟常量走（现 CN 5.13.2 / GL 5.13.4）；Electron/Chrome 段未变——两版 5.13.2 /
// 5.13.4 的 version 文件仍是 37.10.3-47，Electron 37.10.3 → Chrome 138.0.7204.251。
func (c *Client) checkinUA(a *auth.Auth) string {
	if c == nil || c.attributionClientName() == "SaaS" {
		return ""
	}
	ver := c.clientVersion(a)
	const suffix = " Chrome/138.0.7204.251 Electron/37.10.3 Safari/537.36"
	head := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) "
	if c.linuxClientFor(a) {
		head = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) "
	}
	if c.globalOn(a) {
		return head + "WorkBuddyAI/" + ver + " workbuddy-ai/" + ver + suffix
	}
	return head + "WorkBuddy/" + ver + suffix
}

// injectDeviceToken 在 req 注入 X-Device-Token 头（仅当取到非空 token）。
func (c *Client) injectDeviceToken(req *http.Request, a *auth.Auth) {
	if c.codeBuddyCLIFor(a) {
		// codebuddy Linux CLI 不加载 Turing SDK，绝不带 X-Device-Token / X-Device-Token-Error。
		return
	}
	if c.linuxClientFor(a) {
		// Linux 官方客户端没有可用 SDK（turing-sdk 只编 darwin/win32）：不报
		// TURING_UNAVAILABLE，而是 SDK 平台报错原文；不带令牌（抓包）。
		req.Header.Set("X-Device-Token-Error", linuxDeviceTokenError)
		return
	}
	if tok := c.resolveDeviceToken(a); tok != "" {
		req.Header.Set("X-Device-Token", tok)
	}
}

// sessionTraceID 按「账号 + 网关粘性会话键」派生 32 hex 的链路 trace。
//
// 真机的 X-Trace-ID / X-B3-TraceId 是**会话级常量**（2026-12-02 国际版抓包，
// 11 条 chat flow 跨 2 个会话：同会话内 trace 与 parent span 恒定、span 逐次变化），
// 而不是每请求一换。网关此前每次出站都新造 trace，同一条用户链路在上游被拆成 N 条
// 互不相干的链路——这是比格式更明显的自造痕迹。
//
// 盐与其他派生（wb2a:machine / wb2a:session）分开，值互不相同：真机 trace、acp、
// 会话 ID 三族从无相等。带 uid 段保证同一客户端会话打在不同账号上不共用同一条链路。
func sessionTraceID(uid, convSource string) string {
	sum := sha256.Sum256([]byte("wb2a:trace:" + uid + ":" + convSource))
	return hex.EncodeToString(sum[:16]) // 32 hex
}

// sessionParentSpanID 按同样口径派生 16 hex 的父 span。
// 真机同会话各次调用的 X-B3-ParentSpanId 同值（父 span 是会话上下文的一部分），
// 只有 X-B3-SpanId 逐次变化；本函数产出的值跨调用稳定，语义与之一致。
func sessionParentSpanID(uid, convSource string) string {
	sum := sha256.Sum256([]byte("wb2a:pspan:" + uid + ":" + convSource))
	return hex.EncodeToString(sum[:8]) // 16 hex
}

// effectiveTraceID 本次出站链路 trace 的生效值：入站透传优先（客户端自己给了就尊重），
// 否则按粘性会话键派生，无会话源（零值 meta）时随机。
//
// 头（X-Trace-ID / X-B3-TraceId）与 body 侧历史消息的 traceId 标注**共用这一口径**，
// 否则头体两处的链路 ID 会对不上——那本身是可判别的自造痕迹。
func effectiveTraceID(uid string, meta ChatMeta) string {
	if meta.TraceID != "" {
		return meta.TraceID
	}
	if src := cacheKeySource(meta); src != "" {
		return sessionTraceID(uid, src)
	}
	return session.NewTraceID()
}

// CommonHeaders 设置所有 API 共享的请求头。
func (c *Client) CommonHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Set("Content-Type", "application/json")
	// Accept：RPC/REST 层真机恒发宽松值 `application/json, text/plain, */*`
	// （2026-10-30 双版本实测：/v2/report、/v2/chat/busy、/console/as/*、
	// /v2/plugin/auth/token/refresh、/v2/user-asset/*、/portal/* 全部同值）。
	// chat 那条链只发 `application/json`，由 ChatHeaders 收窄覆盖。
	req.Header.Set("Accept", "application/json, text/plain, */*")
	// X-Requested-With：**RPC/REST 层不发**。
	//
	// 2026-10-30 双版本全量扫描（1182 条 flow，125 条路径）按 UA 族切开后形态是干净的：
	//
	//	UA workbuddy-ai/…                         → 无 XRW（30/30）   ← RPC 层（node fetch）
	//	UA WorkBuddy/<ver> WorkBuddy/<ver> CLI/…  → 无 XRW（26/26）   ← CN 的 RPC 层
	//	UA WorkBuddy/<ver> <slug>/<ver> CLI/…     → 有 XRW（10/10）   ← 渲染器侧另一条链
	//
	// 即「带不带 XRW」由**哪条代码路径发的**决定，不是按 realm 切。本函数服务的是
	// RPC 层（refresh / report / busy / console-as / user-asset / portal），
	// 恒不带。chat 那条（SDK 链）**带**，由 ChatHeaders 自己补。
	req.Header.Set("X-Product", "SaaS")
	// Accept-Encoding：**与真机完全一致的四段声明**（夹具
	// testdata/official_chat_head.txt / official_report_cn_head.txt 逐字节确认，
	// chat / report / busy / refresh 全链路同值 `gzip, compress, deflate, br`）。
	//
	// 代价：显式声明会关闭 net/http 的透明解压，所以 RPC 链路的响应体必须由
	// doJSON → decodeResponseBody 自己解 gzip/deflate/br。漏了那一步所有
	// JSON 接口都会解析失败——这两处是一个整体，不能只改一头。
	//
	// chat 链路例外：ChatHeaders 会把这个头 Del 掉，交回 net/http 自动 gzip
	// （SSE 长流的解压改造风险太大，见那边的注释）。
	req.Header.Set("Accept-Encoding", "gzip, compress, deflate, br")
	// Origin / Referer：**不发**。桌面端 RPC 层（refresh / v3-config / chat / busy /
	// report）是 node fetch 调用，没有浏览器同源语义，5.9.3 真机这些路径一律不带这两个头
	// （refresh idx 556、/v3/config idx 558 逐头确认）。旧实现在 CommonHeaders 里塞
	// Origin+Referer，等于给每个 RPC 请求盖一个浏览器痕迹——反而不是客户端形态。
	// 需要浏览器语义的调用方（登录页 / web 层）自行设置 originRefererFor。
	req.Header.Set("User-Agent", c.cliUAFor(a))
	// 5.11.3 的 X-Client-* 身份头：按 realm 隔离注入（国际版不发），见
	// injectClientIdentityHeaders。放在这里是因为 chat / refresh / v3-config /
	// console 各族都从 CommonHeaders 起头，一处覆盖 RPC 层全部路径。
	c.injectClientIdentityHeaders(req, a)
	// 设备风控头：真机 RPC 族（/v2/chat/busy、/v3/config、/v2/report、
	// /v2/plugin/auth/token/refresh）恒带 X-Device-Token。
	// 2026-12-25 双版本真机抓包：CN 5.13.2 busy 19/19、v3config 6/6、report 11/11；
	// GL 5.13.4 busy 32/32、report 10/10、refresh 2/2 全部携带。账号/配置里没有
	// device_token 时注入函数直接跳过（不伪造）。
	c.injectDeviceToken(req, a)
	// X-CodeBuddy-Request：**只有 chat 带**（见 ChatHeaders）。5.9.3 真机全量扫描——
	// 7 条 /v2/chat/completions 全带（`x-codebuddy-request: 1`），而 busy / report /
	// refresh / v3-config / billing 等 30+ 条业务路径**一条都没有**。旧实现把它放在
	// CommonHeaders 里"全出站覆盖"，等于给 refresh 等轻请求多发一个客户端从不发的头。
	// （CLI 文档说「所有 API 请求必须携带」是 CLI 自身网关的口径，桌面端并非如此。）
	//
	// Accept-Language：客户端 RPC 层同样不发（refresh / v3-config / busy / report /
	// chat 逐条确认均无该头）。浏览器语义的 web 层才由 Chromium 自动带。
	// X-Machine-ID / X-Session-ID 已移除（2026-10-28，5.9.3 真机 + 静态反编译双重确认）：
	// 客户端**从不发这两个头**——app.asar（main/ + renderer/）与内置 cli/dist 全量字符串
	// 里 `X-Machine-ID` 命中 0 次，`X-Session-ID` 只作为常量表条目存在、从不出现在出站
	// 头里；真机 /v2/chat/completions 的 40 个出站头逐一比对也没有它们。设备标识是放在
	// /v2/report 的 **body** 里（machineId / sessionId 字段），不是头。旧实现按 uid 派生
	// 两个 36 hex 塞进头里，是纯粹的网关自造指纹。
}

// acceptLanguageFor 返回 Accept-Language。
//
// 2026-10-28 更新：**出站已不再调用本函数**。5.9.3 真机确认桌面端 RPC 层（chat /
// refresh / v3-config / busy / report / billing）全部不发 Accept-Language——
// 只有浏览器语义的 web 层才由 Chromium 自动带。保留函数是因为仍有测试钉住
// 「两域同值」这条历史结论，且将来若要给 web 层补这个头可直接复用。
//
// 2026-10-20 双版本真机抓包实测：这个头**不按账号域切**，而是跟随操作系统区域。
// 同一台中文系统机器上，CN 与 GL 的表现一致：多数请求根本不带该头（CN 128 条里
// 71 条无、GL 218 条里 80 条无），显式带上时以 `zh`（billing 层固定）与
// `zh-CN`（Chromium 渲染层）为主，`en-US` 只在 GL 出现 1 次。
//
// 旧实现「global → en-US」是按账号域臆测的，实测不成立（曾据此把国际版所有请求
// 都打成 en-US，反而成了与真机不符的指纹）。网关没有操作系统区域可言，统一取
// billing 层实测的 `zh`，两端同值。
func acceptLanguageFor(a *auth.Auth) string {
	return "zh"
}

// injectIdentityHeaders 注入官方客户端的身份头族（X-Auth-Method / X-Id-Source /
// X-Userinfo）。官方客户端的 runIdentityHeaders()（cli 反编译）等价于：
//
//	有 uid           → X-User-Id = uid
//	有 enterpriseId  → X-Enterprise-Id = enterpriseId
//	有 auth.method   → X-Auth-Method = method
//	有 idSource      → X-Id-Source = idSource
//	有 uid 且 (enterpriseId 或 idSource 或 method 任一存在) →
//	    X-Userinfo = base64(JSON{uin, owner_uin?, id_source?, token_source?})
//
// **2026-12-25 CN 5.13.2 真机抓包（个人号）**：5.13.x 起个人号也发这两个头：
//
//	X-Auth-Method: bearer
//	X-Userinfo:    base64({"uin":"<uid>","token_source":"bearer"})
//
// 其中 method 不再是 JWT 的 token_source 声明（该号 JWT 声明是 enterprise_switch，
// 但线上值是 bearer）——5.13.x 的 CLI 把 method 取成注册 run 时的鉴权方式（bearer），
// 与 JWT 声明无关。5.8.x/5.9.x 时代个人号两个头都不发（旧实测结论），已过期。
//
// 静态 API Key 账号（无 Bearer JWT）仍按旧口径零注入：客户端没有这种形态，
// 不臆造 bearer 值。
func (c *Client) injectIdentityHeaders(req *http.Request, a *auth.Auth) {
	if a == nil || a.UID == "" {
		return
	}
	if a.IsAPIKey() {
		// 静态 Key 账号：非桌面登录形态，保持零注入。
		return
	}
	enterprise := strings.TrimSpace(a.EnterpriseID)
	method := "bearer"
	idSource := a.IdSource()
	if idSource != "" {
		req.Header.Set("X-Id-Source", idSource)
	}
	req.Header.Set("X-Auth-Method", method)
	// X-Userinfo 的每段都是**条件拼接**：缺哪个维度就不出现该键，而不是写空串。
	payload := map[string]any{"uin": a.UID}
	if enterprise != "" {
		payload["owner_uin"] = enterprise
	}
	if idSource != "" {
		payload["id_source"] = idSource
	}
	payload["token_source"] = method
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	req.Header.Set("X-Userinfo", base64.StdEncoding.EncodeToString(raw))
}

// injectCodeBuddyRequest 在 req 注入 X-CodeBuddy-Request: 1。
// **仅 chat 路径调用**：5.9.3 真机只有 /v2/chat/completions 带该头（7/7），
// 其余 30+ 业务路径一条都没有。
func (c *Client) injectCodeBuddyRequest(req *http.Request) {
	req.Header.Set("X-CodeBuddy-Request", "1")
}

// ChatMeta 一次 chat 出站的会话头族元数据（issue #35：后台按 X-Conversation-Request-ID
// 聚合请求，官方客户端一次 user send 内所有 tool call/重试/换号复用同一个 ID）。
// handler 在轮转循环外生成 conversationID / conversationRequestID，循环内每次出站
// 复用同值；TraceID 透传入站值（空 = 回落 conversationRequestID）。
// messageID（消息级，每条独立）由 ChatHeaders 内部生成，无需外部可见。
type ChatMeta struct {
	// Model 本轮实际请求的网关模型名（已映射后的名字，可带 realm 前缀）。
	// 只用于网关侧策略（按模型的首字节超时），不注入任何请求头——上游不认识它。
	Model          string
	ConversationID string // X-Conversation-ID：body 提取的入站值，空则不发（透传优先，不伪造）
	// CacheKeyID prompt_cache_key 的会话段来源（网关派生的粘性会话键 sessKey）。
	// 与 ConversationID 分开：头是「客户端声明的会话」，缓存槽是「网关认的同一会话」——
	// 无 conversation_id 的客户端（Claude Code 等）只填这个，头部仍不伪造。
	CacheKeyID            string
	ConversationRequestID string // X-Conversation-Request-ID：对话轮级聚合主键，必发
	// RootRequestID X-Root-Request-ID：**会话级根**请求 ID（真机取 session.meta.rootRequestId，
	// 会话首个请求生成、整会话复用，与轮级的 ConversationRequestID 不是同一个值）。
	// 空 → 回落 ConversationRequestID：真机 chat 7/7 都带该头，零值 meta 的调用方
	// （夜猫子、面板任务、测试）不能因为「没有根」就把头整个丢掉。
	RootRequestID string
	TraceID       string // X-Trace-ID：入站透传值，空则回落 conversationRequestID
	// AgentType X-Agent-Type 场景枚举：空 = main（用户主对话）。网关自发、不属于用户
	// 对话的模型调用（面板自动任务、夜猫子、工具侧摘要）填 auxiliary。真机另有
	// compaction / subagent / team 三档，网关没有对应路径，故不预留假值。
	AgentType string
}

// ChatHeaders 在 common 之上加 chat 专属的账号头。
// 缺省字段用 X-No-* 约定（与 CodeBuddy 官方 CLI 一致）。
// clientIP 为本次请求的客户端 IP（按参数传递，不读共享字段——避免并发串扰）；
// PassthroughIP=false 或 clientIP 为空时不注入 IP 头。
// meta 为会话头族元数据（纯新增，不改既有头），见 injectConversationHeaders。
// body 为本次出站请求体（可选，用于 custom 模型判定：meta.Model 为空时回落 body.model）。
func (c *Client) ChatHeaders(req *http.Request, a *auth.Auth, clientIP string, meta ChatMeta, body ...[]byte) {
	c.CommonHeaders(req, a)
	// chat 出站头剥离：CommonHeaders 是 REST 层通用形态，桌面端 chat 并不发这几个
	// （两版客户端真机实测，见 capture/raw3 + capture/raw8 的逐头对照）：
	//   Origin / Referer     ← CLI 客户端没有浏览器语义，chat 路径从不发
	//   Accept-Language      ← 桌面端 chat 不发（billing 层才偶发 zh）
	// X-Machine-ID / X-Session-ID 已从 CommonHeaders 整体移除（客户端从不发），
	// 这里保留 Del 是给外部直接构造的 req 兜底，无副作用。
	req.Header.Del("Origin")
	req.Header.Del("Referer")
	req.Header.Del("Accept-Language")
	req.Header.Del("X-Machine-ID")
	req.Header.Del("X-Session-ID")
	// Accept-Encoding：**必须删掉交给 net/http 自己写 gzip**。
	//
	// CommonHeaders 已按真机声明 `gzip, compress, deflate, br`（RPC 链路由
	// doJSON 的 decodeResponseBody 自己解压）。但 chat 是 **SSE 长流**：一旦显式
	// 声明就关闭 net/http 的透明解压，resp.Body 变成压缩流，ChatStreamContext
	// 原样透传给下游 → 客户端收到乱码。这条链路的解压改造要动 monitorBody /
	// idle 监控 / 首包计时三处，风险远大于一个头带来的收益，故保持 Go 自动 gzip。
	//
	// 已知残留差异（写死在这里，别再当"忘了"）：真机 chat 是
	// `Accept-Encoding: gzip, compress, deflate, br`，我们是 `gzip`。
	req.Header.Del("Accept-Encoding")
	// Accept 与官方 chat 完全一致：客户端只发 application/json，照样收 SSE 流
	// （两版实测；旧值多带 ", text/event-stream" 属自造）。
	// Accept-Encoding 的处理见上方 Del —— chat 保持 Go 自动 gzip。
	req.Header.Set("Accept", "application/json")
	// 实验性 Linux 身份（5.11.8 抓包）：chat 带 X-Requested-With；5.13.x Windows 不发。
	if c.linuxClientFor(a) {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	// X-Requested-With（Windows 5.13.x）：真机 chat **不再发**（2026-12-25 CN 5.13.2 抓包，
	// main 与 auxiliary 两条 /v2/chat/completions 都没有）。5.9.3/5.11.3 时代 chat 带它，
	// 5.13.x 的 chat 改由内置 CLI 的模型层直发（axios），只有 RPC 族（/v3/config 等）
	// 仍带 X-Requested-With。CommonHeaders 对 RPC 族照旧设置，这里显式删掉。
	// User-Agent：chat 走 OpenAI SDK 的 buildUserAgent，首段**恒为驼峰 productName**
	// `WorkBuddy/<ver>`，第二段才是品牌 slug——与 RPC/REST 层（首段即 slug，见
	// rpcUAFor）不同。CommonHeaders 已按 RPC 形态设过，这里按 chat 形态覆盖。
	//
	//	CN 5.13.2    → WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0
	//	global 5.13.4 → WorkBuddy/5.13.4 workbuddy-ai/5.13.4 CLI/2.185.0
	//
	// 2026-10-30 双版本真机 /v2/chat/completions 实测即上式（同一会话里 RPC 族
	// 首段是 slug，两族并存本身就是官方形态）。
	req.Header.Set("User-Agent", c.cliUAFor(a))
	// AccessToken 加锁快照：keepalive 定时刷新会在 a.mu 内改写它，锁外直读构成数据竞争
	// （见 auth.AccessTokenValue 注释）。
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
		// 静态 API Key 账号：官方 CLI 两个头都发（Authorization 与 X-API-Key 任一
		// 均可鉴权）。双头对齐官方形态，避免只看 X-API-Key 的边缘网关判定缺头。
		if a.IsAPIKey() {
			req.Header.Set("X-API-Key", at)
		}
	} else {
		req.Header.Set("X-No-Authorization", "true")
	}
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	} else {
		req.Header.Set("X-No-User-Id", "true")
	}
	// 安全红线：绝不在 chat 请求里携带 X-Refresh-Token。
	// 企业/域头：**只发有值的**。桌面端个人号实测两个方向都不发 X-No-* 哨兵头
	// （capture/raw3 国际版、capture/raw8 国内版，逐头对照均无 X-No-Enterprise-Id /
	// X-No-Department-Info）。旧实现用 X-No-* 声明「无企业」，那是 CodeBuddy CLI 的
	// 约定，不是 WorkBuddy 桌面端的形态——多发一个客户端从不发的头同样是指纹。
	if a != nil && !a.IsGlobal() {
		if a.EnterpriseID != "" {
			req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		}
		// X-Domain 必发：5.9.3 真机 chat 恒带 `X-Domain: www.workbuddy.cn`（裸主机名）。
		// auth 文件没写 domain 时回落 chat base 的主机名，而不是干脆不发——该头缺失
		// 同样是可判别形态（客户端从无「缺 X-Domain 的 chat」）。
		req.Header.Set("X-Domain", c.chatHost(a))
	} else {
		c.injectGlobalChatHeaders(req, a)
	}
	// 用量归属头：默认伪造 WorkBuddy 桌面端指纹（client_name="SaaS" 还原旧行为）。
	c.injectAttribution(req, a, meta.AgentType)
	// X-Private-Data: **false** —— 5.9.3 真机实测值为 "false"，不是 "true"。
	//
	// 客户端逻辑（cli/dist 反编译 applyPrivateDataHeaderPolicy + ModelProvider）：
	//
	//	p[PRIVATE_DATA_HEADER] = resolveModelOptimizationEnabled(...) ? "false" : "true"
	//
	// 即「开了模型优化（默认开）→ 声明 false（允许用于改进）」；只有企业版或用户显式
	// 关掉优化时才发 "true"。真机 7 条 /v2/chat/completions 全部是 `X-Private-Data: false`
	// （含 main 与 auxiliary 两条链）。旧实现写死 "true"，与客户端默认态相反。
	// 2026-10-28 补：值不再写死 false —— privateDataHeaderValue 按账号形态二选一
	// （企业版默认关模型优化 → true；个人号 → false）。
	if c.codeBuddyCLIFor(a) && !a.IsEnterprise() {
		// codebuddy CLI 档：个人号 false（企业号保持 true）。
		req.Header.Set("X-Private-Data", "false")
	} else {
		req.Header.Set("X-Private-Data", privateDataHeaderValue(a))
	}
	// custom 模型（网关自定义模型名，如 cn:custom-* / custom-* / 带 custom 前缀的
	// 别名）不带 X-Private-Data：该头按官方模型策略注入，自定义模型没有对应策略。
	// 仅在 CN codebuddy 协议档生效，切到 workbuddy 时完整恢复桌面行为。
	if c.codeBuddyCLIFor(a) && (isCustomModel(meta.Model) || (len(body) > 0 && bodyModelIsCustom(body[0]))) {
		req.Header.Del("X-Private-Data")
	}
	// 身份头族（X-Auth-Method / X-Userinfo）：按账号形态条件注入，见
	// injectIdentityHeaders——个人号三头全不发才是官方形态。
	// 实验性 Linux 5.11.8 抓包两者都没有（无 X-Auth-Method / X-Userinfo）。
	if !c.linuxClientFor(a) {
		c.injectIdentityHeaders(req, a)
	}
	// 客户端 IP 透传（仅 PassthroughIP=true 且本次请求带 IP）。
	c.injectClientIP(req, clientIP)
	// 设备风控头：auth 每号 > config 全局 > 文件兜底；空则不注入。
	c.injectDeviceToken(req, a)
	// 会话头族（对话/请求/消息/B3 链路），见 injectConversationHeaders。
	c.injectConversationHeaders(req, a, meta)
	// SDK / agent 段指纹头（x-stainless-* / x-agent-type / x-agent-intent）。
	c.injectClientSDKHeaders(req, a, meta.AgentType)
	if c.linuxClientFor(a) {
		// Linux 5.11.8 chat 仍带这两个头（5.13.x 已移除；抓包 Linux 5.11.8 有）。
		c.injectCodeBuddyRequest(req)
		req.Header.Set("acp-connection-id", acpConnectionID())
	}
	// X-CodeBuddy-Request: 1 —— 5.9.3 真机**仅 chat** 携带；2026-12-25 CN 5.13.2 抓包
	// 显示 5.13.x chat **已不再发**（main/auxiliary 两条都没有，CLI 里该头只剩回环健康检查
	// 用）。故 chat 不再注入。
	// X-Agent-Runtime: local-agent —— 5.9.3 真机 chat 必带（本地 agent 运行时）。
	// 值是枚举 ["local-agent","cloud-agent","agent-agent"] 之一，桌面端本地对话取
	// local-agent；客户端常量表 hK.AGENT_RUNTIME 与 cli resolveAgentRuntime 同源。
	if c.codeBuddyCLIFor(a) {
		req.Header.Set("X-Agent-Runtime", codeBuddyAgentRuntime)
	} else {
		req.Header.Set("X-Agent-Runtime", agentRuntimeLocal)
	}
	// baggage：W3C 传播头，客户端把会话/轮次 ID 以逗号分隔的 k=v 列表塞进去
	// （真机：buddyId=,buddyName=,codebuddy.session_id=<conv>,codebuddy.conversation_request_id=<req>）。
	// 注意空值也发（`buddyId=`），是与 OTel baggage 序列化一致的形态，不是漏填。
	c.injectBaggage(req, a, meta)
}

// privateDataHeaderValue 出站 X-Private-Data 取值。
//
// 客户端逻辑（cli/dist 反编译 applyPrivateDataHeaderPolicy）：
//
//	A = resolveModelOptimizationEnabled({explicitEnabled, productDefaultEnabled, isEnterpriseEdition})
//	p[PRIVATE_DATA_HEADER] = A ? "false" : "true"
//	resolveModelOptimizationEnabled = (t,i,n) => typeof t=="boolean" ? t : !n && (i ?? true)
//
// 其中 productDefaultEnabled = !productFeatures.DefaultModelOptimizationOff，i.e.
//
//	真机值 = 企业版 || (发行版 DefaultModelOptimizationOff==true) ? "true" : "false"
//
// **判定维度是发行版，不是账号形态**——2026-10-30 双版本真机 + 拆包双向确认：
//
//	国际版 5.9.4  product.json DefaultModelOptimizationOff = true  → 个人号发 "true"（实测 4/4 条）
//	国内版 5.9.3  product.json DefaultModelOptimizationOff = false → 个人号发 "false"（实测）
//
// 旧实现按「企业号 → true，其余 false」，把国际版个人号判成 false，方向正好相反
// （每条 chat 都错）。网关没有「用户手动关优化」这个开关可读，故按 realm 取发行版默认。
func privateDataHeaderValue(a *auth.Auth) string {
	if a == nil {
		return "false"
	}
	if a.IsEnterprise() {
		return "true"
	}
	// 国际版（workbuddy.ai / codebuddy.ai）发行版默认关模型优化 → 声明 true。
	if a.IsGlobal() {
		return "true"
	}
	return "false"
}

// isCustomModel 报告本轮出站模型名是否为自定义模型（meta.Model 为空时回落到
// 本次出站 body 的 model 字段；ChatHeaders 直接调用方无 meta.Model 时同样覆盖）。
// 只识别明确的 custom 语义（cn:custom-* / global:custom-* / custom-* / *-custom），
// 避免误伤官方模型（含混合名）。
func isCustomModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.IndexByte(m, ':'); i >= 0 {
		m = m[i+1:]
	}
	return m == "custom" || strings.HasPrefix(m, "custom-") ||
		strings.HasPrefix(m, "custom/") || strings.HasSuffix(m, "-custom")
}

// bodyModelIsCustom 从出站 chat body 的 model 字段判定自定义模型。
// 只扫描首个 JSON 对象、上限 64 KiB，失败一律 false（不因解析问题改头）。
func bodyModelIsCustom(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 64<<10 {
		trimmed = trimmed[:64<<10]
	}
	var obj struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(trimmed, &obj) != nil {
		return false
	}
	return isCustomModel(obj.Model)
}

// injectGlobalChatHeaders global 账号的 chat 专属域声明头。
//
// 只发 X-Domain：桌面端个人号实测并不发 X-No-Enterprise-Id（旧实现按 CodeBuddy CLI
// 约定补的哨兵头），国际版 5.8.4 与国内版 5.8.3 的真机报文里都不存在该头
// （capture/raw3/001-chat.json、capture/raw8/002-chat.json）。
func (c *Client) injectGlobalChatHeaders(req *http.Request, a *auth.Auth) {
	if a == nil || !a.IsGlobal() {
		return
	}
	req.Header.Set("X-Domain", "www.workbuddy.ai")
}

// injectConversationHeaders 注入官方客户端会话头族（issue #35 后台聚合）。
// 头族分四层，各司其职：
//   - X-Conversation-ID：会话级，多轮稳定。客户端声明（body conversationId）→ 原值透传；
//     客户端没声明 → 用网关的 uid 隔离会话键（见 issue #169 实验：该头是前缀缓存槽的
//     实际来源，缺了它大前缀在 hy4/step 这类后端上恒 0% 命中）；两者都没有（零值
//     ChatMeta）→ 现造 32 hex，**不留空**——上游按三件套是否齐全做渠道校验，缺任一头
//     即 400 code=11-128 "conversation id missing"。
//   - X-Conversation-Request-ID：**对话轮级聚合主键**，必发。一次 user send 内的
//     所有 tool call/重试/换号/降级复用同一个 → 后台按它聚合成一条（不再碎片化）。
//   - X-Conversation-Message-ID = X-Request-ID：消息级，每条独立（32 位 hex）。
//   - X-Root-Request-ID：= conversationRequestID（根请求追踪）。
//   - X-Trace-ID：入站透传，否则独立新值（**不**回落 conversationRequestID——官方实测
//     两族恒不相等，见下方实现注释）。
//   - X-B3-TraceId / X-B3-SpanId / X-B3-Sampled：链路族，TraceId 跟随 X-Trace-ID。
//     B3 规范只认 16/32 hex TraceId 与 16 hex SpanId；入站透传值非法时 TraceId 回落
//     messageID（恒 32 hex），SpanId 取 messageID[:16]（每消息新）。
func (c *Client) injectConversationHeaders(req *http.Request, a *auth.Auth, meta ChatMeta) {
	uid := a.UID
	linux := c.linuxClientFor(a)
	convReqID := meta.ConversationRequestID
	if convReqID == "" {
		// 零值 meta（直接调 ChatHeaders 的调用方/测试）也要保证聚合主键必发：
		// 本级补一个 32 hex，调用方（handler）已生成稳定的不走到这里。
		convReqID = session.NewMessageID()
	}
	// 网关的粘性会话键：会话级稳定值的唯一来源（X-Conversation-ID 兜底、
	// acp-connection-id、链路族 trace/parent span 都从它派生）。
	convSrc := cacheKeySource(meta)
	messageID := session.NewMessageID()
	if meta.ConversationID != "" {
		req.Header.Set("X-Conversation-ID", meta.ConversationID)
	} else if convSrc != "" {
		// 客户端没声明会话：用与 prompt_cache_key 同源的 uid 隔离键填该头。
		// 不带 uid 段的话，同一客户端会话打在不同账号上会共用同一个上游缓存槽（见文件头隔离约束）。
		// 形态必须 v7（真机恒 01a1815d-… 时间有序），故走 buildTimeOrderedUUID 而非
		// buildCacheKey——后者是 v4，摆到该头上就是与真机相反的形态（见该函数注释）。
		if linux {
			// 实验性 Linux 5.11.8 抓包：X-Conversation-ID 是 v4 UUID。
			req.Header.Set("X-Conversation-ID", buildCacheKey(uid, convSrc))
		} else {
			req.Header.Set("X-Conversation-ID", buildTimeOrderedUUID(uid, convSrc, ""))
		}
	} else {
		// 零值 ChatMeta（夜猫子对话、面板模型任务等无 body 会话概念的调用方）：
		// 头族是**渠道校验**的一部分——上游要求三件套齐全，缺任一头即 400
		// code=11-128 "conversation id missing"（官方客户端 chat/speech 都带）。
		// 故不留空，现造一个**客户端同形态**的时间有序 UUIDv7。旧实现发 32 hex 无
		// 横线串，而 5.9.3 真机的 X-Conversation-ID 恒为 `01a1815d-dacf-75f1-…`
		// 这种 36 字符 v7 形态（见 session.NewTimeOrderedID）。
		if linux {
			req.Header.Set("X-Conversation-ID", session.NewConversationID())
		} else {
			req.Header.Set("X-Conversation-ID", session.NewTimeOrderedID())
		}
	}
	req.Header.Set("X-Conversation-Request-ID", convReqID)
	req.Header.Set("X-Conversation-Message-ID", messageID)
	req.Header.Set("X-Request-ID", messageID)
	// X-Root-Request-ID：真机取 session.meta.rootRequestId（会话根，整会话复用），
	// 删掉「恒等于轮级聚合主键」的旧行为——那让该头只是 X-Conversation-Request-ID 的
	// 复制品，两族恒等本身就是网关自造的痕迹（真机两者语义分层：根 vs 轮）。
	// 调用方给不出会话根时（零值 meta）仍回落轮级值，头不丢。
	rootReqID := meta.RootRequestID
	if rootReqID == "" || linux {
		// Linux 5.11.8 抓包：X-Root-Request-ID 恒等于轮级 X-Conversation-Request-ID。
		rootReqID = convReqID
	}
	if c.codeBuddyCLIFor(a) {
		// codebuddy CLI 档：X-Root-Request-ID = X-Conversation-Request-ID（32 hex）。
		rootReqID = convReqID
	}
	req.Header.Set("X-Root-Request-ID", rootReqID)
	// X-Trace-ID 与 request id **互不回落**：国际版真机实测，X-Trace-ID 恒为一条独立
	// 的 32 hex，而 X-Conversation-Request-ID 是另一条时间有序 ID（01a160b2…），
	// 二者从无相等。入站透传值仍优先（客户端自己给了就尊重）。
	//
	// 2026-12-02 国际版抓包（11 条 chat flow，跨 2 个会话）修正了「每请求随机」：
	// **trace 与 parent span 都是会话级常量，只有 span 每次调用新值**——
	//	会话 A（acp 01a235f1…）3 条：trace 792fb0e4… parent 1ec956eb… span 各不相同
	//	会话 B（acp 01a235fa…）8 条：trace 2cf4824d… parent 88cdb0bc… span 各不相同
	// 同一会话内还混着 auxiliary（标题生成）与 main（主对话）两类调用，trace/parent 依然
	// 共用——说明它挂在 OTel 的会话上下文上，不是挂在轮或请求上。网关每次 inbound
	// 请求各造一个新 trace，等于让同一条用户链路在上游看来是 N 条互不相干的链路。
	traceID := effectiveTraceID(uid, meta)
	req.Header.Set("X-Trace-ID", traceID)
	// B3 跟着 trace 走（官方 X-B3-TraceId == X-Trace-ID），而不是 request id。
	b3Trace := traceID
	if !validTraceID(b3Trace) {
		b3Trace = messageID // 入站透传值非法（含横线/超长/非 hex）→ 回落恒 32 hex
	}
	req.Header.Set("X-B3-TraceId", b3Trace)
	// SpanId 必须独立随机：官方 span 与 trace/request 均无关系，且同会话内逐次变化。
	// 曾用 messageID[:16]，那会把这个头的 12 hex 时间前缀一起带出来。
	spanID := session.NewSpanID()
	req.Header.Set("X-B3-SpanId", spanID)
	// ParentSpanId：官方每条 chat 都带，且**同会话恒定**（上表两次调用同值）。
	// 网关没有真实 span 树，按会话键派生一个稳定 16 hex——语义与真机一致：同会话的
	// 各次调用共享同一个父 span，父子关系可被上游串起来。
	parentSpanID := ""
	if convSrc != "" {
		parentSpanID = sessionParentSpanID(uid, convSrc)
	} else {
		// 无会话源（零值 meta / 面板任务）：没有「会话」可挂，退回独立随机值。
		parentSpanID = session.NewSpanID()
	}
	req.Header.Set("X-B3-ParentSpanId", parentSpanID)
	req.Header.Set("X-B3-Sampled", "1")
	// B3 单头与 W3C traceparent：官方两版都双发（b3 = trace-span-flags-parent，
	// traceparent = 00-trace-span-flags）。缺这两个头时只有 X-B3-* 三件套，
	// 而客户端从不只发三件套。
	req.Header.Set("b3", b3Trace+"-"+spanID+"-1-"+parentSpanID)
	req.Header.Set("traceparent", "00-"+b3Trace+"-"+spanID+"-01")
	// acp-connection-id：5.9.3 真机 chat 带过，但 2026-12-25 CN 5.13.2 抓包显示
	// **5.13.x chat 已不再发**（main/auxiliary 两条 /v2/chat/completions 都没有；该头在
	// 5.13.x CLI 里只用于 ACP 会话初始化，不在模型请求头集里）。故不再注入。
	// 保留 convSrc 计算：X-Conversation-ID 兜底与链路族 trace/parent span 仍从它派生。
	_ = convSrc
}

// 官方 chat 出站的自报 SDK 指纹（国际版 5.8.4 与国内版 5.8.3 实测**完全一致**，
// 见 capture/raw3/001-chat.json 与 capture/raw8/002-chat.json）。
//
// 这些是 openai-node SDK 自动加的 x-stainless-* 头 + 业务语义头 x-agent-type/intent。
// 网关是 Go 实现，没有对应的 SDK 运行时；这里按官方实测值固定，理由是「客户端形态
// 一致性」优先——不发这几个头，上游看到的是一份缺了 SDK 段的残缺头集合。
// 一旦客户端版本变化（package-version / node 版本），这几个常量需要跟着更新。
const (
	clientArch    = "x64"
	clientOS      = "Windows"
	clientLang    = "js"
	clientRuntime = "node"
	// clientNodeVer 客户端进程的 node 版本：CLI 用 Electron 的 node 跑
	// （ELECTRON_RUN_AS_NODE=1 WorkBuddy-app.exe -e "process.version" → v22.21.1，
	// 5.13.2 与 5.13.4 两侧相同），SDK 的 X-Stainless-Runtime-Version 取 process.version。
	clientNodeVer = "v22.21.1"
	// clientSDKVer 官方 chat 链路内置的 openai-node SDK 版本（X-Stainless-Package-Version）。
	// 2026-12-25 拆包：5.13.2 / 5.13.4 的 @genie/agent-harness（0.2.0-beta.16）与 cli 懒加载
	// chunk（lazy-lite-wb/4829、9781）里都是 `X-Stainless-Package-Version: "7.39.0"`
	// （SDK getUserAgent() → `OpenAI/JS 7.39.0`）。旧值 6.25.0 是 5.9.3 抓包时代的 SDK。
	clientSDKVer = "7.39.0"
	// agentCoreValue / featureModuleValue 5.13.x CLI 的 ModelProvider 给每条模型请求
	// 无条件写的两个头。
	//
	// 2026-12-25 CN 5.13.2 真机抓包（main + auxiliary 两条 /v2/chat/completions）：
	//   X-Agent-Core 恒 "agent-cli"；
	//   X-Feature-Module 按场景：main → "local-task"，auxiliary → 空串。
	//   静态拆包印证：renderer 的 use-claw-control 把本地任务的 telemetryClientInfo.featureModule
	//   置为 "local-task"（claw 为 "local-claw"），辅助链没有该值 → 代码里 `?? ""` 写成空值头。
	agentCoreValue         = "agent-cli"
	featureModuleValue     = ""
	featureModuleLocalTask = "local-task"
	agentTypeMain          = "main"
	agentIntentCrf         = "craft"
	// agentTypeAuxiliary 辅助链档位：真机 resolveModelCallAgentType 的次要分支取值，
	// 用于非用户主对话的模型调用（标题/摘要/网关自发任务）。主对话恒 main。
	agentTypeAuxiliary = "auxiliary"
)

// X-Agent-Type 的服务层取值（ChatMeta.AgentType 用）：空串等价 AgentTypeMain。
const (
	AgentTypeMain      = agentTypeMain
	AgentTypeAuxiliary = agentTypeAuxiliary
)

// injectClientSDKHeaders 注入 x-stainless-* 与 x-agent-* 两族出站头。
// 仅在 chat 路径调用（ChatHeaders）——billing / checkin 等 REST 域没有真机对照证据，
// 不臆造。
//
// 2026-12-25 静态拆包（CN 5.13.2 / WorkBuddy AI 5.13.4 的 cli/dist/codebuddy-lite-wb.mjs，
// ModelProvider 的模型请求头组装段）：5.13.x 起客户端在每条模型请求上**无条件**再写
// 两个头（此前 5.11.3 抓包的 47 个头里没有它们，属新版新增）：
//
//	X-Agent-Core: agent-cli        ← 字面量写死（CLI 版 agent 核心）
//	X-Feature-Module: <空串>        ← resolveFeatureModule({ideType, ideName})：
//	                                   桌面端 ideType/ideName 都是 WorkBuddy（非 "cli"）
//	                                   → undefined → `?? ""` 写成空值头。
//	                                   （同文件另一处 base 头构造函数只在 truthy 时才写，
//	                                   所以桌面端 chat 实际发的是空值头，不是缺头。）
//
// 条件头（**不**注入，网关没有对应请求形态）：
//
//	X-Compaction / X-Context-Compacted  仅 compaction 请求带（applyCompactionHeaders）
//	X-Parent-Conversation-ID            仅子会话/分叉会话带
func (c *Client) injectClientSDKHeaders(req *http.Request, a *auth.Auth, agentType string) {
	linux := c.linuxClientFor(a)
	codebuddy := c.codeBuddyCLIFor(a)
	// X-Agent-Type 按场景取（ChatMeta.AgentType）：空 = 用户主对话 main；
	// auxiliary = 网关自发/辅助链。真机还会出 compaction/subagent/team，网关无对应
	// 路径，不臆造。旧实现恒发 main，等于让面板任务、夜猫子都自称用户主对话。
	if agentType == "" {
		agentType = agentTypeMain
	}
	req.Header.Set("X-Agent-Type", agentType)
	req.Header.Set("X-Agent-Intent", agentIntentCrf)
	if !linux {
		// Linux 5.11.8 抓包没有这两个头（5.13.x 才新增）。
		if codebuddy {
			req.Header.Set("X-Agent-Core", "agent-cli")
			req.Header.Set("X-Feature-Module", codeBuddyFeatureModule)
		} else {
			req.Header.Set("X-Agent-Core", agentCoreValue)
			// X-Feature-Module：主对话（本地任务）→ "local-task"；辅助链 → 空串（真机抓包）。
			fm := featureModuleValue
			if agentType == agentTypeMain {
				fm = featureModuleLocalTask
			}
			req.Header.Set("X-Feature-Module", fm)
		}
	}
	osName, sdkVer := clientOS, clientSDKVer
	nodeVer := clientNodeVer
	if linux {
		osName, sdkVer = "Linux", linuxClientSDKVersion
	} else if codebuddy {
		osName, nodeVer = "Linux", codeBuddyClientNodeVersion
	}
	req.Header.Set("X-Stainless-Lang", clientLang)
	req.Header.Set("X-Stainless-Package-Version", sdkVer)
	req.Header.Set("X-Stainless-OS", osName)
	req.Header.Set("X-Stainless-Arch", clientArch)
	req.Header.Set("X-Stainless-Runtime", clientRuntime)
	req.Header.Set("X-Stainless-Runtime-Version", nodeVer)
	req.Header.Set("X-Stainless-Retry-Count", "0")
}

// agentRuntimeLocal 出站 X-Agent-Runtime 取值（桌面端本地 agent）。
const agentRuntimeLocal = "local-agent"

// injectBaggage 注入 W3C `baggage` 头，对齐客户端 chat 出站形态。
//
// 5.9.3 真机逐字（main 与 auxiliary 两条链同形）：
//
//	baggage: buddyId=,buddyName=,codebuddy.session_id=<X-Conversation-ID 同值>,
//	         codebuddy.conversation_request_id=<X-Conversation-Request-ID 同值>
//
// 客户端由 OTel W3CBaggagePropagator 序列化（空值保留 `k=` 形态），故 buddyId /
// buddyName 恒为空串但仍在列表里。这里照抄：两个 buddy 键发空值，两个 codebuddy.*
// 键取本次出站真实值，保证与同请求的 X-Conversation-ID / X-Conversation-Request-ID
// 一致（头体不一致本身就是可判别形态）。
func (c *Client) injectBaggage(req *http.Request, a *auth.Auth, meta ChatMeta) {
	conv := meta.ConversationID
	if conv == "" {
		conv = req.Header.Get("X-Conversation-ID")
	}
	reqID := meta.ConversationRequestID
	if reqID == "" {
		reqID = req.Header.Get("X-Conversation-Request-ID")
	}
	if c.linuxClientFor(a) {
		// Linux 5.11.8 抓包：还是旧 4 成员 baggage（无 workbuddy.* / x-agent-intent）。
		req.Header.Set("baggage", "buddyId=,buddyName=,codebuddy.session_id="+conv+
			",codebuddy.conversation_request_id="+reqID)
		return
	}
	// 2026-12-25 CN 5.13.2 真机抓包（main + auxiliary 两条 /v2/chat/completions 逐字一致，
	// 只有 client_send_time 不同）：baggage 现在是 **8 个成员**，顺序固定：
	//
	//	buddyId=,buddyName=,workbuddy.prompt_request_id=<traceId>,
	//	workbuddy.client_send_time=<ms>,codebuddy.session_id=<conv>,
	//	workbuddy.client_platform=pc,codebuddy.conversation_request_id=<req>,
	//	x-agent-intent=craft
	//
	//   - prompt_request_id = 本次请求的 X-Trace-ID / X-B3-TraceId（真机两者同值）
	//   - client_send_time  = 发送时刻 epoch 毫秒
	//   - client_platform   = 固定 "pc"
	//   - x-agent-intent    = 与 X-Agent-Intent 同值（craft）
	//
	// 5.9.3/5.9.4 时代只有 4 个成员（buddyId/buddyName/session_id/conversation_request_id），
	// 5.13.x 的 CLI 把这几项也放进了 baggage。
	trace := req.Header.Get("X-Trace-ID")
	if trace == "" {
		trace = req.Header.Get("X-B3-TraceId")
	}
	req.Header.Set("baggage", "buddyId=,buddyName="+
		",workbuddy.prompt_request_id="+trace+
		",workbuddy.client_send_time="+strconv.FormatInt(time.Now().UnixMilli(), 10)+
		",codebuddy.session_id="+conv+
		",workbuddy.client_platform=pc"+
		",codebuddy.conversation_request_id="+reqID+
		",x-agent-intent="+agentIntentCrf)
}

// validTraceID 判断 B3 TraceId 是否合法：16 或 32 位 hex（大小写均可）。
// 官方客户端生成的 conversationRequestId 是 32 位 hex（UUID 去横线），入站透传值
// 可能是任意形状（含横线/超长/非 hex），直接塞进 B3 头会破坏链路关联（issue #35）。
func validTraceID(s string) bool {
	if len(s) != 16 && len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

// attributionClientName 生效的用量归属名：ClientName 非空取之；
// 空默认 "WorkBuddy"（伪造官方桌面端指纹；显式配 "SaaS" 可还原旧行为）。
func (c *Client) attributionClientName() string {
	if c != nil && c.ClientName != "" {
		return c.ClientName
	}
	return "WorkBuddy"
}

// injectAttribution 注入用量归属头（X-Agent-Purpose / X-IDE-* / X-Product）。
// 仅在 chat/completions 路径生效（ChatHeaders 调用）。
//
// X-Product 恒为 "SaaS"，与 X-IDE-* 分开取值——这是真机抓包纠正过的形态（issue #51）：
//
//	国际版 5.8.4 出站：X-Product: SaaS  X-IDE-Name: WorkBuddy  X-IDE-Type: WorkBuddy  X-IDE-Version: 5.8.4
//	（capture/raw3/001-chat.json 官方全量头；CN 侧 desktop.go 文件头的逆向结论同为 SaaS）
//
// 旧实现让 X-Product 也取客户端名（=WorkBuddy），于是同一个头官方发 SaaS、网关发 WorkBuddy
// ——「同名不同值」比多一个头更容易被规则命中。X-IDE-* 才是承载产品名的地方。
func (c *Client) injectAttribution(req *http.Request, a *auth.Auth, agentType string) {
	name := c.attributionClientName()
	if c.codeBuddyCLIFor(a) {
		name = "CLI"
	}
	// X-Product 是 SKU 段，恒 SaaS：官方两版实测都不是产品名。
	req.Header.Set("X-Product", "SaaS")
	if name == "SaaS" {
		// 显式 ClientName=SaaS：仅声明 SKU，不补 X-IDE-*（旧行为，保留兼容）。
		return
	}
	// X-Agent-Purpose：2026-12-25 CN 5.13.2 抓包实测按场景分档——
	//   main      → "conversation"
	//   auxiliary → "conversation_topic"（话题/标题生成那条辅助链）
	purpose := "conversation"
	if agentType == agentTypeAuxiliary {
		purpose = "conversation_topic"
	}
	req.Header.Set("X-Agent-Purpose", purpose)
	req.Header.Set("X-IDE-Name", name)
	req.Header.Set("X-IDE-Type", name)
	if c.codeBuddyCLIFor(a) {
		req.Header.Set("X-IDE-Version", codeBuddyCLIVersion)
	} else {
		req.Header.Set("X-IDE-Version", c.clientVersion(a))
	}
}

// injectClientIP 在 PassthroughIP 开启时把 clientIP 参数透传给上游（三等价头）。
func (c *Client) injectClientIP(req *http.Request, clientIP string) {
	if c == nil || !c.PassthroughIP || clientIP == "" {
		return
	}
	req.Header.Set("X-Forwarded-For", clientIP)
	req.Header.Set("X-Real-IP", clientIP)
	req.Header.Set("X-Client-IP", clientIP)
}

// ExtractClientIP 从入站请求提取客户端 IP 首段（X-Forwarded-For 首段，回落 X-Real-IP）。
func ExtractClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		for i := 0; i < len(xff); i++ {
			if xff[i] == ',' {
				return strings.TrimSpace(xff[:i])
			}
		}
		return strings.TrimSpace(xff)
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
		return real
	}
	return ""
}

// chatHost 返回当前 chat base 的裸主机名（X-Domain 用），解析失败回落
// www.workbuddy.cn。客户端 X-Domain 恒为主机名，不带 scheme/端口。
func (c *Client) chatHost(a *auth.Auth) string {
	return hostOf(c.chatBase(a), "www.workbuddy.cn")
}

// billingHost 返回当前 billing base 的裸主机名（X-Domain 兜底用）。
func (c *Client) billingHost(a *auth.Auth) string {
	return hostOf(c.billingBase(a), "www.workbuddy.cn")
}

// hostOf 从 base URL 剥出裸主机名（去 scheme 与路径/端口后的 host:port 原样保留
// 会与真机不符，故同时去掉端口）。空 base 回落 fallback。
func hostOf(base, fallback string) string {
	if i := strings.Index(base, "://"); i >= 0 {
		base = base[i+3:]
	}
	if i := strings.IndexByte(base, '/'); i >= 0 {
		base = base[:i]
	}
	if base == "" {
		return fallback
	}
	return base
}

// BillingHeaders billing 接口请求头。
// UA 语义：默认**不设置**（保持现状，Go 客户端自带默认 UA）；仅当显式配置
// c.UserAgent 非空才覆盖——避免默认路径给 billing 引入新的 UA 指纹。
func (c *Client) BillingHeaders(req *http.Request, a *auth.Auth) {
	// AccessToken 加锁快照（同 ChatHeaders：keepalive 可在 a.mu 内改写）。
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	// Accept-Encoding：真机 billing 族 21/21 条全是四段声明（抓包统计，
	// 与 chat / report 同值）。显式声明关闭透明解压，响应由 doJSON 解。
	req.Header.Set("Accept-Encoding", "gzip, compress, deflate, br")
	// X-Request-ID：5.9.3 真机 billing 族必带（checkin 23 条、resource-summary 等全部有）。
	// 值为纯随机 32 hex（无时间前缀）。
	req.Header.Set("X-Request-ID", session.NewTraceID())
	// X-CodeBuddy-Request：billing 族**不发**。Accept-Language 只在
	// get-user-resource-{summary,paid-packages,free-packages} 三条上出现（2026-12-16
	// CN/GL 5.13.1/5.12.5 动态抓包：CN zh、GL en）；其余 billing 路径不发。
	if p := req.URL.Path; strings.HasSuffix(p, "/billing/meter/get-user-resource-summary") ||
		strings.HasSuffix(p, "/billing/meter/get-user-resource-paid-packages") ||
		strings.HasSuffix(p, "/billing/meter/get-user-resource-free-packages") {
		lang := "zh"
		if c != nil && c.globalOn(a) {
			lang = "en"
		}
		req.Header.Set("Accept-Language", lang)
	}
	if c != nil && c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	} else if ua := c.checkinUA(a); ua != "" && isCheckinPath(req.URL.Path) {
		req.Header.Set("User-Agent", ua)
	} else if ua := c.billingUA(a); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
	if a.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		req.Header.Set("X-Tenant-Id", a.EnterpriseID)
	}
	// X-Domain：客户端恒发裸主机名（真机 `X-Domain: www.workbuddy.cn`）。优先用 auth 文件
	// 声明的 domain，空则回落 billing base 的主机名——缺头是可判别形态。
	if d := a.DomainValue(); d != "" {
		req.Header.Set("X-Domain", d)
	} else {
		req.Header.Set("X-Domain", c.billingHost(a))
	}
	// 设备风控头：billing 域（report/travel/balance/checkin）同样注入。
	c.injectDeviceToken(req, a)
	// X-Client-* 身份头：billing 真机同样带（3/3 条 resource-summary 全有），
	// 与 RPC 层同口径按 realm 隔离。
	c.injectClientIdentityHeaders(req, a)
}

// RefreshHeaders refresh 端点专属头（X-Refresh-Token 只允许出现在这里）。
//
// 头族按 5.9.3 真机 /v2/plugin/auth/token/refresh（idx 556）逐头对齐：
//
//	Accept: application/json, text/plain, */*
//	Content-Type: application/json
//	X-Requested-With: XMLHttpRequest
//	X-Domain: www.workbuddy.cn        X-Product: SaaS
//	X-Refresh-Token / X-Auth-Refresh-Source: plugin
//	X-Request-ID / User-Agent(三段) / Authorization / X-User-Id
//
// 客户端这条路径**不发** X-CodeBuddy-Request 与 Accept-Language，且 body 是 `{}`。
func (c *Client) RefreshHeaders(req *http.Request, a *auth.Auth) {
	c.CommonHeaders(req, a)
	if c.linuxClientFor(a) {
		// Linux 官方刷新由 CLI 进程发起（5.11.8 抓包）：不带任何设备令牌头（CommonHeaders
		// 里刚打上的 X-Device-Token-Error 撤掉），带 X-Requested-With。
		req.Header.Del("X-Device-Token-Error")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	// Accept 用客户端值（CommonHeaders 发的是收窄后的 application/json）。
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("X-Refresh-Token", a.RefreshToken)
	if a.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
	}
	// X-Auth-Refresh-Source 对齐官方客户端 refresh 渠道标识 "plugin"（D3）。
	req.Header.Set("X-Auth-Refresh-Source", "plugin")
	// X-Product: SaaS —— 5.9.3 真机 refresh 实测必带。
	req.Header.Set("X-Product", "SaaS")
	// Authorization：真机 refresh **同时**带旧的 access token 与 refresh token
	// （idx 556 两行并存）。旧实现只发 X-Refresh-Token，漏了这个头。
	// 注意与 chat 相反——chat 绝不带 X-Refresh-Token，refresh 则双发。
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	} else {
		req.Header.Set("X-No-Authorization", "true")
	}
	// X-Request-ID / X-User-Id / X-Domain：真机三头齐全，旧实现全漏。
	req.Header.Set("X-Request-ID", session.NewTraceID())
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
	if c.linuxClientFor(a) {
		// Linux 抓包 X-Domain 是 chat 主机（www.workbuddy.cn），不是账号库里的签发域。
		req.Header.Set("X-Domain", c.chatHost(a))
	} else if d := a.DomainValue(); d != "" {
		req.Header.Set("X-Domain", d)
	} else {
		req.Header.Set("X-Domain", c.chatHost(a))
	}
}
