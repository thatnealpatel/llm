package compactlit

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags compact keyed struct
// literals with at least three fields.
var Analyzer = &analysis.Analyzer{
	Name: "compactlit",
	Doc:  "put each struct literal field on its own line",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	for _, file := range pass.Files {
		if !strings.HasSuffix(pass.Fset.File(file.Pos()).Name(), ".go") {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || len(lit.Elts) < 3 || pass.Fset.Position(lit.Lbrace).Line != pass.Fset.Position(lit.Rbrace).Line {
				return true
			}
			typ := pass.TypesInfo.TypeOf(lit)
			if typ == nil {
				return true
			}
			if _, ok := typ.Underlying().(*types.Struct); !ok {
				return true
			}
			for _, elt := range lit.Elts {
				if _, ok := elt.(*ast.KeyValueExpr); !ok {
					return true
				}
			}
			pass.Reportf(lit.Pos(), "put each struct literal field on its own line")
			return true
		})
	}
	return nil, nil
}
