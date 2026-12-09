// blackcat.go 夜猫子任务（black_cat）：23:00–08:00 窗口内完成 glm-5.2
// 真实对话并上报 chat 事件链。
//
// 判据（WorkBuddy-Daily 实测口径 + 上游验证）：black_cat 在 CST 23:00–08:00
// 窗口内累计 3 次 glm-5.2 对话；窗口外的对话不计分。真实对话走网关既有
// ChatStream，事件链用 ReportChatActivityModel（chat_5 同款上报形状）。
package upstream

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
	"github.com/misakano7545/workbuddy2api-panel/internal/session"
)

// InNightWindow 当前是否处于夜猫子计数窗口（23:00–08:00 CST）。
// 宿主时区可能是 UTC，必须显式转 cst.Loc，不能读 now.Hour()。
func InNightWindow(now time.Time) bool {
	h := now.In(cst.Loc).Hour()
	return h >= 23 || h < 8
}

// BlackcatNeed 查 black_cat 剩余差额（还需几次对话）。
// 任务不存在 / 已达标 / 已领取返回 0。
func (c *Client) BlackcatNeed(a *auth.Auth) (int64, error) {
	tasks, err := c.ListTasks(a)
	if err != nil {
		return 0, err
	}
	for _, t := range tasks {
		if t.TaskCode != "black_cat" {
			continue
		}
		if t.Claimed || t.Target <= 0 || t.Current >= t.Target {
			return 0, nil
		}
		return t.Target - t.Current, nil
	}
	return 0, nil
}

// nightChatGap 两次夜间对话之间的间隔（真实使用节奏；测试可置 0）。
var nightChatGap = 4 * time.Second

// RunNightChats 夜猫子：发 need 次 glm-5.2 真实对话（读干流）并上报事件链。
// 返回成功次数；任一步失败立即返回已完成次数与错误。
func (c *Client) RunNightChats(a *auth.Auth, need int) (int64, error) {
	var ok int64
	for i := 0; i < need; i++ {
		body, _ := json.Marshal(map[string]any{
			"model":    "glm-5.2",
			"messages": []map[string]any{{"role": "user", "content": "1+1等于几？直接回答。"}},
			"stream":   true,
		})
		rc, status, respBody, err := c.ChatStream(a, body, "", ChatMeta{})
		if err != nil || status >= 400 {
			if rc != nil {
				rc.Close()
			}
			return ok, fmt.Errorf("第 %d 次对话失败: http=%d err=%v body=%.120s", i+1, status, err, respBody)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(rc, 1<<20))
		rc.Close()
		if err := c.ReportChatActivityModel(a, session.NewConversationID(), "", "glm-5.2", "GLM-5.2"); err != nil {
			return ok, fmt.Errorf("第 %d 次上报失败: %w", i+1, err)
		}
		ok++
		if i < need-1 && nightChatGap > 0 {
			time.Sleep(nightChatGap)
		}
	}
	return ok, nil
}
