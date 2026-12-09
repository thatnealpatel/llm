package antisynctest

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"

	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "antisynctest",
	Doc:  "flag clock-injection seams in production code; time.Now is deterministic under synctest.Test",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		if vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch t := n.(type) {
			case *ast.StructType:
				for _, f := range t.Fields.List {
					if !isClockSignature(pass.TypesInfo.TypeOf(f.Type)) {
						continue
					}
					pass.Reportf(f.Pos(), "func() time.Time field injects a clock; time.Now is deterministic under synctest.Test")
				}
			case *ast.InterfaceType:
				for _, m := range t.Methods.List {
					if len(m.Names) == 0 || m.Names[0].Name != "Now" {
						continue
					}
					if !isClockSignature(pass.TypesInfo.TypeOf(m.Type)) {
						continue
					}
					pass.Reportf(m.Pos(), "interface method Now() time.Time injects a clock; time.Now is deterministic under synctest.Test")
				}
			}
			return true
		})
	}
	return nil, nil
}

func isClockSignature(t types.Type) bool {
	if t == nil {
		return false
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok || sig.Variadic() || sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return false
	}
	named, ok := types.Unalias(sig.Results().At(0).Type()).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == "time" && obj.Name() == "Time"
}
