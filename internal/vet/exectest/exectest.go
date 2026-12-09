package exectest

import (
	"go/ast"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"

	"patel.codes/llm/internal/vet"
)

const execPkg = "os/exec"

var Analyzer = &analysis.Analyzer{
	Name:     "exectest",
	Doc:      "flag exec.Command and exec.CommandContext in test files",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	filter := []ast.Node{(*ast.CallExpr)(nil)}
	insp.Preorder(filter, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		if !vet.IsTestFile(pass.Fset, call.Pos()) {
			return
		}
		fn := typeutil.StaticCallee(pass.TypesInfo, call)
		if fn == nil || fn.Pkg() == nil {
			return
		}
		if fn.Pkg().Path() == execPkg && (fn.Name() == "Command" || fn.Name() == "CommandContext") {
			pass.Reportf(call.Pos(), "exec.%s is banned in tests", fn.Name())
		}
	})
	return nil, nil
}
