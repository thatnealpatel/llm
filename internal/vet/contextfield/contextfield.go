// Package contextfield flags context.Context fields in structs.
package contextfield

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"

	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "contextfield",
	Doc:  "flag context.Context fields in structs",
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
		ast.Inspect(file, func(node ast.Node) bool {
			strct, ok := node.(*ast.StructType)
			if !ok {
				return true
			}
			for _, field := range strct.Fields.List {
				if isContext(pass.TypesInfo.TypeOf(field.Type)) {
					pass.Reportf(field.Pos(), "do not store context.Context in a struct; pass it to methods instead")
				}
			}
			return true
		})
	}
	return nil, nil
}

func isContext(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == "context" && obj.Name() == "Context"
}
