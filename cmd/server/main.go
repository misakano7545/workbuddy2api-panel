// main.go workbuddy2api 入口：加载配置、构建 pool、起调度器与 HTTP 服务。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	_ "net/http/pprof" // WB2API_PPROF 打开时提供 /debug/pprof（默认无监听）
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/alert"
	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/balance"
	"github.com/misakano7545/workbuddy2api-panel/internal/cachestat"
	"github.com/misakano7545/workbuddy2api-panel/internal/credithist"
	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
	"github.com/misakano7545/workbuddy2api-panel/internal/panel"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/proxypool"
	"github.com/misakano7545/workbuddy2api-panel/internal/quotascan"
	"github.com/misakano7545/workbuddy2api-panel/internal/redisstore"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
	"github.com/misakano7545/workbuddy2api-panel/internal/scheduler"
	"github.com/misakano7545/workbuddy2api-panel/internal/server"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
	"github.com/misakano7545/workbuddy2api-panel/internal/taskhist"
	"github.com/misakano7545/workbuddy2api-panel/internal/updater"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
	"github.com/misakano7545/workbuddy2api-panel/internal/usage"
)

// appVersion 面板版本，透出到 /panel/api/overview。
// 本地构建保持 dev。发布构建由 CI 用 -X 注入上海时间（2026.9.26.711），不跟上游 1.x。
var appVersion = "dev"
var appRepository = "misakano7545/workbuddy2api-panel"

// insecureKeyWarning 空 api_key = 完全不鉴权（httpauth.VerifyBearer 对空 key 恒放
// 行），样例占位符 test_key = 人尽皆知的弱密钥；叠加非回环监听（显式配成
// "0.0.0.0:7863" 或 ":7863"）等于把网关与面板 API 暴露给整个内网/公网。返回非空告警文本供启动日志
// 打印，安全状态返回空串。首启自动生成的随机 key 不会命中——这是给「照抄样例 /
// 显式清空」的最后提醒，不阻塞启动。
func insecureKeyWarning(listen, apiKey string) string {
	if apiKey != "" && apiKey != "test_key" {
		return ""
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		host = listen // 非 host:port 形态：按具名地址保守处理（继续告警）
	}
	switch {
	case host == "", host == "0.0.0.0", host == "::":
		// 空 host = 所有网卡，维持告警
	case host == "127.0.0.1", host == "::1", strings.EqualFold(host, "localhost"):
		return "" // 只听回环：暴露面有限，不打扰
	}
	what := "为空（网关与面板完全不鉴权）"
	if apiKey != "" {
		what = "为样例占位符 test_key"
	}
	return fmt.Sprintf("api_key %s，且监听 %s 非回环地址——对外无有效鉴权，请尽快修改配置里的 api_key", what, listen)
}

// usagePathFor 由 state 文件路径推出用量文件路径：同目录、文件名 usage.json。
// 这样 config 里改 state_file 时用量数据跟着走，不需要额外配置项。
func usagePathFor(stateFile string) string { return stateSibling(stateFile, "usage.json") }

// stateSibling 返回与 state 文件同目录的指定文件名路径（相对路径场景回落当前目录）。
// usage.json（用量记录）与 output_probes.json（模型上限探测）共用本规则。
func stateSibling(stateFile, name string) string {
	dir := filepath.Dir(stateFile)
	if dir == "" || dir == "." {
		return name
	}
	return filepath.Join(dir, name)
}

func main() {
	prepareDesktopUI()
	if handled, err := updater.HandleSelfUpdate(os.Args); handled {
		if err != nil {
			log.Printf("[updater] %v", err)
			os.Exit(1)
		}
		return
	}
	cfgPath := flag.String("config", "config.json", "配置文件路径（默认当前目录 config.json；不存在时自动生成推荐配置）")
	flag.Parse()
	// 实际生效的配置路径。必须在 flag.Parse() **之后**取值：flag.String 返回的指针
	// 在 Parse 时才写入命令行值，此前取到的是默认值拷贝，-config 自定义路径时横幅
	// 会报一份根本没读的文件。下面退回「默认+env」时清空，同理（issue #155）。
	loadedFrom := *cfgPath

	cfg, err := Load(*cfgPath)
	if err != nil {
		// errors.Is 才能看穿 Load 里 fmt.Errorf("%w") 的包装；os.IsNotExist 不行。
		if errors.Is(err, fs.ErrNotExist) {
			// 首次运行：目录下没有配置 → 自动落一份推荐配置（含随机 api_key）再加载。
			// 双击 exe / 裸跑 docker 即开，无需先手工复制样例。
			if key, werr := WriteDefault(*cfgPath); werr == nil {
				log.Printf("config %s 不存在，已生成推荐配置（api_key=%s，记录在该文件里，可自行修改）", *cfgPath, key)
				cfg, err = Load(*cfgPath)
			}
			if err != nil {
				// 生成失败（目录只读等）：退回纯默认 + env（旧行为兜底），不阻塞启动。
				log.Printf("config %s not found (auto-generate failed), using defaults+env: %v", *cfgPath, err)
				loadedFrom = ""
				cfg, err = Load("")
			}
		}
		if err != nil {
			log.Fatalf("load config: %v", err)
		}
	}

	// 升级后新增的配置项在旧 config.json 里是看不见的（运行时已按默认值生效，
	// 但用户翻文件不知道有这个开关，issue #341）。只补缺的键，已有值不动。
	if loadedFrom != "" {
		if added, ferr := FillMissingConfigKeys(loadedFrom); ferr != nil {
			log.Printf("[config] 补齐新配置项失败（不影响运行）：%v", ferr)
		} else if len(added) > 0 {
			// 补齐数量可能几十个，整行打出来没人看：只列前 8 个，其余在文件里。
			show, suffix := added, ""
			if len(show) > 8 {
				show, suffix = show[:8], " …"
			}
			log.Printf("[config] config.json 已补齐 %d 个新配置项（值取默认）：%s%s",
				len(added), strings.Join(show, ", "), suffix)
		}
	}

	auths, err := auth.LoadDir(cfg.AuthDir)
	if err != nil {
		log.Fatalf("load auths: %v", err)
	}
	log.Printf("loaded %d account(s) from %s", len(auths), cfg.AuthDir)

	// redisstore：未配置/连接失败 → Noop（纯内存模式，一切功能照常）。
	store := redisstore.New(cfg.Upstash.URL, cfg.Upstash.Token)

	p := pool.New(cfg.StateFile)
	// 停机序：先 pool.Close()（最后一次 Flush → SaveState 已提交到 store），
	// 再 store.Close() 排空在途异步写（最后一笔 Redis 镜像必须写完才关连接）。
	defer func() {
		p.Close()
		_ = store.Close()
	}()
	p.SetStore(store)
	p.RestoreFromSnapshot() // 择新恢复：Redis 快照比本地新才采用，否则本地优先
	p.SyncToDir(auths)      // 与 auths 目录对齐：新账号加入、已删除文件账号剔除（状态保留）

	// 熔断器 + 在途上限（含 global 分档）+ 连败降权 + 闲置补偿调优（从 config 注入，
	// 非正值回退默认）。
	p.SetBreaker(cfg.Pool.BreakerThreshold, cfg.BreakerCooldownDur, cfg.BreakerCooldownMaxD)
	p.SetMaxInFlight(cfg.Pool.MaxInFlight)
	p.SetMaxInFlightGlobal(cfg.Pool.MaxInFlightGlobal) // global 域 WAF 风控分档（P1-1）
	p.SetDispatchGate(cfg.MinDispatchIntervalDur, cfg.MinDispatchJitterDur, cfg.DispatchMaxWaitDur)
	p.SetDegrade(cfg.Pool.DegradeThreshold, cfg.DegradeCooldownDur, cfg.DegradeCooldownMaxD)
	p.SetSoftRateMax(cfg.SoftRateMaxDur)                 // 软冷却指数退避封顶（soft_rate_max，默认 2h）
	p.SetCostExploreInterval(cfg.CostExploreIntervalDur) // costTier 探索窗口（issue #136，默认 30m；0 关停）
	p.SetBalanceWindow(cfg.BalanceWindowDur)             // 窗口用量调度（issue #112，默认 1h；0 关停）
	p.SetDailyCreditLimit(cfg.Pool.DailyCreditLimit)     // 每账号每日积分预算（0 = 关闭）
	p.SetCreditFloor(cfg.Pool.CreditFloor)               // 积分保底（默认 0 = 关闭）
	p.SetCreditFloorMaxRate(cfg.Pool.CreditFloorMaxRate) // 保底兜底的目录倍率上限（0 = 严格模式）
	p.SetWeights(cfg.Pool.IdleWeightPerHour, cfg.Pool.IdleWeightMax)
	p.SetModelQuotaSkipPercent(cfg.Pool.ModelQuotaSkipPercent) // 模型 24h 窗口已用百分比阈值（0 = 关闭）
	p.SetReserveCredits(*cfg.Pool.ReserveCredits)              // 保留积分：余额低于阈值停止接单（0 = 关闭，缺省 10）
	p.SetReserveCreditsSoft(cfg.Pool.ReserveCreditsSoft)       // 保留积分软线：只停新会话（0 = 关闭）
	p.SetReserveCreditsByRealm(cfg.Pool.ReserveCreditsByRealm)
	p.SetReserveCreditsByUID(cfg.Pool.ReserveCreditsByUID) // 账号级覆盖（#68）：空表 = 不启用
	// 跨域借调（pool.realm_pool_join，**默认关闭**）：把别的 realm 的账号借进本 realm
	// 的选号候选，补充并发容量。nil/空 = 关闭，行为与无此功能时逐字节一致。
	rules := realmJoinRulesOf(cfg)
	p.SetRealmJoin(rules)
	if len(rules) > 0 {
		log.Printf("INFO: [server] 跨域借调已启用 %d 条规则", len(rules))
	}
	p.SetPreferExpiring(cfg.Pool.PreferExpiring, cfg.ExpiringSoonDur)
	p.SetExpiringFirst(cfg.Pool.ExpiringTodayFirst, cfg.Pool.ExpiringFirstDays)
	p.SetExpiringFirstPolicy(cfg.Pool.ExpiringFirstMinTotal, cfg.Pool.ExpiringFirstBypassSticky)
	p.SetAccountPriority(cfg.Pool.AccountPriority) // 账号优先级/占比（issue #62）：空表 = 不启用
	p.SetAccountShare(cfg.Pool.AccountShare)
	// 选号策略（pool.selection_strategy）：weighted 缺省 / round_robin / sequential。
	p.SetStrategy(cfg.Pool.SelectionStrategy)

	// 会话粘性路由（可配关闭）。
	var sessRouter *session.Router
	redisMode := "noop"
	if _, ok := store.(redisstore.Noop); !ok {
		redisMode = "upstash"
	}
	if cfg.SessionSticky.Enabled {
		sessRouter = session.New(session.Config{
			TTL:          cfg.SessionTTL,
			GCInterval:   cfg.SessionGCInterval,
			HistoryDepth: cfg.SessionSticky.HistoryDepth,
			Store:        store,
			Available:    p.AvailableUIDs,
			// realm 感知闭包：带前缀模型名按 realm 过滤可用账号（跨 realm 不泄漏）；
			// 裸名走 cn（现状零回归）。闭包内部 resolveModel 剥前缀，再按 realm 过滤。
			AvailableForModel: realmAwareAvailableForModel(p),
			// 粘性绑定本地落盘（与 state 同目录）：没配 Upstash 时重启不再清零，
			// 重启后会话首轮仍落回原号、不丢上游前缀缓存。见 internal/session/persist.go。
			PersistPath: stateSibling(cfg.StateFile, "session-sticky.json"),
			Saving:      sessionSavingOf(cfg),
		})
		sessRouter.LoadFromStore() // 启动时从 Redis 恢复粘性（读操作仅此处）
		sessRouter.StartGC()
		defer sessRouter.StopGC()
	}
	sessCount := func() int {
		if sessRouter != nil {
			return sessRouter.Count()
		}
		return 0
	}

	up := upstream.New()

	// 账号级出站节拍：do() 每次出站前按 uid 预约间隔（pool 的 DispatchWait）。
	// 方法值读的是 Pool 当前快照，热重载不需要重新赋值。
	up.BeforeDispatch = p.DispatchWait

	// 出站 ClientHello 指纹档位：默认 node（复刻官方 Node/OpenSSL 的 JA3/JA4）。
	// 配 go 才退回 crypto/tls 原生形态——唯一用途是指纹导致握手异常时紧急回滚。
	if err := up.SetTLSFingerprint(cfg.Upstream.TLSFingerprint); err != nil {
		log.Fatalf("CONFIG: %v", err)
	}
	if up.TLSFingerprint == upstream.TLSFingerprintNode {
		log.Printf("[upstream] TLS 指纹复刻已启用（JA3 %s / JA4 %s）",
			upstream.OfficialJA3MD5, upstream.OfficialJA4)
	} else {
		log.Printf("[upstream] TLS 指纹为原生 Go 形态（JA3/JA4 与官方客户端不一致）")
	}

	// 3D 临时云凭证：手工表（features.three_d_temp_tokens）优先，自动签发兜底
	// （features.three_d_auto_token，默认 true——用账号自己的 access token 调官方
	// /v2/api-keys 换 ck_t_，协议见 internal/upstream/three_d_credential.go）。
	// 两条路径都拿不到时 3D 链路在发请求前就回 503。凭证内容不进日志。
	static3D := configureThreeDCredentials(up, cfg)
	if static3D.Empty() && cfg.Features.ThreeDEnabled {
		if cfg.Features.ThreeDAutoToken {
			log.Printf("[3d] 已开启 features.three_d_enabled：临时凭证将用账号 access token 自动签发（features.three_d_auto_token=true）")
		} else {
			log.Printf("[3d] 已开启 features.three_d_enabled，但没有配置 features.three_d_temp_tokens 且自动签发已关闭；" +
				"3D 请求会回 503 three_d_credential_missing")
		}
	}

	// 出站 DNS（config dns_servers / WB2A_DNS）：显式指定解析器，绕开系统配置。
	// 典型场景是 Android（无 /etc/resolv.conf，Go 解析器退回 [::1]:53 全域名失败）
	// 与本地 DNS 被污染。未配置时保持系统解析器，行为零变化。
	if len(cfg.DNSServers) > 0 {
		up.SetDNSDialer(upstream.NewDNSDialer(cfg.DNSServers))
	}

	// 积分保底的「收费」兜底判据：接上游模型目录的积分倍率表。本地实测台账无观测
	// 时用它判收费——否则「没学过」恒等于「放行」，高价新模型会把触底号一笔打穿
	// （kimi-k3-1 实案：全池无观测 → 保底全放行 → 两笔打穿并硬冷却到次日 04:00）。
	// 位于 up 装配之后：倍率表由探测下发，闭包每次调用读实时快照。
	p.SetModelRateOf(func(realm, model string) string { return up.ModelRate(realm, model) })
	// 「免费号调不通」的模型（modelTiers accessMode=exclusive）：知道账号免费就不派给它。
	// 付费状态来自 billing summary 的 IsPaidUser（顺手记在 upstream 里），没观测过就放行。
	p.SetExclusiveModels(up.ModelExclusive, up.PaidUser)
	// 短 RPC 总时长上限（refresh/checkin/balance/FetchModels），语义不变。
	up.HTTP.Timeout = time.Duration(cfg.Upstream.TimeoutSeconds) * time.Second
	// 聊天 SSE 首字节前（响应头）上限：cfg 已 normalize（缺省回落 timeout_seconds）。
	up.HeaderTimeout = time.Duration(cfg.Upstream.HeaderTimeoutSeconds) * time.Second
	// 按模型的首字节上限（键可带 realm: 前缀）。为空时全部回落 HeaderTimeout。
	up.SetModelHeaderTimeouts(cfg.ModelHeaderTimeoutDurations())
	if tr, ok := up.ChatHTTP.Transport.(*http.Transport); ok {
		// 0 = 交给请求级定时器（ChatStreamContext），否则慢模型的 600s 会先被
		// 全局值掐掉；短 RPC 仍由 HTTP.Timeout 约束，不受影响。
		tr.ResponseHeaderTimeout = 0
	}
	// 聊天 SSE 流中空闲上限（S3 空闲监控读取）。
	up.IdleTimeout = time.Duration(cfg.Upstream.IdleTimeoutSeconds) * time.Second
	// 按模型/档位覆盖空闲上限（键 "model" 或 "model|effort"）。
	up.SetModelIdleTimeouts(cfg.ModelIdleTimeoutDurations())
	// 连接池按凭据隔离：默认开（nil = 开）。关掉即回落单池，见 upstream.connPool。
	connPoolOn := cfg.Upstream.ConnPoolPerCredential == nil || *cfg.Upstream.ConnPoolPerCredential
	up.ConfigureConnPool(connPoolOn, cfg.Upstream.ConnPoolMaxIdentities, cfg.Upstream.ConnPoolIdleSeconds)
	proxies, err := proxypool.New(stateSibling(cfg.StateFile, "proxy-pool.json"),
		up.HTTP.Transport.(*http.Transport), upstream.NewDNSDialer(cfg.DNSServers))
	if err != nil {
		log.Fatalf("proxy pool: %v", err)
	}
	defer proxies.Close()
	proxies.SetTLSOver(up.TLSOver) // 经代理的 HTTPS 与直连同一指纹、同一请求头顺序
	// 出口画像（国家 / 住宅或机房 / ISP）：缺省关闭，打开后随健康探测经该代理顺手查，不参与选号。
	proxies.SetExitLookup(cfg.Features.ProxyExitLookup)
	up.ProxyPool = proxies
	up.SanitizeFingerprints.Store(cfg.Features.SanitizeBlacklistFingerprints)
	up.SanitizeBrandScope.Store(cfg.Features.SanitizeBrandScope)
	upstream.SetRedact(cfg.Features.RedactEnabled, cfg.Features.RedactWords, cfg.Features.RedactAllow)
	up.KeepRecentRounds.Store(int64(cfg.Prompt.KeepRecentRounds))
	// 思考档位策略（thinking 节）：启动装载，面板保存配置时经 saveConfig 热更新。
	up.SetEffortPolicy(effortPolicyOf(cfg))
	if cfg.Thinking.Enabled {
		priority := "客户端优先（只在缺档时补默认档）"
		if !cfg.Thinking.ClientPriority {
			priority = "网关优先（改写客户端档位）"
			if cfg.Thinking.OverrideScope == "all" {
				priority = "网关优先（档位与关闭意图一起覆盖）"
			}
		}
		log.Printf("思考档位策略：默认档 %s；%s", cfg.Thinking.DefaultEffort, priority)
	} else {
		log.Printf("思考档位策略已关闭（不补档、不改写客户端档位）")
	}
	if cfg.Features.SanitizeBlacklistFingerprints {
		if cfg.Features.SanitizeBrandScope == "identity" {
			log.Printf("指纹脱敏已启用；品牌词规则仅作用于 system/developer 与工具描述（features.sanitize_brand_scope=identity）")
		} else {
			log.Printf("指纹脱敏已启用；品牌词规则作用于所有消息角色（features.sanitize_brand_scope=all）")
		}
	}
	if cfg.Features.RedactEnabled {
		log.Printf("出站 prompt 双向脱敏已启用（features.redact_enabled）：自定义脱敏词 %d 个（原值只在内存中）", len(cfg.Features.RedactWords))
	}
	// 出站 UA 与归属头（issue #42 + 上游同步）：
	// UserAgent 非空则完全覆盖；ClientVersion/CliVersion 缺省对齐官方形态；
	// ClientName 非空时 chat 路径注入 X-IDE-* 四头（用量归因对齐官方桌面端）。
	up.UserAgent = cfg.Upstream.UserAgent
	up.ClientVersion = cfg.Upstream.ClientVersion
	up.CliVersion = cfg.Upstream.CliVersion
	up.ClientName = cfg.Upstream.ClientName
	up.SetDeviceTokenConfig(cfg.Upstream.DeviceToken, cfg.Upstream.DeviceTokenFile, cfg.Upstream.DeviceTokenIntl)
	up.SetDeviceTokenMaxLen(cfg.Upstream.DeviceTokenMaxLen)
	up.ConfigureDeviceTokenFeeder(cfg.Upstream.DeviceTokenSDKDir, cfg.Upstream.DeviceTokenNode)
	up.DumpDir = cfg.Upstream.DumpDir
	up.DumpRequestMax = cfg.Upstream.DumpMaxBytes
	// 认证诊断自动抓取（401/session_dead/refresh 现场）：默认与 state 同目录的
	// auth-diag/；upstream.auth_diag_dir 可改路径（"off"/"false" 关闭）。
	if d := strings.TrimSpace(cfg.Upstream.AuthDiagDir); d == "off" || strings.EqualFold(d, "false") {
		up.AuthDiagDir = ""
	} else if d != "" {
		up.AuthDiagDir = d
	} else {
		up.AuthDiagDir = stateSibling(cfg.StateFile, "auth-diag")
	}
	if up.AuthDiagDir != "" {
		log.Printf("[authdiag] 认证诊断自动抓取已启用：%s（401/session_dead/refresh，保留 7 天）", up.AuthDiagDir)
	} else {
		log.Printf("[authdiag] 认证诊断自动抓取已关闭")
	}
	up.PassthroughIP = cfg.Upstream.PassthroughIP
	// global realm 路由（config global 段）：上游侧开关（第一道闸）+ base 覆盖；
	// auth 侧开关（auth.SetGlobalEnabled）是第二道闸，两者同 config global.enabled。
	up.GlobalEnabled = cfg.Global.Enabled
	up.ChatBaseGlobal = cfg.Global.ChatBase
	up.BillingBaseGlobal = cfg.Global.BillingBase
	applyCNChatBase(up, cfg)
	auth.SetGlobalEnabled(cfg.Global.Enabled)
	// model.json 本地缓存接线（context_length/max_output_tokens 四级查找链第 3 级）：
	// 数据目录与 state.json 同风格（Docker volume 持久化路径）。首次缺失/损坏自动
	// 回落仓库内嵌种子；models.dev 按需拉取成功后原子写回。
	upstream.SetModelCatalogPath(stateSibling(cfg.StateFile, "model.json"))

	// 余额采样记录器：与 state 文件同目录（路径由 state 推出，不加配置项）。
	// 采样动作挂在余额刷新之后（见 internal/scheduler），这里只管装配与落盘生命周期。
	// 主动配额扫描状态机：只在开关打开时装配（真计费，必须显式 opt-in）。
	// 路径与 state 同目录；关掉时不建实例，各调用点判 nil 即静默跳过。
	var quotaScan *quotascan.Recorder
	if cfg.Pool.QuotaScanEnabled {
		quotaScan = quotascan.Open(stateSibling(cfg.StateFile, "quota_scan.json"))
		defer quotaScan.Close()
		log.Printf("[quotascan] 主动配额扫描已启用: %s（%s）",
			stateSibling(cfg.StateFile, "quota_scan.json"), quotaScan.Describe())
	}
	balPath := stateSibling(cfg.StateFile, "balance_history.json")
	bal := balance.New(balPath)
	// 任务历史：一行一次真实尝试（见 internal/taskhist）。与 state.json 同目录，
	// 改 state_file 时历史目录跟着走，不需要额外配置项。
	taskHistPath := stateSibling(cfg.StateFile, "task-history")
	taskHist := taskhist.Open(taskHistPath, taskhist.DefaultDays, taskhist.DefaultMaxLines)
	if taskHist != nil {
		log.Printf("[taskhist] 任务历史已启用: %s（保留 %d 天）", taskHistPath, taskhist.DefaultDays)
	}
	bal.Start()
	defer bal.Stop()
	log.Printf("[balance] 余额趋势采样已启用: %s 每 %v 一点（%s）", balPath, balance.Interval(), bal.Describe())

	sch := scheduler.New(scheduler.Config{
		Pool:           p,
		Upstream:       up,
		CheckinHours:   cfg.Schedule.CheckinHours,
		TravelHours:    cfg.Schedule.TravelHours,
		ActivityHours:  cfg.Schedule.ActivityHours,
		KeepaliveHours: cfg.Schedule.KeepaliveHours,
		GrowthHours:    cfg.Schedule.GrowthHours,
		// 余额采样记录器：挂在余额刷新之后（scheduler 内），nil = 不采样。
		Balance: bal,
		Tasks:   taskHist,
		// 主动配额扫描：nil = 关闭。周期由 SetQuotaScanInterval 在下面设（0 = 关闭）。
		QuotaScan:           quotaScan,
		QuotaScanModels:     cfg.Pool.QuotaScanModels,
		QuotaScanBatch:      cfg.Pool.QuotaScanBatch,
		QuotaScanMaxFails:   cfg.Pool.QuotaScanMaxFails,
		QuotaScanMaxPerAcct: 8,
		// 快过期积分优先消耗：签到/余额刷新按此窗口分桶（issue:积分过期）。
		ExpiringSoonWindow:  cfg.ExpiringSoonDur,
		CheckinDisabled:     !cfg.Schedule.CheckinEnabled,
		TravelDisabled:      !cfg.Schedule.TravelEnabled,
		ActivityDisabled:    !cfg.Schedule.ActivityEnabled,
		WebActivityDisabled: !cfg.Schedule.WebActivityEnabled,
		KeepaliveDisabled:   !cfg.Schedule.KeepaliveEnabled,
		GrowthDisabled:      !cfg.Schedule.GrowthEnabled,
		// 周期保活只刷新临期凭证（默认 7 天窗口）；面板手动全量保活不受影响。
		KeepaliveRefreshWindow: cfg.KeepaliveRefreshWindowDur,
		// 保号类四任务是否覆盖禁用账号（缺省 false = 禁用即跳过，保持既有行为）。
		IncludeDisabledInTasks: cfg.Schedule.IncludeDisabledInTasks,
		JitterMinutes:          cfg.Schedule.JitterMinutes,
		// 账号级摊开（issue #45）：默认 0/0 = 关闭，同一秒打全池。
		AccountSpreadMinutes:       cfg.Schedule.AccountSpreadMinutes,
		AccountSpreadMinGapSeconds: cfg.Schedule.AccountSpreadMinGapSeconds,
		// 启动补跑去重：与 state.json 同目录，重启多次只在当天补一轮。
		RunStampFile: filepath.Join(filepath.Dir(cfg.StateFile), "task-runs.json"),
		// 积分到期提醒去重记账：与 state.json 同目录，重启不重发当天已发过的。
		CreditReminderFile: filepath.Join(filepath.Dir(cfg.StateFile), "credit-reminders.json"),
	})
	// 扫描周期：0 = 关闭（开关关着时也不启动）。热改走同一入口。
	if cfg.Pool.QuotaScanEnabled {
		sch.SetQuotaScanInterval(time.Duration(cfg.Pool.QuotaScanIntervalMinutes) * time.Minute)
		schedulerCtx, cancelScheduler := context.WithCancel(context.Background())
		defer cancelScheduler()
		sch.StartQuotaScan(schedulerCtx)
	}
	switch {
	case !cfg.Schedule.CheckinEnabled:
		log.Printf("签到已禁用（schedule.checkin_enabled=false）")
	default:
		log.Printf("签到已启用：%v 点（签到 + 余额查询解冻）", cfg.Schedule.CheckinHours)
	}
	switch {
	case !cfg.Schedule.TravelEnabled:
		log.Printf("猫猫旅行已禁用（schedule.travel_enabled=false）")
	default:
		log.Printf("猫猫旅行已启用：%v 点（独立排程：领养 / 派出 / 领奖）", cfg.Schedule.TravelHours)
	}
	switch {
	case !cfg.Schedule.ActivityEnabled:
		log.Printf("活跃上报已禁用（schedule.activity_enabled=false）")
	default:
		log.Printf("活跃上报已启用：%v 点（每日 1 次，点亮连登 + 解锁 first_buddy）", cfg.Schedule.ActivityHours)
	}
	if !cfg.Schedule.KeepaliveEnabled {
		log.Printf("token 保活已禁用（schedule.keepalive_enabled=false）")
	} else {
		log.Printf("token 保活已启用：%v 点", cfg.Schedule.KeepaliveHours)
	}
	switch {
	case !cfg.Schedule.GrowthEnabled:
		log.Printf("成长任务队列已禁用（schedule.growth_enabled=false）")
	default:
		log.Printf("成长任务队列已启用：%v 点（每日自动跑一遍任务中心待办，账号间并发 %d）",
			cfg.Schedule.GrowthHours, cfg.Schedule.GrowthConcurrency)
	}
	if cfg.Schedule.JitterMinutes > 0 {
		log.Printf("排程抖动：各任务在名义整点后 0-%d 分钟（schedule.jitter_minutes）", cfg.Schedule.JitterMinutes)
	}
	if cfg.Schedule.AccountSpreadMinutes > 0 {
		log.Printf("账号摊开：账号遍历型任务在 %d 分钟内按账号错开，最小间隔 %d 秒（schedule.account_spread_minutes）",
			cfg.Schedule.AccountSpreadMinutes, cfg.Schedule.AccountSpreadMinGapSeconds)
	}
	switch {
	case !cfg.Schedule.BalanceRefreshEnabled:
		log.Printf("余额后台刷新已禁用（schedule.balance_refresh_enabled=false）")
	case cfg.BalanceRefreshInterval > 0:
		log.Printf("余额后台刷新：每 %s（签到时点照常额外刷新）", cfg.BalanceRefreshInterval)
	}
	switch {
	case !cfg.Schedule.TaskSweepEnabled:
		log.Printf("补领清扫已禁用（schedule.task_sweep_enabled=false）")
	case cfg.TaskSweepInterval > 0:
		log.Printf("补领清扫：每 %s（只 accept 待接受的、只 claim 已达标未领的）", cfg.TaskSweepInterval)
	}
	if !cfg.Schedule.WindowProbeEnabled {
		log.Printf("额度窗口探针已禁用（schedule.window_probe_enabled=false）")
	}
	if cfg.Schedule.BalanceRefreshJitterPermill > 0 {
		log.Printf("周期抖动（人味化）：余额刷新 ±%d‰（账号遍历同步摊开）、补领清扫 ±%d‰，不再精确固定间隔（schedule.*_jitter_permill）",
			cfg.Schedule.BalanceRefreshJitterPermill, cfg.Schedule.TaskSweepJitterPermill)
	}
	if cfg.Schedule.IncludeDisabledInTasks {
		log.Printf("保号任务覆盖禁用账号（schedule.include_disabled_in_tasks=true）：禁用号仍签到 / 活跃 / 保活 / 刷新余额，但不参与选号")
	}

	// 控制台日志镜像：标准 log（stderr）与 chat 表格日志（stdout）双路复制进
	// 面板环形缓冲，供 /panel/api/logs 读取；控制台输出行为完全不变。
	// live 承载可热改字段（api_key/soft_rate/脱敏开关），面板保存配置时在线替换。
	// 模型白名单（issue #68）：启动时归一化一次，快照只读持有。
	allowedModels, allowlistEnabled := livecfg.NormalizeAllowedModels(cfg.Models.Allowed)
	live := livecfg.New(livecfg.Snapshot{
		APIKey:                cfg.APIKey,
		SoftCooldown:          cfg.SoftRateDur,
		SanitizeFingerprints:  cfg.Features.SanitizeBlacklistFingerprints,
		EmbeddingsEnabled:     cfg.Features.EmbeddingsEnabled,
		TTSEnabled:            cfg.Features.TTSEnabled,
		ASREnabled:            cfg.Features.ASREnabled,
		NarrationOff:          !cfg.Features.NarrationEnabled,
		WebSearchOff:          !cfg.Features.HostedWebSearchEnabled,
		ToolOnlyOff:           !cfg.Features.ToolOnlyEnabled,
		LoginBindOff:          !cfg.Features.LoginBindProxy,
		WatermarkStripEnabled: cfg.Features.WatermarkStripEnabled,
		ThreeDEnabled:         cfg.Features.ThreeDEnabled,
		RecordClientInfo:      cfg.Logging.RequestClientInfo,
		RecordContext:         cfg.Logging.RequestArchiveContext,
		HiddenModels:          livecfg.NormalizeHiddenModels(cfg.Models.Hidden),
		// 模型白名单（issue #68）：归一化集合 + 启用标志；空配置 = 不启用。
		AllowedModels:    allowedModels,
		AllowlistEnabled: allowlistEnabled,
		ModelAliases:     livecfg.NormalizeModelAliases(cfg.Models.Aliases),
		// 裸名域偏好（issue #320）：默认空 = 裸名固定走 cn（现状零变化）。
		BareRealm: cfg.Models.BareRealm,
		// 模型路由（models.routes，对齐上游 #20）：默认空 = 不路由。
		ModelRoutes: cfg.Models.Routes,
		// 统计层模型别名归并（默认关）：开关字段本身热生效，见下面 SetAliasMerge。
		MergeAliasesInUsage: cfg.Models.MergeAliasesInUsage,
		// 入站 IP 黑名单（security.ip_blacklist，issue #244）：命中即在入口 403。
		IPBlacklist: livecfg.NormalizeIPBlacklist(cfg.Security.IPBlacklist),
		// 会话粘性按模型自动调参（config session_sticky 节）。
		SessionTuning: sessionTuningOf(cfg),
		// 模型降级路由表（pool.model_fallback）：6004 限流时同账号改用等价模型。
		ModelFallback: cfg.Pool.ModelFallback,
		// 思考档位策略镜像：面板「模型与档位」页的「网关档位」列据此显示当前生效值。
		ThinkingEnabled:        cfg.Thinking.Enabled,
		ThinkingDefaultEffort:  cfg.Thinking.DefaultEffort,
		ThinkingClientPriority: cfg.Thinking.ClientPriority,
		ThinkingOverrideScope:  cfg.Thinking.OverrideScope,
		ThinkingModelDefaults:  cfg.Thinking.ModelDefaults,
	})
	// 用量记录器：与 state 文件同目录，随 state_file 配置一起搬移。
	// datapath 由 state 文件路径推出，避免再加一个配置项。
	usagePath := usagePathFor(cfg.StateFile)
	rec := usage.New(usagePath)
	rec.Start()
	defer rec.Stop()
	log.Printf("[usage] 逐请求用量记录已启用: %s (%s)", usagePath, rec.Describe())

	// 统计层模型别名归并（models.merge_aliases_in_usage，默认关）：聚合时才读快照，
	// 所以开关与 aliases 的改动都热生效。只做一跳——表里 A→B、B→C 时报表显示 B
	// （别名表本身是一跳语义，不做传递闭包，免得报表链路和路由链路口径分叉）。
	rec.SetAliasMerge(func(realm, model string) string {
		s := live.Load()
		if !s.MergeAliasesInUsage || s.ModelAliases == nil {
			return ""
		}
		k := strings.ToLower(strings.TrimSpace(model))
		dst, ok := s.ModelAliases[realm+":"+k]
		if !ok {
			if dst, ok = s.ModelAliases[k]; !ok {
				return ""
			}
		}
		_, bare := upstream.SplitRealmPrefix(dst)
		return bare
	})

	// 模型限流映射 tracker：面板与网关共用**同一个实例**——面板改完策略，网关下一次判定
	// 就按新策略走；两边各建一个会出现「面板说已超额、请求照样放行」。
	// 策略文件与 state.json 同目录（<数据目录>/model_limits.json），随数据目录搬移。
	modelLimits := newModelLimitsTracker(p, up, rec, live, cfg.StateFile)

	// 请求指标始终启用；JSONL 归档只写脱敏元数据，写盘失败不影响聊天请求。
	requestLog := reqlog.New(reqlog.Config{
		Dir:           stateSibling(cfg.StateFile, "request-logs"),
		Enabled:       cfg.Logging.RequestArchiveEnabled,
		RetentionDays: cfg.Logging.RequestRetentionDays,
		MaxBytes:      int64(cfg.Logging.RequestArchiveMaxMB) << 20,
	})
	defer requestLog.Close()
	rs := requestLog.Snapshot().Archive
	if rs.Enabled {
		log.Printf("[reqlog] 请求指标已启用；JSONL 归档 %s（保留 %d 天，上限 %d MiB）",
			rs.Dir, cfg.Logging.RequestRetentionDays, cfg.Logging.RequestArchiveMaxMB)
	} else {
		log.Printf("[reqlog] 请求指标已启用；JSONL 归档已关闭")
	}

	// 模型缓存时间统计：从实时请求事件推断每个模型的前缀缓存存活时长，给出会话
	// 粘性 TTL 建议值；smart_ttl 开启时自动应用（按间隔与变化阈值节流）。
	cacheStats := cachestat.New(cachestat.Config{
		Path: stateSibling(cfg.StateFile, "cache-stats.json"),
		Settings: func() cachestat.Settings {
			st := live.Load().SessionTuning
			return cachestat.Settings{
				SmartTTL:               st.SmartTTL,
				GlobalTTL:              st.GlobalTTL,
				ModelTTL:               st.ModelTTL,
				AutoInterval:           st.AutoInterval,
				EvalInterval:           st.EvalInterval,
				SampleWindow:           st.SampleWindow,
				MinSamples:             st.MinSamples,
				ChangeThresholdPercent: st.ChangeThresholdPercent,
			}
		},
	})
	requestLog.SetObserver(cacheStats.Observe)
	if sessRouter != nil {
		sessRouter.SetTTLFor(cacheStats.TTLFor)
		// 本地落盘恢复放在 SetTTLFor 之后：过期判定用（cachestat 的）按模型 TTL。
		sessRouter.LoadFromFile()
	}
	cacheStats.Start()
	defer cacheStats.Stop()
	log.Printf("[cachestat] 模型缓存时间统计已启用: %s（智能设定会话粘性=%v）",
		stateSibling(cfg.StateFile, "cache-stats.json"), cfg.SessionSticky.SmartTTL)

	var gw *server.Handler
	// configSaveMu 串行化面板配置保存（并发两次保存会在读-改-写文件与热应用之间互踩）。
	var configSaveMu sync.Mutex
	// pn 先声明再赋值：SaveConfig 闭包要在同一条语句里捕获它（:= 的作用域从语句结束才开始）。
	// 积分历史：把每次真实查到的余额与上一次比对，变动即留痕（新账号首次只建
	// 基线）。挂载在余额查询路径上（upstream 的余额观察者），签到 / 活跃上报 /
	// 旅行 / 保活 / 面板手动刷新全覆盖——上游只在少数渠道落金额日志，比对余额
	// 是唯一可靠的口径。与 state/usage/request-logs 同目录，随 state_file 搬移。
	creditHist := credithist.New(stateSibling(cfg.StateFile, "credit-history.json"), 2000)
	up.SetCreditObserver(creditHist.Observe)
	log.Printf("[credithist] 积分历史已启用: %s", stateSibling(cfg.StateFile, "credit-history.json"))

	updateManager := updater.New(appVersion, appRepository, *cfgPath, updateSettingsFrom(cfg))
	var pn *panel.Panel
	var savingReset func() int
	if sessRouter != nil {
		savingReset = sessRouter.ClearAllBindings
	}
	pn = panel.New(panel.Config{
		Pool:       p,
		ProxyPool:  proxies,
		Usage:      rec,
		RequestLog: requestLog,
		Upstream:   up,
		Scheduler:  sch,
		// 降级路由表：面板据此在限流提示里标注「已路由至 <等价模型>」。
		ModelFallback: func() map[string]string { return live.Load().ModelFallback },
		// 模型限流映射 tracker（与网关共用同一个实例）。
		ModelLimits: modelLimits,
		// 余额趋势采样记录器：nil 时该视图返回 501。
		Balance: bal,
		// 任务历史（签到/活跃/旅行等一行一次真实尝试）：nil 时 /panel/api/tasks 返回 501。
		Tasks: taskHist,
		// 单模型测试最近结果的持久化（data/model-tests.json）。
		ModelTests: panel.NewModelTestStore(stateSibling(cfg.StateFile, "model-tests.json")),
		// 模型收藏置顶（data/model-favorites.json，纯面板排序用）。
		ModelFavs: panel.NewModelFavStore(stateSibling(cfg.StateFile, "model-favorites.json")),
		// 主动配额扫描：nil 时视图降级为「未启用」，手动触发返回 501。
		QuotaScan: quotaScan,
		// RunQuotaScan 手动跑一轮（面板按钮）。sch 为 nil 时返回 0，不报错——
		// 面板只管展示「跑了 0 条」，不必区分「没调度器」和「没有到期线」。
		RunQuotaScan: func() int {
			if sch == nil {
				return 0
			}
			return sch.RunQuotaScanOnce(context.Background())
		},
		QuotaScanEnabled:         func() bool { return quotaScan != nil },
		QuotaScanIntervalMinutes: cfg.Pool.QuotaScanIntervalMinutes,
		QuotaScanBatch:           cfg.Pool.QuotaScanBatch,
		// 后台任务的自动触发开关与成长任务排程共用热配置（schedule.growth_enabled）。
		AutoTasksEnabled: sch.GrowthEnabled,
		AuthDir:          cfg.AuthDir,
		APIKey:           cfg.APIKey,
		RedisMode:        redisMode,
		StickyCount:      sessCount,
		// 模型缓存时间统计快照（面板「配置」页展示）。
		CacheStats:  func() any { return cacheStats.Snapshot() },
		RescueToday: server.RescueToday,
		// 一键解除 11140 连坐暂停（gate 在 gateway Handler 里，面板只拿闭包）。
		ReleaseRestriction: func() map[string]string {
			if gw == nil {
				return nil
			}
			return gw.ReleaseRestriction()
		},
		Version:         appVersion,
		Updater:         updateManager,
		PollIntervalSec: cfg.Panel.PollIntervalSec,
		Live:            live,
		// 模型上限探测数据（scripts/probe_max_tokens.py --panel-out 写入）：
		// 与 state 文件同目录，缺省 data/output_probes.json。
		ProbeFile: stateSibling(cfg.StateFile, "output_probes.json"),
		// 错误汇总「确认」状态（服务端持久化，跨浏览器一致）。
		ErrorAckFile: stateSibling(cfg.StateFile, "panel-error-acks.json"),
		ConfigPath:   *cfgPath,
		SavingMode: func() bool {
			return sessRouter != nil && sessRouter.SavingEnabled()
		},
		SavingOccupied: func() int {
			if sessRouter == nil {
				return 0
			}
			return sessRouter.Occupancy()
		},
		SavingReset: savingReset,
		LoadConfig: func() (any, error) {
			return Load(*cfgPath)
		},
		SaveConfig: func(raw []byte) ([]string, error) {
			configSaveMu.Lock()
			defer configSaveMu.Unlock()
			fields, err := saveConfig(raw, *cfgPath, live, p, up, sch, gw, pn, cfg)
			if err != nil {
				return nil, err
			}
			if saved, loadErr := Load(*cfgPath); loadErr == nil {
				updateManager.Configure(updateSettingsFrom(saved))
			} else if loadErr != nil {
				log.Printf("WARN: reload update settings: %v", loadErr)
			}
			return fields, nil
		},
		// 积分历史账本（只读展示；写入由上面的余额观察者完成）。
		CreditHistory: creditHist,
	})
	// 面板运行日志全频道按天落盘（logging.panel_log_*）：重启后回填、支持按区间导出。
	// 装配顺序必须在 log.SetOutput 之前——回填完再把实时输出接上，否则启动期的
	// 那几行会先入环、再被回填的历史插到前面，时间序就乱了。
	var panelLogs *panel.LogStore
	if cfg.Logging.PanelLogEnabled {
		panelLogs = panel.NewLogStore(stateSibling(cfg.StateFile, "panel-logs"),
			cfg.Logging.PanelLogRetentionDays, cfg.Logging.PanelLogMaxMB)
		if panelLogs == nil {
			log.Printf("WARN: 面板日志落盘不可用（数据目录建不出来），退回纯内存环")
		} else {
			if err := pn.Logs().SetLogStore(panelLogs); err != nil {
				log.Printf("WARN: 面板日志回填失败（不影响新日志）: %v", err)
			}
			defer panelLogs.Close()
			log.Printf("[panel] 运行日志落盘 %s（保留 %d 天，上限 %d MiB）",
				panelLogs.Dir(), cfg.Logging.PanelLogRetentionDays, cfg.Logging.PanelLogMaxMB)
		}
	}
	// 兜底：落盘关掉或不可用时，仍用任务频道那份 JSON 快照回填（旧行为）。
	if panelLogs == nil {
		if err := pn.Logs().SetTaskArchive(stateSibling(cfg.StateFile, "task-logs.json")); err != nil {
			log.Printf("WARN: task log archive: %v", err)
		}
	}
	// 日志落盘在 Ring 的后台 goroutine 里做：退出前把排队的行写完（先于上面的 panelLogs.Close 执行）。
	defer pn.Logs().Flush()
	log.SetOutput(io.MultiWriter(desktopLogTargets(pn.Logs())...))
	server.SetChatLogOutput(io.MultiWriter(errTolerant{os.Stdout}, pn.Logs()))
	// 成长任务队列排程的执行体在面板（队列逻辑唯一实现）：注入回调，避免 scheduler → panel 循环依赖。
	sch.SetGrowthRunner(pn.RunGrowthQueueNow)
	sch.SetSweepRunner(pn.RunTaskSweepNow)
	pn.SetGrowthConcurrency(cfg.Schedule.GrowthConcurrency)

	var auditLog *server.AuditLog
	if cfg.Admin.AuditEnabled {
		al, aerr := server.NewAuditLog(cfg.Admin.AuditFile, cfg.APIKey)
		if aerr != nil {
			p.Flush() // Fatal 绕过 defer：至少把池状态落盘再退，否则丢整轮运行状态
			log.Fatalf("admin audit: %v", aerr)
		}
		auditLog = al
		log.Printf("admin audit: %s", al.Path())
	}
	// MCP serverInfo.version 与面板 /status 用同一个版本串（本地构建是 dev）。
	server.BuildVersion = appVersion
	gw = server.NewHandler(server.Config{
		Pool:              p,
		Upstream:          up,
		APIKey:            cfg.APIKey,
		Session:           sessRouter,
		StickyCount:       sessCount,
		StickyMaxMessages: cfg.SessionSticky.MaxMessages,
		RedisMode:         redisMode,
		SoftCooldown:      cfg.SoftRateDur,
		Panel:             pn,
		PanelPath:         cfg.Panel.Path,
		Live:              live,
		Usage:             rec,
		RequestLog:        requestLog,
		PromptMode:        cfg.Prompt.Mode,
		// 模型降级路由表：读 live 快照（支持面板热更，改完即生效、无需重启）。
		ModelFallback: func() map[string]string { return live.Load().ModelFallback },
		// 模型限流映射 tracker：本地强制（选号前判定）与降级链都走它（nil = 未启用）。
		ModelLimits: modelLimits,
		PromptText:  cfg.PromptText,
		// 来源记录开关经 livecfg 热生效；此处同时填静态字段，供 Live 为 nil 的
		// 裸用/测试路径拿到同一缺省值。
		RecordClientInfo: cfg.Logging.RequestClientInfo,
		RecordContext:    cfg.Logging.RequestArchiveContext,
		// handler 侧第三道闸（global realm）：false（显式逃生门）时不列 global: 模型名。
		GlobalEnabled: cfg.Global.Enabled,
		// 模型黑名单原始条目；运行期以 livecfg 快照为准（热生效），此处供
		// Live 为 nil 的裸用/测试路径。
		ModelsHidden: cfg.Models.Hidden,
		// 模型白名单原始条目（issue #68）；同上，运行期以 livecfg 快照为准。
		ModelsAllowed: cfg.Models.Allowed,
		// 模型映射原始条目（issue #30）；同上，运行期以 livecfg 快照为准。
		ModelsAliases: cfg.Models.Aliases,
		// 模型路由原始条目（models.routes）；同上，运行期以 livecfg 快照为准。
		ModelsRoutes: cfg.Models.Routes,
		// 入站 IP 黑名单原始条目（security.ip_blacklist，issue #244）；同上。
		IPBlacklist:    cfg.Security.IPBlacklist,
		AdminEnabled:   cfg.Admin.Enabled,
		MetricsEnabled: cfg.Metrics.Enabled,
		// 3D 开关的静态回退（运行期以 livecfg 快照为准，热生效）。
		ThreeDEnabled:    cfg.Features.ThreeDEnabled,
		Tasks:            sch,
		Audit:            auditLog,
		BudgetLimit:      cfg.Budget.DailyCreditLimit,
		BurstCreditLimit: cfg.Budget.BurstCreditLimit,
		CacheLowRate:     cfg.Budget.CacheLowRate,
		// 入站请求体 OOM 护栏 + 11140 连坐暂停（两处都只在启动时读，改完需重启）。
		MaxPayloadBytes: cfg.Server.MaxPayloadBytes,
		// 大请求体图片整形（默认关闭；WB2A_SHAPE_MAX_BYTES 开启）。
		Shape:           server.ShapeOptionsFromEnv(),
		RestrictionHold: time.Duration(cfg.Upstream.RestrictionHoldSeconds) * time.Second,
		// 等上游首帧期间的 SSE 注释帧间隔（server.head_keepalive，缺省 1.5s）。
		HeadKeepalive: cfg.HeadKeepaliveDur,
		// 伪流式：先聚合再合成 SSE，流内断流/空完成可换号（server.pseudo_stream，缺省关）。
		PseudoStream: cfg.Server.PseudoStream,
		// 6020/6021 渠道排队：网关内先等一轮（features.busy_retry / busy_wait_seconds）。
		BusyRetry:   cfg.Features.BusyRetry,
		BusyWaitMax: time.Duration(cfg.Features.BusyWaitSeconds) * time.Second,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// 模型限流映射 tracker 的后台刷新（重算额度快照、落盘策略）挂在服务生命周期上：
	// ctx 一取消就停，不留孤儿 goroutine。
	modelLimits.Start(ctx)
	// 内置设备令牌供给器（配置了 upstream.device_token_sdk_dir 才会实际拉起子进程）。
	go up.RunDeviceTokenFeeder(ctx)
	proxyCtx, stopProxies := context.WithCancel(ctx)
	proxyDone := make(chan struct{})
	defer func() { stopProxies(); <-proxyDone }()
	// 首轮探测起在所有会经代理的启动路径之前（issue #340）：重启后此刻一个 healthy 都没有，
	// 而 warm、billing 启动刷新、真实入站都赶在这次探测之前——billing 刷 WARN、入站 503。
	// 屏障本身在 proxypool 的选号处（route 会等这一轮），这里只保证「探测在跑」这个标记
	// 早于排程起手；周期探测必须等 CheckAll 回来才起（issue #330：Run 第一轮会把 attemptedAt
	// 为零的节点置 checking，而 Probe 撞上 checking 直接返回 nil，CheckAll 因此瞬间返回）。
	// warm 也挂在这一轮之后：倍率只在 FetchModels/FetchGlobalModelInfos 成功时填充，重启后
	// 到首次访问模型目录之前 ModelRate 恒返回空串，积分兜底在这段空窗期形同虚设（实测
	// 重启 2 分钟后 97 分的账号打收费模型归零）。异步执行，失败仅记日志。
	go func() {
		defer close(proxyDone)
		probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		proxies.CheckAll(probeCtx)
		cancel()
		go warmModelRates(ctx, up, p)
		proxies.Run(proxyCtx)
	}()
	updateManager.SetRestart(stop)
	go updateManager.Run(ctx)
	// 账号目录热重载（issue #199）：外部同步进来的 auths/*.json 不必重启进程即可入池，
	// 删文件也会在连续 N 次扫描确认后出池。面板「刷新」按钮之外还提供
	// POST /panel/api/accounts/reload 给脚本用；间隔 0s 时只保留手动接口。
	pn.SetReloadConfig(cfg.ReloadIntervalDur, cfg.Accounts.ReloadDeleteConfirm)
	go pn.ReloadLoop(ctx.Done())
	// 账号后台任务（taskjobs）：状态与主 state 同目录，重启后自动恢复未完成作业。
	if err := pn.StartTaskJobs(ctx, stateSibling(cfg.StateFile, "task-jobs.json")); err != nil {
		p.Flush() // Fatal 绕过 defer：至少把池状态落盘再退
		log.Fatalf("task jobs: %v", err)
	}
	defer pn.StopTaskJobs()
	pn.ResumeTaskJobs()
	go sch.Run(ctx)
	sch.SetJitter(cfg.Schedule.BalanceRefreshJitterPermill, cfg.Schedule.TaskSweepJitterPermill)
	sch.SetMakeupCardsPerRound(cfg.Schedule.MakeupCardsPerRound)
	sch.StartBalanceRefresh(ctx, cfg.BalanceRefreshInterval)
	sch.StartTaskSweep(ctx, cfg.TaskSweepInterval)
	// 额度窗口探针：上游按首次请求起算额度窗口，429 重置时刻到了没人发请求窗口就
	// 不开始（额度空转）。到点主动发一个最小请求把起点钉住。开关见
	// schedule.window_probe_enabled（缺省开）。
	if cfg.Schedule.WindowProbeEnabled {
		sch.StartModelWindowProbe(ctx)
	}
	// 告警监视器恒建：认证审计的 Notify 也走它；Enabled=false 时 Run/Notify 都是空操作。
	mon := alert.New(alert.Config{
		Enabled:          cfg.Alerting.Enabled,
		WebhookURL:       cfg.Alerting.WebhookURL,
		Secret:           cfg.Alerting.Secret,
		Interval:         time.Duration(cfg.Alerting.IntervalSeconds) * time.Second,
		Timeout:          time.Duration(cfg.Alerting.TimeoutSeconds) * time.Second,
		StartupGrace:     time.Duration(cfg.Alerting.StartupGraceSeconds) * time.Second,
		MinHealthyCN:     cfg.Alerting.MinHealthyCN,
		MinHealthyGlobal: cfg.Alerting.MinHealthyGlobal,
		RecoverHealthy:   cfg.Alerting.RecoverHealthy,
		BreakerThreshold: cfg.Alerting.BreakerThreshold,
		ForTicks:         cfg.Alerting.ForTicks,
		ClearTicks:       cfg.Alerting.ClearTicks,
		SendResolve:      cfg.Alerting.SendResolve,
		PoolPctThreshold: cfg.Alerting.PoolPctThreshold,
		PoolPctModels:    cfg.Alerting.PoolPctModels,
	}, alertSource{pool: p, h: gw, modelLimits: modelLimits})
	// 认证债务审计：5 分钟一次，状态变化才打日志/推送。重登、封禁、RT 失效倒计时
	// 都从这里出，不再要求运维盯面板。
	go authAudit(ctx, p, mon)
	if cfg.Alerting.Enabled {
		go mon.Run(ctx)
		// 排程轮次结果汇总的推送出口（告警 webhook 同一条管道；未启用则只落面板日志）。
		pn.SetNotifier(mon.Notify)
		// 积分到期提醒复用同一条 webhook（未启用告警时这里不注入，只剩进程日志）。
		sch.SetNotifier(mon.Notify)
		log.Printf("alerting: webhook on, every %ds", cfg.Alerting.IntervalSeconds)
		// 上游目录改版监控也走这条管道（未启用告警时只写日志，见下方 watchdog 段）。
		if cfg.Watchdog.Enabled {
			go gw.WatchCatalog(ctx, time.Duration(cfg.Watchdog.IntervalSeconds)*time.Second, mon.Notify)
			log.Printf("watchdog: 上游目录监控开，每 %ds", cfg.Watchdog.IntervalSeconds)
		}
	} else if cfg.Watchdog.Enabled {
		// 没有 webhook 也要能开：变化只写日志（面板任务日志里能翻到）。
		go gw.WatchCatalog(ctx, time.Duration(cfg.Watchdog.IntervalSeconds)*time.Second, nil)
		log.Printf("watchdog: 上游目录监控开（未配置 alerting，仅写日志），每 %ds", cfg.Watchdog.IntervalSeconds)
	}

	// 诊断用：WB2API_PPROF=127.0.0.1:6060 时另起一个只跑 pprof 的监听。
	// 默认不开启（不设环境变量就完全没有这个监听），供「并发一高就降速」这类
	// 只能靠真实负载定位的 CPU 问题取 profile（取完即关容器，不常驻生产）。
	if addr := os.Getenv("WB2API_PPROF"); addr != "" {
		go func() {
			log.Printf("[pprof] 诊断监听开启 %s（CPU: /debug/pprof/profile?seconds=30）", addr)
			if err := http.ListenAndServe(addr, nil); err != nil {
				log.Printf("WARN: [pprof] 监听失败 %v", err)
			}
		}()
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           gw,
		ReadHeaderTimeout: 30 * time.Second,
		// ReadTimeout 覆盖整个请求读取（含 body 上传）：防慢速 body 拖死连接。
		// 请求体已无网关侧上限（max_body_mb 移除）。缺省 300s（issue #100：旧固定
		// 60s 会掐掉大上下文/文件块经反代链的慢速上传，客户端收到
		// 400 "read body: ... i/o timeout"）；server.read_timeout="0" 显式关闭。
		// 改动需重启进程。
		ReadTimeout: cfg.ServerReadTimeoutDur,
		// IdleTimeout keep-alive 空闲连接回收：配合 chat 出站 ctx 传播防连接泄漏堆积。
		// 注意：SSE 流式响应期间连接非空闲，不受此项掐断；不设全局 WriteTimeout
		// （长流式生成合法时长可达数分钟，全局 WriteTimeout 会误杀在途 SSE）。
		IdleTimeout: 120 * time.Second,
	}
	// 先显式监听再启动桌面入口，保证托盘/自动打开控制台时端口已经可用。
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		p.Flush()
		log.Fatalf("http listen: %v", err)
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		p.Flush() // 信号或托盘退出：先落盘再做优雅停机
		// 在途请求排干窗口可配（server.shutdown_timeout，缺省 30s）：长流式 SSE
		// 合法时长可达分钟级，固定 5s 必然把在途请求掐成连接重置；超时不再静默。
		shutdownTimeout := cfg.ShutdownTimeoutDur
		if shutdownTimeout <= 0 {
			shutdownTimeout = 5 * time.Second
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("WARN: 优雅关停未在 %s 内完成，在途请求被放弃: %v", shutdownTimeout, err)
		}
	}()

	if warn := insecureKeyWarning(cfg.Listen, cfg.APIKey); warn != "" {
		log.Printf("WARN: %s", warn)
	}
	log.Print(listenBanner(cfg.Listen, loadedFrom, cfg.APIKey, cfg.Panel.Path))
	panelURL := "http://127.0.0.1" + panelListenPath(cfg.Listen) + cfg.Panel.Path + "/"
	go startDesktop(ctx, stop, panelURL, desktopStatsFor(p, rec), cfg.AuthDir)
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		p.Flush() // 监听失败时信号路径不会跑：这里同样兜底落盘再退
		log.Fatalf("http: %v", err)
	}
	if ctx.Err() != nil {
		<-shutdownDone
	}
	log.Printf("bye")
}

// warmModelRates 启动预热各域模型积分倍率表（供积分保底的目录兜底判定）。
//
// 为什么需要：倍率表只在 FetchModels（CN）/ FetchGlobalModelInfos（global）成功时
// 填充，两者都是懒触发（被 /v1/models 或面板模型页访问才跑）。重启后到首次触发
// 之间的空窗期里 ModelRate 恒返回空串，保底的目录兜底判不出收费，触底号会被
// 当成「收费未知」放行并打穿（实测：重启后 2 分钟，97 分的账号打收费模型归零）。
//
// 失败处理：单域失败只记 WARN（不阻塞、不致命——后续懒触发仍会补上）；global 域
// 仅在其路由开关开启时预热（逃生门关锁时按 CN 处理，无需探测）。
func warmModelRates(ctx context.Context, up *upstream.Client, p *pool.Pool) {
	// 预热不得拖住进程退出：ctx 取消（SIGINT/SIGTERM）时立刻放弃剩余域。
	if ctx.Err() != nil {
		return
	}
	// CN：有可用 CN 账号才拉（与面板 models 同口径，避免无谓上游调用；首号失败顺延）。
	if accts := p.RealmAuths("cn", upstream.CatalogProbeAccounts); len(accts) > 0 {
		if _, _, err := up.FetchModelsFirstOK(accts); err != nil {
			log.Printf("WARN: [upstream] warm model rates (cn): %v", err)
		} else {
			log.Printf("[upstream] warm model rates: cn ok")
		}
	}
	// global：独立目录端点（workbuddy.ai），倍率按 "global" 域键存储。
	if up.GlobalEnabled && ctx.Err() == nil {
		if accts := p.RealmAuths("global", upstream.CatalogProbeAccounts); len(accts) > 0 {
			// FetchGlobalModelInfosAny 无错误返回（内部负缓存自行节流），
			// 仅按结果条数判断是否拿到目录。
			if infos, _ := up.FetchGlobalModelInfosAny(accts); len(infos) == 0 {
				log.Printf("WARN: [upstream] warm model rates (global): empty model list")
			} else {
				log.Printf("[upstream] warm model rates: global ok (%d models)", len(infos))
			}
		}
	}
}

// desktopStatsFor 生成托盘菜单的实时统计行。积分口径与面板顶部卡片一致
// （Pool.List 的 credits / credits_total 求和），今日消耗取 usage 的实测 credit，
// 与用量页「今天」筛选同源；没有 credit 样本时显示破折号而不是伪造的 0。
func desktopStatsFor(p *pool.Pool, rec *usage.Recorder) desktopStatsFunc {
	return func() desktopStats {
		var remaining, total int64
		for _, s := range p.List() {
			remaining += s.Credits
			total += s.CreditsTotal
		}
		credits := fmt.Sprintf("%d", remaining)
		if total > 0 {
			credits = fmt.Sprintf("%d / %d", remaining, total)
		}

		today := "—"
		if rec != nil {
			now := time.Now()
			from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
			snap := rec.SnapshotWindow(usage.Window{From: from}, nil, nil)
			if snap.Totals.CreditSamples > 0 {
				today = strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", snap.Totals.Credits), "0"), ".")
				if today == "" {
					today = "0"
				}
			}
		}

		return desktopStats{
			CreditsLine: "积分剩余/总额：" + credits,
			TodayLine:   "今日消耗积分：" + today,
		}
	}
}

// listenBanner 组装启动横幅。api_key 的来源必须写明（issue #155：改了 config.json 却不
// 生效，旧日志只写 api_key=true，看不出是 WB2A_API_KEY 覆盖了文件还是改错了文件），
// 密钥本身只出掩码。path 传「实际加载的那份」，退回默认时传空。
func listenBanner(listen, path, key, panelPath string) string {
	return fmt.Sprintf("workbuddy2api listening on %s (api_key=%s, 来源 %s)，控制台 http://127.0.0.1%s%s/",
		listen, maskSecret(key), apiKeySource(path), panelListenPath(listen), panelPath)
}

// apiKeySource 报生效的 api_key 来自哪里，顺序同 applyEnv：env 非空即覆盖文件。
func apiKeySource(path string) string {
	if os.Getenv("WB2A_API_KEY") != "" {
		return "环境变量 WB2A_API_KEY"
	}
	if path == "" {
		return "内置默认值"
	}
	return "配置文件 " + path
}

// maskSecret 只留首尾各两位便于对号入座；不足 8 位或未设置则整条隐去。
func maskSecret(s string) string {
	if s == "" {
		return "(未设置)"
	}
	r := []rune(s)
	if len(r) < 8 {
		return strings.Repeat("*", len(r))
	}
	return string(r[:2]) + strings.Repeat("*", len(r)-4) + string(r[len(r)-2:])
}

// panelListenPath 从 listen 地址提取 ":port" 形式，用于启动日志拼面板 URL
// （":7863" 或 "0.0.0.0:7863" → ":7863"；异常输入原样返回）。
func panelListenPath(listen string) string {
	for i := len(listen) - 1; i >= 0; i-- {
		if listen[i] == ':' {
			return listen[i:]
		}
	}
	return listen
}

// configureThreeDCredentials 装配一次 3D 凭证来源；自动开关的变化需要重启。
func configureThreeDCredentials(up *upstream.Client, cfg *Config) *upstream.StaticThreeDCredentials {
	static := upstream.NewStaticThreeDCredentials(cfg.Features.ThreeDTempTokens)
	if cfg.Features.ThreeDAutoToken {
		up.ThreeDCredential = upstream.NewAutoThreeDCredentials(up.FetchClientTempKey, static)
	} else {
		up.ThreeDCredential = static
	}
	return static
}

// saveConfig 面板保存配置：校验 → 落盘 → 热应用 → 返回需重启的字段列表。
//
// 热生效范围（设计取舍）：
//   - api_key / cooldown.soft_rate / features.sanitize_blacklist_fingerprints → livecfg 快照
//   - pool.* → pool.SetBreaker/SetMaxInFlight/SetSoftRateMax/SetWeights/SetCostExploreInterval/SetPreferExpiring（含快过期窗口）/SetExpiringFirst/SetAccountPriority/SetAccountShare/SetRealmJoin/SetCreditFloor
//   - schedule.* → scheduler.Reconfigure/SetBalanceInterval/SetExpiringSoonWindow
//
// 需重启（涉及监听地址、HTTP client 超时、auth_dir 等装配期依赖）：
//   - listen / auth_dir / state_file / upstream.* / upstash.* / session_sticky.enabled /
//     session_sticky.gc_interval / session_sticky.history_depth / session_sticky.max_messages
//   - 会话粘性 TTL 与按模型自动调参字段（ttl / smart_ttl / model_ttl / auto_apply_interval /
//     sample_window / min_samples / change_threshold_percent）已热生效，不再需要重启。
//
// 落盘用"先写 tmp 再 rename"原子替换，且优先保留磁盘上的原始 JSON 结构（只改
// 面板表单覆盖到的键），避免把用户手写的注释性字段/未知键洗掉——这里直接整体
// 序列化校验后的配置，未知键在 json.Unmarshal 时已丢失，故先合并原始 map。
// writeConfigInPlace 原地重写配置（O_TRUNC），给两种「原子替换做不到」的部署形态复用：
// 单文件 bind mount 不能被 rename 覆盖（EBUSY）；配置目录不可写但文件可写（EACCES，
// Docker 以 PUID 运行而 /app 属主是镜像内的 app，见 issue #134）。代价是失去原子性：
// 写失败时文件可能只剩半截 —— 这两种形态下本来也没有可用 tmp 的目录。
func writeConfigInPlace(path string, out []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(out)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// effortPolicyOf 把 config thinking 节转成 upstream 运行时策略。nil 配置/
// 未启用时返回的策略由 Client.SetEffortPolicy 统一处理（Enabled=false 即不生效）。
func effortPolicyOf(cfg *Config) *upstream.EffortPolicy {
	if cfg == nil {
		return nil
	}
	return &upstream.EffortPolicy{
		Enabled:        cfg.Thinking.Enabled,
		DefaultEffort:  cfg.Thinking.DefaultEffort,
		ClientPriority: cfg.Thinking.ClientPriority,
		OverrideScope:  cfg.Thinking.OverrideScope,
		ModelDefaults:  cfg.Thinking.ModelDefaults,
	}
}

// realmJoinRulesOf 把 config pool.realm_pool_join 转成 pool 内部规则（启动装配与
// saveConfig 热更新共用，避免两处字段漂移）。空/未配置返回空切片 = SetRealmJoin 关闭借调。
func realmJoinRulesOf(cfg *Config) []pool.RealmJoinRule {
	if cfg == nil || len(cfg.Pool.RealmPoolJoin) == 0 {
		return []pool.RealmJoinRule{}
	}
	rules := make([]pool.RealmJoinRule, 0, len(cfg.Pool.RealmPoolJoin))
	for _, r := range cfg.Pool.RealmPoolJoin {
		rules = append(rules, pool.RealmJoinRule{
			ToRealm:   r.ToRealm,
			FromRealm: r.FromRealm,
			Models:    r.Models,
			MaxShare:  r.MaxShare,
		})
	}
	return rules
}

// updateSettingsFrom 把 config 的 update 段翻成 updater.Settings（issue #198）。
//
// 单独抽成函数是因为「启动装配」与「配置保存后热更新」两处必须用同一口 IO——
// 各写一份字面量时，新增字段必然只接一处（热更新丢了 proxy/mirror，面板看着
// 保存成功、实际还是旧通道）。
//
// proxy_from_env 在 config 里是 *bool：JSON 缺键 = 未表态 → 沿用环境变量（历史
// 行为，也是绝大多数部署的实际形态）；显式 false 才完全不读环境。
func updateSettingsFrom(u *Config) updater.Settings {
	fromEnv := true
	if u.Update.ProxyFromEnv != nil {
		fromEnv = *u.Update.ProxyFromEnv
	}
	return updater.Settings{
		AutoEnabled:  u.Update.AutoEnabled,
		AutoTime:     u.Update.AutoTime,
		Proxy:        u.Update.Proxy,
		ProxyFromEnv: fromEnv,
		Mirror:       u.Update.Mirror,
	}
}

func saveConfig(raw []byte, path string, live *livecfg.Holder, p *pool.Pool, up *upstream.Client, sch *scheduler.Scheduler, gw *server.Handler, pn *panel.Panel, running ...*Config) ([]string, error) {
	// 1) 解析原始 JSON 为 map（保留用户手写的未知键），再叠加面板提交的键。
	// BOM 在这里剥：这里用 os.ReadFile 直读、不过 safefile.Read；ParseConfig
	// 内部也剥一次（双保险），但 Unmarshal 用的这份必须本处先剥。
	oldRaw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read current config: %w", err)
	}
	oldRaw = bytes.TrimPrefix(oldRaw, []byte{0xEF, 0xBB, 0xBF})
	// 重启清单的比较基线：优先用「运行中配置」（含 env 覆盖与启动归一化）；
	// 未传入（测试/旧调用）时退化为磁盘旧值。见 restartRequiredFields。
	previous, err := ParseConfig(oldRaw)
	if err != nil {
		return nil, fmt.Errorf("parse current config: %w", err)
	}
	baseline := previous
	if len(running) > 0 && running[0] != nil {
		baseline = running[0]
	}
	var cur, incoming map[string]any
	if err := json.Unmarshal(oldRaw, &cur); err != nil {
		cur = map[string]any{}
	}
	if err := json.Unmarshal(raw, &incoming); err != nil {
		return nil, fmt.Errorf("parse submitted config: %w", err)
	}
	// session_sticky.model_ttl 是用户可编辑的映射：面板提交即整体替换（删掉某个模型
	// 要真正生效）。mergeConfigMaps 对嵌套对象做深合并，会保留被删掉的键，故先清掉
	// 磁盘上的旧值再合并（null / 空对象都得到空配置）。
	if incomingSS, ok := incoming["session_sticky"].(map[string]any); ok {
		if _, has := incomingSS["model_ttl"]; has {
			if curSS, ok := cur["session_sticky"].(map[string]any); ok {
				delete(curSS, "model_ttl")
			}
		}
	}
	merged := mergeConfigMaps(cur, incoming)

	// 2) 校验（与启动同一套 Default+normalize），失败直接返回、不落盘。
	newCfg, err := ParseConfig(mergedJSON(merged))
	if err != nil {
		return nil, err
	}
	// 环境变量覆盖与启动同优先级：保存路径同样应用（否则 env 托管字段会被文件值
	// 抢班——面板显示 env 值、运行却按文件值）。移植上游 PR #104。
	applyEnv(newCfg)
	if err := newCfg.normalize(); err != nil {
		return nil, err
	}

	// 3) 落盘（原子替换）。
	out, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	// safefile：tmp fsync 后才 rename，并把上一份有效配置留成 config.json.bak
	// —— 掉电把 config.json 留成半截时，下次启动能捡回上一份。
	if err := safefile.WriteKeep(path, out, 0o600); err != nil {
		switch {
		case errors.Is(err, fs.ErrPermission):
			// 配置所在目录不可写：Docker 里 /app 属主是镜像内的 app(10001)，而 compose 让
			// 容器以 PUID(如 1000) 运行 —— 挂载进去的 config.json 可写、目录不行，于是原子
			// 替换连 tmp 都建不出来（issue #134：write config: open /app/config.json.tmp:
			// permission denied）。文件本身可写就退回原地重写，不再要求目录可写。
			if inPlaceErr := writeConfigInPlace(path, out); inPlaceErr != nil {
				return nil, fmt.Errorf("write config (目录不可写，原地重写也失败): %w", inPlaceErr)
			}
		case errors.Is(err, syscall.EBUSY):
			// A single-file Docker bind mount cannot be renamed over its mount
			// target (Linux returns EBUSY / "device or resource busy"). Keep the
			// atomic path for regular files, but update the mounted file in place
			// for this specific deployment shape.
			if inPlaceErr := writeConfigInPlace(path, out); inPlaceErr != nil {
				return nil, fmt.Errorf("replace config (bind mount fallback): %w", inPlaceErr)
			}
		default:
			return nil, fmt.Errorf("write config: %w", err)
		}
	}

	// 4) 热应用：能立即生效的字段全部应用，并列出仍需重启的字段。
	// 白名单同步重建（issue #68）：面板保存 models.allowed 后即时生效。
	newAllowedModels, newAllowlistEnabled := livecfg.NormalizeAllowedModels(newCfg.Models.Allowed)
	live.Store(livecfg.Snapshot{
		APIKey:                newCfg.APIKey,
		SoftCooldown:          newCfg.SoftRateDur,
		SanitizeFingerprints:  newCfg.Features.SanitizeBlacklistFingerprints,
		EmbeddingsEnabled:     newCfg.Features.EmbeddingsEnabled,
		TTSEnabled:            newCfg.Features.TTSEnabled,
		ASREnabled:            newCfg.Features.ASREnabled,
		NarrationOff:          !newCfg.Features.NarrationEnabled,
		WebSearchOff:          !newCfg.Features.HostedWebSearchEnabled,
		ToolOnlyOff:           !newCfg.Features.ToolOnlyEnabled,
		LoginBindOff:          !newCfg.Features.LoginBindProxy,
		WatermarkStripEnabled: newCfg.Features.WatermarkStripEnabled,
		ThreeDEnabled:         newCfg.Features.ThreeDEnabled,
		RecordClientInfo:      newCfg.Logging.RequestClientInfo,
		RecordContext:         newCfg.Logging.RequestArchiveContext,
		HiddenModels:          livecfg.NormalizeHiddenModels(newCfg.Models.Hidden),
		// 白名单热生效：与 HiddenModels 同一条快照重建通路（issue #68）。
		AllowedModels:    newAllowedModels,
		AllowlistEnabled: newAllowlistEnabled,
		ModelAliases:     livecfg.NormalizeModelAliases(newCfg.Models.Aliases),
		// 裸名域偏好热生效（issue #320）：面板保存即重建快照。
		BareRealm: newCfg.Models.BareRealm,
		// 模型路由热生效：面板保存即重建快照。
		ModelRoutes: newCfg.Models.Routes,
		// 统计层模型别名归并开关（聚合时读快照，保存即生效）。
		MergeAliasesInUsage: newCfg.Models.MergeAliasesInUsage,
		// 会话粘性按模型自动调参（session_sticky 节）：保存即生效。
		SessionTuning: sessionTuningOf(newCfg),
		// 入站 IP 黑名单（issue #244）：面板保存即热生效。
		IPBlacklist: livecfg.NormalizeIPBlacklist(newCfg.Security.IPBlacklist),
		// 思考档位策略镜像：与 up.SetEffortPolicy 同批热更新，面板立即回显新生效值。
		ThinkingEnabled:        newCfg.Thinking.Enabled,
		ThinkingDefaultEffort:  newCfg.Thinking.DefaultEffort,
		ThinkingClientPriority: newCfg.Thinking.ClientPriority,
		ThinkingOverrideScope:  newCfg.Thinking.OverrideScope,
		ThinkingModelDefaults:  newCfg.Thinking.ModelDefaults,
		ModelFallback:          newCfg.Pool.ModelFallback,
	})
	up.SanitizeFingerprints.Store(newCfg.Features.SanitizeBlacklistFingerprints)
	if up.ProxyPool != nil {
		up.ProxyPool.SetExitLookup(newCfg.Features.ProxyExitLookup)
	}
	up.SanitizeBrandScope.Store(newCfg.Features.SanitizeBrandScope)
	upstream.SetRedact(newCfg.Features.RedactEnabled, newCfg.Features.RedactWords, newCfg.Features.RedactAllow)
	up.KeepRecentRounds.Store(int64(newCfg.Prompt.KeepRecentRounds))
	// 3D 临时凭证热生效：面板保存后整体替换手工凭证表（内容不进日志）。
	// 自动签发开关（three_d_auto_token）只在启动时装配，面板改了它要重启才生效。
	if sc, ok := up.ThreeDCredential.(*upstream.StaticThreeDCredentials); ok {
		sc.Replace(newCfg.Features.ThreeDTempTokens)
	}
	if au, ok := up.ThreeDCredential.(*upstream.AutoThreeDCredentials); ok {
		au.ReplaceManual(newCfg.Features.ThreeDTempTokens)
	}
	// 思考档位策略热生效：改默认档 / 切换客户端优先或作用域后，下一次 chat 即按新策略。
	up.SetEffortPolicy(effortPolicyOf(newCfg))
	// 设备令牌配置热生效（v3 字符串 / 文件或目录路径 / intl 开关），并清空文件热读缓存。
	up.SetDeviceTokenConfig(newCfg.Upstream.DeviceToken, newCfg.Upstream.DeviceTokenFile, newCfg.Upstream.DeviceTokenIntl)
	up.SetDeviceTokenMaxLen(newCfg.Upstream.DeviceTokenMaxLen)
	up.ConfigureDeviceTokenFeeder(newCfg.Upstream.DeviceTokenSDKDir, newCfg.Upstream.DeviceTokenNode)
	up.InvalidateDeviceTokenCaches()
	newConnPoolOn := newCfg.Upstream.ConnPoolPerCredential == nil || *newCfg.Upstream.ConnPoolPerCredential
	up.ConfigureConnPool(newConnPoolOn, newCfg.Upstream.ConnPoolMaxIdentities, newCfg.Upstream.ConnPoolIdleSeconds)
	p.SetBreaker(newCfg.Pool.BreakerThreshold, newCfg.BreakerCooldownDur, newCfg.BreakerCooldownMaxD)
	p.SetMaxInFlight(newCfg.Pool.MaxInFlight)
	p.SetMaxInFlightGlobal(newCfg.Pool.MaxInFlightGlobal)
	p.SetDispatchGate(newCfg.MinDispatchIntervalDur, newCfg.MinDispatchJitterDur, newCfg.DispatchMaxWaitDur)
	p.SetDegrade(newCfg.Pool.DegradeThreshold, newCfg.DegradeCooldownDur, newCfg.DegradeCooldownMaxD)
	p.SetSoftRateMax(newCfg.SoftRateMaxDur)
	p.SetCostExploreInterval(newCfg.CostExploreIntervalDur) // costTier 探索窗口热生效（0 关停）
	p.SetBalanceWindow(newCfg.BalanceWindowDur)             // 窗口用量调度热生效（0 关停）
	p.SetDailyCreditLimit(newCfg.Pool.DailyCreditLimit)     // 每日预算热生效（0 = 关闭）
	// 主动配额扫描周期热生效：0 = 关闭。开关本身要重启（要建/销毁状态机），
	// 周期与批量只改节流，随时可改。
	if newCfg.Pool.QuotaScanEnabled {
		sch.SetQuotaScanParams(time.Duration(newCfg.Pool.QuotaScanIntervalMinutes)*time.Minute,
			newCfg.Pool.QuotaScanBatch, newCfg.Pool.QuotaScanMaxFails)
	}
	p.SetCreditFloor(newCfg.Pool.CreditFloor)               // 积分保底热生效（0 = 关闭）
	p.SetCreditFloorMaxRate(newCfg.Pool.CreditFloorMaxRate) // 保底倍率上限热生效（0 = 严格模式）
	p.SetWeights(newCfg.Pool.IdleWeightPerHour, newCfg.Pool.IdleWeightMax)
	p.SetPreferExpiring(newCfg.Pool.PreferExpiring, newCfg.ExpiringSoonDur)
	p.SetExpiringFirst(newCfg.Pool.ExpiringTodayFirst, newCfg.Pool.ExpiringFirstDays)
	p.SetExpiringFirstPolicy(newCfg.Pool.ExpiringFirstMinTotal, newCfg.Pool.ExpiringFirstBypassSticky)
	sch.SetExpiringSoonWindow(newCfg.ExpiringSoonDur)
	sch.SetKeepaliveRefreshWindow(newCfg.KeepaliveRefreshWindowDur)
	p.SetModelQuotaSkipPercent(newCfg.Pool.ModelQuotaSkipPercent) // 窗口百分比阈值热生效（0 = 关闭）
	p.SetReserveCredits(*newCfg.Pool.ReserveCredits)              // 保留积分热生效（0 = 关闭，缺省 10）
	p.SetReserveCreditsSoft(newCfg.Pool.ReserveCreditsSoft)       // 软线热生效（0 = 关闭）
	p.SetReserveCreditsByRealm(newCfg.Pool.ReserveCreditsByRealm) // 按域覆盖热生效（issue #147）
	p.SetReserveCreditsByUID(newCfg.Pool.ReserveCreditsByUID)     // 账号级覆盖热生效（#68）
	p.SetAccountPriority(newCfg.Pool.AccountPriority)             // 账号优先级/占比热生效（issue #62）
	p.SetAccountShare(newCfg.Pool.AccountShare)
	p.SetStrategy(newCfg.Pool.SelectionStrategy) // 选号策略热生效
	p.SetRealmJoin(realmJoinRulesOf(newCfg))     // 跨域借调规则热生效（空 = 关闭）
	sch.Reconfigure(scheduler.ScheduleParams{
		CheckinHours:   newCfg.Schedule.CheckinHours,
		TravelHours:    newCfg.Schedule.TravelHours,
		ActivityHours:  newCfg.Schedule.ActivityHours,
		KeepaliveHours: newCfg.Schedule.KeepaliveHours,
		GrowthHours:    newCfg.Schedule.GrowthHours,

		CheckinDisabled:        !newCfg.Schedule.CheckinEnabled,
		TravelDisabled:         !newCfg.Schedule.TravelEnabled,
		ActivityDisabled:       !newCfg.Schedule.ActivityEnabled,
		WebActivityDisabled:    !newCfg.Schedule.WebActivityEnabled,
		KeepaliveDisabled:      !newCfg.Schedule.KeepaliveEnabled,
		GrowthDisabled:         !newCfg.Schedule.GrowthEnabled,
		IncludeDisabledInTasks: newCfg.Schedule.IncludeDisabledInTasks,

		JitterMinutes:              newCfg.Schedule.JitterMinutes,
		AccountSpreadMinutes:       newCfg.Schedule.AccountSpreadMinutes,
		AccountSpreadMinGapSeconds: newCfg.Schedule.AccountSpreadMinGapSeconds,
	})
	sch.SetBalanceInterval(newCfg.BalanceRefreshInterval)
	sch.SetTaskSweepInterval(newCfg.TaskSweepInterval)
	sch.SetJitter(newCfg.Schedule.BalanceRefreshJitterPermill, newCfg.Schedule.TaskSweepJitterPermill)
	sch.SetMakeupCardsPerRound(newCfg.Schedule.MakeupCardsPerRound)
	if pn != nil {
		pn.SetGrowthConcurrency(newCfg.Schedule.GrowthConcurrency) // 排程轮次并发热生效
	}
	if gw != nil {
		gw.SetBudgetLimit(newCfg.Budget.DailyCreditLimit)
		gw.SetBudgetGuards(newCfg.Budget.BurstCreditLimit, newCfg.Budget.CacheLowRate)
		if sr := gw.SessionRouter(); sr != nil {
			sr.SetSaving(sessionSavingOf(newCfg)) // 省积分模式配置热生效
		}
	}

	return restartRequiredFields(baseline, newCfg), nil
}

// sessionSavingOf 把 session_sticky.saving_* 映射成 session.Router 的省积分模式配置
// （启动装配与 saveConfig 热更新共用，避免两处字段漂移）。
func sessionSavingOf(c *Config) session.SavingConfig {
	if c == nil {
		return session.SavingConfig{}
	}
	return session.SavingConfig{
		Enabled:     c.SessionSticky.SavingMode,
		CreditFloor: c.SessionSticky.SavingCreditFloor,
		BusyPolicy:  c.SessionSticky.SavingBusyPolicy,
		WaitSeconds: c.SessionSticky.SavingWaitSeconds,
		OnCooldown:  c.SessionSticky.SavingOnCooldown,
		IdleRelease: time.Duration(c.SessionSticky.SavingIdleMinutes) * time.Minute,
	}
}

// sessionTuningOf 把 session_sticky 节的解析结果映射成 livecfg 的会话粘性热配置。
// 供初始快照与面板保存后热替换共用，避免两处字段漂移。
func sessionTuningOf(c *Config) livecfg.SessionTuning {
	return livecfg.SessionTuning{
		SmartTTL:               c.SessionSticky.SmartTTL,
		GlobalTTL:              c.SessionTTL,
		ModelTTL:               c.SessionModelTTL,
		AutoInterval:           c.SessionAutoInterval,
		EvalInterval:           c.SessionEvalInterval,
		SampleWindow:           c.SessionSampleWindow,
		MinSamples:             c.SessionSticky.MinSamples,
		ChangeThresholdPercent: c.SessionSticky.ChangeThresholdPercent,
	}
}

// applyCNChatBase 把 config cn.chat_base / cn.billing_base 装配进上游 client；
// 空则保留内置默认，老配置（无 cn 段）行为不变。
func applyCNChatBase(up *upstream.Client, cfg *Config) {
	if cfg.CN.ChatBase != "" {
		up.ChatBaseCN = cfg.CN.ChatBase
	}
	if len(cfg.CN.BillingFallback) > 0 {
		up.BillingFallbackCN = cfg.CN.BillingFallback
	}
	if cfg.CN.BillingBase != "" {
		up.BillingBaseCN = cfg.CN.BillingBase
		// 运维显式指定了 billing base（自建/反代）时关掉换域：备用域是官方站点，
		// 不能让用户的 token 被发到没被选中的主机上。放在 fallback 之后，后者被覆盖。
		up.BillingFallbackCN = nil
	}
}

// restartRequiredFields 比较运行中装配值与新配置（有运行配置时以它为准，否则退化
// 为磁盘旧值），只报告「确实变化且无法热生效」的字段——第二次保存不再重复携带上
// 一处的待重启项、改回原值即自动清除（无独立的 pending 集合）。移植上游 PR #104；
// 字段集保留本 fork 自有项（admin/metrics/alerting 整块）。
func restartRequiredFields(current, next *Config) []string {
	var out []string
	changed := func(name string, before, after any) {
		if !reflect.DeepEqual(before, after) {
			out = append(out, name)
		}
	}
	changed("listen", current.Listen, next.Listen)
	changed("auth_dir", current.AuthDir, next.AuthDir)
	changed("state_file", current.StateFile, next.StateFile)
	changed("upstream.timeout_seconds", current.Upstream.TimeoutSeconds, next.Upstream.TimeoutSeconds)
	changed("upstream.header_timeout_seconds", current.Upstream.HeaderTimeoutSeconds, next.Upstream.HeaderTimeoutSeconds)
	changed("upstream.idle_timeout_seconds", current.Upstream.IdleTimeoutSeconds, next.Upstream.IdleTimeoutSeconds)
	// map 用语义比较：nil 与空 map 等价（否则缺键配置 vs 面板提交空对象会误报）。
	if !maps.Equal(current.Upstream.ModelIdleTimeoutSeconds, next.Upstream.ModelIdleTimeoutSeconds) {
		out = append(out, "upstream.model_idle_timeout_seconds")
	}
	changed("upstream.user_agent", current.Upstream.UserAgent, next.Upstream.UserAgent)
	changed("upstream.client_version", current.Upstream.ClientVersion, next.Upstream.ClientVersion)
	changed("upstream.cli_version", current.Upstream.CliVersion, next.Upstream.CliVersion)
	changed("upstream.client_name", current.Upstream.ClientName, next.Upstream.ClientName)
	changed("upstream.passthrough_ip", current.Upstream.PassthroughIP, next.Upstream.PassthroughIP)
	changed("features.three_d_auto_token", current.Features.ThreeDAutoToken, next.Features.ThreeDAutoToken)
	// cn.chat_base / cn.billing_base / cn.billing_fallback 同样只在装配期写进上游
	// client（请求路径并发读取，不做热改）。
	changed("cn.chat_base", current.CN.ChatBase, next.CN.ChatBase)
	changed("cn.billing_base", current.CN.BillingBase, next.CN.BillingBase)
	changed("cn.billing_fallback", fmt.Sprint(current.CN.BillingFallback), fmt.Sprint(next.CN.BillingFallback))
	changed("global.enabled", current.Global.Enabled, next.Global.Enabled)
	changed("global.chat_base", current.Global.ChatBase, next.Global.ChatBase)
	changed("global.billing_base", current.Global.BillingBase, next.Global.BillingBase)
	changed("prompt.mode", current.Prompt.Mode, next.Prompt.Mode)
	changed("prompt.file", current.Prompt.File, next.Prompt.File)
	changed("prompt.text", current.PromptText, next.PromptText)
	changed("upstash.url", current.Upstash.URL, next.Upstash.URL)
	changed("upstash.token", current.Upstash.Token, next.Upstash.Token)
	changed("session_sticky.enabled", current.SessionSticky.Enabled, next.SessionSticky.Enabled)
	changed("session_sticky.gc_interval", current.SessionGCInterval, next.SessionGCInterval)
	// 这两项只在装配期读取（session.New / NewHandler），热更新不会生效，必须提示重启。
	changed("session_sticky.history_depth", current.SessionSticky.HistoryDepth, next.SessionSticky.HistoryDepth)
	changed("session_sticky.max_messages", current.SessionSticky.MaxMessages, next.SessionSticky.MaxMessages)
	// 主动配额扫描开关只在启动装配期读（建/销毁状态机与扫描循环），面板改完必须重启。
	// 周期/条数/阈值是热生效的，不列进来。不列这一项的表现是：面板说「已保存并立即生效」，
	// 实际扫描没起、也没有任何提示。
	changed("pool.quota_scan_enabled", current.Pool.QuotaScanEnabled, next.Pool.QuotaScanEnabled)
	// 模型白名单与开关同形：只在装配期注入 scheduler（没有热改入口），改完要重启。
	// 用 slices.Equal 而不是 reflect.DeepEqual：旧配置缺键/null 反序列化为 nil，
	// 面板表单空输入提交 []（非 nil 空切片），两者语义完全一样（都不限白名单）；
	// DeepEqual 会把它们判成变化，导致每次保存都误报需要重启。
	if !slices.Equal(current.Pool.QuotaScanModels, next.Pool.QuotaScanModels) {
		out = append(out, "pool.quota_scan_models")
	}
	changed("admin", current.Admin, next.Admin)
	changed("metrics", current.Metrics, next.Metrics)
	changed("alerting", current.Alerting, next.Alerting)
	changed("logging.request_archive_enabled", current.Logging.RequestArchiveEnabled, next.Logging.RequestArchiveEnabled)
	changed("logging.request_retention_days", current.Logging.RequestRetentionDays, next.Logging.RequestRetentionDays)
	changed("logging.request_archive_max_mb", current.Logging.RequestArchiveMaxMB, next.Logging.RequestArchiveMaxMB)
	// 面板自动刷新间隔只在装配期读进 Panel.Config（无热改入口），UI 却可改；
	// 不提示重启的话用户改完以为已生效（审计 L2）。
	changed("panel.poll_interval_sec", current.Panel.PollIntervalSec, next.Panel.PollIntervalSec)
	// 以下 6 项同样只在装配期注入（NewHandler/探针启动），saveConfig 不更新，漏列会让
	// 面板报「已保存」而运行值没变。
	changed("server.max_payload_bytes", current.Server.MaxPayloadBytes, next.Server.MaxPayloadBytes)
	changed("server.head_keepalive", current.Server.HeadKeepalive, next.Server.HeadKeepalive)
	changed("server.pseudo_stream", current.Server.PseudoStream, next.Server.PseudoStream)
	changed("upstream.restriction_hold_seconds", current.Upstream.RestrictionHoldSeconds, next.Upstream.RestrictionHoldSeconds)
	if !maps.Equal(current.Upstream.ModelHeaderTimeoutSeconds, next.Upstream.ModelHeaderTimeoutSeconds) {
		out = append(out, "upstream.model_header_timeout_seconds")
	}
	changed("schedule.window_probe_enabled", current.Schedule.WindowProbeEnabled, next.Schedule.WindowProbeEnabled)
	changed("server.read_timeout", current.Server.ReadTimeout, next.Server.ReadTimeout)
	changed("server.shutdown_timeout", current.Server.ShutdownTimeout, next.Server.ShutdownTimeout)
	return out
}

// mergeConfigMaps 把 incoming 深合并进 cur（原地），返回 cur。
// 对嵌套对象逐键覆盖而不是整体替换：面板表单只提交它管理的键，
// 未提交的兄弟键（含用户手写的未知键）保持原样。
func mergeConfigMaps(cur, incoming map[string]any) map[string]any {
	for k, v := range incoming {
		if inMap, ok := v.(map[string]any); ok {
			if curMap, ok := cur[k].(map[string]any); ok {
				cur[k] = mergeConfigMaps(curMap, inMap)
				continue
			}
		}
		cur[k] = v
	}
	return cur
}

// mergedJSON 把合并后的 map 序列化回 JSON（供 ParseConfig 校验）。
func mergedJSON(m map[string]any) []byte {
	b, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return b
}
