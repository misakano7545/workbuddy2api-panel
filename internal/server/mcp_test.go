package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/ratelimit"
)

// mcpCall 发一条 JSON-RPC 消息（走完整的 Handler：路由 + 鉴权 + 分发）。
func mcpCall(t *testing.T, h *Handler, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", strings.NewReader(body)))
	var out map[string]any
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec, out
}

// mcpToolNames 从 tools/list 结果里取工具名集合。
func mcpToolNames(t *testing.T, result map[string]any) map[string]map[string]any {
	t.Helper()
	list, _ := result["tools"].([]any)
	names := map[string]map[string]any{}
	for _, raw := range list {
		tool, _ := raw.(map[string]any)
		name, _ := tool["name"].(string)
		names[name] = tool
	}
	return names
}

// TestMCPInitializeAndToolsList 握手 + 工具面：协议版本回显、能力声明、5 个工具齐全。
func TestMCPInitializeAndToolsList(t *testing.T) {
	h := NewHandler(Config{Pool: imagePool(), Upstream: (&imageFake{status: 200, body: imageOK}).client()})

	rec, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":`+
		`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	if rec.Code != 200 {
		t.Fatalf("initialize code=%d body=%s", rec.Code, rec.Body)
	}
	if out["jsonrpc"] != "2.0" || out["id"] != float64(1) {
		t.Fatalf("回包信封不对：%v", out)
	}
	result, _ := out["result"].(map[string]any)
	if result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("协议版本应回显客户端请求的：%v", result["protocolVersion"])
	}
	caps, _ := result["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Fatalf("必须声明 tools 能力：%v", caps)
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "workbuddy2api" {
		t.Fatalf("serverInfo.name=%v", info["name"])
	}
	if s, _ := result["instructions"].(string); !strings.Contains(s, "generate_video") {
		t.Fatalf("instructions 应说明怎么用：%v", result["instructions"])
	}

	_, out = mcpCall(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	res, _ := out["result"].(map[string]any)
	names := mcpToolNames(t, res)
	for _, want := range []string{"generate_image", "edit_image", "generate_video", "get_video_task", "list_generation_models"} {
		if _, ok := names[want]; !ok {
			t.Fatalf("缺工具 %s（现有 %v）", want, names)
		}
	}
	// 生图的 inputSchema 必须把 prompt 标成 required：模型据此知道不能省。
	schema, _ := names["generate_image"]["inputSchema"].(map[string]any)
	req, _ := schema["required"].([]any)
	if len(req) != 1 || req[0] != "prompt" {
		t.Fatalf("generate_image.required=%v want [prompt]", schema["required"])
	}
}

// TestMCPProtocolVersionFallback 客户端报未支持的版本：回我们最新支持的版本，不报错。
func TestMCPProtocolVersionFallback(t *testing.T) {
	h := NewHandler(Config{Pool: imagePool()})
	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"2099-01-01"}}`)
	result, _ := out["result"].(map[string]any)
	if result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("未支持的版本应回落到 2025-06-18，got %v", result["protocolVersion"])
	}
}

// TestMCPNotificationsAccepted 通知（无 id）按规范只回 202、不回包。
//
// JSON-RPC 2.0：没有 id 的请求是通知，服务端一律不回应——不管方法认不认识，也不管是不是
// notifications/ 开头（客户端发来新版规范里的通知、或不带 id 的调用，都不能回一个 id:null 的错误）。
func TestMCPNotificationsAccepted(t *testing.T) {
	h := NewHandler(Config{Pool: imagePool()})
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info"}}`,
		`{"jsonrpc":"2.0","method":"ping"}`,
		`{"jsonrpc":"2.0","method":"no/such/method","id":null}`,
	} {
		rec, _ := mcpCall(t, h, body)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("通知 %s code=%d want 202", body, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("通知 %s 不该有 body：%s", body, rec.Body)
		}
	}
}

// TestMCPMethodAndToolErrors 未知方法 -32601、未知工具 -32602、坏 JSON -32700。
func TestMCPMethodAndToolErrors(t *testing.T) {
	h := NewHandler(Config{Pool: imagePool()})

	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"no/such"}`)
	errObj, _ := out["error"].(map[string]any)
	if errObj["code"] != float64(-32601) {
		t.Fatalf("未知方法应 -32601：%v", out)
	}

	_, out = mcpCall(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	errObj, _ = out["error"].(map[string]any)
	if errObj["code"] != float64(-32602) {
		t.Fatalf("未知工具应 -32602：%v", out)
	}

	_, out = mcpCall(t, h, `{not json`)
	errObj, _ = out["error"].(map[string]any)
	if errObj["code"] != float64(-32700) {
		t.Fatalf("坏 JSON 应 -32700：%v", out)
	}

	// ping 必须有回执（客户端保活用）
	_, out = mcpCall(t, h, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if _, ok := out["result"]; !ok {
		t.Fatalf("ping 应回 result：%v", out)
	}
}

// TestMCPGetNotAllowed GET /mcp 不做 SSE 流：405 + Allow（客户端据此退回纯 POST）。
func TestMCPGetNotAllowed(t *testing.T) {
	h := NewHandler(Config{Pool: imagePool()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/mcp", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("code=%d want 405 body=%s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Allow") != "POST" {
		t.Fatalf("Allow=%q want POST", rec.Header().Get("Allow"))
	}
}

// TestMCPGenerateImage 工具调用走的是同一条出图路径：上游真的被调、回执在 structuredContent。
func TestMCPGenerateImage(t *testing.T) {
	f := &imageFake{status: 200, body: imageOK}
	h := NewHandler(Config{Pool: imagePool(), Upstream: f.client()})

	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"generate_image",`+
		`"arguments":{"prompt":"一只猫","size":"1024x1024"}}}`)
	result, _ := out["result"].(map[string]any)
	if result["isError"] != false {
		t.Fatalf("出图失败：%v", result)
	}
	sc, _ := result["structuredContent"].(map[string]any)
	items, _ := sc["data"].([]any)
	if len(items) != 1 {
		t.Fatalf("structuredContent.data 应有一张图：%v", sc)
	}
	if u, _ := items[0].(map[string]any)["url"].(string); u != "https://cos.example/img.png?sig=x" {
		t.Fatalf("图片 URL 不对：%v", items[0])
	}
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content 应有一段文本：%v", result)
	}
	if txt, _ := content[0].(map[string]any)["text"].(string); !strings.Contains(txt, "cos.example") {
		t.Fatalf("content.text 应含结果 JSON：%v", txt)
	}
	if len(f.paths) != 1 || f.paths[0] != "/v2/images/generations" {
		t.Fatalf("MCP 出图应走 /v2/images/generations，实际 %v", f.paths)
	}
}

// TestMCPGenerateVideoAndTaskMCP 生视频（wait=false）+ 用 get_video_task 收片，
// 证明 MCP 与 REST 共用同一份任务台账。
func TestMCPGenerateVideoAndTaskMCP(t *testing.T) {
	fastVideoPoll(t)
	f := &videoFake{on: func(c videoCall) (int, string) {
		switch c.Path {
		case "/v2/videos/generations":
			return 200, videoSubmitOK
		case "/v2/videos/tasks":
			return 200, videoTaskDone
		}
		return 404, `{"code":404,"msg":"unexpected"}`
	}}
	h := NewHandler(Config{Pool: imagePool(), Upstream: f.client()})

	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"generate_video",`+
		`"arguments":{"prompt":"一只猫在跑","seconds":4,"wait":false}}}`)
	result, _ := out["result"].(map[string]any)
	sc, _ := result["structuredContent"].(map[string]any)
	if sc["task_id"] != videoTestTaskID {
		t.Fatalf("应立刻回 task_id：%v", result)
	}
	if sc["status"] != "queued" {
		t.Fatalf("status=%v want queued", sc["status"])
	}

	// 用 MCP 查任务：台账里已有，直接命中提交它的账号。
	_, out = mcpCall(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_video_task",`+
		`"arguments":{"task_id":"`+videoTestTaskID+`"}}}`)
	result, _ = out["result"].(map[string]any)
	sc, _ = result["structuredContent"].(map[string]any)
	if sc["status"] != "completed" {
		t.Fatalf("查任务 status=%v want completed：%v", sc["status"], result)
	}
	videos, _ := sc["data"].([]any)
	if len(videos) != 1 {
		t.Fatalf("应有成品 URL：%v", sc)
	}

	// 参数缺失：task_id 是必须的，坏参数走 JSON-RPC 错误而不是 isError。
	_, out = mcpCall(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_video_task","arguments":{}}}`)
	errObj, _ := out["error"].(map[string]any)
	if errObj["code"] != float64(-32602) {
		t.Fatalf("缺 task_id 应 -32602：%v", out)
	}
}

// TestMCPVideoArgsDefaultBlocks MCP 的 generate_video 仍按工具描述「默认阻塞等到出片」：调用方
// 没写 wait 时补 wait=true（REST 侧缺省是异步，见 videos.go videoWait）。
func TestMCPVideoArgsDefaultBlocks(t *testing.T) {
	in := map[string]any{"prompt": "x"}
	got := mcpVideoArgs(in)
	if got["wait"] != true {
		t.Fatalf("缺 wait 应补 true：%v", got)
	}
	if _, ok := in["wait"]; ok {
		t.Fatalf("不该就地改调用方的 map：%v", in)
	}
	if v, _ := mcpVideoArgs(map[string]any{"prompt": "x", "wait": false})["wait"].(bool); v {
		t.Fatalf("显式 wait=false 不该被改掉")
	}
}

// TestMCPToolBusinessErrorIsError 上游拒绝属于「工具执行失败」：result.isError=true，
// 错误原文进 content（模型能读到），而不是 JSON-RPC error。
func TestMCPToolBusinessErrorIsError(t *testing.T) {
	h := NewHandler(Config{Pool: imagePool(), Upstream: (&videoFake{on: func(videoCall) (int, string) {
		return 400, videoBadDuration
	}}).client()})
	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"generate_video",`+
		`"arguments":{"prompt":"x","seconds":1}}}`)
	result, _ := out["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("上游 400 应标成 isError：%v", out)
	}
	content, _ := result["content"].([]any)
	txt, _ := content[0].(map[string]any)["text"].(string)
	if !strings.Contains(txt, "supported range: 4-15") {
		t.Fatalf("错误原文应进 content：%q", txt)
	}
}

// TestMCPListModels 列模型工具：读目录旁路留存，给出带前缀的 id 与 kind，不产生上游请求。
func TestMCPListModels(t *testing.T) {
	resetDynamicModelsCache()
	t.Cleanup(resetDynamicModelsCache)
	catalog := func() (int, string, bool) {
		return 200, `{"code":0,"data":{"models":[` +
			`{"id":"glm-5.2","maxInputTokens":200000,"maxOutputTokens":32000},` +
			`{"id":"minimax-video-h3","name":"MiniMax-H3","tags":["text-to-video","image-to-video"]},` +
			`{"id":"hunyuan-image-alpha","name":"Hunyuan Image Alpha","tags":["text-to-image"]}],` +
			`"agents":[{"name":"cli","models":["glm-5.2"]}]}}`, false
	}
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: newFakeUpstream(t, func(string) (int, string, bool) { return catalog() }),
	})
	// 先触发一次目录探测（等价于客户端先看过 /v1/models）。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))

	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_generation_models","arguments":{"kind":"video"}}}`)
	result, _ := out["result"].(map[string]any)
	sc, _ := result["structuredContent"].(map[string]any)
	models, _ := sc["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("kind=video 应只有一条（%v）：%v", models, sc)
	}
	m, _ := models[0].(map[string]any)
	if m["id"] != "cn:minimax-video-h3" || m["kind"] != "video" {
		t.Fatalf("列出的视频模型不对：%v", m)
	}
	notes, _ := sc["notes"].([]any)
	if len(notes) == 0 {
		t.Fatalf("应带计费/有效期说明：%v", sc)
	}
}

// TestMCPCreditBalance 只读预检：与 /status.credits 同口径的汇总 + 逐号明细，
// realm 可只查一个出口；非法 realm 属于参数写错 → -32602，不是工具业务失败。
func TestMCPCreditBalance(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "c1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
		&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"},
	)
	p.SetCredits("c1", 30, 100)
	p.SetCredits("g1", 70, 200)
	h := NewHandler(Config{Pool: p})

	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_credit_balance","arguments":{}}}`)
	result, _ := out["result"].(map[string]any)
	if result["isError"] != false {
		t.Fatalf("查余额不该失败：%v", out)
	}
	sc, _ := result["structuredContent"].(map[string]any)
	if sc["realm"] != "all" {
		t.Fatalf("省略 realm 应报 all，got %v", sc["realm"])
	}
	if sc["available"] != float64(100) || sc["quota"] != float64(300) {
		t.Fatalf("汇总应 available=100 quota=300：%v", sc)
	}
	if accounts, _ := sc["accounts"].([]any); len(accounts) != 2 {
		t.Fatalf("应逐号列出两个号：%v", sc["accounts"])
	}

	// realm=cn：只回国内号，明细里必须带 reserve_threshold（配置能否自证生效）。
	_, out = mcpCall(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_credit_balance","arguments":{"realm":"cn"}}}`)
	result, _ = out["result"].(map[string]any)
	sc, _ = result["structuredContent"].(map[string]any)
	if sc["available"] != float64(30) {
		t.Fatalf("realm=cn 应只算国内号：%v", sc)
	}
	accounts, _ := sc["accounts"].([]any)
	if len(accounts) != 1 {
		t.Fatalf("realm=cn 应只有一个号：%v", accounts)
	}
	row, _ := accounts[0].(map[string]any)
	if row["uid"] != "c1" {
		t.Fatalf("uid=%v want c1", row["uid"])
	}
	if _, ok := row["reserve_threshold"]; !ok {
		t.Fatalf("明细应带 reserve_threshold：%v", row)
	}

	// 非法 realm 是参数错误，不是「查不到余额」。
	_, out = mcpCall(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_credit_balance","arguments":{"realm":"eu"}}}`)
	errObj, _ := out["error"].(map[string]any)
	if errObj["code"] != float64(-32602) {
		t.Fatalf("非法 realm 应 -32602：%v", out)
	}
}

// TestMCPModelRemaining 只读预检：模型余量投影本地窗口快照；model 过滤不分大小写；
// 未注入 tracker 时报 isError 并明说「未启用」（空表会被读成额度用完）。
func TestMCPModelRemaining(t *testing.T) {
	pol := ratelimit.DefaultPolicy()
	pol.Overrides = []ratelimit.ModelLimit{manLimit("cn", "model-a", 1000, ratelimit.OnHitDegrade)}
	h, _ := newModelLimitHandler(t, pol)

	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_model_remaining","arguments":{"realm":"cn","model":"MODEL-A"}}}`)
	result, _ := out["result"].(map[string]any)
	if result["isError"] != false {
		t.Fatalf("查余量不该失败：%v", out)
	}
	sc, _ := result["structuredContent"].(map[string]any)
	if sc["model_filter"] != "MODEL-A" {
		t.Fatalf("应回显过滤串：%v", sc["model_filter"])
	}
	models, _ := sc["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("model=MODEL-A 应匹配一行：%v", models)
	}
	m, _ := models[0].(map[string]any)
	if m["model"] != "model-a" || m["full_name"] != "cn:model-a" {
		t.Fatalf("投影的模型不对：%v", m)
	}
	if m["remaining_tokens"] != float64(998) {
		t.Fatalf("remaining_tokens 应为 1000-2=998：%v", m)
	}
	if accounts, _ := m["accounts"].([]any); len(accounts) != 1 {
		t.Fatalf("应带逐号明细：%v", m["accounts"])
	}

	// 未注入 tracker：明确说「未启用」，不能伪装成空表。
	h2 := NewHandler(Config{Pool: imagePool()})
	_, out = mcpCall(t, h2, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_model_remaining","arguments":{}}}`)
	result, _ = out["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("未启用应标 isError：%v", result)
	}
	content, _ := result["content"].([]any)
	txt, _ := content[0].(map[string]any)["text"].(string)
	if !strings.Contains(txt, "未启用") {
		t.Fatalf("文案应说明未启用：%q", txt)
	}

	// model 非字符串是参数错误。
	_, out = mcpCall(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_model_remaining","arguments":{"model":1}}}`)
	errObj, _ := out["error"].(map[string]any)
	if errObj["code"] != float64(-32602) {
		t.Fatalf("model 非字符串应 -32602：%v", out)
	}
}
