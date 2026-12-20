package panel

import (
	"os"
	"strings"
	"testing"
)

// TestVoiceFeaturePanelControls：403 文案让用户「在面板配置里打开 features.tts_enabled /
// asr_enabled」，面板就必须真有这两个开关；缺一个都是指向不存在的入口（issue #414）。
func TestVoiceFeaturePanelControls(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"tts_enabled", "asr_enabled"} {
		if !strings.Contains(string(html), `name="`+n+`"`) {
			t.Errorf("index.html 缺少 %s 开关", n)
		}
		if !strings.Contains(string(js), n+": ['features', '"+n+"']") {
			t.Errorf("app.js CFG_MAP 缺少 %s 到 features.%s 的映射", n, n)
		}
	}
}
