package ratelimit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
)

// LimitEvent 是一次真实限流命中的可核对快照。
//
// 为什么不在 6004 时只记一条冷却：冷却只能回答「什么时候恢复」，回答不了
// 「触发时这个号在这个模型上已经用了多少」。运营把 200M 写高了、上游 197M
// 就 6004 时，真正有用的是触发时的窗口累计，而不是一个笼统的「吃紧」。
//
// Tokens/Credits 是**网关本地账本在触发时刻的窗口累计**，不是上游内部计数器；
// 上游 6004 响应本身通常没有 usage，所以不能把这次失败请求当成一次有 token 的
// 成功请求。CreditSamples=0 表示没有观测到积分样本，页面必须显示「—」。
type LimitEvent struct {
	At            time.Time `json:"at"`
	Realm         string    `json:"realm,omitempty"`
	UID           string    `json:"uid,omitempty"`
	Model         string    `json:"model"`
	Source        string    `json:"source"`          // upstream_6004 | upstream_429 | local_quota | local_hold | pool_credit
	Scope         string    `json:"scope,omitempty"` // account = 单号窗口；pool = 池级窗口
	Count         int       `json:"count,omitempty"` // 同一 key 在合并窗口内累计触发次数
	Tokens        int64     `json:"tokens,omitempty"`
	Credits       float64   `json:"credits,omitempty"`
	CreditSamples int64     `json:"credit_samples,omitempty"`
	Requests      int64     `json:"requests,omitempty"`
	UpstreamCode  int       `json:"upstream_code,omitempty"`
	ResetAt       time.Time `json:"reset_at,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	RequestID     string    `json:"request_id,omitempty"`
}

const (
	limitEventsVersion = 1
	maxLimitEvents     = 300
	// limitEventMergeWindow：同一 (realm, uid, model, source) 在这段时间内
	// 只更新已有事件，避免 hold / 本地全满按请求刷屏并把 6004 快照挤掉。
	limitEventMergeWindow = 5 * time.Minute
	// 合并更新不必每个请求都落盘；最多每 30 秒写一次，进程崩溃最多丢这半分钟
	// 的计数增量，但不会把 6004 快照挤掉。
	limitEventSaveEvery = 30 * time.Second
	limitEventReasonMax = 200
)

// 事件来源是 JSON 契约的一部分，集中在这里，避免 handler / view / 前端各写一份。
const (
	LimitSourceUpstream6004 = "upstream_6004"
	LimitSourceUpstream429  = "upstream_429"
	LimitSourceLocalQuota   = "local_quota"
	LimitSourceLocalHold    = "local_hold"
	LimitSourcePoolCredit   = "pool_credit"

	// AccountLimitSourceLocalTokens 是账号行（不是事件）的来源标签。
	AccountLimitSourceLocalTokens = "local_tokens"
)

const (
	LimitEventScopeAccount = "account"
	LimitEventScopePool    = "pool"
)

type limitEventFile struct {
	Version int          `json:"version"`
	Events  []LimitEvent `json:"events"`
}

// loadLimitEvents 读取事件账本；坏文件只记错误并返回空表，不能让限流页起不来。
func loadLimitEvents(path string) ([]LimitEvent, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var f limitEventFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("解析限流事件账本: %w", err)
	}
	if len(f.Events) > maxLimitEvents {
		f.Events = f.Events[len(f.Events)-maxLimitEvents:]
	}
	return f.Events, nil
}

func saveLimitEvents(path string, events []LimitEvent) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if len(events) > maxLimitEvents {
		events = events[len(events)-maxLimitEvents:]
	}
	raw, err := json.MarshalIndent(limitEventFile{Version: limitEventsVersion, Events: events}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		// MkdirAll 不会收紧已存在目录的权限；状态目录统一 0700。
		_ = os.Chmod(dir, 0o700)
	}
	return safefile.WriteKeep(path, raw, 0o600)
}

// RecordLimitEvent 追加或合并一条限流事件。同一 (realm, uid, model, source)
// 在 limitEventMergeWindow 内只更新已有行，避免 hold / 本地全满按请求刷屏，
// 把真正需要留存的 6004 快照挤出 300 条上限。事件账本只保留最近
// maxLimitEvents 条；写盘失败不阻断请求路径，错误通过 Tracker.Err 暴露给页面。
func (t *Tracker) RecordLimitEvent(ev LimitEvent) {
	if t == nil || strings.TrimSpace(ev.Source) == "" {
		return
	}
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	ev.Realm = normalizeRealm(ev.Realm)
	ev.Model = strings.TrimSpace(ev.Model)
	if ev.Model == "" {
		return
	}
	if ev.Count < 1 {
		ev.Count = 1
	}
	// 上游 body 可能很长，而 /panel/api/model_limits 每 5 秒全量拉一次；
	// 在落账边界统一截断，避免把原始错误体反复推给面板。
	ev.Reason = logfmt.Truncate(ev.Reason, limitEventReasonMax)

	t.mu.Lock()
	merged := false
	for i := len(t.events) - 1; i >= 0; i-- {
		prev := &t.events[i]
		if !sameLimitEventKey(*prev, ev) {
			continue
		}
		delta := ev.At.Sub(prev.At)
		if delta < 0 {
			delta = -delta
		}
		if delta > limitEventMergeWindow {
			continue
		}
		if prev.Count < 1 {
			prev.Count = 1
		}
		prev.Count += ev.Count
		prev.At = ev.At
		prev.Realm = ev.Realm
		prev.UID = ev.UID
		prev.Model = ev.Model
		prev.Source = ev.Source
		prev.Scope = ev.Scope
		prev.Tokens = ev.Tokens
		prev.Credits = ev.Credits
		prev.CreditSamples = ev.CreditSamples
		prev.Requests = ev.Requests
		prev.UpstreamCode = ev.UpstreamCode
		prev.ResetAt = ev.ResetAt
		prev.Reason = ev.Reason
		prev.RequestID = ev.RequestID
		merged = true
		break
	}
	if !merged {
		t.events = append(t.events, ev)
	}
	if len(t.events) > maxLimitEvents {
		t.events = t.events[len(t.events)-maxLimitEvents:]
	}
	saveDelta := ev.At.Sub(t.lastEventAt)
	if saveDelta < 0 {
		saveDelta = -saveDelta
	}
	saveNeeded := !merged || t.lastEventAt.IsZero() || saveDelta >= limitEventSaveEvery
	events := append([]LimitEvent(nil), t.events...)
	t.mu.Unlock()

	if !saveNeeded {
		return
	}
	if err := saveLimitEvents(t.cfg.EventPath, events); err != nil {
		t.mu.Lock()
		t.lastErr = fmt.Errorf("保存限流事件账本: %w", err)
		t.mu.Unlock()
		t.logf("模型限流映射：保存限流事件账本失败: %v", err)
		return
	}
	t.mu.Lock()
	if t.lastEventAt.IsZero() || ev.At.After(t.lastEventAt) {
		t.lastEventAt = ev.At
	}
	t.mu.Unlock()
}

func sameLimitEventKey(a, b LimitEvent) bool {
	return normalizeRealm(a.Realm) == normalizeRealm(b.Realm) &&
		strings.EqualFold(strings.TrimSpace(a.UID), strings.TrimSpace(b.UID)) &&
		strings.EqualFold(strings.TrimSpace(a.Model), strings.TrimSpace(b.Model)) &&
		a.Source == b.Source
}

// Events 返回最近的事件（新事件在前），供面板和导出读取。
func (t *Tracker) Events() []LimitEvent {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	out := append([]LimitEvent(nil), t.events...)
	t.mu.Unlock()
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// UsageSnapshot 返回某账号某模型当前窗口的累计用量。事件记录和页面
// 「触发时已用」共用这一份口径，避免各自读一遍桶导致数字对不上。
func (t *Tracker) UsageSnapshot(realm, uid, model string) UsageRow {
	if t == nil || t.cfg.Deps.Usage == nil {
		return UsageRow{}
	}
	window := int64(DefaultWindowSec)
	if row, ok := t.RowOf(realm, model); ok && row.WindowSec > 0 {
		window = row.WindowSec
	}
	var out UsageRow
	for _, r := range t.cfg.Deps.Usage(time.Duration(window) * time.Second) {
		if normalizeRealm(r.Realm) != normalizeRealm(realm) ||
			!strings.EqualFold(strings.TrimSpace(r.UID), strings.TrimSpace(uid)) ||
			!strings.EqualFold(strings.TrimSpace(r.Model), strings.TrimSpace(model)) {
			continue
		}
		out.Tokens += r.Tokens
		out.Requests += r.Requests
		out.Errors += r.Errors
		out.Credits += r.Credits
		out.CreditSamples += r.CreditSamples
		if !r.FirstAt.IsZero() && (out.FirstAt.IsZero() || r.FirstAt.Before(out.FirstAt)) {
			out.FirstAt = r.FirstAt
		}
	}
	return out
}

// SetAccountQuota 只改某个账号在某模型上的 token 例外，不碰该层其它字段。
// 这是 P2「建议配额一键应用」的后端入口：只写一条 AccountOverride，源/窗口/
// 链等策略原样保留。quota<=0 表示删除该账号例外，回到继承值。
func (t *Tracker) SetAccountQuota(realm, model, uid string, quota int64) (Policy, error) {
	if t == nil {
		return DefaultPolicy(), fmt.Errorf("模型限流映射未启用")
	}
	t.opMu.Lock()
	defer t.opMu.Unlock()
	realm = normalizeRealm(realm)
	model = strings.TrimSpace(model)
	uid = strings.TrimSpace(uid)
	if realm == "" || model == "" || uid == "" {
		return t.Policy(), fmt.Errorf("域、模型、uid 都不能为空")
	}
	if quota < 0 {
		return t.Policy(), fmt.Errorf("账号配额不能为负")
	}

	p := t.Policy()
	want := NormalizeOverride(ModelLimit{Realm: realm, Model: model})
	for i := range p.Overrides {
		if !sameScope(p.Overrides[i], want) {
			continue
		}
		cur := p.Overrides[i]
		out := make([]AccountOverride, 0, len(cur.AccountOverrides)+1)
		replaced := false
		for _, ov := range cur.AccountOverrides {
			if strings.EqualFold(strings.TrimSpace(ov.UID), uid) {
				if quota > 0 {
					ov.Token = quota
					out = append(out, ov)
				}
				replaced = true
				continue
			}
			out = append(out, ov)
		}
		if quota > 0 && !replaced {
			out = append(out, AccountOverride{UID: uid, Token: quota})
		}
		p.Overrides[i].AccountOverrides = out
		return t.save(p)
	}
	if quota <= 0 {
		return p, nil
	}
	p.Overrides = append(p.Overrides, NormalizeOverride(ModelLimit{
		Realm:            realm,
		Model:            model,
		AccountOverrides: []AccountOverride{{UID: uid, Token: quota}},
	}))
	return t.save(p)
}
