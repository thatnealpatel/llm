package stdguard

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"
)

func checkCancel(pass *analysis.Pass, body *ast.BlockStmt, assign *ast.AssignStmt) {
	if len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return
	}
	lit, ok := ast.Unparen(assign.Rhs[0]).(*ast.FuncLit)
	if !ok {
		return
	}
	cancel, ok := ast.Unparen(assign.Lhs[0]).(*ast.SelectorExpr)
	if !ok {
		return
	}
	info := pass.TypesInfo
	cmd := variable(info, cancel.X)
	field := selectedObject(info, cancel)
	if cmd == nil || field == nil || field.Name() != "Cancel" || field.Pkg() == nil || field.Pkg().Path() != "os/exec" {
		return
	}
	pkg := field.Pkg()
	cmdType := pkg.Scope().Lookup("Cmd").Type()
	cancelField, _, _ := types.LookupFieldOrMethod(cmdType, true, nil, "Cancel")
	if field != cancelField {
		return
	}
	process, _, _ := types.LookupFieldOrMethod(cmdType, true, nil, "Process")
	var guards []*ast.BinaryExpr
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BinaryExpr:
			sel, ok := ast.Unparen(nilOperand(info, n, token.EQL)).(*ast.SelectorExpr)
			if ok && variable(info, sel.X) == cmd && selectedObject(info, sel) == process {
				guards = append(guards, n)
			}
		}
		return true
	})
	if len(guards) == 0 || !localCommand(info, body, cmd, cancel, process, pkg.Scope().Lookup("CommandContext")) {
		return
	}
	for _, guard := range guards {
		pass.ReportRangef(guard, "redundant Process nil check: os/exec calls Cmd.Cancel only after setting Process")
	}
}

func selectedObject(info *types.Info, sel *ast.SelectorExpr) types.Object {
	if selection := info.Selections[sel]; selection != nil {
		return selection.Obj()
	}
	return nil
}

// Only os/exec may invoke this callback; the command must not escape or
// change identity.
func localCommand(info *types.Info, body *ast.BlockStmt, cmd *types.Var, cancel *ast.SelectorExpr, process, constructor types.Object) bool {
	initialized, safe := false, true
	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		if !safe {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if info.Defs[id] == cmd {
			call, ok := ast.Unparen(initializer(stack[len(stack)-1])).(*ast.CallExpr)
			initialized = ok && typeutil.StaticCallee(info, call) == constructor
		} else if info.Uses[id] == cmd {
			safe = safeCommandUse(info, stack, cancel, process)
		}
		return true
	})
	return initialized && safe
}

func initializer(parent ast.Node) ast.Expr {
	switch decl := parent.(type) {
	case *ast.AssignStmt:
		if len(decl.Lhs) == 1 && len(decl.Rhs) == 1 {
			return decl.Rhs[0]
		}
	case *ast.ValueSpec:
		if len(decl.Names) == 1 && len(decl.Values) == 1 {
			return decl.Values[0]
		}
	}
	return nil
}

func safeCommandUse(info *types.Info, stack []ast.Node, cancel *ast.SelectorExpr, process types.Object) bool {
	parent, stack := unparenParent(stack)
	sel, ok := parent.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	parent, _ = unparenParent(stack)
	obj := selectedObject(info, sel)
	switch obj {
	case selectedObject(info, cancel):
		return sel == cancel
	case process:
		// Allow reads through Process, not
		// access to the field's storage.
		switch parent.(type) {
		case *ast.BinaryExpr, *ast.SelectorExpr:
			return true
		}
		return false
	}
	if method, ok := obj.(*types.Func); ok {
		call, ok := parent.(*ast.CallExpr)
		if !ok || ast.Unparen(call.Fun) != sel {
			return false
		}
		switch method.Name() {
		case "Start", "Run", "Wait", "Output", "CombinedOutput":
			return true
		}
		return false
	}
	return true
}

func unparenParent(stack []ast.Node) (ast.Node, []ast.Node) {
	for len(stack) > 0 {
		last := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, ok := last.(*ast.ParenExpr); !ok {
			return last, stack
		}
	}
	return nil, nil
}
