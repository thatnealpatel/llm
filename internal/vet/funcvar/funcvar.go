package funcvar

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"

	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "funcvar",
	Doc:  "flag package-level vars whose underlying type is a func type",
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
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for _, name := range vs.Names {
					obj := pass.TypesInfo.Defs[name]
					if obj == nil {
						continue
					}
					if _, ok := obj.Type().Underlying().(*types.Signature); ok {
						pass.Reportf(vs.Pos(), "package-level var %s has func type; inject via constructor parameter", name.Name)
					}
				}
			}
		}
	}
	return nil, nil
}
