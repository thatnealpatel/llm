package newserver

import (
	"go/ast"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
	"patel.codes/llm/internal/vet"
)

const httptestPkg = "net/http/httptest"

var Analyzer = &analysis.Analyzer{
	Name:     "newserver",
	Doc:      "flag httptest.NewServer in test files; use httptest.NewTestServer(t, h) instead",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	filter := []ast.Node{(*ast.CallExpr)(nil)}
	insp.Preorder(filter, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		if !vet.IsTestFile(pass.Fset, call.Pos()) {
			return
		}
		fn := typeutil.StaticCallee(pass.TypesInfo, call)
		if fn == nil || fn.Pkg() == nil {
			return
		}
		if fn.Pkg().Path() == httptestPkg && fn.Name() == "NewServer" {
			pass.Reportf(call.Pos(), "httptest.NewServer is banned; use httptest.NewTestServer(t, h)")
		}
	})
	return nil, nil
}
