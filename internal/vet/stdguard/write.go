package stdguard

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

func checkWrites(pass *analysis.Pass, start token.Pos, body *ast.BlockStmt, list []ast.Stmt) {
	for i := 1; i < len(list); i++ {
		assign, ok := list[i-1].(*ast.AssignStmt)
		if !ok {
			continue
		}
		guard, ok := list[i].(*ast.IfStmt)
		if !ok || guard.Init != nil {
			continue
		}
		var next ast.Stmt
		if i+1 < len(list) {
			next = list[i+1]
		}
		checkWrite(pass, start, body, assign, guard, next)
	}
}

func checkWrite(pass *analysis.Pass, start token.Pos, body *ast.BlockStmt, assign *ast.AssignStmt, guard *ast.IfStmt, next ast.Stmt) {
	if len(assign.Lhs) != 2 || len(assign.Rhs) != 1 {
		return
	}
	info := pass.TypesInfo
	call, ok := ast.Unparen(assign.Rhs[0]).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return
	}
	sig := writerSignature(info, call.Fun)
	if sig == nil {
		return
	}
	count := variable(info, assign.Lhs[0])
	errVar := variable(info, assign.Lhs[1])
	data := variable(info, call.Args[0])
	localType := func(v *types.Var, t types.Type) bool {
		return v != nil && v.Pos() >= start && v.Pos() < body.End() && types.Identical(v.Type(), t)
	}
	if !localType(count, sig.Results().At(0).Type()) || !localType(errVar, sig.Results().At(1).Type()) ||
		!localType(data, sig.Params().At(0).Type()) {
		return
	}
	cmp := guardedComparison(info, errVar, guard, next)
	if cmp != nil && comparesLength(info, cmp, count, data) && stableLocals(info, body, count, errVar, data) {
		pass.ReportRangef(cmp, "redundant write count check: io.Writer returns an error on a short write")
	}
}

func writerSignature(info *types.Info, fun ast.Expr) *types.Signature {
	sel, ok := ast.Unparen(fun).(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	selection := info.Selections[sel]
	if selection == nil || selection.Kind() != types.MethodVal {
		return nil
	}
	fn := selection.Obj().(*types.Func)
	if fn.Name() != "Write" || fn.Pkg() == nil {
		return nil
	}
	// Identity with a documented Write
	// method also fixes its exact signature.
	var name string
	switch fn.Pkg().Path() {
	case "io":
		name = "Writer"
	case "os":
		name = "File"
	default:
		return nil
	}
	obj, _, _ := types.LookupFieldOrMethod(fn.Pkg().Scope().Lookup(name).Type(), true, nil, "Write")
	if obj != fn {
		return nil
	}
	return fn.Signature()
}

// No statement may execute between the nil-error test and the comparison.
func guardedComparison(info *types.Info, errVar *types.Var, guard *ast.IfStmt, next ast.Stmt) *ast.BinaryExpr {
	expr := guard.Cond
	if and, ok := ast.Unparen(expr).(*ast.BinaryExpr); ok && and.Op == token.LAND {
		if variable(info, nilOperand(info, and.X, token.EQL)) == errVar {
			cmp, _ := ast.Unparen(and.Y).(*ast.BinaryExpr)
			return cmp
		}
	}
	var stmt ast.Stmt
	switch {
	case variable(info, nilOperand(info, expr, token.EQL)) == errVar:
		stmt = guard.Body
	case variable(info, nilOperand(info, expr, token.NEQ)) == errVar:
		stmt = guard.Else
		if stmt == nil && len(guard.Body.List) == 1 {
			if _, ok := guard.Body.List[0].(*ast.ReturnStmt); ok {
				stmt = next
			}
		}
	}
	if block, ok := stmt.(*ast.BlockStmt); ok && len(block.List) > 0 {
		stmt = block.List[0]
	}
	if branch, ok := stmt.(*ast.IfStmt); ok && branch.Init == nil {
		cmp, _ := ast.Unparen(branch.Cond).(*ast.BinaryExpr)
		return cmp
	}
	return nil
}

func comparesLength(info *types.Info, cmp *ast.BinaryExpr, count, data *types.Var) bool {
	switch cmp.Op {
	case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
	default:
		return false
	}
	x, y := cmp.X, cmp.Y
	if variable(info, y) == count {
		x, y = y, x
	}
	length, ok := ast.Unparen(y).(*ast.CallExpr)
	return variable(info, x) == count && ok && isBuiltin(info, length.Fun, "len") &&
		len(length.Args) == 1 && variable(info, length.Args[0]) == data
}

func stableLocals(info *types.Info, body *ast.BlockStmt, count, errVar, data *types.Var) bool {
	tracked := func(v *types.Var) bool { return v == count || v == errVar || v == data }
	for n := range ast.Preorder(body) {
		switch n := n.(type) {
		case *ast.UnaryExpr:
			if n.Op == token.AND && tracked(variable(info, n.X)) {
				return false
			}
		case *ast.FuncLit:
			for child := range ast.Preorder(n.Body) {
				if id, ok := child.(*ast.Ident); ok && tracked(variable(info, id)) {
					return false
				}
			}
		}
	}
	return true
}
