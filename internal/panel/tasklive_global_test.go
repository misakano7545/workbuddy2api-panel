package panel

import "testing"

// 国际号只走桌面口径，不切小程序头：小程序那条链路对国际账号没有验证过的契约
// （单号任务弹窗同样明确不探 MP）。
//
// 断言的是「**没有**自报小程序平台」，不是「一个 X-Client-Platform 都不发」：
// 桌面端 5.11.7 国际版真机同样带 X-Client-*（2026-12-02 抓包 280/339 条），
// 所以国际号的合理取值是桌面段的 windows，绝不能是 miniprogram。
func TestTasksLiveGlobalAccountSkipsMiniProgramHeader(t *testing.T) {
	f := &liveFake{}
	p := newLivePanel(t, f, testRealmAuth(t, "gl-1", "global"))

	out := getLiveJSON(t, p, "/panel/api/tasks/live")
	if row := liveRowOf(out, "gl-1"); row == nil || row["realm"] != "global" {
		t.Fatalf("国际号应出现在结果里：%+v", out["accounts"])
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.mpCalls["gl-1"]; got == "miniprogram" {
		t.Fatalf("国际号不该自报小程序平台，实际 X-Client-Platform=%q", got)
	}
	if got := f.mpCalls["cn-1"]; got != "miniprogram" {
		t.Fatalf("国内号应走小程序口径，实际 X-Client-Platform=%q", got)
	}
}
