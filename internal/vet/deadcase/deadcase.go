// Package deadcase classifies constants referenced only by production matches.
package deadcase

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"patel.codes/llm/internal/vet"
	"patel.codes/llm/internal/vet/module"
)

// Run joins direct references by declaration
// source position across packages and test
// variants. Match-only references do not
// establish unreachability: persisted data
// or a peer may still supply the value.
func Run(idx *module.Index) []module.Finding {
	decls := make(map[token.Position]string)
	used := make(map[token.Position]bool)
	other := make(map[token.Position]bool)
	for _, p := range idx.Pkgs {
		if p.Module == nil || !p.Module.Main || p.TypesInfo == nil || strings.HasSuffix(p.PkgPath, ".test") {
			continue
		}
		matches := make(map[*ast.Ident]bool)
		for _, file := range p.Syntax {
			if vet.IsTestFile(p.Fset, file.Pos()) {
				continue
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SwitchStmt:
					if n.Tag != nil {
						for _, stmt := range n.Body.List {
							for _, expr := range stmt.(*ast.CaseClause).List {
								mark(matches, expr)
							}
						}
					}
				case *ast.BinaryExpr:
					if n.Op == token.EQL || n.Op == token.NEQ {
						mark(matches, n.X)
						mark(matches, n.Y)
					}
				}
				return true
			})
		}
		for id, obj := range p.TypesInfo.Uses {
			if _, ok := obj.(*types.Const); !ok || vet.IsTestFile(p.Fset, id.Pos()) {
				continue
			}
			pos := p.Fset.Position(obj.Pos())
			used[pos] = true
			if !matches[id] {
				other[pos] = true
			}
		}
		if vet.IsSelfPath(p.PkgPath) || p.PkgPath == "patel.codes/llm/cmd/yet" {
			continue
		}
		for id, obj := range p.TypesInfo.Defs {
			c, ok := obj.(*types.Const)
			if !ok || c.Pkg() == nil || c.Parent() != c.Pkg().Scope() || c.Name() == "_" || vet.IsTestFile(p.Fset, id.Pos()) {
				continue
			}
			basic, ok := c.Type().Underlying().(*types.Basic)
			if !ok || basic.Info()&types.IsUntyped != 0 || isZero(c.Val()) {
				continue
			}
			decls[p.Fset.Position(c.Pos())] = c.Pkg().Name() + "." + c.Name()
		}
	}
	var findings []module.Finding
	for pos, name := range decls {
		if used[pos] && !other[pos] {
			findings = append(findings, module.Finding{Pos: pos, Text: name + " referenced only by production case/equality matches; check whether persisted data or a peer supplies it."})
		}
	}
	slices.SortFunc(findings, func(a, b module.Finding) int {
		if n := strings.Compare(a.Pos.Filename, b.Pos.Filename); n != 0 {
			return n
		}
		if n := a.Pos.Offset - b.Pos.Offset; n != 0 {
			return n
		}
		return strings.Compare(a.Text, b.Text)
	})
	return findings
}

// mark accepts only a direct reference expression,
// allowing parentheses and package qualification but
// not references nested in calls or arithmetic.
func mark(matches map[*ast.Ident]bool, expr ast.Expr) {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.Ident:
		matches[expr] = true
	case *ast.SelectorExpr:
		matches[expr.Sel] = true
	}
}

func isZero(v constant.Value) bool {
	switch v.Kind() {
	case constant.Bool:
		return !constant.BoolVal(v)
	case constant.String:
		return constant.StringVal(v) == ""
	case constant.Int, constant.Float, constant.Complex:
		return constant.Sign(v) == 0
	}
	return false
}
