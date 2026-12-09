// Package nolatest defines a go/analysis
// pass that flags every `:latest` string
// literal in Go source. Container
// image tags must use explicit semver;
// `:latest` is a drift hazard.
package nolatest

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags `:latest` string
// literals so no container image
// reference silently drifts.
var Analyzer = &analysis.Analyzer{
	Name: "nolatest",
	Doc:  "flag :latest string literals; container images must use explicit semver tags",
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
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if strings.Contains(val, ":latest") {
				pass.Reportf(lit.Pos(), "string literal contains \":latest\": use an explicit semver tag")
			}
			return true
		})
	}
	return nil, nil
}
