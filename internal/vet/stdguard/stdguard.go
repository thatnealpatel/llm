// Package stdguard flags redundant guards implied by standard-library contracts.
package stdguard

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"

	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "stdguard",
	Doc:  "flag redundant io.Writer count checks and exec.Cmd.Cancel process checks",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	for _, file := range pass.Files {
		if vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		for n := range ast.Preorder(file) {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Body != nil {
					checkFunc(pass, n.Pos(), n.Body)
				}
			case *ast.FuncLit:
				checkFunc(pass, n.Pos(), n.Body)
			}
		}
	}
	return nil, nil
}

func checkFunc(pass *analysis.Pass, start token.Pos, body *ast.BlockStmt) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BlockStmt:
			checkWrites(pass, start, body, n.List)
		case *ast.CaseClause:
			checkWrites(pass, start, body, n.Body)
		case *ast.CommClause:
			checkWrites(pass, start, body, n.Body)
		case *ast.IfStmt:
			if assign, ok := n.Init.(*ast.AssignStmt); ok {
				checkWrite(pass, start, body, assign, n, nil)
			}
		case *ast.AssignStmt:
			checkCancel(pass, body, n)
		}
		return true
	})
}

func variable(info *types.Info, expr ast.Expr) *types.Var {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	v, _ := info.ObjectOf(id).(*types.Var)
	return v
}

func nilOperand(info *types.Info, expr ast.Expr, op token.Token) ast.Expr {
	cmp, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok || cmp.Op != op {
		return nil
	}
	if isBuiltin(info, cmp.Y, "nil") {
		return cmp.X
	}
	if isBuiltin(info, cmp.X, "nil") {
		return cmp.Y
	}
	return nil
}

func isBuiltin(info *types.Info, expr ast.Expr, name string) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && info.Uses[id] == types.Universe.Lookup(name)
}
