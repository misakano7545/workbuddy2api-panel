package panel

import (
	"os"
	"strings"
	"testing"
)

// TestExpiringTodayFirstPanelControl：面板配置页必须有「今日到期积分优先清仓」开关，
// 且 CFG_MAP 把它映射到 pool.expiring_today_first（缺一保存时会被静默丢弃）。
func TestExpiringTodayFirstPanelControl(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	h := string(html)
	if !strings.Contains(h, `name="expiring_today_first"`) {
		t.Fatal("index.html 缺少 expiring_today_first 开关")
	}
	if !strings.Contains(h, "今日到期积分优先清仓") {
		t.Fatal("index.html 缺少开关文案")
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), "expiring_today_first: ['pool', 'expiring_today_first']") {
		t.Fatal("app.js CFG_MAP 缺少 expiring_today_first 映射")
	}
}
