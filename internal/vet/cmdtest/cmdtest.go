package cmdtest

import (
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
	"patel.codes/yah/internal/vet"
)

// Analyzer flags test files in this project's cmd tree.
var Analyzer = &analysis.Analyzer{
	Name: "cmdtest",
	Doc:  "put business logic and its tests in internal packages",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	path := pass.Pkg.Path()
	for _, file := range pass.Files {
		inCmd := path == "patel.codes/yah/cmd" || strings.HasPrefix(path, "patel.codes/yah/cmd/")
		if !inCmd && path == "patel.codes/yah/cmd_test" {
			inCmd = filepath.Base(filepath.Dir(pass.Fset.File(file.Pos()).Name())) == "cmd"
		}
		if inCmd && vet.IsTestFile(pass.Fset, file.Pos()) {
			pass.Reportf(file.Package, "put business logic and its tests in internal packages")
		}
	}
	return nil, nil
}
