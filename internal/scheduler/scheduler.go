// Package scheduler 定时任务：签到 / 活跃上报 / 猫猫旅行 / token keepalive 四类独立排程。
// 签到成功后重新查余额，余额 > 0 的冷却账号自动解冻。
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/balance"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/quotascan"
	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
	"github.com/misakano7545/workbuddy2api-panel/internal/taskhist"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// Config 调度器依赖。
//
// 任务开关用「禁用」命名而非「启用」：零值 Config 即各类任务都启用（hours 回落默认），
// 与引入开关前的行为逐字一致（老调用方/老测试无需改动）。
type Config struct {
	Pool         *pool.Pool
	Upstream     *upstream.Client
	CheckinHours []int // 默认 [9, 21]
	// Balance 余额采样记录器（可为 nil = 不采样）。
	// 采样动作挂在 RunBalanceRefreshNow 之后：那里已拿到新鲜余额，不额外打上游。
	Balance *balance.Recorder
	// Tasks 任务历史记录器（可为 nil = 不记录）。见 internal/taskhist。
	// 只记真实尝试：签到/每日活跃/旅行/成长任务/清扫的终态各一行，
	// 门控跳过与纯读轮询不入表（否则一天下来全是噪声，真失败反而被淹）。
	Tasks *taskhist.Store

	// QuotaScan 主动配额扫描状态机（nil = 关闭）。见 internal/quotascan。
	// 与 windowprobe 的分工：探针管「已知满了、等开窗」，扫描管「不知道满没满，去打一枪」。
	QuotaScan           *quotascan.Recorder
	QuotaScanModels     []string // 空 = 用每个账号近期观测到的模型
	QuotaScanBatch      int      // 每轮最多发几条，0 = 用状态机默认
	QuotaScanMaxFails   int      // 连续失败几次推到下一周期，0 = 默认
	QuotaScanMaxPerAcct int      // 每账号最多扫多少个模型，0 = 默认 8
	TravelHours         []int    // 默认 [9,21]：一趟派出 + 一趟领奖闭环
	ActivityHours       []int    // 默认 [10]
	KeepaliveHours      []int    // 默认 [22]
	GrowthHours         []int    // 默认 [11]：成长任务队列（任务中心待办）每日自动跑一遍

	// ExpiringSoonWindow 快过期积分窗口：签到/余额刷新查余额时，把到期时间
	// <= now+window 的套餐余额标记为"快过期"（pool 据此做最早到期优先，见
	// entry.creditsEarliestExpiry）。<=0 时不做路由门槛；展示仍使用完整逐包数据。
	ExpiringSoonWindow time.Duration

	// KeepaliveRefreshWindow 周期保活的临期窗口：排程到点的 token 保活只刷新
	// NeedsRefresh(window) 为真的账号（剩余有效期 <= window，或已过期/无 expiry），
	// 避免每天对全部账号轮换 refresh token。面板手动「全部保活」（RunKeepaliveNow）
	// 不受本窗口影响，始终全量刷新。0 = 未配置（New 回落默认 7 天）。
	KeepaliveRefreshWindow time.Duration

	// CheckinDisabled 显式关闭签到排程（对应 config 的 schedule.checkin_enabled=false）。
	// 禁用后不再有任何签到时点。旅行不再搭签到便车（已剥离为独立排程）。
	CheckinDisabled bool
	// TravelDisabled 显式关闭猫猫旅行排程（schedule.travel_enabled=false）。
	TravelDisabled bool
	// ActivityDisabled 显式关闭活跃上报排程（schedule.activity_enabled=false）。
	ActivityDisabled bool
	// WebActivityDisabled 显式关闭国际版「网页通道」每日活跃腿（schedule.web_activity_enabled
	// =false，缺省关）。issue #111 反馈实测：每日 30 积分只靠 /v2/report 就照常到账，
	// 网页会话不是必要条件——而它每天要为每个国际号建一条真实会话、占一条活跃名额，
	// 关掉时零上游调用。
	WebActivityDisabled bool
	// KeepaliveDisabled 显式关闭 token 保活排程（schedule.keepalive_enabled=false）。
	KeepaliveDisabled bool
	// GrowthDisabled 显式关闭成长任务队列排程（schedule.growth_enabled=false）。
	GrowthDisabled bool
	// IncludeDisabledInTasks 让「保号类」四任务（签到 / 活跃上报 / token 保活 /
	// 余额刷新）对已禁用（disabled）的账号也执行（schedule.include_disabled_in_tasks）。
	// 缺省 false = 保持「禁用的跳过」既有语义；打开后禁用号照常签到保号，但**仍不参与
	// 选号**——pool.pick 侧的 disabled 过滤与本开关无关。
	IncludeDisabledInTasks bool
	// GrowthRunner 成长任务队列执行器：main 注入 panel 的实现（panel 已依赖本包，
	// 反向 import 成环）。返回启动的待办项数与提示文案（0 项 = 无可执行待办）。
	// 未注入（nil）时 growth 排程静默跳过——测试/未装配面板的部署不需额外判断。
	GrowthRunner func() (int, string)

	// SweepRunner 补领清扫执行器：main 注入 panel.RunTaskSweepNow。
	// 未注入（nil）时排程静默跳过（同 GrowthRunner）。
	SweepRunner func() (int, string)
	// JitterMinutes 名义整点之后的确定性偏移窗口。0 = 精确整点。
	JitterMinutes int
	// AccountSpreadMinutes 账号级摊开窗口（issue #45）：排程触发的账号遍历型任务
	// 把每个账号放在窗口内各自的偏移上（见 spread.go）。0 = 关闭（同一秒打全池）。
	AccountSpreadMinutes int
	// AccountSpreadMinGapSeconds 同批两个账号的最小间隔（冲突时推开）。0 = 只做随机。
	AccountSpreadMinGapSeconds int
	// RunStampFile 启动补跑去重记录的落盘路径（见 runstamps.go）。空 = 不持久化，
	// 每次重启都补一轮（旧行为）。
	RunStampFile string

	// CreditReminderFile 积分到期提醒的「已发记账」落盘路径（见 credit_expiry 段）。
	// 空 = 只记进程内，重启后当天会重发一次。
	CreditReminderFile string

	// Notifier 排程侧通知出口（main 装配期注入 alerting 的 Notify；nil = 只写进程日志）。
	// 与 GrowthRunner / SweepRunner 同款：Config 给默认值，SetNotifier 供装配期后置注入
	// （main 里 mon 比 sch 晚创建）。
	Notifier func(string)
}

// Scheduler 调度器。
type Scheduler struct {
	cfg Config

	// mu/adoptTried 领养当日失败记录：uid → 自然日（CST）。门槛未达的账号当日不再重试，
	// 避免同日多趟对上游重试轰炸；进程重启即清零（无需持久化）。
	mu         sync.Mutex
	adoptTried map[string]string

	// stampMu 串行化补跑标记文件的读写（见 runstamps.go）。
	stampMu sync.Mutex

	// retryMu/retryPending 正在延后补签的账号（checkin_retry.go）：手动与排程签到各自排补签时去重。
	retryMu      sync.Mutex
	retryPending map[string]bool

	// schedMu 保护排程参数（时点/开关）；Reconfigure 可在运行期热改（面板保存配置时调用）。
	// rearmSchedule/rearmBalance/rearmSweep 是「排程已变，立即重算」通知：Run 与两个
	// 分钟级循环各自消费，分别用独立 channel（同 channel 被多个 select 消费会丢信号）。
	schedMu       sync.Mutex
	rearmSchedule chan struct{}
	rearmBalance  chan struct{}
	rearmSweep    chan struct{}

	// balanceInterval 余额刷新间隔（纳秒，0=暂停）。atomic 读写：执行循环每轮读当前值，
	// SetBalanceInterval 可任意时刻热改（面板保存配置）。sweepInterval 同款，用于补领清扫。
	balanceInterval atomic.Int64
	sweepInterval   atomic.Int64
	// quotaScanInterval 主动配额扫描周期（纳秒，0=关闭）。与 balanceInterval 同款：
	// 执行循环每轮读当前值，SetQuotaScanInterval 可热改。
	quotaScanInterval atomic.Int64

	// balanceJitter/sweepJitter 周期抖动比例（千分比 0-500 = 0-50%，atomic 读写）。
	// >0 时余额刷新/补领清扫的下一轮间隔在 ±frac×interval 内随机偏移（见 humanize.go），
	// 不再精确固定间隔打卡。余额刷新另把账号遍历摊开（spreadStaggerDelay）。
	balanceJitter atomic.Int64
	sweepJitter   atomic.Int64

	// makeupPerRound 每轮连登管家最多用几张补签卡（0 = 不限，补到卡用光）。
	// atomic 读写，Reconfigure 可热改（schedule.makeup_cards_per_round）。
	makeupPerRound atomic.Int64

	// benefitGuardMu/benefitGuard 福利领取「本期已试过」记账（key = "gift|" + uid + "|" + end_time）。
	//
	// 为什么需要：上游福利类 status 端点的 claimed 字段**恒为 false**（2026-10-20 实测，
	// 已领过的号照样回 claimed:false），于是 Pending() 恒真 → 每次签到都重复 claim 一遍
	// 全池账号，白打请求却永远拿不到新发放。
	// 只记进程内：重启后每期再试一次，代价可接受（次数极少），也不会漏掉上游新开的期次
	// （end_time 变了就是新 key）。
	benefitGuardMu sync.Mutex
	benefitGuard   map[string]bool

	// creditReminderMu/creditReminder 积分到期提醒的去重记账（key = uid|YYYY-MM-DD）。
	// 有 CreditReminderFile 时以磁盘为准（见本文件 credit expiry 段的 load/save），这个
	// map 只在未配置路径时当进程内兜底。
	creditReminderMu sync.Mutex
	creditReminder   map[string]creditReminderMark

	// notifyMu 保护 notify：装配期之后才注入，读取时可能并发。
	notifyMu sync.Mutex
	notify   func(string)

	// authHealMu/authHealAt 401→refresh 求证的退避记账（uid → 上次求证成功时刻）。
	// 降级 token（billing 恒 401、chat 仍可用）会让每轮探测都 401，不设退避就是每
	// 5 分钟轮换一次 RT——换不来可用凭据，只放大上游风控与并发竞态。
	authHealMu sync.Mutex
	authHealAt map[string]time.Time
	// authHealLogAt 上次打印「跳过 refresh」的时刻：退避期内每 5 分钟一轮探测，
	// 不加限流会把日志刷成 7 行/5 分钟；同一窗口只留一条即可证明退避在工作。
	authHealLogAt map[string]time.Time

	// lastBalanceRefresh 最近一次后台余额刷新的完成时刻（Unix 纳秒，0=尚未跑过）。
	// 供面板「到期提醒」标注数据年龄：卡片展示的是这份快照，必须让年龄可读，
	// 否则界面 5 秒轮询会让人误以为数据也是 5 秒级新鲜。
	lastBalanceRefresh atomic.Int64
	// balanceDueMu/balanceDueAt 后台余额刷新的「分档到期」记账（uid → 本轮被排上的时刻）。
	// 活跃号每轮都到期，空闲号每 balanceIdleRefreshEvery 轮才到期一次。
	balanceDueMu sync.Mutex
	balanceDueAt map[string]time.Time
	// balanceLimitMu/balanceLimit 各 realm 的余额查询 429 连击与退避。上游已经在
	// 限流时继续按分钟级刷，只会延长封锁，故整域停刷一段时间（见 nextBalanceLimit）。
	balanceLimitMu sync.Mutex
	balanceLimit   map[string]*balanceRealmLimit
	// webLeg 网页通道每日活跃的当日去重表（仅国际版，见 webactivity.go）。
	// 放 Scheduler 上而不是包级变量：多实例/测试各自独立，互不污染。
	webLeg webLegDay
}

// New 构建。
func New(cfg Config) *Scheduler {
	if len(cfg.CheckinHours) == 0 {
		cfg.CheckinHours = []int{9, 21}
	}
	if len(cfg.TravelHours) == 0 {
		cfg.TravelHours = []int{9, 21}
	}
	if len(cfg.ActivityHours) == 0 {
		cfg.ActivityHours = []int{10}
	}
	if len(cfg.KeepaliveHours) == 0 {
		cfg.KeepaliveHours = []int{22}
	}
	if len(cfg.GrowthHours) == 0 {
		cfg.GrowthHours = []int{11}
	}
	if cfg.KeepaliveRefreshWindow == 0 {
		cfg.KeepaliveRefreshWindow = 7 * 24 * time.Hour
	}
	return &Scheduler{
		cfg:            cfg,
		adoptTried:     make(map[string]string),
		rearmSchedule:  make(chan struct{}, 1),
		rearmBalance:   make(chan struct{}, 1),
		rearmSweep:     make(chan struct{}, 1),
		creditReminder: map[string]creditReminderMark{},
		notify:         cfg.Notifier,
	}
}

// ScheduleParams 排程热更新参数（面板保存配置后 Reconfigure 一次性传全量）。
// ponytail: 位置参数已到 11 个（再加 growth 就是 13 个相邻 bool，传错不自知），
// 改结构体按字段名传，语义自解释。
type ScheduleParams struct {
	CheckinHours   []int
	TravelHours    []int
	ActivityHours  []int
	KeepaliveHours []int
	GrowthHours    []int

	CheckinDisabled     bool
	TravelDisabled      bool
	ActivityDisabled    bool
	WebActivityDisabled bool
	KeepaliveDisabled   bool
	GrowthDisabled      bool
	// IncludeDisabledInTasks 保号类四任务是否覆盖禁用账号（见 Config 同名字段）。
	IncludeDisabledInTasks bool

	JitterMinutes int
	// AccountSpreadMinutes / AccountSpreadMinGapSeconds 见 Config 同名字段。
	AccountSpreadMinutes       int
	AccountSpreadMinGapSeconds int
}

// ExpiringSoonWindow 返回当前快过期路由窗口（读取时与热配置写在 schedMu 下同步）。
func (s *Scheduler) ExpiringSoonWindow() time.Duration {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	return s.cfg.ExpiringSoonWindow
}

// SetExpiringSoonWindow 热更新快过期路由窗口。窗口变化时清空池内旧快照，避免在下一轮
// 余额刷新覆盖前，继续用旧窗口得出的最早到期顺序选号。
func (s *Scheduler) SetExpiringSoonWindow(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.schedMu.Lock()
	changed := s.cfg.ExpiringSoonWindow != d
	s.cfg.ExpiringSoonWindow = d
	poolRef := s.cfg.Pool
	s.schedMu.Unlock()
	if changed && poolRef != nil {
		poolRef.ClearExpiringSnapshots()
	}
}

// keepaliveRefreshWindow 返回周期保活的临期窗口（配置快照）。
func (s *Scheduler) keepaliveRefreshWindow() time.Duration {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	return s.cfg.KeepaliveRefreshWindow
}

// SetKeepaliveRefreshWindow 热更新周期保活的临期窗口（schedule.keepalive_refresh_window，
// 面板保存配置后调用）。<=0 视为不过滤（等价全量刷新）。
func (s *Scheduler) SetKeepaliveRefreshWindow(d time.Duration) {
	s.schedMu.Lock()
	s.cfg.KeepaliveRefreshWindow = d
	s.schedMu.Unlock()
}

// SetNotifier 后置注入排程侧通知出口（main 里 alerting Monitor 比 Scheduler 晚创建）。
// nil（或未注入）= 只写进程日志。
func (s *Scheduler) SetNotifier(fn func(string)) {
	s.notifyMu.Lock()
	s.notify = fn
	s.notifyMu.Unlock()
}

// notifier 当前通知出口；未注入返回 nil。
func (s *Scheduler) notifier() func(string) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	return s.notify
}

// Reconfigure 热更新排程参数（面板保存配置后调用）：改时点/开关并通知运行中的循环重算。
// 空 hours 视为「未配置」保留原值（与 config.normalize 的回落语义一致）。
func (s *Scheduler) Reconfigure(p ScheduleParams) {
	hours := [][]int{p.CheckinHours, p.TravelHours, p.ActivityHours, p.KeepaliveHours, p.GrowthHours}
	s.schedMu.Lock()
	dst := []*[]int{&s.cfg.CheckinHours, &s.cfg.TravelHours, &s.cfg.ActivityHours,
		&s.cfg.KeepaliveHours, &s.cfg.GrowthHours}
	for i, h := range hours {
		if len(h) > 0 {
			*dst[i] = h
		}
	}
	s.cfg.CheckinDisabled = p.CheckinDisabled
	s.cfg.TravelDisabled = p.TravelDisabled
	s.cfg.ActivityDisabled = p.ActivityDisabled
	s.cfg.WebActivityDisabled = p.WebActivityDisabled
	s.cfg.KeepaliveDisabled = p.KeepaliveDisabled
	s.cfg.GrowthDisabled = p.GrowthDisabled
	s.cfg.IncludeDisabledInTasks = p.IncludeDisabledInTasks
	s.cfg.JitterMinutes = p.JitterMinutes
	s.cfg.AccountSpreadMinutes = p.AccountSpreadMinutes
	s.cfg.AccountSpreadMinGapSeconds = p.AccountSpreadMinGapSeconds
	s.schedMu.Unlock()
	poke(s.rearmSchedule)
	poke(s.rearmBalance)
}

// includeDisabledInTasks 保号类任务是否覆盖禁用账号（排程参数快照，循环开头取一次，
// 与 Reconfigure 的并发写隔离——同本文件其它开关的读法）。
func (s *Scheduler) includeDisabledInTasks() bool {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	return s.cfg.IncludeDisabledInTasks
}

// GrowthEnabled 返回当前成长任务自动执行开关（与面板热配置同步）。
func (s *Scheduler) GrowthEnabled() bool {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	return !s.cfg.GrowthDisabled
}

// SetGrowthRunner 注入成长任务队列执行器（装配期调用一次；见 Config.GrowthRunner）。
func (s *Scheduler) SetGrowthRunner(fn func() (int, string)) {
	s.schedMu.Lock()
	s.cfg.GrowthRunner = fn
	s.schedMu.Unlock()
}

// SetSweepRunner 注入补领清扫执行器（装配期调用一次）。
func (s *Scheduler) SetSweepRunner(fn func() (int, string)) {
	s.schedMu.Lock()
	s.cfg.SweepRunner = fn
	s.schedMu.Unlock()
}

// poke 非阻塞发一次唤醒信号（已有待处理信号则忽略，语义等价）。
func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// nextFire 零抖动，供旧测试。正式排程走 nextFireKind。
func nextFire(now time.Time, hours []int) time.Time {
	return nextFireKind(now, hours, taskCheckin, 0)
}

func (k taskKind) String() string {
	switch k {
	case taskCheckin:
		return "checkin"
	case taskTravel:
		return "travel"
	case taskActivity:
		return "activity"
	case taskKeepalive:
		return "keepalive"
	case taskGrowth:
		return "growth"
	default:
		return "task"
	}
}

// jitterOffset 同一任务、同一天、同一小时永远同一偏移。
// ponytail: FNV, not math/rand. nextWake recomputes every loop; a fresh random would refire the hour.
func jitterOffset(kind taskKind, nominal time.Time, jitterMinutes int) time.Duration {
	if jitterMinutes <= 0 {
		return 0
	}
	secs := int64(jitterMinutes) * 60
	h := fnv.New32a()
	_, _ = fmt.Fprintf(h, "%s|%s", kind, nominal.Format("2006-01-02T15"))
	return time.Duration(int64(h.Sum32())%secs) * time.Second
}

func nextFireKind(now time.Time, hours []int, kind taskKind, jitterMinutes int) time.Time {
	var earliest time.Time
	for _, hour := range hours {
		// 时点按上游自然日的钟点解释（CST），不按宿主时区：UTC 容器里配 [10] 若用
		// now.Location() 会跑在 CST 18:00（见 internal/cst 的包注释）。
		local := now.In(cst.Loc)
		for d := 0; d < 2; d++ {
			nominal := time.Date(local.Year(), local.Month(), local.Day(), hour, 0, 0, 0, cst.Loc).AddDate(0, 0, d)
			t := nominal.Add(jitterOffset(kind, nominal, jitterMinutes))
			if !t.After(now) {
				continue
			}
			if earliest.IsZero() || t.Before(earliest) {
				earliest = t
			}
			break
		}
	}
	return earliest
}

// taskKind 调度任务类型。
type taskKind int

const (
	taskCheckin taskKind = iota
	taskTravel
	taskActivity
	taskKeepalive
	taskGrowth
)

// plannedSlot 一类任务的下一个触发时点（零时点 = 未配小时数 = 不跑）。
type plannedSlot struct {
	kind taskKind
	at   time.Time
}

// enabledSlots 枚举启用任务族的下一个触发时点，是「有哪些任务族」的唯一口径。
// nextWake（排程）与 missedToday（启动补跑）共用：两处各写一份枚举，正是
// 「同一件事两套纪律」的温床——新增第七类任务时漏改一处，补跑会静默少一类，
// 而这类缺口在日志里看不见（sheng-du0521 的「三十号误杀」复盘同源）。
func (s *Scheduler) enabledSlots(now time.Time) []plannedSlot {
	type spec struct {
		off   bool
		hours []int
		kind  taskKind
	}
	s.schedMu.Lock()
	specs := []spec{
		{s.cfg.CheckinDisabled, s.cfg.CheckinHours, taskCheckin},
		{s.cfg.TravelDisabled, s.cfg.TravelHours, taskTravel},
		{s.cfg.ActivityDisabled, s.cfg.ActivityHours, taskActivity},
		{s.cfg.KeepaliveDisabled, s.cfg.KeepaliveHours, taskKeepalive},
		{s.cfg.GrowthDisabled, s.cfg.GrowthHours, taskGrowth},
	}
	jitter := s.cfg.JitterMinutes
	s.schedMu.Unlock()

	out := make([]plannedSlot, 0, len(specs))
	for _, sp := range specs {
		if sp.off {
			continue
		}
		out = append(out, plannedSlot{kind: sp.kind, at: nextFireKind(now, sp.hours, sp.kind, jitter)})
	}
	return out
}

// missedToday 返回「今天的时点已全部过去」的启用任务族（下一次触发已落到别的日子）。
// 进程停机跨过时点后重启时用它补跑——迟到唤醒补跑只管「进程活着、timer 被睡眠冻结」，
// 管不到进程本身没在跑。各任务按天幂等，补一轮无副作用。
//
// shortcut: 判据只看「下一次触发是否落在今天」，若跨零点重启，昨夜那一轮不会被补
// ——真有这种重启再升级判据。
func (s *Scheduler) missedToday(now time.Time) []taskKind {
	var out []taskKind
	for _, sl := range s.enabledSlots(now) {
		if sl.at.IsZero() {
			continue // 未配小时数：本来就不跑
		}
		if sl.at.Year() != now.Year() || sl.at.YearDay() != now.YearDay() {
			if s.ranToday(sl.kind, now) {
				continue // 今天已补跑过一轮：重启不该再把同样的请求打一遍
			}
			out = append(out, sl.kind)
		}
	}
	return out
}

// nextWake 返回 now 之后最近的唤醒时刻，以及该时刻需要执行的全部任务。
// 多类任务若配到同一小时（如签到与旅行都含 9），该时刻多类任务需一并执行。
// 已显式禁用的任务不进候选（nextFire 对其零值返回零时间，nextWake 再跳过零时点）。
// 排程参数在 schedMu 下快照，与 Reconfigure 的并发写隔离。
func (s *Scheduler) nextWake(now time.Time) (time.Time, []taskKind) {
	slots := s.enabledSlots(now)
	var earliest time.Time
	for _, sl := range slots {
		if sl.at.IsZero() {
			continue
		}
		if earliest.IsZero() || sl.at.Before(earliest) {
			earliest = sl.at
		}
	}
	if earliest.IsZero() {
		return time.Time{}, nil
	}
	var kinds []taskKind
	for _, sl := range slots {
		if !sl.at.IsZero() && sl.at.Equal(earliest) {
			kinds = append(kinds, sl.kind)
		}
	}
	return earliest, kinds
}

// wakeupGraceDelay 迟到唤醒补跑的派发前网络宽限：Windows Modern Standby exit 后
// 网络栈/DNS 1-2s 才恢复（issue #152 实测 dial tcp lookup no such host 与
// Kernel-Power 507 standby exit ≤1s 重合），宽限 5s 覆盖 90%+ 唤醒场景。
// 只对迟到补跑生效（准点触发零延迟），零配置。测试可缩短（与
// travelAccountDelay「测试可置 0」同口径）。
var wakeupGraceDelay = 5 * time.Second

// wakeupLateThreshold 迟到判定阈值：now 晚于槽位计划时刻超过 1s 才算迟到补跑。
// 毫秒级抖动（timer 正常触发的偏移量级）不算，避免准点触发被误宽限。
const wakeupLateThreshold = 1 * time.Second

// awaitWakeupGrace 迟到唤醒补跑派发前的网络宽限：槽位时刻已过点超过阈值
// （机器刚从睡眠唤醒）时先等满 wakeupGraceDelay 让网络栈/DNS 就绪再派发。
// 准点/阈值内抖动零延迟直接放行。ctx 取消立即返回 false（优雅停机不等宽限
// 睡满，本批放弃，下轮 nextWake 照旧从"现在"起算）。返回是否继续派发。
func awaitWakeupGrace(ctx context.Context, planned time.Time) bool {
	if late := time.Since(planned); late <= wakeupLateThreshold {
		return ctx.Err() == nil // 准点触发：零延迟放行
	}
	log.Printf("wakeup grace %s: late catch-up for slot %s", wakeupGraceDelay, planned.Format("15:04"))
	return sleepCtx(ctx, wakeupGraceDelay)
}

// wallclockCheckStep 墙钟校验段长：等待槽位时单次 timer 的最大时长，每段醒来用
// 墙钟重判是否到点。值是「时点精度」与「空闲唤醒频率」的折中——60s 段内时点
// 偏差上限 60s，对签到/保活类任务足够。
const wallclockCheckStep = time.Minute

// slotWake waitSlot 的三态结果。
type slotWake int

const (
	slotFired  slotWake = iota // 墙钟已到达计划时点：补跑本批
	slotRearm                  // 排程已变（Reconfigure）：上层重算下一次唤醒
	slotCancel                 // ctx 取消：上层优雅退出
)

// waitSlot 分段等待到 next 的**墙钟**时刻（next 由 nextFire 用 time.Date 构造、
// 不携带单调读数，time.Until 对它是纯墙钟差）。
//
// 为什么不一把 time.NewTimer(time.Until(next)) 睡到底：timer 的等待基于单调时钟，
// macOS / Windows Modern Standby 睡眠会冻结它——睡眠时长不足整个等待时，fire
// 被顺延「睡眠时长」（墙钟已过点、timer 还要继续等），时点被错过且不会立即补跑；
// 睡眠时长超过整个等待时倒是无害的（唤醒瞬间 timer 到期，awaitWakeupGrace 补跑）。
// 分段睡、每段醒来用墙钟重判，把冻结的影响限制在一段之内：睡眠结束后的第一段
// 末尾必然发现「墙钟已越过时点」并立即补跑，偏差上限 = step + 睡眠落段余量。
//
// ctx 取消 / rearmSchedule（在线改配置重排）在每段的 select 里随时返回，段长
// 不影响两者响应性。返回三态见 slotWake。
func (s *Scheduler) waitSlot(ctx context.Context, next time.Time, step time.Duration) slotWake {
	for {
		wallRemain := time.Until(next)
		if wallRemain <= 0 {
			return slotFired
		}
		d := wallRemain
		if d > step {
			d = step
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return slotCancel
		case <-s.rearmSchedule:
			timer.Stop()
			return slotRearm
		case <-timer.C:
			// 段末回到循环顶用墙钟重判：正常推进时若干段后到点；单调时钟被
			// 睡眠冻结时，墙钟大幅前进，至多一段之后即到点补跑。
		}
	}
}

// Run 主循环，阻塞直到 ctx 取消。
// Reconfigure 触发 rearmSchedule 时提前唤醒重算（新时点/开关立即生效）。
func (s *Scheduler) Run(ctx context.Context) {
	// 启动补跑：进程停机（部署 / 重启 / 崩溃）跨过今天的时点，迟到唤醒补跑救不了
	// ——它只管进程活着时 timer 被睡眠冻结。这里补一轮：各任务按天幂等，
	// 重复一轮不会打出无意义请求。
	if missed := s.missedToday(cst.Now()); len(missed) > 0 {
		log.Printf("启动补跑：%v（今天的时点已过）", missed)
		if !sleepCtx(ctx, wakeupGraceDelay) {
			return // 开机瞬间网络/DNS 可能未就绪（同 issue #152 的宽限口径）
		}
		s.runBatch(ctx, missed)
		s.markRan(missed, cst.Now())
	}
	for {
		next, kinds := s.nextWake(cst.Now())
		if next.IsZero() {
			// 四类任务全部禁用：不空转，等重排通知（在线改配置重新启用）或退出信号。
			select {
			case <-ctx.Done():
				return
			case <-s.rearmSchedule:
				continue
			}
		}
		switch s.waitSlot(ctx, next, wallclockCheckStep) {
		case slotCancel:
			return
		case slotRearm:
			continue // 排程已变：重算下一次唤醒
		case slotFired:
			// 到点任务在排程时确定（不依赖唤醒时刻的小时数），迟到唤醒也不会漏跑。
			// 迟到唤醒（睡眠跨过槽位时刻，timer 在唤醒瞬间才到期）先等网络宽限：
			// 唤醒瞬间 DNS 未就绪，零宽限派发等于把唯一一次补跑机会打在注定失败
			// 的窗口里（issue #152）；准点触发零延迟不受影响。
			if !awaitWakeupGrace(ctx, next) {
				return // ctx 取消：放弃本批，优雅退出
			}
			// 唤醒时全部并行派发：每类一个 goroutine，慢任务族（如活跃上报
			// 多号 × 间隔 ≈ 数分钟睡眠）不再阻塞同槽其他任务族；返回前等全部
			// 任务收尾（下一轮 nextWake 照旧从"现在"起算，多轮重叠的风险与
			// 串行版相同——nextWake 只挑现在之后的时点）。
			s.runBatch(ctx, kinds)
		}
	}
}

// spreadRunning 窗口 > 0 时各任务族的「上一批还没收尾」标记。
//
// 摊开会把一批从几十秒拉长到数十分钟，跨过下一个时点；没有它，下一时点会再派一批
// 同类任务，两批在同一模型/同一账号上并发叠加——摊开换来的相关性收益当场还回去。
var spreadRunning [6]atomic.Bool

// runBatch 并行派发一批任务（同一唤醒时刻的多类任务），等全部完成返回。
// ctx 取消时由各任务内部的可取消等待快速收尾。
//
// 账号摊开启用时不等待：一批可能持续到下一个时点，等它等于让后面所有时点排队漏跑
// （Run() 只挑现在之后的时点，过了就是漏掉，不是延迟）。收尾靠 spreadRunning。
func (s *Scheduler) runBatch(ctx context.Context, kinds []taskKind) {
	spread := s.spreadEnabled()
	var wg sync.WaitGroup
	for _, k := range kinds {
		if spread && !spreadRunning[k].CompareAndSwap(false, true) {
			log.Printf("spread: %s 上一批尚未收尾，跳过本时点", k)
			continue
		}
		wg.Add(1)
		go func(k taskKind) {
			defer wg.Done()
			if spread {
				defer spreadRunning[k].Store(false)
			}
			switch k {
			case taskCheckin:
				s.runCheckin(ctx, spread)
			case taskTravel:
				s.runTravel(ctx, spread)
			case taskActivity:
				s.runActivity(ctx, spread)
			case taskKeepalive:
				s.runKeepalive(ctx, spread, true, false)
			case taskGrowth:
				s.RunGrowthNow()
			}
		}(k)
	}
	if !spread {
		wg.Wait()
	}
}

// spreadEnabled 账号摊开是否启用（窗口 > 0）。
func (s *Scheduler) spreadEnabled() bool {
	w, _ := s.spreadParams()
	return w > 0
}

// sleepCtx 可取消的等待：ctx 取消立即返回 false（优雅停机不必等限速睡醒），
// 等满返回 true。d<=0 立即放行。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// RunCheckinNow 立即对所有账号执行签到 + 余额刷新 + 解冻。
// 冷却中的账号也参与（签到就是为了解冻它们）；禁用账号默认跳过——
// 若 schedule.include_disabled_in_tasks 打开则一并执行（禁用只关选号，不停保号）。
// 旅行已从签到剥离为独立排程（travel_hours），不再搭签到便车。
// 末尾追加连登管家（streak.go）：可兑换档位自动兑换 + 抽奖次数自动抽完——
// 连登兑换按天数解锁，挂在每日签到后即「到天数那天自动完成兑换→抽奖闭环」。
func (s *Scheduler) RunCheckinNow() {
	s.runCheckin(context.Background(), false)
}

// runCheckin 签到遍历。spread=true（排程路径）时按账号级偏移错开，见 spread.go。
func (s *Scheduler) runCheckin(ctx context.Context, spread bool) {
	plan := s.spreadPlan(taskCheckin, spread, cst.Now())
	expiringSoon := s.ExpiringSoonWindow()
	includeDisabled := s.includeDisabledInTasks()
	// retryUIDs 本轮「瞬时失败」的账号：本批跑完后按 checkinRetryDelays 后台补签。
	// 上游对签到偶发返回 500 + code 10001「签到失败，请稍后重试」，而 DailyCheckin 的
	// 内联重试只有 2s/4s——覆盖不了分钟级沉降，之前只能等 21:00 那一轮（12 小时后）。
	var retryUIDs []string
	for _, st := range plan.order(s.cfg.Pool.List()) {
		if st.Disabled && !includeDisabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		// 无 refresh token 的账号默认跳过（保号以刷新为前提）；静态 API Key 例外——
		// 它没有 refresh token 也不需要刷新，但下方余额刷新（企业口径）是 credit_floor
		// 与面板额度的唯一数据源，必须照跑。带 access token 的 JWT 账号保持现状跳过。
		if a == nil || (a.RefreshTokenValue() == "" && !a.IsAPIKey()) {
			continue
		}
		// 国际版签到：**不是**「无签到体系」——checkin-activity-status 与 daily-checkin
		// 两个端点在国际域都存在（2026-10-29 复验：前者 200，后者在活动未开启时
		// 400 code=10001），国际客户端的 main/account.js 里也有 checkinStatus /
		// claimDailyCheckin 两个方法。与 CN 的差别只在**判据**：国际版活动长期处于
		// 未配置状态（active=false、start/end 全空），盲发写请求只会每天撞一次 10001，
		// 白白多一次风控面。故国际版走「先查 status，仅 active 且当日未签才 claim」。
		// 经 auth.Realm() 统一判定：逃生门（global.enabled=false）下 global 账号被降级
		// 为 cn、按 CN 处理——这是逃生门的刻意语义（纯 CN 部署锁死一切 global）。
		if a.IsGlobal() {
			s.checkinGlobal(a)
			continue
		}
		if !plan.wait(ctx, st.UID) {
			return // ctx 取消：剩余账号下轮再签
		}
		// 企业版无签到体系：上游对 POST /v2/billing/meter/daily-checkin 直接
		// 400 code 10001「企业账号不支持该操作」。跳过签到，但**不 continue**——
		// 下方余额查询照常跑（企业额度走 get-enterprise-user-usage 口径，且是
		// credit_floor 判定与面板额度展示的唯一数据源）。
		if a.SupportsPersonalEndpoints() {
			done, cerr := s.checkinOne(a, st.UID)
			if !done && checkinRetryable(cerr) {
				// 只有「过一会儿再试可能好」的失败才值得排补签（含准点齐发撞出来的
				// 429 软限流，见 checkinRetryable）。业务拒绝（企业号、参数错）重试
				// 必然同样失败，排进去只会每天多打几轮无效请求。
				retryUIDs = append(retryUIDs, st.UID)
			}
		}
		// 分桶查余额：配置窗口内的积分单独标记，同时记录最早未来到期批次与
		// 按自然日聚合的全部批次（首页快照与明细共用同一口径）。
		remain, total, expiring, earliestAt, earliestRemaining, buckets, err := s.cfg.Upstream.UserResourceSnapshot(a, expiringSoon)
		if err != nil {
			log.Printf("WARN: user-resource %s: %v", logfmt.Label(st.UID, st.Nickname), err)
			continue
		}
		s.cfg.Pool.ReenableIfCredits(st.UID, remain, total)
		s.cfg.Pool.SetCreditsSnapshot(st.UID, pool.CreditsSnapshot{
			Remain:            remain,
			Total:             total,
			Expiring:          expiring,
			EarliestAt:        earliestAt,
			EarliestRemaining: earliestRemaining,
			ExpiryBuckets:     poolExpiryBuckets(buckets),
		})
	}
	s.RunStreakBonusNow()
	// 补签放在本批收尾之后：不阻塞主排程（后台 goroutine），且只在真有瞬时失败时启动。
	s.startCheckinRetry(ctx, retryUIDs)
}

// RunActivityNow 立即对池内所有可用账号执行一次对话活跃上报。
// 禁用账号跳过；无 AccessToken 的跳过；账号间限速 activityAccountDelay。
// 一条上报同时点亮 growth 连登 + 解锁 first_buddy 任务。
// 上报成功后续跑 streak 自检（checkActivityStreak）：回读连登天数，发现
// 「上报 200 但 streak 没涨」的静默丢弃（只读 oracle，不做重试）。
// RunActivityNow 是无 ctx 的外部入口（面板/测试一次性触发）；排程主循环走
// runActivity（ctx 取消时立即放弃剩余账号，不等限速睡满）。
func (s *Scheduler) RunActivityNow() {
	s.runActivity(context.Background(), false)
}

// runActivity 活跃上报遍历，随 ctx 取消立即退出。
func (s *Scheduler) runActivity(ctx context.Context, spread bool) {
	plan := s.spreadPlan(taskActivity, spread, cst.Now())
	first := true
	includeDisabled := s.includeDisabledInTasks()
	for _, st := range plan.order(s.cfg.Pool.List()) {
		if st.Disabled && !includeDisabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.AccessTokenValue() == "" {
			continue
		}
		// 企业版跳过活跃上报：/v2/report 本身返回 200（不报错），但它唯一的作用是
		// 点亮 growth 连登天数 / 解锁 first_buddy 领养——两者对企业号都是 403
		// （「growth system is only available for personal users」），即零收益。
		// 该类「静默无效」最易被忽略（日志无异常），故显式跳过，不给上游多发一次请求。
		if !a.SupportsPersonalGrowth() {
			continue
		}
		if !plan.wait(ctx, st.UID) {
			return // ctx 取消：剩余账号下轮再报
		}
		// 注意：活跃上报**不**跳过 global 账号（上游 a190252 同口径）。国际版
		// /v2/report 在 workbuddy.ai 上实测 code=0 可用（PR #45），billingBase(a)
		// 按 realm 切 base、BillingHeaders 按 realm 切 Origin/Referer/UA——此前
		// 照抄的「D4 门控：global 无任务中心/活跃体系」会让国际版从不发上报，
		// 连登永远点不亮、每日积分拿不到。签到/旅行各自的 global 门控不在此列
		// （它们确实没有国际版端点），别顺手删。
		if !first {
			if !sleepCtx(ctx, activityAccountDelay) {
				return // 优雅停机：不等限速睡满，剩余账号下轮再报
			}
		}
		first = false
		// 会话 ID 用官方形态（v4 UUID）。旧值是 `wb2api-<毫秒>`——项目缩写直接进上报体
		// （issue #51）；ReportChatActivity 把它写进 conversationId / parentConversationId。
		cid := session.NewConversationID()
		if err := s.cfg.Upstream.ReportChatActivity(a, cid, ""); err != nil {
			log.Printf("WARN: activity %s: %v", logfmt.Label(a.UID, a.Nickname), err)
		} else {
			s.checkActivityStreak(a) // 上报成功 → 回读 streak 自检
		}
		// 国际版另有网页通道腿（issue #111）：默认关（WebActivityDisabled）。上游实测
		// 每日 30 积分的判据是活跃上报本身，网页会话不是必要条件（对照号从没跑过会话
		// 照样 +30），而这条腿每天要为每个国际号建一条真实会话、占一条活跃名额
		// （上限 10，漏收尾就永久少一条）。需要时用 schedule.web_activity_enabled=true
		// 打开；国内号在 runWebActivityLeg 内部按 IsGlobal 直接返回，零上游调用。
		if !s.cfg.WebActivityDisabled {
			s.runWebActivityLeg(ctx, a)
		}
	}
}

// checkActivityStreak 上报成功后回读连登天数（只读 oracle，发现静默失败）。
// 背景：REPORT-active-map.md §2 实测「上报 200 但静默丢弃」（缺 userId 时 progress 不动），
// 上报 200 ≠ streak 计分——需要回读验证闭环。
// 异常检测口径：days==0 → warn（report OK but streak.days=0 (silent drop?)）；
// GET 失败 → warn 但不影响主流程（上报本身已成功，按天幂等，不做重试）。
// 日志每号一行、一眼可 grep：`activity %s: streak days=%d`（成功也打，方便对账）。
// 返回 true 表示「上报 OK 但 streak 可疑」（days==0 或回读失败），供测试断言。
func (s *Scheduler) checkActivityStreak(a *auth.Auth) bool {
	days, err := s.cfg.Upstream.GrowthStreak(a)
	if err != nil {
		log.Printf("WARN: activity %s: streak check failed (report OK): %v", logfmt.Label(a.UID, a.Nickname), err)
		return true
	}
	if days == 0 {
		log.Printf("WARN: activity %s: report OK but streak.days=0 (silent drop?)", logfmt.Label(a.UID, a.Nickname))
		return true
	}
	log.Printf("activity %s: streak days=%d", logfmt.Label(a.UID, a.Nickname), days)
	return false
}

// RunKeepaliveNow 立即对所有账号刷新 token；session 死亡的自动禁用。
// 禁用账号默认跳过；若 schedule.include_disabled_in_tasks 打开，禁用号也会续期 token
// （这是轮换用法下把闲置号保持可用的关键），但**不再对已禁用的号重复计数 12153**——
// 它已经是终态，再计一次只会打出一行「— 禁用」的误导日志。
// 12153 禁用走 Pool.NoteSessionDead 的**连续计数**语义：一次刷新失败不再立即杀号，
// 连续 sessionDeadThreshold 次（3 次）才禁用（P0-1：13 个 disabled 号全是历史误判）。
// 刷新成功 → ClearSessionDead 清计数（错误判定的账号有复活路径）。
// 手动入口始终全量且**覆盖禁用号**（force=true）：禁用是自动判定，运维点「立即保活」
// 就是在问「这些号到底还救不救得回来」，此时跳过禁用号等于不回答（issue #296）。
// 排程到点走 selective=true（只刷新临期窗口内的账号），禁用号仍按
// schedule.include_disabled_in_tasks 决定是否覆盖。
func (s *Scheduler) RunKeepaliveNow() {
	s.runKeepalive(context.Background(), false, false, true)
}

// runKeepalive 保活遍历。spread=true（排程路径）时按账号级偏移错开，见 spread.go。
// selective=true（排程路径）时按临期窗口过滤：token 距过期还早的账号本轮跳过，
// 不轮换其 refresh token。窗口 <=0 视为不过滤（退化为全量）。
// force=true（手动入口）时无视 disabled 过滤。
func (s *Scheduler) runKeepalive(ctx context.Context, spread, selective, force bool) {
	var window time.Duration
	if selective {
		window = s.keepaliveRefreshWindow()
		if window <= 0 {
			selective = false
		}
	}
	plan := s.spreadPlan(taskKeepalive, spread, cst.Now())
	includeDisabled := s.includeDisabledInTasks() || force
	for _, st := range plan.order(s.cfg.Pool.List()) {
		if st.Disabled && !includeDisabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			continue
		}
		// NeedsRefresh 对已过期/无 expiry 返回 true，天然兜底。
		if selective && !a.NeedsRefresh(window) {
			continue
		}
		if !plan.wait(ctx, st.UID) {
			return // ctx 取消：剩余账号下轮再续
		}
		if err := s.cfg.Upstream.RefreshToken(a); err != nil {
			var ue *upstream.Error
			// refresh token 失效 ≠ 账号不可用：AT 还没过期时 chat 仍正常（issue #83）。
			// 这种号既不计 session dead（连续 3 次保活就会禁用掉健康号），也不打 WARN——
			// 面板的错误汇总按 WARN 聚合，打 WARN 会让「保活失败」一直挂在页面上。
			// SessionDeadFails>0 例外：那说明 chat 侧已经真打过 401 且 refresh 求证死亡，
			// 此时 JWT 的 exp 是假的（#296 实测被提前 15 天拉黑），再说「仍有效」是撒谎。
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead && upstream.SessionDeadButUsable(a) && st.SessionDeadFails == 0 {
				kind := upstream.RefreshDeadKind(ue)
				s.cfg.Pool.MarkRenewDead(st.UID, kind)
				log.Printf("INFO: keepalive %s: refresh token 已失效（%s）但 access token 仍有效，本轮跳过（对话仍可用）",
					logfmt.Label(st.UID, st.Nickname), kind)
				continue
			}
			log.Printf("WARN: keepalive %s: %v", logfmt.Label(st.UID, st.Nickname), err)
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead && !st.Disabled {
				if s.cfg.Pool.NoteSessionDead(st.UID) {
					log.Printf("WARN: keepalive %s: 连续 %d 次 12153 session dead — 禁用", logfmt.Label(st.UID, st.Nickname), pool.SessionDeadThreshold())
				}
			}
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID) // 刷新成功清误判计数，失败不该累计
		if err := a.SaveAtomicRetry(); err != nil {
			log.Printf("WARN: keepalive %s save: %v", logfmt.Label(st.UID, st.Nickname), err)
		}
	}
}

// poolExpiryBuckets 把 upstream 的按日到期批次转换为 pool 结构。两个包字段同构，
// 手工转换是为了不让底层 pool 反向依赖 upstream。
func poolExpiryBuckets(in []upstream.ExpiryBucket) []pool.ExpiryBucket {
	if len(in) == 0 {
		return nil
	}
	out := make([]pool.ExpiryBucket, len(in))
	for i, b := range in {
		out[i] = pool.ExpiryBucket{Date: b.Date, ExpireAt: b.ExpireAt, Remain: b.Remain, Estimated: b.Estimated}
	}
	return out
}

// 余额刷新的活跃/空闲分档与渠道级 429 退避（对齐上游 modelmux
// packages/core/gateway/src/pool/pool-usage.ts 的 refreshIntervalOf / nextRateLimitState）。
//
// 为什么需要：此前每一轮（默认 5 分钟）都把全池启用号查一遍，不管它是刚服务过
// 流量还是闲了一整天。额度查询本身也是一次上游登录态请求：闲置号按活跃节奏查
// 只会白烧请求、并抬高被按查询频率限流的概率；真撞上 429 之后继续按原节奏刷，
// 还会把限流窗口越拖越长。
//
// 两条判据，都不新增对外配置：
//   - 分档：最近 balanceActiveWindow 内服务过流量（或当前在途）算活跃，每轮都刷；
//     其余算空闲，每 balanceIdleRefreshEvery 轮刷一次（首见的号立即刷）。
//   - 429 退避：同一 realm 连续 balanceRateLimitStreak 轮全部 429 → 整域停刷
//     balanceRateLimitBackoff，退避期内一次查询都不发；任意一次成功即清零。
const (
	// balanceIdleRefreshEvery 空闲号每几轮查一次余额（以 balanceInterval 为单位）。
	balanceIdleRefreshEvery = 3
	// balanceActiveWindow 判活跃的窗口：最近一次成功出站在这个窗口内即视为活跃。
	balanceActiveWindow = 30 * time.Minute
	// balanceRateLimitStreak 同一 realm 连续几轮余额查询全 429 后整域停刷。
	balanceRateLimitStreak = 2
	// balanceRateLimitBackoff 整域停刷时长。
	balanceRateLimitBackoff = 10 * time.Minute
)

// balanceRealmLimit 一个 realm 的余额查询 429 连击与退避截止（仅进程内，重启清零）。
type balanceRealmLimit struct {
	streak int
	until  time.Time
}

// balanceTickInterval 后台刷新的基准间隔。循环没起（测试 / 手动入口）时按配置缺省
// 5 分钟算，分档尺度不会因为 balanceInterval=0 退化成「永远到期」。
func (s *Scheduler) balanceTickInterval() time.Duration {
	if d := time.Duration(s.balanceInterval.Load()); d > 0 {
		return d
	}
	return 5 * time.Minute
}

// balanceAccountActive 报告账号最近是否还在服务流量（决定分档）。
func balanceAccountActive(st pool.Status, now time.Time) bool {
	if st.InFlight > 0 {
		return true
	}
	return !st.LastSuccessTime.IsZero() && now.Sub(st.LastSuccessTime) < balanceActiveWindow
}

// balanceDue 报告该账号本轮是否到期；到期即记账，同一轮里并发 goroutine 不会重复查。
func (s *Scheduler) balanceDue(uid string, active bool, now time.Time, interval time.Duration) bool {
	every := interval
	if !active {
		every *= balanceIdleRefreshEvery
	}
	s.balanceDueMu.Lock()
	defer s.balanceDueMu.Unlock()
	if t, ok := s.balanceDueAt[uid]; ok && now.Sub(t) < every {
		return false
	}
	if s.balanceDueAt == nil {
		s.balanceDueAt = make(map[string]time.Time)
	}
	s.balanceDueAt[uid] = now
	return true
}

// balanceLimitUntil realm 的 429 退避截止（零值 = 未退避）。
func (s *Scheduler) balanceLimitUntil(realm string, now time.Time) time.Time {
	s.balanceLimitMu.Lock()
	defer s.balanceLimitMu.Unlock()
	st := s.balanceLimit[realm]
	if st == nil || !st.until.After(now) {
		return time.Time{}
	}
	return st.until
}

// noteBalanceQueryResult 记一轮某个 realm 的查询结果（每轮只记一次，不是每号一次）：
// 429 累加连击、到阈值设置退避；任意成功清零。返回新设置的退避截止（未触发为零值）。
func (s *Scheduler) noteBalanceQueryResult(realm string, rateLimited bool, now time.Time) time.Time {
	s.balanceLimitMu.Lock()
	defer s.balanceLimitMu.Unlock()
	if s.balanceLimit == nil {
		s.balanceLimit = make(map[string]*balanceRealmLimit)
	}
	st := s.balanceLimit[realm]
	if st == nil {
		st = &balanceRealmLimit{}
		s.balanceLimit[realm] = st
	}
	if !rateLimited {
		st.streak, st.until = 0, time.Time{}
		return time.Time{}
	}
	st.streak++
	if st.streak < balanceRateLimitStreak {
		return time.Time{}
	}
	if !st.until.After(now) {
		st.until = now.Add(balanceRateLimitBackoff)
	}
	return st.until
}

// balanceRateLimited 报告余额查询失败是否属于上游限流（HTTP 429 或业务码限流）。
func balanceRateLimited(err error) bool {
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		return false
	}
	return ue.Status == http.StatusTooManyRequests || ue.Kind == upstream.ErrSoftRate
}

// RunBalanceRefreshNow 并发查询余额并更新池内 credits。
// 账号范围：默认跳过禁用账号；schedule.include_disabled_in_tasks 打开时一并刷新
// （轮换用法下据此判断下一个该启用谁）。注意 ReenableIfCredits 对 disabled 是
// no-op，所以本开关**不会**导致禁用号被自动解冻——它只让已有账号的积分保持新鲜。
// 解冻语义与签到一致（ReenableIfCredits：余额 > 0 的冷却账号自动解冻），
// 但不做签到、不刷新 token——只让"积分"这个观测量保持新鲜。
// 供两类入口复用：面板手动全量刷新（本方法，不看分档/退避）与后台周期任务
// （runBalanceRefreshDue）。
func (s *Scheduler) RunBalanceRefreshNow() { s.runBalanceRefresh(false) }

// runBalanceRefreshDue 后台周期入口：只刷本轮到期的号（活跃/空闲分档），
// 并整域跳过 429 退避中的 realm。
func (s *Scheduler) runBalanceRefreshDue() { s.runBalanceRefresh(true) }

func (s *Scheduler) runBalanceRefresh(dueOnly bool) {
	now := time.Now()
	interval := s.balanceTickInterval()
	var wg sync.WaitGroup
	expiringSoon := s.ExpiringSoonWindow()
	includeDisabled := s.includeDisabledInTasks()
	// 账号级起跑错峰（人味化，humanize.go）：并发齐射改为窗口内逐号错开，
	// 消除「同一秒全池同动作」的时间指纹。窗口量级 = frac×interval（周期抖动
	// 关闭时为 0 = 旧行为全并发）；偏移逐号、逐轮独立——固定映射会把「每轮第
	// i 个号」钉在同一相对位置。手动全量刷新也走这里，延迟上界 frac×interval
	//（默认配置下 ≤ 分钟级）；未启用抖动时行为与旧版逐字一致。
	stagger := spreadIntervalStagger(time.Duration(s.balanceInterval.Load()), s.periodicJitterFor(false))
	// 每个 realm 本轮的结果（成功 / 429），轮末统一更新连击：按**轮**计而不是按号计，
	// 否则一个 realm 里 2 个号同时 429 就算「连续两轮被限流」，退避来得太早。
	type realmOutcome struct{ ok, limited bool }
	var outMu sync.Mutex
	outcomes := map[string]*realmOutcome{}
	noteRealm := func(realm string, err error) {
		outMu.Lock()
		defer outMu.Unlock()
		o := outcomes[realm]
		if o == nil {
			o = &realmOutcome{}
			outcomes[realm] = o
		}
		switch {
		case err == nil:
			o.ok = true
		case balanceRateLimited(err):
			o.limited = true
		}
	}
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled && !includeDisabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		realm := a.Realm()
		if dueOnly {
			if until := s.balanceLimitUntil(realm, now); !until.IsZero() {
				continue // 该域还在 429 退避里：连查都不查
			}
			if !s.balanceDue(st.UID, balanceAccountActive(st, now), now, interval) {
				continue
			}
		}
		wg.Add(1)
		go func(a *auth.Auth, uid, realm string, wait time.Duration) {
			defer wg.Done()
			if wait > 0 && !sleepCtx(context.Background(), wait) {
				return
			}
			remain, total, expiring, earliestAt, earliestRemaining, buckets, err := s.cfg.Upstream.UserResourceSnapshot(a, expiringSoon)
			noteRealm(realm, err)
			if err != nil {
				log.Printf("WARN: balance %s: %v", logfmt.Label(uid, a.Nickname), err)
				s.noteBalanceAuthFailure(a, uid, err)
				return
			}
			s.cfg.Pool.ReenableIfCredits(uid, remain, total)
			s.cfg.Pool.SetCreditsSnapshot(uid, pool.CreditsSnapshot{
				Remain:            remain,
				Total:             total,
				Expiring:          expiring,
				EarliestAt:        earliestAt,
				EarliestRemaining: earliestRemaining,
				ExpiryBuckets:     poolExpiryBuckets(buckets),
			})
			// 余额采样：这里已拿到新鲜余额，顺手记一点（不额外打上游）。
			// 内部按 30 分钟节流，故多数刷新周期不会落点。
			if s.cfg.Balance != nil {
				s.cfg.Balance.SetName(uid, st.Nickname)
				if s.cfg.Balance.Add(uid, remain) {
					log.Printf("balance-sample %s: credits=%d", uid, remain)
				}
			}
		}(a, st.UID, realm, spreadStaggerDelay(stagger, st.UID))
	}
	wg.Wait()
	// 轮末统一记连击：本轮有任一成功即清零；整轮全 429 才 +1（见 noteRealm 注释）。
	for realm, o := range outcomes {
		switch {
		case o.ok:
			s.noteBalanceQueryResult(realm, false, time.Now())
		case o.limited:
			if until := s.noteBalanceQueryResult(realm, true, time.Now()); !until.IsZero() {
				log.Printf("WARN: balance 域 %s 连续 %d 轮 429 → 停刷余额 %s（上游已在限流，继续按分钟级刷只会延长封锁）",
					realm, balanceRateLimitStreak, balanceRateLimitBackoff)
			}
		}
	}
	s.lastBalanceRefresh.Store(time.Now().UnixNano())
	// 余额快照刚写完，顺手看一眼到期批次（见本文件 credit expiry 段）。必须放在
	// wg.Wait() 之后：buckets 是各 goroutine 并发写进去的，提前看会漏掉本轮刚更新的账号。
	s.checkCreditExpiryReminders(cst.Now())
}

// SetJitter 热改周期抖动比例（千分比；<=0 关闭）。balance 与 sweep 各自独立。
func (s *Scheduler) SetJitter(balancePermill, sweepPermill int) {
	if balancePermill < 0 {
		balancePermill = 0
	}
	if sweepPermill < 0 {
		sweepPermill = 0
	}
	s.balanceJitter.Store(int64(balancePermill))
	s.sweepJitter.Store(int64(sweepPermill))
}

// SetMakeupCardsPerRound 热改每轮补签卡上限；<0 视为 0（不限）。
func (s *Scheduler) SetMakeupCardsPerRound(n int) {
	if n < 0 {
		n = 0
	}
	s.makeupPerRound.Store(int64(n))
}

// MakeupCardsPerRound 当前每轮补签卡上限（0 = 不限）。
func (s *Scheduler) MakeupCardsPerRound() int { return int(s.makeupPerRound.Load()) }

// periodicJitterFor 当前生效的周期抖动（千分比 → 比例）。
func (s *Scheduler) periodicJitterFor(sweep bool) float64 {
	if sweep {
		return float64(s.sweepJitter.Load()) / 1000
	}
	return float64(s.balanceJitter.Load()) / 1000
}

// StartBalanceRefresh 后台周期性余额刷新（独立 ticker goroutine，ctx 取消即停）。
// interval<=0 不启动（schedule.balance_refresh_enabled=false 时 main 不调用即可）。
// 独立于 Run 的小时制排程：余额是分钟级观测量，不值得为它扩展 nextFire 的粒度。
// 运行期可用 SetBalanceInterval 热改间隔（下一轮生效）。
func (s *Scheduler) StartBalanceRefresh(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	s.balanceInterval.Store(int64(interval))
	go func() {
		// 启动即刷一轮：进程重启（含升级到带按日批次的版本）后旧 state 可能没有
		// credits_expiry_buckets；不等第一个 ticker，首页快照就能拿到与明细
		// 同口径的完整数据，避免升级后前 5 分钟仍显示旧口径。
		s.RunBalanceRefreshNow()
		var logged time.Duration
		for {
			cur := time.Duration(s.balanceInterval.Load())
			// 人味化抖动：间隔在 ±frac×interval 内偏移（每轮重取，进程种子稳定），
			// 不再精确固定间隔打卡。基准间隔不变（热改/暂停语义不受影响）。
			delay := cur + periodicJitter(cur, s.periodicJitterFor(false), "bal")
			if delay < 0 {
				delay = 0
			}
			if cur != logged {
				log.Printf("scheduler: 余额后台刷新每 %s（暂停中显示 0s）", cur)
				logged = cur
			}
			if cur <= 0 {
				// 被热改暂停：等重排通知（重新启用时唤醒）或退出。
				select {
				case <-ctx.Done():
					return
				case <-s.rearmBalance:
					continue
				}
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.rearmBalance:
				timer.Stop() // 间隔已变：立刻按新值重算
			case <-timer.C:
				s.runBalanceRefreshDue()
			}
		}
	}()
}

// SetBalanceInterval 热改余额刷新间隔；<=0 表示暂停循环（面板关闭该开关时）。
func (s *Scheduler) SetBalanceInterval(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.balanceInterval.Store(int64(d))
	poke(s.rearmBalance)
}

// BalanceInterval 当前余额后台刷新间隔（0=暂停）。面板 overview 据此告诉用户
// 「到期提醒」卡片的数据节奏，而不是让 5 秒界面轮询冒充数据新鲜度。
func (s *Scheduler) BalanceInterval() time.Duration {
	return time.Duration(s.balanceInterval.Load())
}

// BalanceRefreshedAt 最近一次后台余额刷新的完成时刻（零值 = 尚未跑过）。
func (s *Scheduler) BalanceRefreshedAt() time.Time {
	if v := s.lastBalanceRefresh.Load(); v != 0 {
		return time.Unix(0, v)
	}
	return time.Time{}
}

// ── 积分到期主动提醒 ──────────────────────────────────────────────────────
//
// 余额快照里早就有「哪天到期多少分」（pool.Status.CreditsExpiryBuckets），但此前只有
// 面板展示与「优先烧快到期」路由，没有任何推送出口——积分到期当天静默作废。
//
// 口径对齐上游 credit-expiry.js：提前 3 天进窗口，同一批次最多提醒 3 次（D-3/D-2/D-1），
// 同一天不重复发，已过期/已消失的批次记账自动清掉。
//
// 为什么不加配置键：新增对外配置项必须同时出现在 config.example.json（TestConfigExampleIsValid
// 守着），而那是本仓禁改文件。默认值就在这里，要可调时再由人补 schedule.* 键与示例。

const (
	// creditExpiryAdvanceDays 进入提醒窗口的提前天数（上游默认 3）。
	creditExpiryAdvanceDays = 3
	// creditExpiryMaxReminders 同一到期批次最多提醒几次（上游默认 3：D-3 / D-2 / D-1）。
	creditExpiryMaxReminders = 3
	// creditExpiryNotifyHour 最早几点开始推（CST）。余额刷新是分钟级循环，不加这道闸
	// 会把提醒推到凌晨；上游默认 09:00，这里同口径。
	creditExpiryNotifyHour = 9
	// creditExpiryMaxLines 一条通知最多列几个批次：账号多时防 webhook / 日志被撑爆。
	creditExpiryMaxLines = 20
)

// creditReminderMark 一个到期批次（uid|日期）的已发记账。
type creditReminderMark struct {
	Count   int    `json:"count"`
	LastDay string `json:"last_day"`
}

// creditExpiryItem 本轮要提醒的一行。
type creditExpiryItem struct {
	key      string
	who      string
	date     string
	daysLeft int
	remain   int64
}

// checkCreditExpiryReminders 扫一遍池内到期批次，按去重规则发一条汇总通知。
// 返回本次记账（= 已提醒）的批次数。由 runBalanceRefresh 在 wg.Wait() 之后调用
// （手动刷新与后台周期两条路径共用同一个入口）。
//
// 整段持 creditReminderMu：面板「刷新余额」与后台 ticker 可能同时进来，两边各自读到
// 「本批还没发过」就会各推一条。持锁期间会做一次 webhook POST（5s 超时），可接受——
// 另一个调用方原本也要等这一轮余额刷完。
func (s *Scheduler) checkCreditExpiryReminders(now time.Time) int {
	if s.cfg.Pool == nil {
		return 0
	}
	now = now.In(cst.Loc)
	if now.Hour() < creditExpiryNotifyHour {
		return 0
	}
	today := cst.Day(now)

	s.creditReminderMu.Lock()
	defer s.creditReminderMu.Unlock()

	marks := s.loadCreditRemindersLocked()
	var items []creditExpiryItem
	for _, st := range s.cfg.Pool.List() {
		// 禁用号不提醒：上游对 enabled=false 的任务同样跳过；这些号不接单，余额冻结
		// 在池里，等 revive 后下一轮会照常提醒。
		if st.Disabled {
			continue
		}
		for _, b := range st.CreditsExpiryBuckets {
			if b.Remain <= 0 || b.Date == "" || b.Date < today {
				continue
			}
			daysLeft := dayDiff(today, b.Date)
			if daysLeft > creditExpiryAdvanceDays {
				continue
			}
			key := st.UID + "|" + b.Date
			m := marks[key]
			// 次数用尽 / 同一天已发：都不再发。
			if m.Count >= creditExpiryMaxReminders || m.LastDay == today {
				continue
			}
			items = append(items, creditExpiryItem{
				key: key, who: logfmt.Label(st.UID, st.Nickname),
				date: b.Date, daysLeft: daysLeft, remain: b.Remain,
			})
		}
	}
	if len(items) == 0 {
		return 0
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].date != items[j].date {
			return items[i].date < items[j].date
		}
		return items[i].who < items[j].who
	})

	msg := creditExpiryMessage(items)
	log.Printf("credit-expiry: %s", msg) // 未配 webhook 时这条就是唯一出口
	if fn := s.notifier(); fn != nil {
		fn(msg)
	}
	for _, it := range items {
		marks[it.key] = creditReminderMark{Count: marks[it.key].Count + 1, LastDay: today}
	}
	s.saveCreditRemindersLocked(marks, today)
	return len(items)
}

// creditExpiryMessage 组装一条人话通知。多行纯文本：webhook 接收方（企业微信/钉钉/
// Slack 的 text 字段）都不需要额外解析。
func creditExpiryMessage(items []creditExpiryItem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "积分到期提醒：%d 个批次将在 %d 天内过期", len(items), creditExpiryAdvanceDays)
	shown := items
	if len(shown) > creditExpiryMaxLines {
		shown = shown[:creditExpiryMaxLines]
	}
	for _, it := range shown {
		left := "今天到期"
		if it.daysLeft > 0 {
			left = fmt.Sprintf("还剩 %d 天", it.daysLeft)
		}
		fmt.Fprintf(&b, "\n- %s：%d 积分，%s到期（%s）", it.who, it.remain, left, it.date)
	}
	if n := len(items) - len(shown); n > 0 {
		fmt.Fprintf(&b, "\n- …… 另有 %d 个批次未列出（详见面板「积分到期提醒」）", n)
	}
	return b.String()
}

// dayDiff to-from 的自然日差（两个日期都按 CST 零点解析）。解析失败返回一个远大于
// 窗口的数——脏日期按「还早」处理，宁可漏提醒也不误报。
func dayDiff(from, to string) int {
	a, err1 := time.ParseInLocation("2006-01-02", from, cst.Loc)
	b, err2 := time.ParseInLocation("2006-01-02", to, cst.Loc)
	if err1 != nil || err2 != nil {
		return 1 << 30
	}
	return int(math.Round(b.Sub(a).Hours() / 24))
}

// loadCreditRemindersLocked 读记账（调用方持 creditReminderMu）。
// 配置了文件时以磁盘为准；读不到/解析失败当空表——最多多提醒一次，不能因此不提醒。
func (s *Scheduler) loadCreditRemindersLocked() map[string]creditReminderMark {
	if s.cfg.CreditReminderFile == "" {
		if s.creditReminder == nil {
			s.creditReminder = map[string]creditReminderMark{}
		}
		return s.creditReminder
	}
	out := map[string]creditReminderMark{}
	if raw, err := safefile.Read(s.cfg.CreditReminderFile, nil); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// saveCreditRemindersLocked 先清掉已过期批次的记账（到期日 < 今天）再落盘。
// 不清的话，下一期同一天数的批次会被旧计数卡住（上游同一处清理逻辑）。
func (s *Scheduler) saveCreditRemindersLocked(marks map[string]creditReminderMark, today string) {
	for k := range marks {
		if i := strings.LastIndexByte(k, '|'); i >= 0 && k[i+1:] < today {
			delete(marks, k)
		}
	}
	if s.cfg.CreditReminderFile == "" {
		s.creditReminder = marks
		return
	}
	raw, err := json.Marshal(marks)
	if err == nil {
		err = safefile.Write(s.cfg.CreditReminderFile, raw, 0o600)
	}
	if err != nil {
		log.Printf("scheduler: 积分提醒记账落盘失败（重启后当天会重发一次）: %v", err)
	}
}
