// Package exttest flags external test
// packages (package foo_test) that are
// not analysistest suites.
package exttest

import (
	"go/ast"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const analysistestPath = "golang.org/x/tools/go/analysis/analysistest"

var Analyzer = &analysis.Analyzer{
	Name: "exttest",
	Doc:  "flag external test packages not sanctioned by an analysistest import",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	name := pass.Pkg.Name()
	if !strings.HasSuffix(name, "_test") {
		return nil, nil
	}
	if importsAnalysistest(pass.Files) {
		return nil, nil
	}
	for _, f := range pass.Files {
		pass.Reportf(f.Package, "external test package %s is not sanctioned: use package %s", name, strings.TrimSuffix(name, "_test"))
	}
	return nil, nil
}

func importsAnalysistest(files []*ast.File) bool {
	for _, f := range files {
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if path == analysistestPath {
				return true
			}
		}
	}
	return false
}
