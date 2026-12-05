// streak_extras.go 新手礼包 / 连登 heatmap / 补签卡 API（growth / billing 域的增补接口）。
//
// 原 blackcat.go：夜猫子 black_cat 已从上游下架，任务链与排程一并删除。
package upstream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// ClaimGift 领取新手礼包（每号一次，已领返回业务错误）。
func (c *Client) ClaimGift(a *auth.Auth) (int64, error) {
	data, err := c.billingJSON(a, http.MethodPost, "/billing/meter/claim-gift", map[string]any{})
	if err != nil {
		return 0, err
	}
	var resp struct {
		Credit int64 `json:"credit"`
	}
	_ = json.Unmarshal(data, &resp)
	return resp.Credit, nil
}

// makeupLaunchFloor 官方成长中心活动起始日（AllTasksPage.canMakeup 的硬地板）：
// 任何补签日期都不得早于这天，与 launch_date 取大。
const makeupLaunchFloor = "2026-06-17"

// makeupDate 校验 YYYY-MM-DD 并原样返回；格式不对返回 false（调用方停止，不猜）。
func makeupDate(s string) (string, bool) {
	if len(s) != 10 {
		return "", false
	}
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return "", false
	}
	return s, true
}

// HeatmapBrokenDates 返回可补签的断登日期（升序）。
//
// 窗口对齐官方 canMakeup：同一自然月、今天之前、不早于
// max(月初, launch_date, makeupLaunchFloor)，且**不在 streak.makeup_dates 里**。
// makeup_dates 是已补登历史，用作待办清单会重复提交最近断点，被上游拒绝后
// 还会按「拒绝即停」把真正可补的更早断点一起挡掉。
// score==0 同时表示「漏签」和「账号还不存在」，所以下界只能靠 launch_date 收窄，
// 剩下的边界仍由 UseMakeupCard 的拒绝兜底（UseMakeupCard 语义不变）。
// today 取响应里的服务端日期，不读宿主机时钟。
// full 为 nil / launch_date 缺失 / makeup_dates 格式异常 → 返回错误，一张卡都不花。
func (c *Client) HeatmapBrokenDates(a *auth.Auth, full *StreakFull) ([]string, error) {
	if full == nil {
		return nil, fmt.Errorf("heatmap: 缺少连登状态，无法确定补签窗口")
	}
	launch, ok := makeupDate(strings.TrimSpace(full.LaunchDate))
	if !ok {
		return nil, fmt.Errorf("heatmap: launch_date 缺失或格式无效（%q），不猜补签窗口", full.LaunchDate)
	}
	madeUp := make(map[string]bool, len(full.Streak.MakeupDates))
	for _, raw := range full.Streak.MakeupDates {
		d, ok := makeupDate(strings.TrimSpace(raw))
		if !ok {
			return nil, fmt.Errorf("heatmap: makeup_dates 里 %q 格式无效", raw)
		}
		madeUp[d] = true
	}
	data, err := c.growthJSON(a, http.MethodGet, "/activity/growth/heatmap", nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Today struct {
			Date string `json:"date"`
		} `json:"today"`
		Cells []struct {
			Date  string `json:"date"`
			Score int    `json:"score"`
		} `json:"cells"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if len(resp.Today.Date) < 10 {
		return nil, fmt.Errorf("heatmap 缺 today.date（结构未知，不敢猜窗口）")
	}
	today, ok := makeupDate(resp.Today.Date[:10])
	if !ok {
		return nil, fmt.Errorf("heatmap today.date 格式无效（%q）", resp.Today.Date)
	}
	floor := today[:8] + "01"
	if launch > floor {
		floor = launch
	}
	if makeupLaunchFloor > floor {
		floor = makeupLaunchFloor
	}
	var out []string
	for _, cell := range resp.Cells {
		if len(cell.Date) < 10 {
			continue
		}
		d, ok := makeupDate(cell.Date[:10])
		if !ok {
			continue
		}
		if cell.Score == 0 && d >= floor && d < today && !madeUp[d] {
			out = append(out, d)
		}
	}
	sort.Strings(out) // 上游是否保证升序未验证
	return out, nil
}

// UseMakeupCard 对指定日期使用补签卡（保住连登连续天数；无卡返回业务错误）。
func (c *Client) UseMakeupCard(a *auth.Auth, date string) error {
	_, err := c.growthJSON(a, http.MethodPost, "/activity/growth/makeup-cards/use",
		map[string]any{"target_date": date})
	return err
}
