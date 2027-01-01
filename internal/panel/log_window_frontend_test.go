package panel

import (
	"regexp"
	"strings"
	"testing"
)

// 运行日志本地窗口与服务端 logstore 回填对齐：SetLogStore 最多回填 3000 条，
// /panel/api/logs 实测可一次返回 1000+ 条；500 的窗口会把回填的前半段直接截掉。
func TestLogWindowMax1000(t *testing.T) {
	js := readPanelFile(t, "app.js")
	if !strings.Contains(js, "const LOG_ROWS_MAX = 1000;") {
		t.Fatal("app.js 的 LOG_ROWS_MAX 应为 1000")
	}
}

// 事件列表与积分历史两个下拉默认展示 1000 条（且同一 select 只能有一个 selected）。
func TestLogLimitSelectDefaults1000(t *testing.T) {
	html := readPanelFile(t, "index.html")
	sel := regexp.MustCompile(`(?s)<select id="(eventFilterLimit|creditLimit)"[^>]*>(.*?)</select>`)
	found := 0
	for _, m := range sel.FindAllStringSubmatch(html, -1) {
		found++
		id, body := m[1], m[2]
		if strings.Count(body, "selected") != 1 {
			t.Errorf("#%s 恰好应有一个 selected，实际 %d 个", id, strings.Count(body, "selected"))
		}
		if !strings.Contains(body, `<option value="1000" selected>`) {
			t.Errorf("#%s 默认应选中最近 1000 条", id)
		}
	}
	if found != 2 {
		t.Fatalf("应找到 eventFilterLimit 和 creditLimit 两个下拉，实际 %d 个", found)
	}
}
