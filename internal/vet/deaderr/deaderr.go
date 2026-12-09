package deaderr

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

type Sentinel struct {
	Pos  token.Position
	Name string
}

type Use struct {
	DeclPos token.Position
}

type Facts struct {
	Sentinels []Sentinel
	Uses      []Use
}

type Finding struct {
	Pos  token.Position
	Name string
}

func (f Finding) Text() string {
	return "sentinel " + f.Name + " is unused"
}

func Extract(fset *token.FileSet, pkg *types.Package, info *types.Info, files []*ast.File) *Facts {
	facts := &Facts{}
	for _, file := range files {
		inTest := strings.HasSuffix(fset.Position(file.Pos()).Filename, "_test.go")
		extractSentinels(fset, pkg, info, file, facts, inTest)
	}
	facts.Uses = ExtractUses(fset, info)
	return facts
}

func ExtractUses(fset *token.FileSet, info *types.Info) []Use {
	uses := make([]Use, 0, len(info.Uses))
	for _, obj := range info.Uses {
		if _, ok := obj.(*types.Var); ok {
			uses = append(uses, Use{DeclPos: fset.Position(obj.Pos())})
		}
	}
	return uses
}

func extractSentinels(fset *token.FileSet, pkg *types.Package, info *types.Info, file *ast.File, facts *Facts, inTest bool) {
	if inTest {
		return
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			if len(vs.Values) != len(vs.Names) {
				continue
			}
			for i, name := range vs.Names {
				obj := info.Defs[name]
				if obj == nil {
					continue
				}
				v, ok := obj.(*types.Var)
				if !ok || v.Parent() != pkg.Scope() {
					continue
				}
				if !isSentinelInit(info, vs.Values[i]) {
					continue
				}
				facts.Sentinels = append(facts.Sentinels, Sentinel{
					Pos:  fset.Position(name.Pos()),
					Name: name.Name,
				})
			}
		}
	}
}

func isSentinelInit(info *types.Info, expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	var fn *types.Func
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		obj := info.Uses[f.Sel]
		if obj == nil {
			return false
		}
		var ok bool
		fn, ok = obj.(*types.Func)
		if !ok {
			return false
		}
	case *ast.Ident:
		obj := info.Uses[f]
		if obj == nil {
			return false
		}
		var ok bool
		fn, ok = obj.(*types.Func)
		if !ok {
			return false
		}
	default:
		return false
	}
	if fn.Pkg() == nil {
		return false
	}
	return (fn.Pkg().Path() == "errors" && fn.Name() == "New") ||
		(fn.Pkg().Path() == "fmt" && fn.Name() == "Errorf")
}

func Report(all []*Facts) []Finding {
	index := make(map[token.Position]Sentinel)
	used := make(map[token.Position]bool)
	for _, f := range all {
		for _, s := range f.Sentinels {
			index[s.Pos] = s
		}
		for _, use := range f.Uses {
			used[use.DeclPos] = true
		}
	}

	var findings []Finding
	for pos, sentinel := range index {
		if used[pos] {
			continue
		}
		findings = append(findings, Finding{
			Pos:  sentinel.Pos,
			Name: sentinel.Name,
		})
	}

	slices.SortFunc(findings, func(a, b Finding) int {
		if c := strings.Compare(a.Pos.Filename, b.Pos.Filename); c != 0 {
			return c
		}
		if a.Pos.Line != b.Pos.Line {
			if a.Pos.Line < b.Pos.Line {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return findings
}
