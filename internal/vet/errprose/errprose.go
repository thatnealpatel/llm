// Package errprose flags tests that identify errors by their messages.
package errprose

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name:     "errprose",
	Doc:      "use errors.Is or errors.As rather than matching error messages in tests",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	info := pass.TypesInfo
	messages := make(map[types.Object]types.Type)
	message := func(x ast.Expr) types.Type {
		if id, ok := ast.Unparen(x).(*ast.Ident); ok {
			return messages[info.Uses[id]]
		}
		return receiver(info, x)
	}
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	filter := []ast.Node{(*ast.AssignStmt)(nil), (*ast.ValueSpec)(nil), (*ast.BinaryExpr)(nil), (*ast.CallExpr)(nil)}
	insp.Preorder(filter, func(n ast.Node) {
		if !vet.IsTestFile(pass.Fset, n.Pos()) {
			return
		}
		switch expr := n.(type) {
		case *ast.ValueSpec:
			if len(expr.Names) == len(expr.Values) {
				for i, id := range expr.Names {
					messages[info.Defs[id]] = receiver(info, expr.Values[i])
				}
			}
			return
		case *ast.AssignStmt:
			for i, lhs := range expr.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				obj := info.ObjectOf(id)
				if len(expr.Lhs) != len(expr.Rhs) {
					delete(messages, obj)
					continue
				}
				messages[obj] = receiver(info, expr.Rhs[i])
			}
			return
		case *ast.BinaryExpr:
			if expr.Op != token.EQL && expr.Op != token.NEQ {
				return
			}
			x, y := message(expr.X), message(expr.Y)
			if x == nil {
				x, y = y, x
			}
			if x == nil || y == nil && !types.IsInterface(x) {
				return
			}
		case *ast.CallExpr:
			if len(expr.Args) != 2 || message(expr.Args[1]) == nil {
				return
			}
			fn := typeutil.StaticCallee(info, expr)
			if fn == nil {
				return
			}
			switch fn.FullName() {
			case "strings.Contains", "strings.HasPrefix", "strings.HasSuffix":
			default:
				return
			}
		}
		pass.Reportf(n.Pos(), "use errors.Is or errors.As instead of matching an error by its message")
	})
	return nil, nil
}

func receiver(info *types.Info, expr ast.Expr) types.Type {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return nil
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Error" {
		return nil
	}
	method := info.Selections[sel]
	if method == nil || method.Kind() != types.MethodVal {
		return nil
	}
	sig := method.Type().(*types.Signature)
	if sig.Params().Len() != 0 || sig.Results().Len() != 1 || !types.Identical(sig.Results().At(0).Type(), types.Typ[types.String]) {
		return nil
	}
	return method.Recv()
}
