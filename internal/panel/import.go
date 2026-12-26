package panel

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// cockpitAccount 映射 cockpit tools 导出格式的单个账号。
type cockpitAccount struct {
	ID             string `json:"id"`
	Email          string `json:"email"`
	UID            string `json:"uid"`
	Nickname       string `json:"nickname"`
	AccessToken    string `json:"access_token"`
	RefreshToken   string `json:"refresh_token"`
	TokenType      string `json:"token_type"`
	ExpiresAt      int64  `json:"expires_at"`
	Domain         string `json:"domain"`
	DosageNotify   string `json:"dosage_notify_code"`
	PaymentType    string `json:"payment_type"`
	Status         string `json:"status"`
	UsageUpdatedAt int64  `json:"usage_updated_at"`
	LastCheckin    int64  `json:"last_checkin_time"`
	CheckinStreak  int    `json:"checkin_streak"`
	CreatedAt      int64  `json:"created_at"`
	LastUsed       int64  `json:"last_used"`

	// Remark/Note：账号备注。本仓导出用 remark；workbuddy-switch 的备份用 note
	// （其 export_import.rs:98 把 note 当本地展示字段合并），两个键当同一语义收。
	// displayField 是上游自己的 UI 选择，不映射。
	Remark string `json:"remark"`
	Note   string `json:"note"`

	// Token 是 BuddyRelay 一类导出把静态 API Key（ck_/pt_）放在单键里的写法：
	// 没有 refresh_token、通常也没有 uid。只在 decodeCockpitOne 的兜底分支使用。
	Token string `json:"token"`

	// EnterpriseID 兼容导出工具的两种写法：cockpit 字段多为 snake_case，
	// auth 文件与登录接口用 camelCase。任一带值即视为企业版，供签到 /
	// 成长任务门控与额度口径使用（见 auth.IsEnterprise）。
	EnterpriseID      string `json:"enterprise_id"`
	EnterpriseIDCamel string `json:"enterpriseId"`

	// Group 面板分组标签，导出（含 ZIP）时一起带走，导入时非空则回填。
	// 不在 cockpit 工具的原生字段里，纯本仓往返用，缺省空。
	Group string `json:"group"`
}

// importCockpit 接收 cockpit tools 导出的账号文件，批量导入账号到池中。
//
//	POST /panel/api/import/cockpit
//	Content-Type: multipart/form-data
//	Body: file=<json|zip>（可重复，按表单顺序逐个解码；ZIP 内只认 .json 成员）
//	      dryRun=true|1 → 只做校验与预览，不落盘、不上游校验、不签到
//	      selectedIndexes=[0,2] 或 0,2 → 只提交勾选的条目（缺省全选，索引即 entries[].index）
//	      duplicatePolicy=replace（缺省）|skip → 池里已有的号是覆盖还是跳过
//
// 多个文件是「整体事务」：任一文件不是合法 JSON / ZIP 或没有任何账号就整体 400，不做
// 「先把前面导进去」（导入不可逆，半成功最难收拾）。超限（4 MiB / 256 KiB / 256 条目 /
// 128 账号 / 32 文件）同样整体 400，由 readTransferFiles 与下面的账号数闸负责。
//
// 返回 {ok, dry_run, total, selected, imported, skipped, errors, warnings, creates,
// overwrites, entries, limits[, backup_id]}。预览与提交共用同一份响应形状，前端按
// entries[].index 回传 selectedIndexes。
func (p *Panel) importCockpit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "parse form: "+err.Error())
		return
	}
	dryRun := strings.EqualFold(strings.TrimSpace(r.FormValue("dryRun")), "true") ||
		strings.TrimSpace(r.FormValue("dryRun")) == "1"

	headers := r.MultipartForm.File["file"]
	if len(headers) == 0 {
		writeErr(w, http.StatusBadRequest, "missing file field")
		return
	}

	files, err := readTransferFiles(headers)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	var accounts []cockpitAccount
	var sources []string // 与 accounts 平行：每个条目来自哪个文件，出错时能说清
	for _, fe := range files {
		list, err := decodeCockpitAccounts(fe.data)
		if err != nil {
			writeErr(w, http.StatusBadRequest, fe.name+": invalid json: "+err.Error())
			return
		}
		if len(list) == 0 {
			writeErr(w, http.StatusBadRequest, fe.name+": empty accounts array")
			return
		}
		for _, acc := range list {
			accounts = append(accounts, acc)
			sources = append(sources, fe.name)
		}
	}
	if len(accounts) > wbTransferAccountsMax {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("一次最多导入 %d 个账号，请分批导入", wbTransferAccountsMax))
		return
	}

	sel, err := parseSelectedIndexes(r.FormValue("selectedIndexes"), len(accounts))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	dupPolicy := strings.ToLower(strings.TrimSpace(r.FormValue("duplicatePolicy")))
	if dupPolicy == "" {
		dupPolicy = "replace"
	}
	if dupPolicy != "replace" && dupPolicy != "skip" {
		writeErr(w, http.StatusBadRequest, "duplicatePolicy 只支持 replace 或 skip")
		return
	}

	total := len(accounts)
	selectedN := 0
	for _, s := range sel {
		if s {
			selectedN++
		}
	}

	// 凭证目录必须在第一次落盘前就位。login.go / apikey.go 各自在写盘前建了目录，
	// 唯独本文件漏了：全新部署（auths/ 还没生成、也没登录过任何账号）时，写盘用的
	// 临时文件创建直接 ENOENT，用户看到的是「导入失败」，而服务本身完全正常
	// ——LoadDir 用 filepath.Glob，目录不存在时返回空列表且不报错，所以启动日志
	// 一切正常（loaded 0 account(s)），问题只在导入时暴露。
	// 放在循环外建一次：目录是进程级前置条件，逐个账号重复 MkdirAll 既无意义，
	// 也会在部分账号失败时给出误导性错误。预览不建任何东西。
	if !dryRun {
		if err := os.MkdirAll(p.cfg.AuthDir, 0o755); err != nil {
			writeErr(w, http.StatusInternalServerError, "mkdir auth dir: "+err.Error())
			return
		}
	}

	var imported, skipped, creates, overwrites int
	var errs, warnings []string
	views := make([]importEntryView, total)
	seenUID := map[string]string{} // uid -> 首次出现的文件，用于批内去重
	var toVerify []importAcct      // 池里已有、要覆盖凭据的号：先求证再落盘
	var pending []importAcct       // 新建的号：建完批次备份后统一落盘
	var committed []importAcct     // 已落盘入池的号：循环后做上游动作

	// commit 落盘并入池；落盘在前、入池在后：入池后选号就会用新凭据，磁盘没跟上则重启后回到旧值。
	// verified 表示新凭据刚被 refresh 求证过：上游已把文件里的 refresh token 轮换，池里原有的那份
	// 多半随之作废（旧导出与池里是同一条登录链时），此时落盘失败也必须把新凭据放进内存，
	// 否则这个号就真的只能重新登录了。调用方串行调用（求证回调自己持 mu）。
	commit := func(ia importAcct, verified bool) {
		if err := ia.a.SaveAtomic(); err != nil {
			if !verified {
				skipped++
				errs = append(errs, fmt.Sprintf("%s: save auth failed: %v", ia.src, err))
				return
			}
			log.Printf("WARN: panel: import uid=%s 新凭据已求证但落盘失败，仅放入内存: %v", ia.uid, err)
			warnings = append(warnings, fmt.Sprintf("%s: uid=%s 凭据落盘失败（%v），新令牌只在内存里生效，请检查凭证目录后重新导入一次", ia.src, ia.uid, err))
		}
		p.cfg.Pool.Add(ia.a)
		p.cfg.Pool.Revive(ia.uid)
		// 标签只从备份写回、且仅在备份带了标签时：同 uid 覆盖时 upsertLocked 只换
		// 凭证、保留 entry，本地备注/分组原样在；备份里没标签就绝不能把本地清空。
		// 备注再加一道：已有本地备注时不被备份里的旧值覆盖（重新导入老备份最常见，
		// 本地才是在用面板里改过的那份）；本地为空才采用备份值（issue #437）。
		if ia.group != "" {
			p.cfg.Pool.SetGroup(ia.uid, ia.group)
		}
		if ia.remark != "" {
			if st, ok := p.cfg.Pool.Status(ia.uid); !ok || st.Remark == "" {
				p.cfg.Pool.SetRemark(ia.uid, ia.remark)
			}
		}
		committed = append(committed, ia)
		imported++
	}
	var mu sync.Mutex // 保护 commit 及其计数：求证回调会并发进来

	for i, acc := range accounts {
		src := sources[i]
		view := importEntryView{Index: i, Source: src, Selected: sel[i]}
		uid := strings.TrimSpace(acc.UID)
		at := strings.TrimSpace(acc.AccessToken)
		rt := strings.TrimSpace(acc.RefreshToken)
		// 静态 API Key（ck_/pt_）没有 refresh token、也没有 OAuth 身份：uid 缺省时按
		// addAPIKey 同一口径从 key 派生 apikey-<id>（resolveAPIKeyUID 在 apikey.go，
		// 同包）。判据复用 auth.IsAPIKey，避免前缀集合在 panel 与 auth 两处各写一遍。
		// 普通 OAuth access token 单独出现（有 at 无 rt）无法刷新，仍按缺字段拒掉。
		staticKey := false
		reject := func(msg string) {
			skipped++
			errs = append(errs, msg)
			view.Error = msg
			views[i] = view
		}
		missing := fmt.Sprintf("%s: missing required fields (id=%s)", src, acc.ID)
		if at == "" {
			reject(missing)
			continue
		}
		if rt == "" {
			if !(&auth.Auth{AccessToken: at}).IsAPIKey() {
				reject(missing)
				continue
			}
			derived, err := resolveAPIKeyUID(uid, at)
			if err != nil {
				reject(fmt.Sprintf("%s: %v (id=%s)", src, err, acc.ID))
				continue
			}
			uid, staticKey = derived, true
		} else if uid == "" {
			reject(missing)
			continue
		}
		view.UID = uid
		view.Nickname = firstNonEmpty(acc.Nickname, acc.Email)
		if !validImportUID(uid) {
			skipped++
			msg := fmt.Sprintf("%s: invalid uid (id=%s)", src, acc.ID)
			errs = append(errs, msg)
			view.Error = msg
			views[i] = view
			continue
		}
		// 批内去重：多个文件可能有重叠账号。保留第一次出现的那条（选择顺序即
		// 提交顺序，先选的优先），后面的记跳过并说明来源，不静默丢弃。
		if first, ok := seenUID[uid]; ok {
			skipped++
			var msg string
			if first == src {
				msg = fmt.Sprintf("%s: duplicate uid=%s in the same file", src, uid)
			} else {
				msg = fmt.Sprintf("%s: duplicate uid=%s (already provided by %s)", src, uid, first)
			}
			errs = append(errs, msg)
			view.Error = msg
			views[i] = view
			continue
		}
		seenUID[uid] = src

		// 按 domain 推断 realm：workbuddy.ai 家族 → global，否则 cn。
		realm := auth.ResolveRealm("", acc.Domain)
		view.Realm = realm
		view.Valid = true

		// expires_at 先统一成毫秒再转秒：批量导出是毫秒，单账号详情导出是秒，
		// 直接除以 1000 会把秒级值算成 1970 年（账号一进池就是「已过期」）。
		expiresAt := normalizeExpiresAtMillis(acc.ExpiresAt) / 1000
		// 静态 Key 无过期时间：与 addAPIKey 同口径留 0，否则面板会显示一个假的
		// 「访问凭据到期」日期（NeedsRefresh 对 API Key 恒 false，不影响刷新）。
		if expiresAt <= 0 && !staticKey {
			expiresAt = time.Now().Add(365 * 24 * time.Hour).Unix()
		}

		nickname := acc.Nickname
		if strings.TrimSpace(nickname) == "" {
			nickname = acc.Email
		}
		enterpriseID := strings.TrimSpace(acc.EnterpriseID)
		if enterpriseID == "" {
			enterpriseID = strings.TrimSpace(acc.EnterpriseIDCamel)
		}
		remark := firstNonEmpty(acc.Remark, acc.Note)

		a := &auth.Auth{
			AccessToken:  at,
			RefreshToken: rt,
			ExpiresAt:    expiresAt,
			Domain:       acc.Domain,
			UID:          uid,
			EnterpriseID: enterpriseID,
			Nickname:     nickname,
			FilePath:     filepath.Join(p.cfg.AuthDir, fmt.Sprintf("workbuddy-%s.json", uid)),
		}

		if realm == "global" {
			if _, err := auth.BackfillRealmFor(a, "global"); err != nil {
				skipped++
				msg := fmt.Sprintf("uid=%s: set realm failed: %v", uid, err)
				errs = append(errs, msg)
				view.Error = msg
				views[i] = view
				continue
			}
		} else {
			_, _ = a.BackfillRealm()
		}

		// 覆盖已有凭据是不可逆动作：先用 refresh 求证这份新凭据还活着，只接受
		// 「明确活着」。起因是把一份旧 cockpit 导出重新导入时，文件里的 RT 早已被
		// 轮换，直接覆盖会让本来能用的账号变成要重新登录——.bak 里虽然留着旧凭据，
		// 但没有任何东西会自动拿它回退。判据用 VerifySessionByRefresh 的三态
		// （alive/dead/inconclusive）：dead 是上游明确拒绝，inconclusive 是没判词
		// （网络/5xx/429），后者同样不覆盖——主动销毁时没有判词就不能动手。
		// 顺带一提：alive 分支里 a 已被 refresh 轮换过 RT，下面的落盘存的是新值。
		existing := p.cfg.Pool.AuthByUID(uid)
		view.Existing = existing != nil
		if !sel[i] {
			// 没勾选：只出现在预览清单里，不参与计数、不落盘、不发上游。
			views[i] = view
			continue
		}
		if existing != nil && dupPolicy == "skip" {
			skipped++
			warnings = append(warnings, fmt.Sprintf("%s: uid=%s 已存在，按 duplicatePolicy=skip 跳过", src, uid))
			views[i] = view
			continue
		}
		if existing != nil {
			overwrites++
			view.Overwrites = true
			view.Warnings = append(view.Warnings, "覆盖前会向上游 refresh 求证；求证通过后旧 refresh token 可能已作废")
		} else {
			creates++
			view.Creates = true
		}
		views[i] = view
		if dryRun {
			// 预览到此为止，**绝不**往上游发请求：VerifySessionByRefresh 会真的
			// 轮换一次 refresh token（单次有效），只为看一眼就烧掉一个 RT 不行，
			// 更别说它还会顺手改掉内存里的凭据。真实导入时这份校验照旧执行。
			imported++
			continue
		}
		ia := importAcct{a: a, src: src, uid: uid, realm: realm, isNew: existing == nil,
			group: strings.TrimSpace(acc.Group), remark: remark}
		// 静态 Key 不参与覆盖求证：它没有 refresh token 可轮换，
		// VerifySessionByRefresh 只会给「没有判词」（inconclusive），反而把同一份
		// 导出再导一次卡成 skipped。
		if existing != nil && !staticKey {
			toVerify = append(toVerify, ia) // 覆盖要先求证，统一在循环后有界并发地做
			continue
		}
		pending = append(pending, ia)
	}

	// 批次备份：所有待写盘的名额（新建 + 覆盖）先在 auth_dir 同级留一份原件快照，
	// 再开始落盘。备份失败就整批中止——宁可不导，也不留「写了一半又没有原件」的状态。
	backupID := ""
	if !dryRun {
		items := make([]transferBackupItem, 0, len(pending)+len(toVerify))
		for _, ia := range pending {
			items = append(items, p.transferBackupItemFor(ia))
		}
		for _, ia := range toVerify {
			items = append(items, p.transferBackupItemFor(ia))
		}
		if len(items) > 0 {
			man, err := p.createTransferBackup("import", items)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "create transfer backup: "+err.Error())
				return
			}
			backupID = man.ID
		}
	}

	for _, ia := range pending {
		commit(ia, false)
	}

	// 覆盖前求证：有界并发 + 总时限（见 verifyImportOverwrites）。每个号求证完立刻落盘入池，
	// 不等整批——求证已把文件里的 refresh token 轮换了，拖着不提交会让它只活在内存里。
	if len(toVerify) > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), importVerifyBudget)
		p.verifyImportOverwrites(ctx, toVerify, func(k int, verdict upstream.VerifyVerdict, ran bool) {
			ia := toVerify[k]
			mu.Lock()
			defer mu.Unlock()
			switch {
			case ran && verdict == upstream.VerifyAlive:
				commit(ia, true)
			case !ran:
				skipped++
				errs = append(errs, fmt.Sprintf("%s: 批量求证超时（开工总限 %s）或请求已断开，保留原有凭据（uid=%s），请分批重试", ia.src, importVerifyBudget, ia.uid))
			default:
				skipped++
				errs = append(errs, fmt.Sprintf("%s: 新凭据校验未通过（%s），保留原有凭据", ia.src, verdict))
			}
		})
		cancel()
	}

	// 上游动作（签到/激活/查余额）放在落盘之后统一做：它们每号几次往返，
	// 不能夹在求证与落盘之间拖慢已轮换令牌的提交。
	for _, ia := range committed {
		p.importFollowUp(ia)
	}

	if dryRun {
		log.Printf("panel: cockpit import preview total=%d selected=%d would_import=%d skipped=%d creates=%d overwrites=%d",
			total, selectedN, imported, skipped, creates, overwrites)
	} else {
		log.Printf("panel: cockpit import finished total=%d selected=%d imported=%d skipped=%d creates=%d overwrites=%d backup=%s",
			total, selectedN, imported, skipped, creates, overwrites, backupID)
	}
	resp := map[string]any{
		"ok":         true,
		"dry_run":    dryRun,
		"total":      total,
		"selected":   selectedN,
		"imported":   imported, // dryRun 时是「将会导入」的条数
		"skipped":    skipped,
		"creates":    creates,
		"overwrites": overwrites,
		"entries":    views, // 逐条清单（不含任何 token）：前端据此勾选
		"limits":     wbTransferLimitsView(),
		"errors":     errs,
		"warnings":   warnings, // 已入池但凭据没能落盘的号（新令牌只在内存里）/ skip 策略说明
	}
	if !dryRun {
		resp["backup_id"] = backupID
	}
	writeJSON(w, http.StatusOK, resp)
}

// importEntryView 预览清单里的单条账号。不含任何 token / refresh token。
type importEntryView struct {
	Index      int      `json:"index"`
	Source     string   `json:"source"`
	UID        string   `json:"uid,omitempty"`
	Nickname   string   `json:"nickname,omitempty"`
	Realm      string   `json:"realm,omitempty"`
	Valid      bool     `json:"valid"`
	Selected   bool     `json:"selected"`
	Existing   bool     `json:"existing"`
	Creates    bool     `json:"creates"`
	Overwrites bool     `json:"overwrites"`
	Warnings   []string `json:"warnings,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// parseSelectedIndexes 解析 selectedIndexes（JSON 数组或逗号串）。缺省 = 全选；
// 越界/非数字直接报错，不静默忽略——少导一个号比报错更难发现。
func parseSelectedIndexes(raw string, total int) ([]bool, error) {
	sel := make([]bool, total)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		for i := range sel {
			sel[i] = true
		}
		return sel, nil
	}
	raw = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]"))
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || n >= total {
			return nil, fmt.Errorf("selectedIndexes 里的 %q 不是有效索引（0-%d）", part, total-1)
		}
		sel[n] = true
	}
	return sel, nil
}

// importAcct 一个通过本地校验、待落盘的导入账号。
type importAcct struct {
	a        *auth.Auth
	src, uid string
	realm    string
	isNew    bool // 池里原先没有：导入后启动新号任务
	// 备份里带来的管理标签（空 = 备份没带，覆盖时不动本地原值）。
	group  string
	remark string
}

// importVerifyConcurrency 覆盖前求证（每号一次 refresh）的并发上限：串行时几百个已有号要等几十分钟，
// 请求先被反向代理 / 浏览器掐断；并发太高又像批量刷 refresh 端点。
// importVerifyBudget 是求证「开工」的总时限：到点后不再为没轮到的号发 refresh，它们一律保留原凭据、
// 由人分批重试。已发出的 refresh 不打断（打断会丢掉已轮换的令牌），所以请求最坏要等
// importVerifyBudget + 一次 refresh 的超时。两者是变量只为让测试不必真等 60 秒。
var (
	importVerifyConcurrency = 8
	importVerifyBudget      = 60 * time.Second
)

// verifyImportOverwrites 用 refresh 求证导入的新凭据还活着，有界并发，开工受 ctx 约束。每号求证完立刻调
// done（并发调用，调用方自己加锁）；没轮到的号也调一次（ran=false），保证每个号恰好一次回调。
func (p *Panel) verifyImportOverwrites(ctx context.Context, list []importAcct, done func(k int, verdict upstream.VerifyVerdict, ran bool)) {
	sem := make(chan struct{}, importVerifyConcurrency)
	var wg sync.WaitGroup
	k := 0
loop:
	for ; k < len(list); k++ {
		// select 在两路都就绪时随机选一路，先判一次 ctx，已结束就一个也不再发。
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		wg.Add(1)
		go func(k int) {
			defer func() { <-sem; wg.Done() }()
			done(k, p.cfg.Upstream.VerifySessionByRefresh(list[k].a), true)
		}(k)
	}
	for ; k < len(list); k++ {
		done(k, upstream.VerifyInconclusive, false)
	}
	wg.Wait()
}

// importFollowUp 导入后顺带签到/激活（幂等；失败仅记日志，不阻断导入）。
func (p *Panel) importFollowUp(ia importAcct) {
	a, uid := ia.a, ia.uid
	if ia.realm == "global" {
		if activated, err := p.cfg.Upstream.GlobalCompleteRegistration(a); err != nil {
			log.Printf("panel: import global 注册激活 uid=%s: %v", uid, err)
		} else if activated {
			log.Printf("panel: import global 注册激活 uid=%s 完成", uid)
		}
		if claimed, err := p.cfg.Upstream.ClaimTrial(a); err != nil {
			log.Printf("panel: import global trial uid=%s: %v", uid, err)
		} else if claimed {
			log.Printf("panel: import global trial uid=%s 已领", uid)
		}
	} else {
		// 企业版 / 静态 API Key 无个人成长体系：CN 签到端点对企业号直接
		// 400 code 10001「企业账号不支持该操作」。跳过签到，但下方余额查询
		// 照常（企业额度走 get-enterprise-user-usage 口径）。
		if !a.SupportsPersonalGrowth() {
			log.Printf("panel: import 跳过签到 uid=%s（企业版/API Key 无个人成长体系）", uid)
		} else if err := p.cfg.Upstream.DailyCheckin(a); err != nil {
			log.Printf("panel: import checkin uid=%s: %v", uid, err)
		}
	}
	if rm, tt, err := p.cfg.Upstream.UserResource(a); err == nil {
		p.cfg.Pool.ReenableIfCredits(uid, rm, tt)
	}
	if ia.isNew {
		p.StartNewAccountTasks(uid)
	}
}

// validImportUID 校验导入 uid 是否可用于拼文件名（同 login.go validUID 口径）。
func validImportUID(uid string) bool {
	if uid == "" || len(uid) > 64 {
		return false
	}
	for _, c := range uid {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// 导入格式归一化
// ---------------------------------------------------------------------------

// nestedCockpit 是 cockpit tools「账号详情」导出的嵌套形态：
//
//	{"account":{"uid":"…","nickname":"…"},"auth":{"accessToken":"…","refreshToken":"…"}}
//
// 同一个导出工具会产出两种形态：批量导出是「顶层数组 + snake_case」，单账号详情
// 导出是上面这种嵌套驼峰。用户不会区分，故在解码处统一，而不是让人手工改写。
type nestedCockpit struct {
	Account struct {
		UID           string `json:"uid"`
		Nickname      string `json:"nickname"`
		EnterpriseID  string `json:"enterpriseId"`
		EnterpriseID2 string `json:"enterprise_id"`
	} `json:"account"`
	Auth struct {
		AccessToken   string `json:"accessToken"`
		AccessToken2  string `json:"access_token"`
		RefreshToken  string `json:"refreshToken"`
		RefreshToken2 string `json:"refresh_token"`
		Domain        string `json:"domain"`
		ExpiresAt     int64  `json:"expiresAt"`
		ExpiresAt2    int64  `json:"expires_at"`
	} `json:"auth"`
}

// decodeCockpitAccounts 把导入 JSON 归一成账号列表。接受：
//   - 顶层数组（批量导出）
//   - 单个扁平对象（蛇形或驼峰）
//   - 单个嵌套对象 {account,auth}（账号详情导出）
//   - 信封 {accounts|data|list|items|results|auths: [...]}
//   - 字典 {"<uid>": {...}}（键即 uid）
//
// 认不出的结构才返回 error（调用方转 400）；认得出但缺字段的条目照旧进主循环
// 记 skipped——错误信息里要能说出是哪一条，不能被解码层吞掉。
func decodeCockpitAccounts(raw []byte) ([]cockpitAccount, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty body")
	}
	switch trimmed[0] {
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		return decodeCockpitItems(items), nil
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, err
		}
		for _, k := range []string{"accounts", "data", "list", "items", "results", "auths"} {
			sub, ok := obj[k]
			if !ok {
				continue
			}
			var items []json.RawMessage
			if err := json.Unmarshal(sub, &items); err == nil {
				return decodeCockpitItems(items), nil
			}
			// 信封的值是**单个账号对象**（用户把单账号详情又包了一层）：
			// 按条目解，但绝不能拿信封键当 uid——见字典分支的说明。
			if acc, ok := decodeCockpitOne(sub); ok {
				return []cockpitAccount{acc}, nil
			}
		}
		if _, ok := obj["account"]; ok {
			return decodeCockpitItems([]json.RawMessage{trimmed}), nil
		}
		if _, ok := obj["auth"]; ok {
			return decodeCockpitItems([]json.RawMessage{trimmed}), nil
		}
		if acc, ok := decodeCockpitOne(trimmed); ok {
			return []cockpitAccount{acc}, nil
		}
		// 字典：{"<uid>": {...}}，键当 uid 兜底
		//
		// 信封名不能当 uid：`{"accounts":{"refresh_token":"r"}}` 是「信封的值是单个
		// 对象」形态，走到这里时 accounts 这个键会命中内层（有 token），兜底就会把
		// 账号的 uid 写成字面量 "accounts"——池里从此多一个格式合法、内容垃圾的号。
		// 信封名本身不是 uid（真实 uid 是手机号/UUID），直接跳过。
		keys := make([]string, 0, len(obj))
		for k := range obj {
			if isCockpitEnvelopeKey(k) {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys) // 稳定顺序，便于前端展示与测试比对
		out := make([]cockpitAccount, 0, len(keys))
		for _, k := range keys {
			acc, ok := decodeCockpitOne(obj[k])
			if !ok {
				continue
			}
			if strings.TrimSpace(acc.UID) == "" {
				acc.UID = k
			}
			out = append(out, acc)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("无法识别的 JSON 结构：既不是账号数组，也不是 {account,auth} 或 {\"<uid>\":{…}}")
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected JSON array or object")
	}
}

// isCockpitEnvelopeKey 报告键名是否是导出工具的信封名（不是 uid）。
func isCockpitEnvelopeKey(k string) bool {
	for _, e := range []string{"accounts", "data", "list", "items", "results", "auths"} {
		if strings.EqualFold(strings.TrimSpace(k), e) {
			return true
		}
	}
	return false
}

// decodeCockpitItems 逐条解码；认不出的条目保留一个空占位，
// 让主循环按「missing required fields」记账，而不是从结果里凭空消失。
func decodeCockpitItems(items []json.RawMessage) []cockpitAccount {
	out := make([]cockpitAccount, 0, len(items))
	for _, it := range items {
		if acc, ok := decodeCockpitOne(it); ok {
			out = append(out, acc)
			continue
		}
		out = append(out, cockpitAccount{})
	}
	return out
}

// decodeCockpitOne 依次尝试：蛇形扁平 → 驼峰扁平 → {account,auth} 嵌套。
// 判据统一是「拿到至少一个 token」：cockpitAccount 的 tag 是蛇形，直接
// Unmarshal 一个驼峰对象会成功但字段全空，不检查就会把有效账号当成空账号。
func decodeCockpitOne(raw json.RawMessage) (cockpitAccount, bool) {
	var a cockpitAccount
	if err := json.Unmarshal(raw, &a); err == nil && (a.AccessToken != "" || a.RefreshToken != "") {
		return a, true
	}
	var f struct {
		UID          string `json:"uid"`
		Nickname     string `json:"nickname"`
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    int64  `json:"expiresAt"`
		Domain       string `json:"domain"`
		EnterpriseID string `json:"enterpriseId"`
		Remark       string `json:"remark"`
		Note         string `json:"note"`
	}
	if err := json.Unmarshal(raw, &f); err == nil && (f.AccessToken != "" || f.RefreshToken != "") {
		a.UID = f.UID
		a.Nickname = f.Nickname
		a.AccessToken = f.AccessToken
		a.RefreshToken = f.RefreshToken
		a.ExpiresAt = f.ExpiresAt
		a.Domain = f.Domain
		a.EnterpriseIDCamel = f.EnterpriseID
		a.Remark = firstNonEmpty(f.Remark, f.Note)
		return a, true
	}
	var n nestedCockpit
	if err := json.Unmarshal(raw, &n); err == nil {
		at := firstNonEmpty(n.Auth.AccessToken, n.Auth.AccessToken2)
		rt := firstNonEmpty(n.Auth.RefreshToken, n.Auth.RefreshToken2)
		if at != "" || rt != "" {
			return cockpitAccount{
				UID:               n.Account.UID,
				Nickname:          n.Account.Nickname,
				EnterpriseIDCamel: firstNonEmpty(n.Account.EnterpriseID, n.Account.EnterpriseID2),
				AccessToken:       at,
				RefreshToken:      rt,
				Domain:            n.Auth.Domain,
				ExpiresAt:         firstNonZero(n.Auth.ExpiresAt, n.Auth.ExpiresAt2),
			}, true
		}
	}
	// 单键 token 兜底：只接受真正的静态 API Key。普通 OAuth access token 单独出现时
	// 无法刷新，主循环会按「missing required fields」拒掉——不该在这里把它当可用凭据
	// 放进来，否则池里会多一个只能在过期前用一次的号。
	if tok := strings.TrimSpace(a.Token); tok != "" {
		if (&auth.Auth{AccessToken: tok}).IsAPIKey() {
			a.AccessToken = tok
			return a, true
		}
	}
	return a, false
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func firstNonZero(v ...int64) int64 {
	for _, n := range v {
		if n != 0 {
			return n
		}
	}
	return 0
}

// normalizeExpiresAtMillis 把 expires_at 统一成毫秒。
// 批量导出是毫秒（≈1.7e12），单账号详情导出是秒（≈1.7e9）。
// 以 1e11 分界：秒制要走 3000 年才到这个数，毫秒制的历史值也远大于它。
func normalizeExpiresAtMillis(v int64) int64 {
	if v <= 0 {
		return 0
	}
	if v < 1e11 {
		return v * 1000
	}
	return v
}

// exportAccount 导出文件里的单个账号（扁平对象，导入侧 decodeCockpitOne 直接吃）。
// 字段顺序即 JSON 输出顺序，保持与旧版逐字节同形（story: 旧脚本按文本对比）。
type exportAccount struct {
	UID          string `json:"uid"`
	Nickname     string `json:"nickname,omitempty"`
	Domain       string `json:"domain,omitempty"`
	Realm        string `json:"realm,omitempty"`
	EnterpriseID string `json:"enterprise_id,omitempty"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"` // 秒（导入侧按 1e11 分界也认毫秒）
	Group        string `json:"group,omitempty"`      // 面板分组标签（随包带走，跨实例迁移不丢）
	Remark       string `json:"remark,omitempty"`     // 面板备注
}

// accountsExport 批量导出账号凭证。
//
//	GET /panel/api/accounts/export[?uids=u1,u2][&format=json|zip]
//
// format=json（缺省）输出 {"accounts":[{uid,nickname,domain,realm,enterprise_id,
// access_token,refresh_token,expires_at,group,remark}]}，与导入同形——导出的文件直接
// 喂给另一个实例的 /panel/api/import/cockpit 就能搬过去。uids 缺省 = 全部；出现未知
// uid 时整体 400，不静默少导（少导一个号比报错更难发现）。
//
// format=zip 每个号一个 workbuddy-001.json，外加 _manifest.tsv（file/uid/nickname/
// realm/group/remark），适合按号分发或归档。
//
// 两个边界：
//   - 这是**凭证转储**（含 refresh_token），只该发给可信的人；面板本身的 api_key 闸是唯一门槛。
//   - 含备注与分组（运维手写的标签，跨实例迁移时跟着走），但**不含**其余运行态（暂停 / 禁用）：
//     那些在 state.json 里，不跟着凭证走，所以导出再导入不会把「已被限流的号」一起带过去。
func (p *Panel) accountsExport(w http.ResponseWriter, r *http.Request) {
	auths, err := auth.LoadDir(p.cfg.AuthDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取 auth_dir 失败："+err.Error())
		return
	}

	q := r.URL.Query()
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "zip" {
		writeErr(w, http.StatusBadRequest, "format 只支持 json 或 zip")
		return
	}

	want := parseUIDList(q["uids"])
	chosen := auths
	if len(want) > 0 {
		byUID := make(map[string]*auth.Auth, len(auths))
		for _, a := range auths {
			byUID[a.UID] = a
		}
		chosen = make([]*auth.Auth, 0, len(want))
		var missing []string
		for _, uid := range want {
			a, ok := byUID[uid]
			if !ok {
				missing = append(missing, uid)
				continue
			}
			chosen = append(chosen, a)
		}
		if len(missing) > 0 {
			writeErr(w, http.StatusBadRequest, "未知 uid: "+strings.Join(missing, ", ")+"（一个都不导出）")
			return
		}
	}

	list := make([]exportAccount, 0, len(chosen))
	for _, a := range chosen {
		item := exportAccount{
			UID:          a.UID,
			Nickname:     a.Nickname,
			Domain:       a.DomainValue(),
			Realm:        a.Realm(),
			EnterpriseID: a.EnterpriseID,
			AccessToken:  a.AccessTokenValue(),
			RefreshToken: a.RefreshTokenValue(),
			ExpiresAt:    a.ExpiresAt,
		}
		// 标签在池里（state.json），不在凭证文件里；池为 nil 时（只做凭证转储的调用方）
		// 退化为不带标签，而不是 panic。
		if p.cfg.Pool != nil {
			if st, ok := p.cfg.Pool.Status(a.UID); ok {
				item.Group = st.Group
				item.Remark = st.Remark
			}
		}
		list = append(list, item)
	}
	// 按 uid 排序：导出的是给人对比/存档的文件，顺序得稳定。
	sort.Slice(list, func(i, j int) bool { return list[i].UID < list[j].UID })

	stamp := cst.Now().Format("20060102-1504")
	if format == "zip" {
		entries := make([]transferEntry, 0, len(list)+1)
		var manifest strings.Builder
		manifest.WriteString("file	uid	nickname	realm	group	remark\n")
		for i, item := range list {
			name := fmt.Sprintf("workbuddy-%03d.json", i+1)
			body, err := json.Marshal(item)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "encode account: "+err.Error())
				return
			}
			entries = append(entries, transferEntry{name: name, data: body})
			fmt.Fprintf(&manifest, "%s	%s	%s	%s	%s	%s\n",
				name, tsvField(item.UID), tsvField(item.Nickname), tsvField(item.Realm),
				tsvField(item.Group), tsvField(item.Remark))
		}
		entries = append(entries, transferEntry{name: "_manifest.tsv", data: []byte(manifest.String())})
		data, err := buildTransferZip(entries)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "build zip: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="wb2api-accounts-`+stamp+`.zip"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	w.Header().Set("Content-Disposition", `attachment; filename="wb2api-accounts-`+stamp+`.json"`)
	writeJSON(w, http.StatusOK, map[string]any{"accounts": list})
}

// tsvField 把制表/换行替换成空格：_manifest.tsv 靠 	 切列，值里带分隔符会错行。
func tsvField(s string) string {
	return strings.NewReplacer("	", " ", "\r", " ", "\n", " ").Replace(s)
}

// parseUIDList 解析 uids 查询参数：重复参数与逗号串都认，去重并保序。
func parseUIDList(values []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			uid := strings.TrimSpace(part)
			if uid == "" || seen[uid] {
				continue
			}
			seen[uid] = true
			out = append(out, uid)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 账号搬运：ZIP 编解码 / 限额 / 批次备份与回滚
// ---------------------------------------------------------------------------

// 与上游 WB_TRANSFER_LIMITS 同口径。超限在解码阶段就拒绝，不先解到内存再判——
// ZIP 的 UncompressedSize64 可以是谎报值，所以每条读取还要再过 io.LimitReader。
const (
	wbTransferInputBytes  = 4 << 20
	wbTransferExpandedMax = 16 << 20
	wbTransferJSONBytes   = 256 << 10
	wbTransferEntriesMax  = 256
	wbTransferAccountsMax = 128
	wbTransferFilesMax    = 32

	transferBackupListMax = 20
)

// wbTransferLimitsView 把限额透出给前端：超限提示要能说出是哪一道闸。
func wbTransferLimitsView() map[string]int64 {
	return map[string]int64{
		"input_bytes": wbTransferInputBytes, "expanded_bytes": wbTransferExpandedMax,
		"json_bytes": wbTransferJSONBytes, "entries": wbTransferEntriesMax,
		"accounts": wbTransferAccountsMax, "files": wbTransferFilesMax,
	}
}

// transferEntry 一份待解码的 JSON 文档；name 只用于报错与 ZIP 内文件名。
type transferEntry struct {
	name string
	data []byte
}

// isZipBytes 判定 ZIP（不看扩展名：用户把 zip 改名为 .json 的情况真实存在）。
func isZipBytes(raw []byte) bool {
	return len(raw) >= 4 && bytes.Equal(raw[:4], []byte("PK\x03\x04"))
}

// readTransferFiles 把 multipart 的 file 字段解成 JSON 文档列表。
// 总输入 / 单文件 / ZIP 条目数三道闸在这里；账号数上限在 importCockpit 里按解码结果判。
func readTransferFiles(headers []*multipart.FileHeader) ([]transferEntry, error) {
	if len(headers) > wbTransferFilesMax {
		return nil, fmt.Errorf("一次最多导入 %d 个文件", wbTransferFilesMax)
	}
	var out []transferEntry
	var total int64
	for _, fh := range headers {
		f, err := fh.Open()
		if err != nil {
			return nil, fmt.Errorf("打开 %s: %w", fh.Filename, err)
		}
		raw, err := io.ReadAll(io.LimitReader(f, wbTransferInputBytes+1))
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: 读取失败: %w", fh.Filename, err)
		}
		if int64(len(raw)) > wbTransferInputBytes {
			return nil, fmt.Errorf("%s: 单个文件超过 4 MiB", fh.Filename)
		}
		total += int64(len(raw))
		if total > wbTransferInputBytes {
			return nil, fmt.Errorf("导入文件总大小超过 4 MiB，请分批导入")
		}
		if isZipBytes(raw) || strings.EqualFold(filepath.Ext(fh.Filename), ".zip") {
			list, err := readTransferArchive(raw)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", fh.Filename, err)
			}
			for _, e := range list {
				e.name = fh.Filename + ":" + e.name // 报错能指到「哪个压缩包里的哪个成员」
				out = append(out, e)
			}
			continue
		}
		out = append(out, transferEntry{name: fh.Filename, data: raw})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("没有可导入的文件")
	}
	if len(out) > wbTransferEntriesMax {
		return nil, fmt.Errorf("导入条目超过 %d 个", wbTransferEntriesMax)
	}
	return out, nil
}

// validTransferName 拒绝绝对路径、反斜杠、控制字符与 "."/".." 段。
// 本仓从不把 ZIP 成员解到磁盘（只读进内存），这里仍按「会落盘」的标准收紧：
// 报错文案与后续若有人加缓存落盘时都不至于变成路径穿越。
func validTransferName(name string) bool {
	if name == "" || len(name) > 240 || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// readTransferArchive 在内存里解 ZIP。只接受 .json 成员；目录项跳过；
// 符号链接直接拒绝（archive/zip 会把链接目标当内容读出，不能当账号 JSON 用）。
func readTransferArchive(raw []byte) ([]transferEntry, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("ZIP 格式不正确: %w", err)
	}
	if len(zr.File) == 0 {
		return nil, fmt.Errorf("ZIP 是空的")
	}
	if len(zr.File) > wbTransferEntriesMax {
		return nil, fmt.Errorf("ZIP 条目超过 %d 个", wbTransferEntriesMax)
	}
	seen := map[string]bool{}
	var out []transferEntry
	var expanded uint64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s: 不接受符号链接", f.Name)
		}
		if !validTransferName(f.Name) {
			return nil, fmt.Errorf("%s: ZIP 内路径不合法", f.Name)
		}
		key := strings.ToLower(f.Name)
		if seen[key] {
			return nil, fmt.Errorf("%s: ZIP 内有重名成员", f.Name)
		}
		seen[key] = true
		if !strings.HasSuffix(key, ".json") {
			continue // _manifest.tsv 等随包文件忽略
		}
		if f.UncompressedSize64 > wbTransferJSONBytes {
			return nil, fmt.Errorf("%s: 单个 JSON 超过 256 KiB", f.Name)
		}
		expanded += f.UncompressedSize64
		if expanded > wbTransferExpandedMax {
			return nil, fmt.Errorf("ZIP 解包后超过 16 MiB")
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("%s: 解压失败: %w", f.Name, err)
		}
		data, err := io.ReadAll(io.LimitReader(rc, wbTransferJSONBytes+1))
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: 解压失败（CRC 或数据损坏）: %w", f.Name, err)
		}
		if len(data) > wbTransferJSONBytes {
			return nil, fmt.Errorf("%s: 单个 JSON 超过 256 KiB", f.Name)
		}
		out = append(out, transferEntry{name: f.Name, data: data})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ZIP 内没有 JSON 文件")
	}
	return out, nil
}

// buildTransferZip 只在内存里拼包，供导出使用。
func buildTransferZip(entries []transferEntry) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		if !validTransferName(e.name) {
			return nil, fmt.Errorf("导出文件名不合法: %q", e.name)
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: cst.Now()})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---------------------------------------------------------------------------
// 批次备份 / 回滚
// ---------------------------------------------------------------------------

var transferBackupIDRe = regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{8}$`)

type transferBackupManifest struct {
	SchemaVersion int                   `json:"schema_version"`
	ID            string                `json:"id"`
	CreatedAt     string                `json:"created_at"`
	Operation     string                `json:"operation"`
	RolledBack    bool                  `json:"rolled_back,omitempty"`
	RolledBackAt  string                `json:"rolled_back_at,omitempty"`
	Entries       []transferBackupEntry `json:"entries"`
}

type transferBackupEntry struct {
	UID     string `json:"uid"`
	File    string `json:"file"` // 只有 basename，回滚时与 AuthDir 拼接
	Existed bool   `json:"existed"`
	Backup  string `json:"backup,omitempty"` // 备份目录内的 .bin 名

	// 运行态快照：commit 里的 Revive 会清暂停/禁用，SetGroup/SetRemark 会改标签，
	// 回滚要把这些一起还原。冷却剩余时间与熔断计数不还原（见「已知边界」）。
	HadState       bool   `json:"had_state,omitempty"`
	Paused         bool   `json:"paused,omitempty"`
	Disabled       bool   `json:"disabled,omitempty"`
	DisabledReason string `json:"disabled_reason,omitempty"`
	Group          string `json:"group,omitempty"`
	Remark         string `json:"remark,omitempty"`
}

// transferBackupItem 建备份前的单条账号快照（manifest 的输入）。
type transferBackupItem struct {
	UID            string
	File           string
	HadState       bool
	Paused         bool
	Disabled       bool
	DisabledReason string
	Group          string
	Remark         string
}

// transferBackupRoot 默认与 auth_dir 同级。auth_dir 是相对路径（parent="."）、
// 或直接挂在根上（parent="/"）时，同级目录会落到工作目录 / 根目录，退回
// auth_dir 内的隐藏目录；LoadDir 只扫顶层 *.json，不会把子目录当账号。
func (p *Panel) transferBackupRoot() string {
	dir := filepath.Clean(p.cfg.AuthDir)
	parent := filepath.Dir(dir)
	if dir == "" || dir == "." || dir == string(filepath.Separator) || parent == "." || parent == dir || parent == string(filepath.Separator) {
		return filepath.Join(dir, ".transfer-backups")
	}
	return filepath.Join(parent, "account-transfer-backups")
}

// transferBackupItemFor 拍一份写盘前的账号快照：文件只管 basename，
// 运行态从池里取（池里没有 = 这是本次新建的号，回滚时删除）。
func (p *Panel) transferBackupItemFor(ia importAcct) transferBackupItem {
	it := transferBackupItem{UID: ia.uid, File: filepath.Base(ia.a.FilePath)}
	if st, ok := p.cfg.Pool.Status(ia.uid); ok {
		it.HadState = true
		it.Paused = st.Paused
		it.Disabled = st.Disabled
		it.DisabledReason = st.DisabledReason
		it.Group = st.Group
		it.Remark = st.Remark
	}
	return it
}

// createTransferBackup 在建任何备份文件前不写账号；中途失败删掉半成品目录并返回错误，
// 调用方据此中止整次导入（宁可不导，也不留「写了一半又没有原件」的状态）。
func (p *Panel) createTransferBackup(op string, items []transferBackupItem) (*transferBackupManifest, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("没有需要备份的账号")
	}
	root := p.transferBackupRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	id := cst.Now().Format("20060102-150405") + "-" + hex.EncodeToString(rnd[:])
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }

	m := &transferBackupManifest{
		SchemaVersion: 1, ID: id, CreatedAt: cst.Now().Format(time.RFC3339), Operation: op,
	}
	for i, it := range items {
		if !validTransferName(it.File) || strings.Contains(it.File, "/") {
			cleanup()
			return nil, fmt.Errorf("uid=%s: 备份文件名不合法: %q", it.UID, it.File)
		}
		be := transferBackupEntry{
			UID: it.UID, File: it.File,
			HadState: it.HadState, Paused: it.Paused, Disabled: it.Disabled,
			DisabledReason: it.DisabledReason, Group: it.Group, Remark: it.Remark,
		}
		src := filepath.Join(p.cfg.AuthDir, it.File)
		raw, err := os.ReadFile(src)
		switch {
		case err == nil:
			be.Existed = true
			be.Backup = fmt.Sprintf("%03d.bin", i)
			if err := safefile.Write(filepath.Join(dir, be.Backup), raw, 0o600); err != nil {
				cleanup()
				return nil, fmt.Errorf("uid=%s: 备份凭据失败: %w", it.UID, err)
			}
		case os.IsNotExist(err):
			// 新号：没有原件可留
		default:
			// 同路径被目录占着（杂项 / 损坏的部署）时没有凭据可备份，
			// 按「不存在」处理；其它读错误（权限等）仍然中止整批。
			if fi, statErr := os.Stat(src); statErr == nil && fi.IsDir() {
				break
			}
			cleanup()
			return nil, fmt.Errorf("uid=%s: 读取原凭据失败: %w", it.UID, err)
		}
		m.Entries = append(m.Entries, be)
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := safefile.Write(filepath.Join(dir, "manifest.json"), body, 0o600); err != nil {
		cleanup()
		return nil, err
	}
	return m, nil
}

// loadTransferBackup 读一个批次的 manifest。id 已经过格式校验，这里再挡一次
// 目录穿越（regexy 只是第一道，拼接前仍按「只允许字母数字与短横线」判）。
func (p *Panel) loadTransferBackup(id string) (*transferBackupManifest, string, error) {
	if !transferBackupIDRe.MatchString(id) {
		return nil, "", fmt.Errorf("invalid backup_id")
	}
	dir := filepath.Join(p.transferBackupRoot(), id)
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, "", err
	}
	var m transferBackupManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", fmt.Errorf("备份清单损坏: %w", err)
	}
	if m.ID != id {
		return nil, "", fmt.Errorf("备份清单与目录不一致")
	}
	return &m, dir, nil
}

// transferBackups 列出批次备份的元数据（永不返回备份内容）。
//
//	GET /panel/api/accounts/transfer/backups
func (p *Panel) transferBackups(w http.ResponseWriter, r *http.Request) {
	type row struct {
		BackupID   string `json:"backup_id"`
		Operation  string `json:"operation"`
		CreatedAt  string `json:"created_at"`
		Accounts   int    `json:"accounts"`
		RolledBack bool   `json:"rolled_back"`
	}
	rows := make([]row, 0, transferBackupListMax)
	ents, err := os.ReadDir(p.transferBackupRoot())
	if err != nil && !os.IsNotExist(err) {
		writeErr(w, http.StatusInternalServerError, "读取备份目录失败："+err.Error())
		return
	}
	for _, ent := range ents {
		if !ent.IsDir() || !transferBackupIDRe.MatchString(ent.Name()) {
			continue
		}
		m, _, err := p.loadTransferBackup(ent.Name())
		if err != nil {
			continue
		}
		rows = append(rows, row{
			BackupID: m.ID, Operation: m.Operation, CreatedAt: m.CreatedAt,
			Accounts: len(m.Entries), RolledBack: m.RolledBack,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].BackupID > rows[j].BackupID })
	if len(rows) > transferBackupListMax {
		rows = rows[:transferBackupListMax]
	}
	writeJSON(w, http.StatusOK, map[string]any{"backups": rows})
}

// transferRollback 按 backup_id 把一批导入还原：凭据文件、池成员与分组/备注。
//
//	POST /panel/api/accounts/transfer/rollback  {"backup_id":"20261209-153012-1a2b3c4d"}
//
// 已知边界：暂停/禁用/分组/备注还原，冷却剩余时间与熔断计数不还原（那些是时间衰减量，
// 按「回滚那一刻」重新起算不会比原来更差）；同一批次重复回滚返回 409。
func (p *Panel) transferRollback(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BackupID string `json:"backup_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	id := strings.TrimSpace(req.BackupID)
	if !transferBackupIDRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "backup_id 格式不正确")
		return
	}
	m, dir, err := p.loadTransferBackup(id)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, http.StatusNotFound, "备份不存在："+id)
			return
		}
		writeErr(w, http.StatusInternalServerError, "读取备份失败："+err.Error())
		return
	}
	if m.RolledBack {
		writeErr(w, http.StatusConflict, "该批次已回滚过："+id)
		return
	}

	restored, removed := 0, 0
	var errs []string
	for _, e := range m.Entries {
		if !validImportUID(e.UID) || e.File != filepath.Base(e.File) || !validTransferName(e.File) {
			errs = append(errs, fmt.Sprintf("%s: 备份条目字段不合法", e.UID))
			continue
		}
		target := filepath.Join(p.cfg.AuthDir, e.File)
		if !e.Existed {
			// 本次新建的号：回滚 = 出池 + 删文件
			if a := p.cfg.Pool.Remove(e.UID); a != nil && a.FilePath != "" {
				target = a.FilePath
			}
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Sprintf("%s: 删除凭据失败: %v", e.UID, err))
				continue
			}
			removed++
			continue
		}
		if e.Backup == "" || e.Backup != filepath.Base(e.Backup) || !validTransferName(e.Backup) {
			errs = append(errs, fmt.Sprintf("%s: 备份文件名不合法", e.UID))
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Backup))
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: 读取备份失败: %v", e.UID, err))
			continue
		}
		if err := safefile.Write(target, raw, 0o600); err != nil {
			errs = append(errs, fmt.Sprintf("%s: 还原凭据失败: %v", e.UID, err))
			continue
		}
		a, err := auth.Parse(raw)
		if err != nil {
			// 文件已经还原成功，只是这次没法立刻回到内存池；下次 reload 会捡回来。
			errs = append(errs, fmt.Sprintf("%s: 凭据文件已还原，但入库失败（下次 reload 会重试）: %v", e.UID, err))
			restored++
			continue
		}
		a.FilePath = target
		p.cfg.Pool.Add(a)
		// 运行态按备份快照还原：标签无论空不空都写回（备份里是空就说明原来是空）。
		p.cfg.Pool.SetGroup(e.UID, e.Group)
		p.cfg.Pool.SetRemark(e.UID, e.Remark)
		if e.Paused {
			p.cfg.Pool.Pause(e.UID)
		} else {
			p.cfg.Pool.Resume(e.UID)
		}
		if e.Disabled {
			p.cfg.Pool.Disable(e.UID, e.DisabledReason)
		} else {
			p.cfg.Pool.ReviveDisabled(e.UID)
		}
		restored++
	}

	if len(errs) > 0 {
		// 有失败就先不标记已回滚：修好（比如补文件权限）可以再打一次。
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "backup_id": id, "restored": restored, "removed": removed, "errors": errs,
		})
		return
	}
	m.RolledBack = true
	m.RolledBackAt = cst.Now().Format(time.RFC3339)
	// 标记没写成功时磁盘上仍是「未回滚」：重试会把旧凭据再写回、覆盖期间的新凭据。
	// 回滚动作本身已完成，所以 ok 仍为 true，但必须把风险带回给调用方。
	markWarn := ""
	if body, err := json.MarshalIndent(m, "", "  "); err != nil {
		markWarn = fmt.Sprintf("已回滚，但回滚标记序列化失败: %v", err)
	} else if err := safefile.Write(filepath.Join(dir, "manifest.json"), body, 0o600); err != nil {
		markWarn = fmt.Sprintf("已回滚，但回滚标记落盘失败（重试会覆盖新凭据，请先修好磁盘再动）: %v", err)
	}
	if markWarn != "" {
		log.Printf("WARN: panel: 回滚 uid 批次 %s 已执行，但标记落盘失败: %s", id, markWarn)
	}
	log.Printf("panel: transfer rollback backup=%s restored=%d removed=%d", id, restored, removed)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "backup_id": id, "restored": restored, "removed": removed, "warning": markWarn,
	})
}
