// Package tctx flags context.Background
// and context.TODO calls inside test
// files. Test contexts should use
// t.Context so they die with the test.
package tctx

import (
	"go/ast"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"

	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name:     "tctx",
	Doc:      "flag context.Background/TODO in test files; use t.Context instead",
	Run:      run,
	Requires: []*analysis.Analyzer{inspect.Analyzer},
}

func run(pass *analysis.Pass) (any, error) {
	ins := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	nodeFilter := []ast.Node{(*ast.CallExpr)(nil)}
	ins.Preorder(nodeFilter, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		if !vet.IsTestFile(pass.Fset, call.Pos()) {
			return
		}
		if !isContextCall(call) {
			return
		}
		pass.Reportf(call.Pos(), "use t.Context() instead of context.Background/TODO in tests")
	})
	return nil, nil
}

func isContextCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	if ident.Name != "context" {
		return false
	}
	return sel.Sel.Name == "Background" || sel.Sel.Name == "TODO"
}
