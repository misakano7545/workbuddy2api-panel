// ring.go 固定容量的结构化日志环形缓冲（并发安全，实现 io.Writer）。
// main 把 log 包输出与 chat 表格日志经 MultiWriter 镜像进来，面板
// /panel/api/logs 读取快照；每个频道独立限额，任务日志可原子落盘。
//
// 每行入环时按前缀规则归类频道（chat=对话请求表格行 / task=任务动作 /
// sys=系统与其它），面板日志视图按频道筛选——对话流量大时任务结果不被冲掉。
package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// 日志频道。
const (
	ChChat = "chat"
	ChTask = "task"
	ChSys  = "sys"
)

// LogEntry 单条日志（时间戳取写入时刻；log 包行的行首日期时间已被剥离）。
//
// Seq 是环形缓冲内的**单调序号**（随写入递增，淘汰不回退；初值取启动时刻的
// 毫秒数，使跨进程重启也保持单调）。增量拉取
// 必须用它做游标，不能用 TS：
//   - time.Now() 的精度不足以保证唯一。Windows 上实测相邻 Write 落在同一
//     ~15.6ms 时钟刻度内，TS 完全相同（一次 Write 的多行、以及背靠背的多次
//     Write 都是）；Linux 上纳秒精度好些但同样不保证。
//   - 用 TS 做游标时，客户端只能拿到毫秒（JS Date）或全精度（原始串）两种形态；
//     无论哪种，「同一 TS 的多条」都无法部分推进——要么重复返回，要么整批漏掉。
//
// 序号没有这个问题：`Seq > since_seq` 精确表达「这一批里的哪些还没给你」。
type LogEntry struct {
	TS   time.Time `json:"ts"`
	Seq  uint64    `json:"seq"`
	Ch   string    `json:"ch"`
	Text string    `json:"text"`
}

// taskPrefixes 任务动作日志的行首标识（scheduler 与 panel 的既有口径）。
var taskPrefixes = []string{
	"streak-bonus ", "travel ", "lottery ",
	"checkin ", "activity ", "keepalive ", "balance ", "user-resource ",
	"panel: 任务", "panel: 一键", "panel: checkin", "panel: 手动",
	"panel: 队列", "panel: task ", "panel: 接受任务", "panel: 定时成长",
}

// tsPrefixRe log 包默认 flags（日期 时间）产生的行首时间戳。
var tsPrefixRe = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

// classifyLine 按行首特征归类频道。
func classifyLine(line string) string {
	if strings.HasPrefix(line, "| #") { // chat 表格日志（server/logging.go logChatRow）
		return ChChat
	}
	for _, p := range taskPrefixes {
		if strings.HasPrefix(line, p) {
			return ChTask
		}
	}
	return ChSys
}

// storeQueueMax 待落盘队列上限：磁盘卡住时内存不无界增长，超出的行只留在环里。
const storeQueueMax = 10000

// Ring 日志环形缓冲。
//
// 落盘（任务频道快照、按天 JSONL）不在 Write 里做：Ring 是 log 的输出，Write 运行时调用方
// 还持着 logger 的锁，落盘路径上任何一次 log.Printf 或慢盘都会让整个进程的日志随之卡死。
// 所以 Write 只入环、排队并发信号，由后台 goroutine 在锁外写；写得慢时多次变更合成一次。
// 进程退出前调 Flush 把尾巴写完。
type Ring struct {
	mu           sync.Mutex
	entries      []LogEntry
	seq          uint64
	cap          int
	taskArchive  string
	archiveError string
	taskDirty    bool   // 有未落盘的任务行
	taskSeq      uint64 // 任务行累积序号：落盘成功且序号未变才清 taskDirty（落盘期间新来的行不丢）

	// store 全频道按天落盘（见 logstore.go）。nil = 未启用（纯内存）。
	store        *LogStore
	storeQ       []LogEntry // 待落盘的行，FIFO
	storeDropped int        // 磁盘跟不上、队列满时丢掉的行数（面板展示）

	wake    chan struct{} // 容量 1：有待落盘的内容
	flushMu sync.Mutex    // 串行化落盘：队列按 FIFO 写，文件里的顺序就是入环顺序；旧快照不盖新的
	loop    sync.Once
}

// SetLogStore 挂上按天落盘存储，并用它回填最近日志。
//
// 回填来源特意取 store 而不是 taskArchive：那份 JSON 只有任务频道、只留 500 条、
// 跨天即丢，重启后「昨天的 chat 行」它给不了。store 可用即由它接管，taskArchive
// 退化为落盘目录建不出来时的兜底（见 main 的装配）。
func (r *Ring) SetLogStore(store *LogStore) error {
	if store == nil {
		return nil
	}
	back := store.Backfill(0)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store = store
	r.loop.Do(func() { go r.persistLoop() })
	for _, entry := range back {
		entry.Text = boundedLogText(entry.Text)
		r.appendLocked(entry)
	}
	sort.SliceStable(r.entries, func(i, j int) bool { return r.entries[i].TS.Before(r.entries[j].TS) })
	return nil
}

// NewRing 构建每频道容量为 capacity 的日志环（非正值回退 500）。
//
// seq 的起点取**当前时间戳的毫秒数**，不是 0：序号要在进程重启后仍然单调，
// 否则浏览器里残留的旧游标（重启前 seq 可能已到几万）会大于新进程的序号，
// `?since_seq=` 一直返回空，「运行日志」页空白最长要到游标老化（5 分钟）才恢复。
// 用时间做纪元后，重启前的游标必然小于重启后写入的任何序号。
func NewRing(capacity int) *Ring {
	if capacity <= 0 {
		capacity = 500
	}
	return &Ring{cap: capacity, seq: uint64(time.Now().UnixMilli()), wake: make(chan struct{}, 1)}
}

// SetTaskArchive 恢复并持久化任务频道的最近日志。不存在的文件是正常首启。
// 在连接 log 输出之前调用；路径与 state_file 同目录，由入口负责注入。
// 移植上游 PR #104。
func (r *Ring) SetTaskArchive(path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.taskArchive = path
	if path == "" {
		return nil
	}
	r.loop.Do(func() { go r.persistLoop() })
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		r.archiveError = err.Error()
		return err
	}
	defer f.Close()
	var entries []LogEntry
	if err := json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&entries); err != nil {
		r.archiveError = err.Error()
		return fmt.Errorf("read task log archive: %w", err)
	}
	for _, entry := range entries {
		if entry.Ch != ChTask || entry.Text == "" {
			continue
		}
		entry.Text = boundedLogText(entry.Text)
		r.appendLocked(entry)
	}
	sort.SliceStable(r.entries, func(i, j int) bool { return r.entries[i].TS.Before(r.entries[j].TS) })
	r.archiveError = ""
	return nil
}

// ArchiveError 供面板反馈写盘故障，日志写失败不阻塞/破坏模型请求。
func (r *Ring) ArchiveError() string {
	r.mu.Lock()
	msg, store, dropped := r.archiveError, r.store, r.storeDropped
	r.mu.Unlock()
	if err := store.Error(); err != "" {
		msg = strings.TrimPrefix(msg+"；运行日志落盘失败: "+err, "；")
	}
	if dropped > 0 {
		msg = strings.TrimPrefix(fmt.Sprintf("%s；落盘跟不上，已丢 %d 行（只留在内存里）", msg, dropped), "；")
	}
	return msg
}

// boundedLogText 超长行截断到 4096 个字符（含恢复路径：防历史文件拖垮面板）。
func boundedLogText(text string) string {
	const maxRunes = 4096
	if len(text) <= maxRunes {
		return text
	}
	runes := []rune(text)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return text
}

// appendLocked 入环并按**同频道**计数淘汰最旧行（频道互不挤占）。
func (r *Ring) appendLocked(entry LogEntry) {
	// 序号在锁内递增：即使 TS 相同（同一时钟刻度内的多次写入），每行也唯一。
	r.seq++
	entry.Seq = r.seq
	r.entries = append(r.entries, entry)
	count, first := 0, -1
	for i, e := range r.entries {
		if e.Ch != entry.Ch {
			continue
		}
		count++
		if first == -1 {
			first = i
		}
	}
	if count > r.cap {
		r.entries = append(r.entries[:first], r.entries[first+1:]...)
	}
}

func (r *Ring) persistLoop() {
	for range r.wake {
		r.Flush()
	}
}

// Flush 同步把排队的行与任务频道快照写盘（后台 goroutine 与停机、导出前调用；
// 不能在持有 logger 锁时调用）。失败只记 archiveError，不影响日志入环。
func (r *Ring) Flush() {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.mu.Lock()
	q, store := r.storeQ, r.store
	r.storeQ = nil
	path, writeTasks := r.taskArchive, r.taskDirty
	seq := r.taskSeq
	var tasks []LogEntry
	if writeTasks {
		tasks = make([]LogEntry, 0, r.cap)
		for _, entry := range r.entries {
			if entry.Ch == ChTask {
				tasks = append(tasks, entry)
			}
		}
	}
	r.mu.Unlock()
	for _, e := range q {
		store.Append(e)
	}
	if !writeTasks {
		return
	}
	err := persistTasks(path, tasks)
	r.mu.Lock()
	r.archiveError = ""
	if err != nil {
		r.archiveError = err.Error()
	} else if r.taskSeq == seq {
		// 只有落盘期间没有新任务行才清 dirty；否则保住脏位留给下一轮（失败同样保留）。
		r.taskDirty = false
	}
	r.mu.Unlock()
}

// persistTasks 把任务频道整体原子落盘（tmp+rename）。
func persistTasks(path string, tasks []LogEntry) error {
	raw, err := json.Marshal(tasks)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0700)
	}
	tmp := path + ".tmp"
	if err == nil {
		err = os.WriteFile(tmp, raw, 0600)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// Write 按 \n 切分入环（实现 io.Writer）。频道互不淘汰，任务结果独立保存。
// 落盘排给后台 goroutine（见 Ring 注释）。
func (r *Ring) Write(p []byte) (int, error) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, line := range strings.Split(strings.TrimRight(string(p), "\r\n"), "\n") {
		if line == "" {
			continue
		}
		text := boundedLogText(tsPrefixRe.ReplaceAllString(line, ""))
		channel := classifyLine(text)
		entry := LogEntry{TS: now, Ch: channel, Text: text}
		r.appendLocked(entry)
		if channel == ChTask && r.taskArchive != "" {
			r.taskDirty = true
			r.taskSeq++
		}
		if r.store != nil {
			if len(r.storeQ) < storeQueueMax {
				r.storeQ = append(r.storeQ, entry)
			} else {
				r.storeDropped++
			}
		}
	}
	if len(r.storeQ) > 0 || r.taskDirty {
		select {
		case r.wake <- struct{}{}:
		default: // 已有一次待落盘，它会取到这些行
		}
	}
	return len(p), nil
}

// Snapshot 按写入顺序返回缓冲内全部条目（拷贝，调用方可安全持有）。
func (r *Ring) Snapshot() []LogEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]LogEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

// ScanRange 扫描 [from, to] 内的日志行：落盘存储可用时走存储（跨天/重启后仍完整），
// 否则回退内存环。返回数据源标识（"logstore"/"ring"）、该数据源最早可用时刻
// （零值 = 没有任何数据）与交给 fn 的行数。
//
// 错误汇总按时间窗口聚合时用：只有落盘存储能覆盖 24h/7d 这种窗口，内存环只是兜底。
func (r *Ring) ScanRange(from, to time.Time, fn func(LogEntry)) (source string, coveredFrom time.Time, scanned int) {
	r.mu.Lock()
	store := r.store
	r.mu.Unlock()
	if store != nil {
		scanned = store.ScanRange(from, to, fn)
		if d, ok := store.OldestDay(); ok {
			coveredFrom = d
		}
		return "logstore", coveredFrom, scanned
	}
	entries := r.Snapshot()
	for _, e := range entries {
		if e.TS.IsZero() {
			continue
		}
		if coveredFrom.IsZero() || e.TS.Before(coveredFrom) {
			coveredFrom = e.TS
		}
	}
	for _, e := range entries {
		if e.TS.IsZero() || e.TS.Before(from) || e.TS.After(to) {
			continue
		}
		fn(e)
		scanned++
	}
	return "ring", coveredFrom, scanned
}
