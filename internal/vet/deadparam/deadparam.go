// Package deadparam reports parameters that are never read or are zero
// at every production call in the module. The unread check overlaps with
// the gopls unusedparams analyzer. The call-site check can flag a
// parameter even when the function reads it.
package deadparam

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"patel.codes/llm/internal/vet/module"
)

func Run(index *module.Index, calls *module.Calls) []module.Finding {
	var findings []module.Finding
	for _, fn := range calls.Funcs {
		if calls.Escapes[fn.Pos] || index.MatchesInterface(fn.Func) {
			continue
		}
		read := parameterReads(fn.Decl.Body, fn.Pkg.TypesInfo)
		sig := fn.Func.Signature()
		for i := range sig.Params().Len() {
			param := sig.Params().At(i)
			var reason string
			if param.Name() != "" && param.Name() != "_" && !read[param] {
				reason = "is never read"
			} else if alwaysZero(calls.Sites[fn.Pos], i, param.Type(), sig.Variadic() && i == sig.Params().Len()-1) {
				reason = "is zero at every production call"
			}
			if reason == "" {
				continue
			}
			name := param.Name()
			if name == "" || name == "_" {
				name = fmt.Sprintf("#%d", i+1)
			}
			findings = append(findings, module.Finding{
				Pos:  fn.Pkg.Fset.Position(param.Pos()),
				Text: fmt.Sprintf("parameter %s of %s %s", name, fn.Func.Name(), reason),
			})
		}
	}
	return findings
}

func parameterReads(body *ast.BlockStmt, info *types.Info) map[types.Object]bool {
	writes := make(map[*ast.Ident]bool)
	ast.Inspect(body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.ASSIGN || n.Tok == token.DEFINE {
				for _, lhs := range n.Lhs {
					if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
						writes[id] = true
					}
				}
			}
		case *ast.RangeStmt:
			for _, lhs := range []ast.Expr{n.Key, n.Value} {
				if lhs != nil {
					if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
						writes[id] = true
					}
				}
			}
		}
		return true
	})
	read := make(map[types.Object]bool)
	ast.Inspect(body, func(node ast.Node) bool {
		if id, ok := node.(*ast.Ident); ok && !writes[id] {
			if obj := info.Uses[id]; obj != nil {
				read[obj] = true
			}
		}
		return true
	})
	return read
}

func alwaysZero(sites []module.Site, i int, typ types.Type, variadic bool) bool {
	prod := false
	for _, site := range sites {
		if site.Test {
			continue
		}
		prod = true
		if variadic {
			if site.Spread || len(site.Args) != i {
				return false
			}
		} else if i >= len(site.Args) || site.Args[i] == nil || !zeroLiteral(site.Info, site.Args[i], typ) {
			return false
		}
	}
	return prod
}

func zeroLiteral(info *types.Info, expr ast.Expr, typ types.Type) bool {
	expr = ast.Unparen(expr)
	if _, basic := typ.Underlying().(*types.Basic); !basic {
		id, ok := expr.(*ast.Ident)
		return ok && info.Uses[id] == types.Universe.Lookup("nil")
	}
	switch e := expr.(type) {
	case *ast.Ident:
		switch obj := info.Uses[e].(type) {
		case *types.Nil:
			return true
		case *types.Const:
			return obj.Parent() == types.Universe && obj.Name() == "false"
		}
	case *ast.BasicLit:
		value := info.Types[e].Value
		if value == nil {
			return false
		}
		switch value.Kind() {
		case constant.String:
			return constant.StringVal(value) == ""
		case constant.Int, constant.Float, constant.Complex:
			return constant.Sign(value) == 0
		}
	}
	return false
}
