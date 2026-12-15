package exectest

import (
	"go/ast"
	"go/constant"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"

	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name:     "exectest",
	Doc:      "flag subprocesses in tests except Git commands using t.Context()",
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
		if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "os/exec" {
			return
		}
		switch fn.Name() {
		case "Command":
		case "CommandContext":
			if len(call.Args) >= 2 && testGit(pass, call.Args[0], call.Args[1]) {
				return
			}
		default:
			return
		}
		pass.Reportf(call.Pos(), `avoid subprocesses in tests; only exec.CommandContext(t.Context(), "git", ...) is allowed`)
	})
	return nil, nil
}

func testGit(pass *analysis.Pass, ctx, program ast.Expr) bool {
	name := pass.TypesInfo.Types[program].Value
	if name == nil || constant.StringVal(name) != "git" {
		return false
	}
	call, ok := ast.Unparen(ctx).(*ast.CallExpr)
	if !ok {
		return false
	}
	fn := typeutil.Callee(pass.TypesInfo, call)
	return fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "testing" && fn.Name() == "Context"
}
