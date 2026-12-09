package stalecapture

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

var Analyzer = &analysis.Analyzer{
	Name:     "stalecapture",
	Doc:      "flag field assignments to a value-receiver inside closures",
	Run:      run,
	Requires: []*analysis.Analyzer{inspect.Analyzer},
}

func run(pass *analysis.Pass) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	filter := []ast.Node{(*ast.FuncDecl)(nil)}
	insp.Preorder(filter, func(n ast.Node) {
		decl := n.(*ast.FuncDecl)
		recvObj := valueRecvObj(pass, decl)
		if recvObj == nil {
			return
		}
		ast.Inspect(decl.Body, func(node ast.Node) bool {
			lit, ok := node.(*ast.FuncLit)
			if !ok {
				return true
			}
			checkClosure(pass, lit, recvObj)
			return false
		})
	})
	return nil, nil
}

// valueRecvObj returns the receiver's [types.Object] when the receiver
// is a non-pointer type. It returns nil for pointer receivers, functions
// without a receiver, or unnamed receivers.
func valueRecvObj(pass *analysis.Pass, decl *ast.FuncDecl) types.Object {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return nil
	}
	field := decl.Recv.List[0]
	if _, isPtr := field.Type.(*ast.StarExpr); isPtr {
		return nil
	}
	if len(field.Names) == 0 {
		return nil
	}
	return pass.TypesInfo.Defs[field.Names[0]]
}

func checkClosure(pass *analysis.Pass, lit *ast.FuncLit, recvObj types.Object) {
	ast.Inspect(lit.Body, func(node ast.Node) bool {
		assign, ok := node.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assign.Lhs {
			if rootIdent(lhs) != nil && selectorRootIs(pass, lhs, recvObj) {
				pass.Reportf(assign.Pos(), "assignment to value-receiver field inside closure captures a stale copy")
			}
		}
		return true
	})
}

// rootIdent returns the leftmost identifier
// in a selector chain (e.g. m.A.B -> m), or
// nil if the expression is not a selector
// chain rooted at an identifier.
func rootIdent(expr ast.Expr) *ast.Ident {
	for {
		switch e := expr.(type) {
		case *ast.SelectorExpr:
			expr = e.X
		case *ast.Ident:
			return e
		default:
			return nil
		}
	}
}

// selectorRootIs reports whether expr is a selector chain (recv.Field or
// recv.A.B) whose root identifier resolves to recvObj.
func selectorRootIs(pass *analysis.Pass, expr ast.Expr, recvObj types.Object) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	root := rootIdent(sel)
	if root == nil {
		return false
	}
	obj := pass.TypesInfo.Uses[root]
	return obj == recvObj
}
