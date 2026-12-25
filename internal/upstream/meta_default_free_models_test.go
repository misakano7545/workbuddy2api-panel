// meta_default_free_models_test.go 回归钉：/v3/config 里只在 data.models 元数据、
// 不在 data.agents[cli].models 的默认/免费模型必须保留在 /v1/models 清单里。
//
// 上游把部分当前在售模型只放 data.models（带 isDefault，或明确 0 分免费），不放进
// agents[cli].models —— 而官方客户端菜单的数据源是 agents[cli].models。纯按
// agents[].models 裁剪会把它们丢掉，表现为「能调用但不在可用模型清单」（生态
// 同型缺陷，另一实现记为 #227）。本测试钉住「补入 meta-only 默认/免费模型」这条
// 规则：hy4flash / hy4flash-free 带 isDefault 只在 meta、不在 agents，必须保留。
package upstream

import (
	"net/http"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

const metaDefaultFreeV3Config = `{"code":0,"data":{
 "models":[
  {"id":"hy4flash","name":"Hy4 flash","isDefault":true,"credits":"0.03","maxOutputTokens":64000},
  {"id":"hy4flash-free","name":"Hy4 flash","isDefault":true,"credits":"0","maxOutputTokens":64000},
  {"id":"glm-5.3","name":"GLM-5.3","maxOutputTokens":64000}
 ],
 "agents":[{"name":"cli","tags":["cli","default","model:craft"],
   "models":["glm-5.3"]}]
}}`

// TestMetaDefaultFreeModelsKeptWhenNotInAgents 默认/免费模型只在 meta（不在 agents）
// 时，fetchV3Models 必须把它们补进结果；同时普通模型按原序保留。
func TestMetaDefaultFreeModelsKeptWhenNotInAgents(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/v3/config") {
			t.Errorf("unexpected path %s", r.URL.Path)
			return jsonResp(404, `{}`), nil
		}
		return jsonResp(200, metaDefaultFreeV3Config), nil
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1", Domain: "copilot.tencent.com"}
	infos, err := c.fetchV3Models(a)
	if err != nil {
		t.Fatalf("fetchV3Models: %v", err)
	}
	got := idsOf(infos)
	t.Logf("fetchV3Models 结果 ids = %v", got)
	for _, id := range []string{"hy4flash", "hy4flash-free"} {
		if !strings.Contains(strings.Join(got, ","), id) {
			t.Errorf("meta-only 默认/免费模型 %q 被 picker 丢弃：%v", id, got)
		}
	}
	if len(got) != 3 {
		t.Fatalf("len=%d want 3 (glm-5.3 + hy4flash + hy4flash-free): %v", len(got), got)
	}
}
