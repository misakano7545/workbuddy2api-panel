package upstream

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"golang.org/x/image/tiff"
)

// 上游对 tiff/svg 回 400 11133「Invalid request parameters」，png/bmp 200
// （2026-12-06 真号实测，见 imagefmt.go 头注释）。这里守住「只转 tiff、
// 其余一个字节不动、转换失败不能变成请求失败」。

func tiffDataURL(t *testing.T) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{0, 0, 255, 255})
		}
	}
	var buf bytes.Buffer
	if err := tiff.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode tiff: %v", err)
	}
	return "data:image/tiff;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestConvertImageURLTIFFToPNG(t *testing.T) {
	got := convertImageURL(tiffDataURL(t))
	if !strings.HasPrefix(got, "data:image/png;base64,") {
		t.Fatalf("tiff 应转成 png data URL，got=%q", got[:min(len(got), 40)])
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(got, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("输出不是合法 base64: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("输出不是合法 png: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 4 || b.Dy() != 4 {
		t.Errorf("尺寸变了: %v", b)
	}
}

// 格式按魔数判，不信 MIME：客户端把 tiff 声明成 image/png 时同样要转。
func TestConvertImageURLSniffsMagicNotMIME(t *testing.T) {
	u := strings.Replace(tiffDataURL(t), "data:image/tiff;base64,", "data:image/png;base64,", 1)
	if got := convertImageURL(u); !strings.HasPrefix(got, "data:image/png;base64,") || got == u {
		t.Error("MIME 声明成 png 的 tiff 应被魔数识别并转换")
	}
}

func TestConvertImageURLLeavesOthersAlone(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	blob := base64.StdEncoding.EncodeToString(buf.Bytes())

	cases := []struct{ name, url string }{
		{"png 原样", "data:image/png;base64," + blob},
		{"bmp 原样（上游实测收）", "data:image/bmp;base64,Qk1GAAAAAAAAADYAAAAoAAAAAgAAAAIAAAABABgAAAAAABAAAAATCwAAEwsAAAAAAAAAAAAA////"},
		{"tiff 头但解不开", "data:image/tiff;base64," + base64.StdEncoding.EncodeToString([]byte("II*\x00garbagegarbage"))},
		{"http 远程 URL 不碰（不新增抓取面）", "https://example.test/a.tiff"},
		{"svga 无 base64 标记", "data:image/tiff,II%2A%00"},
		{"空值", ""},
	}
	for _, c := range cases {
		if got := convertImageURL(c.url); got != c.url {
			t.Errorf("%s: 不该改写，got=%q", c.name, got[:min(len(got), 40)])
		}
	}
}

// 像素上限挡解压炸弹：超限一律原样返回，不进解码器。
func TestConvertImageURLPixelLimit(t *testing.T) {
	u := tiffDataURL(t)
	old := maxConvertPixels
	maxConvertPixels = 4 // 4x4 图正好 16 像素
	defer func() { maxConvertPixels = old }()
	if got := convertImageURL(u); got != u {
		t.Error("超像素上限应原样透传")
	}
}

// normalizeImageURL 是三条入站协议的汇合点：字符串与对象两种形态都要转。
func TestNormalizeImageURLConvertsFormat(t *testing.T) {
	src := tiffDataURL(t)
	obj := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image_url", "image_url": src},
		}},
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": src, "detail": "low"}},
		}},
	}}
	normalizeImageURL(obj)

	msgs := obj["messages"].([]any)
	str := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)["image_url"]
	if h, ok := str.(map[string]any); !ok || !strings.HasPrefix(h["url"].(string), "data:image/png;base64,") {
		t.Errorf("字符串形态应转成 {url: png}，got=%#v", str)
	}
	holder := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)["image_url"].(map[string]any)
	if !strings.HasPrefix(holder["url"].(string), "data:image/png;base64,") {
		t.Error("对象形态的 url 应转成 png")
	}
	if holder["detail"] != "low" {
		t.Error("对象形态的其它字段必须原样保留")
	}
}
