package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"testing"
)

// Test413CodeRegistered 把「同一事实只有一个错误码」变成可执行检查。
//
// 413 是最容易分叉的一处：通用 JSON body 上限（readBody、/v1/responses 整形后、
// embeddings）客户端按 payload_too_large 分支。媒体端点有自己更具体的既有契约
// （audio_too_large / invalid_image），不在这里改；watermark 解码前的超限仍是
// invalid_request，也是既有对外形状。除此之外新写一处 413 必须走 payload_too_large。
func Test413CodeRegistered(t *testing.T) {
	byFile := map[string]map[string]bool{
		"watermark.go": {"invalid_request": true, "invalid_image": true},
		"audio.go":     {"audio_too_large": true},
	}
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return true }, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 3 {
					return true
				}
				fn, ok := call.Fun.(*ast.Ident)
				if !ok || (fn.Name != "writeOpenAIError" && fn.Name != "writeOpenAIErrorHint") {
					return true
				}
				if !isStatus413(call.Args[1]) {
					return true
				}
				code, ok := call.Args[2].(*ast.BasicLit)
				if !ok || code.Kind != token.STRING {
					t.Errorf("%s: 413 的 error.code 必须是字符串字面量", fset.Position(call.Pos()))
					return true
				}
				s, _ := strconv.Unquote(code.Value)
				file := filepath.Base(fset.Position(call.Pos()).Filename)
				if s != "payload_too_large" && !byFile[file][s] {
					t.Errorf("%s: 413 的 error.code=%q 未注册；通用入站上限请用 payload_too_large", fset.Position(call.Pos()), s)
				}
				return true
			})
		}
	}
}

func isStatus413(e ast.Expr) bool {
	switch v := e.(type) {
	case *ast.SelectorExpr:
		return v.Sel.Name == "StatusRequestEntityTooLarge"
	case *ast.BasicLit:
		return v.Kind == token.INT && v.Value == "413"
	}
	return false
}
