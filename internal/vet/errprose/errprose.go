// Package errprose flags test assertions
// on error prose — the string returned
// by .Error(). Tests must use errors.Is
// against named sentinels.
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
	Doc:      "flag test assertions on error prose; use errors.Is with named sentinels",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

// stringsFuncs are the strings package
// functions that, when called with an
// error-derived argument, constitute a
// prose assertion.
var stringsFuncs = map[string]bool{
	"Contains":  true,
	"HasPrefix": true,
	"HasSuffix": true,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}

	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	// errorDefs maps *types.Var to true
	// if that variable was defined as the
	// result of an .Error() call — our
	// one-hop tracking set.
	errorDefs := buildErrorDefs(pass, insp)

	filter := []ast.Node{(*ast.CallExpr)(nil), (*ast.BinaryExpr)(nil)}
	insp.Preorder(filter, func(n ast.Node) {
		if !vet.IsTestFile(pass.Fset, n.Pos()) {
			return
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			checkStringsCall(pass, node, errorDefs)
		case *ast.BinaryExpr:
			checkEquality(pass, node, errorDefs)
		}
	})
	return nil, nil
}

func checkStringsCall(pass *analysis.Pass, call *ast.CallExpr, errorDefs map[*types.Var]bool) {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn == nil || fn.Pkg() == nil {
		return
	}
	if fn.Pkg().Path() != "strings" || !stringsFuncs[fn.Name()] {
		return
	}
	for _, arg := range call.Args {
		if derivesFromError(pass, arg, errorDefs) {
			pass.Reportf(call.Pos(), "assertion on error prose: use errors.Is with a named sentinel")
			return
		}
	}
}

func checkEquality(pass *analysis.Pass, expr *ast.BinaryExpr, errorDefs map[*types.Var]bool) {
	if expr.Op != token.EQL && expr.Op != token.NEQ {
		return
	}
	if derivesFromError(pass, expr.X, errorDefs) || derivesFromError(pass, expr.Y, errorDefs) {
		pass.Reportf(expr.Pos(), "assertion on error prose: use errors.Is with a named sentinel")
	}
}

func derivesFromError(pass *analysis.Pass, expr ast.Expr, errorDefs map[*types.Var]bool) bool {
	if isErrorCall(pass, expr) {
		return true
	}
	ident, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	obj := pass.TypesInfo.Uses[ident]
	if obj == nil {
		return false
	}
	v, ok := obj.(*types.Var)
	if !ok {
		return false
	}
	return errorDefs[v]
}

func isErrorCall(pass *analysis.Pass, expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Error" {
		return false
	}
	fn := pass.TypesInfo.ObjectOf(sel.Sel)
	if fn == nil {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return false
	}
	// The error interface's Error() method: no params, one
	// string return.
	if sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return false
	}
	if sig.Recv() == nil {
		return false
	}
	if types.Identical(sig.Results().At(0).Type(), types.Typ[types.String]) {
		return implementsError(pass, sig.Recv().Type())
	}
	return false
}

func implementsError(pass *analysis.Pass, typ types.Type) bool {
	errorType := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
	return types.Implements(typ, errorType) ||
		types.Implements(types.NewPointer(typ), errorType)
}

func buildErrorDefs(pass *analysis.Pass, insp *inspector.Inspector) map[*types.Var]bool {
	m := make(map[*types.Var]bool)
	filter := []ast.Node{(*ast.AssignStmt)(nil)}
	insp.Preorder(filter, func(n ast.Node) {
		if !vet.IsTestFile(pass.Fset, n.Pos()) {
			return
		}
		assign := n.(*ast.AssignStmt)
		for i, rhs := range assign.Rhs {
			if !isErrorCall(pass, rhs) {
				continue
			}
			if i >= len(assign.Lhs) {
				continue
			}
			ident, ok := assign.Lhs[i].(*ast.Ident)
			if !ok {
				continue
			}
			obj := pass.TypesInfo.Defs[ident]
			if obj == nil {
				obj = pass.TypesInfo.ObjectOf(ident)
			}
			if v, ok := obj.(*types.Var); ok {
				m[v] = true
			}
		}
	})
	return m
}
