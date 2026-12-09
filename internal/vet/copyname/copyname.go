package copyname

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags variable declarations named copy.
var Analyzer = &analysis.Analyzer{
	Name: "copyname",
	Doc:  "choose a variable name other than copy",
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
		ast.Inspect(file, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || id.Name != "copy" {
				return true
			}
			if _, ok := pass.TypesInfo.Defs[id].(*types.Var); ok {
				pass.Reportf(id.Pos(), "choose a variable name other than copy")
			}
			return true
		})
	}
	return nil, nil
}
