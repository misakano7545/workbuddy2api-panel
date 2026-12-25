package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
)

// readUpstreamBody 读假上游收到的请求体，遇到 gzip 流先解压再返回字符串。
//
// 出站 chat body ≥ upstream.gzipMinChatBody（1KB）会被压成 gzip 并带
// Content-Encoding: gzip（真机形态，见 client.go）。真上游照解，测试假上游也得解——
// 否则 string(raw) 记下来的是压缩流：JSON 解析失败、字符串断言也匹配不到。
func readUpstreamBody(r *http.Request) string {
	raw, _ := io.ReadAll(r.Body)
	return decodeUpstreamBody(raw)
}

// decodeUpstreamBody 对已读出的字节做同一件事（供先读过 body 再记日志的假上游复用）。
func decodeUpstreamBody(raw []byte) string {
	if len(raw) > 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		if zr, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
			if plain, err := io.ReadAll(zr); err == nil {
				raw = plain
			}
		}
	}
	return string(raw)
}
