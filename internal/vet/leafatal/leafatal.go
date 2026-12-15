package leafatal

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags Fatalf got/want
// assertions in a function's final if
// statement.
var Analyzer = &analysis.Analyzer{
	Name: "leafatal",
	Doc:  "use Errorf for final got/want assertions",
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
		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return false
			}
			stack = append(stack, n)
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			index := formatIndex(pass, call)
			if index < 0 || len(call.Args) <= index {
				return true
			}
			value := pass.TypesInfo.Types[call.Args[index]].Value
			if value == nil || value.Kind() != constant.String || !strings.Contains(constant.StringVal(value), "want") {
				return true
			}
			var nearest *ast.IfStmt
			for i := len(stack) - 2; i >= 0; i-- {
				switch ancestor := stack[i].(type) {
				case *ast.IfStmt:
					if nearest == nil {
						nearest = ancestor
					}
				case *ast.FuncDecl:
					reportFinal(pass, call, nearest, ancestor.Body)
					return true
				case *ast.FuncLit:
					reportFinal(pass, call, nearest, ancestor.Body)
					return true
				}
			}
			return true
		})
	}
	return nil, nil
}

func reportFinal(pass *analysis.Pass, call *ast.CallExpr, nearest *ast.IfStmt, body *ast.BlockStmt) {
	if nearest == nil || body == nil || len(body.List) == 0 || body.List[len(body.List)-1] != nearest {
		return
	}
	for _, stmt := range body.List {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		c, ok := expr.X.(*ast.CallExpr)
		if !ok {
			continue
		}
		fn := typeutil.StaticCallee(pass.TypesInfo, c)
		if fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "testing" && fn.Name() == "Helper" {
			return
		}
	}
	pass.Reportf(call.Pos(), "use Errorf for final got/want assertions")
}

func formatIndex(pass *analysis.Pass, call *ast.CallExpr) int {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Fatalf" {
		return -1
	}
	selection := pass.TypesInfo.Selections[sel]
	if selection == nil || selection.Obj().Pkg() == nil || selection.Obj().Pkg().Path() != "testing" {
		return -1
	}
	typ := types.Unalias(selection.Recv())
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = types.Unalias(ptr.Elem())
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "testing" || (named.Obj().Name() != "T" && named.Obj().Name() != "B") {
		return -1
	}
	if selection.Kind() == types.MethodExpr {
		return 1
	}
	return 0
}
