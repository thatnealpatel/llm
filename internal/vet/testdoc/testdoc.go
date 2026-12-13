package testdoc

import (
	"go/ast"
	"strings"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags attached doc comments on
// test and benchmark functions.
var Analyzer = &analysis.Analyzer{
	Name: "testdoc",
	Doc:  "omit doc comments on test and benchmark functions",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	for _, file := range pass.Files {
		if !vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Doc != nil && (strings.HasPrefix(fn.Name.Name, "Test") || strings.HasPrefix(fn.Name.Name, "Benchmark")) {
				pass.Reportf(fn.Pos(), "omit doc comments on test and benchmark functions")
			}
		}
	}
	return nil, nil
}
