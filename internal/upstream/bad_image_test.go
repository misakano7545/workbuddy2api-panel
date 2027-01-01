package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

const badImgReq = `{"model":"hy4flash-free","stream":true,"messages":[
{"role":"system","content":"you are helpful"},
{"role":"user","content":[{"type":"text","text":"看这两张图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"image_url","image_url":{"url":"data:image/png;base64,BBBB"}}]},
{"role":"assistant","content":"ok"}
]}`

const badImgErr0 = `{"code":11101,"msg":"Unmarshal chat params failed: unsupported_image_format at messages[1].content[1]"}`
const badImgErr1 = `{"code":11101,"msg":"Unmarshal chat params failed: unsupported_image_format at messages[2].content[2]"}`

func TestIsBadImageFormatAndParam(t *testing.T) {
	wrapped := `{"error":{"message":"{\"code\":11101,\"msg\":\"unsupported_image_format at messages[1].content[2]\"}"}}`
	if !IsBadImageFormat(wrapped) {
		t.Fatal("嵌套错误信封应识别为坏图")
	}
	m, c, ok := BadImageParam(wrapped)
	if !ok || m != 1 || c != 2 {
		t.Fatalf("嵌套索引解析失败: %d,%d,%v", m, c, ok)
	}
	if IsBadImageFormat(`{"code":11101,"msg":"Unmarshal chat params failed"}`) {
		t.Fatal("普通 11101 不应误判为坏图")
	}
	if _, _, ok := BadImageParam(`{"code":11101,"msg":"bad body"}`); ok {
		t.Fatal("无索引时不应给出参数")
	}
}

func TestStripBadImagePartByIndex(t *testing.T) {
	// 0-based 索引：删掉第一张坏图，第二张保留
	out, ok := StripBadImagePart([]byte(badImgReq), badImgErr0)
	if !ok || !json.Valid(out) {
		t.Fatalf("剥离失败: ok=%v", ok)
	}
	s := string(out)
	if strings.Contains(s, "AAAA") {
		t.Fatal("0-based 指定的坏图 AAAA 应被删掉")
	}
	if !strings.Contains(s, "BBBB") || !strings.Contains(s, "看这两张图") {
		t.Fatal("正常文本与另一张图必须保留")
	}
	if !strings.Contains(s, `"you are helpful"`) || !strings.Contains(s, `"model":"hy4flash-free"`) {
		t.Fatal("顶层字段与非目标消息字节应保持不变（前缀缓存）")
	}

	// 1-based 索引：messages[2].content[2] → 0-based (1,1) = AAAA
	out1, ok := StripBadImagePart([]byte(badImgReq), badImgErr1)
	if !ok || strings.Contains(string(out1), "AAAA") || !strings.Contains(string(out1), "BBBB") {
		t.Fatalf("1-based 索引应删 AAAA 留 BBBB: ok=%v body=%s", ok, out1)
	}
}

func TestStripBadImagePartFallback(t *testing.T) {
	// 越界索引 → 兜底删第一张图
	oor := `unsupported_image_format at messages[99].content[99]`
	out, ok := StripBadImagePart([]byte(badImgReq), oor)
	if !ok || strings.Contains(string(out), "AAAA") || !strings.Contains(string(out), "BBBB") {
		t.Fatalf("越界索引应兜底删第一张图: ok=%v", ok)
	}

	// 索引指向文本块 → 不得删文本，兜底删第一张图
	toText := `unsupported_image_format at messages[1].content[0]`
	out, ok = StripBadImagePart([]byte(badImgReq), toText)
	if !ok || !strings.Contains(string(out), "看这两张图") || strings.Contains(string(out), "AAAA") {
		t.Fatalf("指向文本块的索引不得删文本: ok=%v body=%s", ok, out)
	}

	// 非坏图错误不修改请求
	if _, ok := StripBadImagePart([]byte(badImgReq), `{"code":11101,"msg":"bad json"}`); ok {
		t.Fatal("非坏图错误不应触发剥离")
	}
}

func TestStripBadImagePartEmptyContentPlaceholder(t *testing.T) {
	req := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`
	out, ok := StripBadImagePart([]byte(req), `unsupported_image_format at messages[0].content[0]`)
	if !ok || !json.Valid(out) {
		t.Fatalf("单图剥离失败: ok=%v", ok)
	}
	var doc struct {
		Messages []struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	got := doc.Messages[0].Content
	if len(got) != 1 || got[0].Type != "text" || got[0].Text != "(image removed)" {
		t.Fatalf("删空 content 应补占位文本，实际 %+v", got)
	}
}

func TestStripBadImagePartSequential(t *testing.T) {
	req := []byte(badImgReq)
	for i := 0; i < 2; i++ {
		out, ok := StripBadImagePart(req, `unsupported_image_format`)
		if !ok {
			t.Fatalf("第 %d 次连续剥离失败", i+1)
		}
		req = out
	}
	if strings.Contains(string(req), "AAAA") || strings.Contains(string(req), "BBBB") {
		t.Fatal("两张坏图应被连续剥完")
	}
	if !strings.Contains(string(req), "看这两张图") {
		t.Fatal("文本段必须保留")
	}
}
