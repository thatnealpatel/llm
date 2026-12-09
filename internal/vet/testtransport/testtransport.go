package testtransport

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags concrete RoundTripper
// types declared in tests.
var Analyzer = &analysis.Analyzer{
	Name: "testtransport",
	Doc:  "use httptest clients rather than test-defined RoundTrippers",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	transport := roundTripper(pass.Pkg, make(map[*types.Package]bool))
	if transport == nil {
		return nil, nil
	}
	for _, file := range pass.Files {
		if !vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok || spec.Assign.IsValid() {
				return true
			}
			obj := pass.TypesInfo.Defs[spec.Name]
			if obj == nil {
				return true
			}
			typ := obj.Type()
			if _, ok := typ.Underlying().(*types.Interface); ok {
				return true
			}
			if types.Implements(typ, transport) || types.Implements(types.NewPointer(typ), transport) {
				pass.Reportf(spec.Name.Pos(), "use httptest.NewTestServer(t, h).Client() rather than a test-defined RoundTripper")
			}
			return true
		})
	}
	return nil, nil
}

func roundTripper(pkg *types.Package, visited map[*types.Package]bool) *types.Interface {
	if visited[pkg] {
		return nil
	}
	visited[pkg] = true
	if pkg.Path() == "net/http" {
		return pkg.Scope().Lookup("RoundTripper").Type().Underlying().(*types.Interface)
	}
	for _, imported := range pkg.Imports() {
		if transport := roundTripper(imported, visited); transport != nil {
			return transport
		}
	}
	return nil
}
