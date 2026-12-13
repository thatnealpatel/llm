package vet

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const pkgPrefix = "patel.codes/llm/internal/vet/"

// Analyzers skip their own infrastructure.
func IsSelfPkg(pass *analysis.Pass) bool {
	return IsSelfPath(pass.Pkg.Path())
}

// IsSelfPath is [IsSelfPkg] for passes
// that run outside an analysis pass.
func IsSelfPath(path string) bool {
	return path == strings.TrimSuffix(pkgPrefix, "/") || strings.HasPrefix(path, pkgPrefix)
}

func IsTestFile(fset *token.FileSet, pos token.Pos) bool {
	f := fset.File(pos)
	return f != nil && strings.HasSuffix(f.Name(), "_test.go")
}

func SynctestBubbles(pass *analysis.Pass, file *ast.File) []*ast.FuncLit {
	var bubbles []*ast.FuncLit
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if !isSynctestTest(pass, call) {
			return true
		}
		if len(call.Args) < 2 {
			return true
		}
		lit, ok := call.Args[1].(*ast.FuncLit)
		if !ok {
			return true
		}
		bubbles = append(bubbles, lit)
		return true
	})
	return bubbles
}

func isSynctestTest(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Test" {
		return false
	}
	obj := pass.TypesInfo.Uses[sel.Sel]
	if obj == nil {
		return false
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	return fn.Pkg() != nil && fn.Pkg().Path() == "testing/synctest" && fn.Name() == "Test"
}

func InBubble(pos token.Pos, bubbles []*ast.FuncLit) bool {
	for _, b := range bubbles {
		if pos >= b.Pos() && pos <= b.End() {
			return true
		}
	}
	return false
}
