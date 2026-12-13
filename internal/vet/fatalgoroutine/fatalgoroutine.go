package fatalgoroutine

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags testing fatal calls in
// direct goroutine and HTTP callbacks.
var Analyzer = &analysis.Analyzer{
	Name: "fatalgoroutine",
	Doc:  "do not call testing fatal methods from goroutine callbacks",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	for _, file := range pass.Files {
		if !vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.GoStmt:
				inspectCallback(pass, n.Call.Fun)
			case *ast.CallExpr:
				if isWaitGroupGo(pass, n) {
					index := 0
					sel := ast.Unparen(n.Fun).(*ast.SelectorExpr)
					if pass.TypesInfo.Selections[sel].Kind() == types.MethodExpr {
						index = 1
					}
					if len(n.Args) == index+1 {
						inspectCallback(pass, n.Args[index])
					}
				} else if isHandlerFunc(pass, n) && len(n.Args) == 1 {
					inspectCallback(pass, n.Args[0])
				}
			}
			return true
		})
	}
	return nil, nil
}

func inspectCallback(pass *analysis.Pass, expr ast.Expr) {
	lit, ok := ast.Unparen(expr).(*ast.FuncLit)
	if !ok {
		return
	}
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok && isFatal(pass, call) {
			pass.Reportf(call.Pos(), "do not call testing fatal methods from goroutine callbacks")
		}
		return true
	})
}

func isFatal(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "Fatal", "Fatalf", "FailNow":
	default:
		return false
	}
	selection := pass.TypesInfo.Selections[sel]
	return selection != nil && selection.Obj().Pkg() != nil && selection.Obj().Pkg().Path() == "testing" && (isNamed(selection.Recv(), "testing", "T") || isNamed(selection.Recv(), "testing", "B"))
}

func isWaitGroupGo(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Go" {
		return false
	}
	selection := pass.TypesInfo.Selections[sel]
	return selection != nil && selection.Obj().Pkg() != nil && selection.Obj().Pkg().Path() == "sync" && isNamed(selection.Recv(), "sync", "WaitGroup")
}

func isHandlerFunc(pass *analysis.Pass, call *ast.CallExpr) bool {
	typ := pass.TypesInfo.TypeOf(call.Fun)
	return typ != nil && pass.TypesInfo.Types[call.Fun].IsType() && isNamed(typ, "net/http", "HandlerFunc")
}

func isNamed(typ types.Type, pkg, name string) bool {
	typ = types.Unalias(typ)
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = types.Unalias(ptr.Elem())
	}
	named, ok := typ.(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg && named.Obj().Name() == name
}
