package argfunc

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

const threshold = 3

var Analyzer = &analysis.Analyzer{
	Name:     "argfunc",
	Doc:      "flag functions with 3+ parameters of function type; migrate to a params struct",
	Run:      run,
	Requires: []*analysis.Analyzer{inspect.Analyzer},
}

func run(pass *analysis.Pass) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	filter := []ast.Node{(*ast.FuncDecl)(nil)}
	insp.Preorder(filter, func(n ast.Node) {
		decl := n.(*ast.FuncDecl)
		obj := pass.TypesInfo.Defs[decl.Name]
		if obj == nil {
			return
		}
		sig, ok := obj.Type().(*types.Signature)
		if !ok {
			return
		}
		count := countFuncParams(sig)
		if count >= threshold {
			pass.Reportf(decl.Name.Pos(), "%s has %d function-typed parameters; consider a params struct", decl.Name.Name, count)
		}
	})
	return nil, nil
}

func countFuncParams(sig *types.Signature) int {
	params := sig.Params()
	n := 0
	for i := range params.Len() {
		t := params.At(i).Type()
		if sig.Variadic() && i == params.Len()-1 {
			// Variadic param: unwrap the slice.
			if sl, ok := t.(*types.Slice); ok {
				t = sl.Elem()
			}
		}
		if _, ok := t.Underlying().(*types.Signature); ok {
			n++
		}
	}
	return n
}
