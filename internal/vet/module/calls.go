package module

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"patel.codes/llm/internal/vet"
)

// Calls joins declarations and references
// by source position across package
// variants.
type Calls struct {
	Funcs   []*Function
	Sites   map[token.Position][]Site
	Escapes map[token.Position]bool
}

type Function struct {
	Func *types.Func
	Decl *ast.FuncDecl
	Pkg  *packages.Package
	Pos  token.Position
}

// Site arguments align with signature
// parameters, without a method-expression
// receiver. A nil argument denotes an
// unknown component of a tuple-valued
// call. Body is the innermost enclosing
// function body, or nil at package scope.
type Site struct {
	Call   *ast.CallExpr
	Args   []ast.Expr
	Info   *types.Info
	Body   *ast.BlockStmt
	Test   bool
	Spread bool
	Pos    token.Position
}

// BuildCalls collects production
// declarations and all direct calls and
// value uses, including tests. Even a
// test-only value use makes a function
// escape. Index.Pkgs must contain all
// module package variants, not just
// report targets.
func BuildCalls(index *Index) *Calls {
	out := &Calls{
		Sites:   make(map[token.Position][]Site),
		Escapes: make(map[token.Position]bool),
	}
	decls := make(map[token.Position]bool)
	sites := make(map[token.Position]bool)
	for _, pkg := range index.Pkgs {
		if pkg.Fset == nil || pkg.TypesInfo == nil {
			continue
		}
		info := pkg.TypesInfo
		direct := make(map[*ast.Ident]bool)
		for _, file := range pkg.Syntax {
			test := vet.IsTestFile(pkg.Fset, file.Pos())
			if !test && !vet.IsSelfPath(pkg.PkgPath) && pkg.PkgPath != "patel.codes/llm/cmd/yet" {
				for _, decl := range file.Decls {
					fd, ok := decl.(*ast.FuncDecl)
					if !ok || fd.Body == nil || fd.Name.Name == "_" {
						continue
					}
					fn, ok := info.Defs[fd.Name].(*types.Func)
					if !ok {
						continue
					}
					pos := pkg.Fset.Position(fn.Origin().Pos())
					if decls[pos] {
						continue
					}
					decls[pos] = true
					out.Funcs = append(out.Funcs, &Function{
						Func: fn,
						Decl: fd,
						Pkg:  pkg,
						Pos:  pos,
					})
				}
			}
			var walk func(ast.Node, *ast.BlockStmt)
			walk = func(node ast.Node, body *ast.BlockStmt) {
				ast.Inspect(node, func(node ast.Node) bool {
					switch n := node.(type) {
					case *ast.FuncDecl:
						walk(n.Type, body)
						if n.Body != nil {
							walk(n.Body, n.Body)
						}
						return false
					case *ast.FuncLit:
						walk(n.Type, body)
						walk(n.Body, n.Body)
						return false
					case *ast.CallExpr:
						id, selection := calledIdent(info, n.Fun)
						if id == nil {
							return true
						}
						fn, ok := info.Uses[id].(*types.Func)
						if !ok {
							return true
						}
						direct[id] = true
						pos := pkg.Fset.Position(n.Lparen)
						if sites[pos] {
							return true
						}
						sites[pos] = true
						args := n.Args
						if len(args) == 1 {
							if tuple, ok := info.TypeOf(args[0]).(*types.Tuple); ok {
								args = make([]ast.Expr, tuple.Len())
							}
						}
						if selection != nil && selection.Kind() == types.MethodExpr && len(args) > 0 {
							args = args[1:]
						}
						key := pkg.Fset.Position(fn.Origin().Pos())
						out.Sites[key] = append(out.Sites[key], Site{
							Call:   n,
							Args:   args,
							Info:   info,
							Body:   body,
							Test:   test,
							Spread: n.Ellipsis.IsValid(),
							Pos:    pos,
						})
					}
					return true
				})
			}
			walk(file, nil)
		}
		for id, obj := range info.Uses {
			if fn, ok := obj.(*types.Func); ok && !direct[id] {
				out.Escapes[pkg.Fset.Position(fn.Origin().Pos())] = true
			}
		}
	}
	slices.SortFunc(out.Funcs, func(a, b *Function) int {
		return compareCallPosition(a.Pos, b.Pos)
	})
	for pos, sites := range out.Sites {
		slices.SortFunc(sites, func(a, b Site) int {
			return compareCallPosition(a.Pos, b.Pos)
		})
		out.Sites[pos] = sites
	}
	return out
}

func calledIdent(info *types.Info, expr ast.Expr) (*ast.Ident, *types.Selection) {
	for {
		switch e := ast.Unparen(expr).(type) {
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return e, nil
		case *ast.SelectorExpr:
			return e.Sel, info.Selections[e]
		default:
			return nil, nil
		}
	}
}

func compareCallPosition(a, b token.Position) int {
	if c := strings.Compare(a.Filename, b.Filename); c != 0 {
		return c
	}
	return a.Offset - b.Offset
}
