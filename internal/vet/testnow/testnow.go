package testnow

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "testnow",
	Doc:  "flag time.Now in test files not lexically enclosed in a synctest.Test func literal",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		if !vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		bubbles := vet.SynctestBubbles(pass, file)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if !isTimeNow(pass, call) {
				return true
			}
			if vet.InBubble(call.Pos(), bubbles) {
				return true
			}
			pass.Reportf(call.Pos(), "time.Now in test outside synctest.Test bubble")
			return true
		})
	}
	return nil, nil
}

func isTimeNow(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Now" {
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
	return fn.Pkg() != nil && fn.Pkg().Path() == "time" && fn.Name() == "Now"
}
