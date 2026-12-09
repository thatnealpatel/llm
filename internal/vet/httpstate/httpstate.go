// Package httpstate flags package-level
// vars that carry HTTP client state or
// base-URL strings — mutable seams that
// must be constructor-injected.
package httpstate

import (
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "httpstate",
	Doc:  "flag package-level vars carrying HTTP client state or URL literals",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				if isHTTPClientType(vs.Type) {
					pass.Reportf(vs.Pos(), "package-level var of HTTP client type; inject via constructor parameter")
					continue
				}
				if isStringType(vs.Type) && initContainsURL(vs.Values) {
					pass.Reportf(vs.Pos(), "package-level string var with http(s):// literal; use a const or inject via constructor parameter")
					continue
				}
				// Untyped var: infer from initializer.
				if vs.Type == nil {
					if anyValueIsHTTPClient(vs.Values) {
						pass.Reportf(vs.Pos(), "package-level var of HTTP client type; inject via constructor parameter")
					} else if initContainsURL(vs.Values) {
						pass.Reportf(vs.Pos(), "package-level string var with http(s):// literal; use a const or inject via constructor parameter")
					}
				}
			}
		}
	}
	return nil, nil
}

func isHTTPClientType(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	switch t := expr.(type) {
	case *ast.StarExpr:
		return isSel(t.X, "http", "Client")
	case *ast.SelectorExpr:
		return isSel(t, "http", "Client") || isSel(t, "http", "RoundTripper")
	}
	return false
}

func isSel(expr ast.Expr, pkg, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	return id.Name == pkg && sel.Sel.Name == name
}

func isStringType(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == "string"
}

func anyValueIsHTTPClient(values []ast.Expr) bool {
	return slices.ContainsFunc(values, exprIsHTTPClient)
}

func exprIsHTTPClient(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return exprIsHTTPClient(e.X)
		}
	case *ast.CompositeLit:
		return isHTTPClientType(e.Type) || isSel(e.Type, "http", "Client")
	case *ast.CallExpr:
		// new(http.Client)
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "new" && len(e.Args) == 1 {
			return isSel(e.Args[0], "http", "Client")
		}
	}
	return false
}

func initContainsURL(values []ast.Expr) bool {
	return slices.ContainsFunc(values, exprContainsURL)
}

func exprContainsURL(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		if strings.Contains(val, "http://") || strings.Contains(val, "https://") {
			found = true
		}
		return !found
	})
	return found
}
