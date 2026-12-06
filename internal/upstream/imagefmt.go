// 入站图片格式归一化：把上游不收的 data URL 图片就地转成 png。
//
// 真号实测（2026-12-06，cn:deepseek-v4.1-flash，同一张纯蓝 8×8）：png 200「蓝色」、
// bmp 200「蓝色」、tiff 400 `11133 model_param_invalid`、svg 400 同码。上游回的文案
// 只是「Invalid request parameters」，客户端看不出是格式问题，只会去怀疑模型或参数。
//
// 只转得动 tiff（x/image 纯 Go 解码）；svg/avif/heic/jp2/ico/tga 要光栅化，本机与
// 部署机都没有 ImageMagick/ffmpeg（甲骨文机实测无二进制），不引入外部进程 → 原样透传，
// 让上游拒并由 GatewayHint 提示「转成 png/jpeg 再发」。
//
// shortcut: 只覆盖 tiff。上游开始接受 tiff、或部署机确定有光栅化能力（要覆盖 svg 等）时再动这里。
package upstream

import (
	"bytes"
	"encoding/base64"
	"image/png"
	"log"
	"strings"

	"golang.org/x/image/tiff"
)

const (
	// maxConvertImage 原图字节上限：超过不转（宁可让上游拒，也别在网关里解大图）。
	maxConvertImage = 12 << 20
)

// maxConvertPixels 解压后像素上限，挡解压炸弹（var 而非 const：用例要压小它验上限）。
var maxConvertPixels = 40_000_000

// convertImageURL 把 `data:image/...;base64,<tiff>` 转成 `data:image/png;base64,...`。
// 非 data URL、非 tiff、超限、解不开一律原样返回 —— 转换失败不能变成请求失败。
//
// 格式按魔数判，不信 MIME：客户端把 tiff 声明成 image/png 的情形实测存在。
func convertImageURL(u string) (out string) {
	if len(u) < 24 || !strings.HasPrefix(u, "data:image/") {
		return u
	}
	comma := strings.IndexByte(u, ',')
	if comma < 0 || !strings.Contains(strings.ToLower(u[:comma]), ";base64") {
		return u
	}
	payload := u[comma+1:]
	if len(payload) > maxConvertImage*4/3+16 || !isTIFFHead(payload) {
		return u
	}
	// 解码器面对畸形输入可能 panic，转换绝不能把请求带崩。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("image convert: tiff panic recovered: %v", r)
			out = u
		}
	}()
	raw, err := decodeBase64(payload)
	if err != nil {
		return u
	}
	cfg, err := tiff.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > maxConvertPixels {
		return u
	}
	img, err := tiff.Decode(bytes.NewReader(raw))
	if err != nil {
		return u
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return u
	}
	log.Printf("image convert: tiff->png %dx%d %d->%d bytes", cfg.Width, cfg.Height, len(raw), buf.Len())
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

// isTIFFHead 只看 base64 前 8 个字节的魔数（II*\0 / MM\0*），不解整张图：
// png/jpeg/gif/webp 这些常见大图走这条路零解码开销。
func isTIFFHead(payload string) bool {
	if len(payload) < 8 {
		return false
	}
	head, err := decodeBase64(payload[:8])
	if err != nil || len(head) < 4 {
		return false
	}
	return string(head[:4]) == "II*\x00" || string(head[:4]) == "MM\x00*"
}

func decodeBase64(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
}
