// cachestat-analyze 离线分析请求日志归档（requests-*.jsonl），用与线上
// internal/cachestat 相同的采样与估算逻辑，给出每个模型的缓存有效期建议值。
//
// 用法：
//
//	go run ./cmd/cachestat-analyze requests-2026-12-01.jsonl requests-2026-12-02.jsonl
//	go run ./cmd/cachestat-analyze -window 0 -min-samples 20 requests-*.jsonl
//
// 日志必须是网关请求归档（data/request-logs/requests-YYYY-MM-DD*.jsonl），
// 每行一个 reqlog.Event JSON；控制台文本日志不含缓存 token 与会话键，无法分析。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/cachestat"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

func main() {
	window := flag.Duration("window", 72*time.Hour, "统计窗口：只用末尾时刻前这段时间内的样本（0 = 全部）")
	minSamples := flag.Int("min-samples", 20, "建议值所需的最少有效样本")
	globalTTL := flag.Duration("global-ttl", 30*time.Minute, "当前全局 TTL（用于「无失效样本时不下调」判断）")
	byAccount := flag.Bool("pair-by-account", false, "日志缺 conversation_key（旧版网关）时按账号配对，仅单会话/单账号场景准确")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "用法: cachestat-analyze [flags] requests-*.jsonl ...")
		flag.PrintDefaults()
		os.Exit(2)
	}

	var events []reqlog.Event
	bad := 0
	for _, path := range flag.Args() {
		n, b, err := readEvents(path, &events)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取 %s: %v\n", path, err)
			os.Exit(1)
		}
		bad += b
		if n == 0 {
			fmt.Fprintf(os.Stderr, "提示: %s 没有解析出请求事件（不是 requests-*.jsonl 归档？）\n", path)
		}
	}
	if len(events) == 0 {
		fmt.Fprintln(os.Stderr, "没有可解析的请求事件")
		os.Exit(1)
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Time.Before(events[j].Time) })
	end := events[len(events)-1].Time
	win := *window
	winLabel := fmtDur(win)
	if win <= 0 {
		win = time.Duration(1<<62 - 1)
		winLabel = "全部"
	}

	tn := cachestat.New(cachestat.Config{
		Path: "",
		Settings: func() cachestat.Settings {
			return cachestat.Settings{
				SmartTTL:               false, // 只统计，不自动应用
				GlobalTTL:              *globalTTL,
				AutoInterval:           time.Hour,
				EvalInterval:           time.Hour,
				SampleWindow:           win,
				MinSamples:             *minSamples,
				ChangeThresholdPercent: 20,
			}
		},
		Now: func() time.Time { return end },
	})
	for _, e := range events {
		if *byAccount && e.ConversationKey == "" && e.Account != "" {
			e.ConversationKey = "acct:" + e.Account
		}
		tn.Observe(e)
	}
	snap := tn.Snapshot()

	fmt.Printf("事件 %d 条（跳过无法解析 %d 行），时间 %s ~ %s，统计窗口 %s\n",
		len(events), bad, fmtTime(events[0].Time), fmtTime(end), winLabel)
	fmt.Printf("最少有效样本 %d，全局 TTL %s\n\n", *minSamples, fmtDur(*globalTTL))
	fmt.Printf("%-34s %8s %8s %8s %10s %10s %10s  %s\n", "模型", "有效", "失效", "短间隔", "有效最大", "失效P25", "建议TTL", "说明")
	for _, m := range snap.Models {
		sug := "—"
		note := ""
		if m.SuggestionMs > 0 {
			sug = fmtDur(time.Duration(m.SuggestionMs) * time.Millisecond)
			if m.HasUpper {
				note = "有失效上界"
			} else {
				note = "仅下界（无失效样本）"
			}
		} else if m.Insufficient != "" {
			note = m.Insufficient
		}
		up := "—"
		if m.HasUpper {
			up = fmtDur(time.Duration(m.InvalidP25Ms) * time.Millisecond)
		}
		fmt.Printf("%-34s %8d %8d %8d %10s %10s %10s  %s\n",
			m.Model, m.ValidSamples, m.InvalidSamples, m.ActiveValidSamples,
			fmtDur(time.Duration(m.ValidMaxMs)*time.Millisecond), up, sug, note)
	}
	if len(snap.Models) == 0 {
		fmt.Println("（没有模型样本：日志里缺少成功请求、缓存 token 或会话键）")
	}
	fmt.Println("\n说明：只统计间隔 ≥5 分钟、prompt ≥10K token 的空闲样本；建议值 = 最长命中×1.2，比最长命中还晚的失效样本≥5 时以 P25×0.9 封顶；无上界时低于当前 TTL 不调整。")
}

func readEvents(path string, out *[]reqlog.Event) (n, bad int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e reqlog.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			bad++
			continue
		}
		if e.Time.IsZero() {
			bad++
			continue
		}
		*out = append(*out, e)
		n++
	}
	return n, bad, sc.Err()
}

func fmtDur(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	if d < 48*time.Hour {
		d = d.Round(time.Minute)
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		if h > 0 {
			return fmt.Sprintf("%dh%dm", h, m)
		}
		return fmt.Sprintf("%dm", m)
	}
	days := float64(d) / float64(24*time.Hour)
	return fmt.Sprintf("%.1fd", days)
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
