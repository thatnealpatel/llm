package tailreturn

import (
	"go/ast"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "tailreturn",
	Doc:  "report final if statements that only return from a no-result function",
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
		for n := range ast.Preorder(file) {
			var typ *ast.FuncType
			var body *ast.BlockStmt
			switch fn := n.(type) {
			case *ast.FuncDecl:
				typ, body = fn.Type, fn.Body
			case *ast.FuncLit:
				typ, body = fn.Type, fn.Body
			default:
				continue
			}
			if typ.Results.NumFields() != 0 || body == nil || len(body.List) == 0 {
				continue
			}
			s, ok := body.List[len(body.List)-1].(*ast.IfStmt)
			if !ok || s.Else != nil || len(s.Body.List) != 1 {
				continue
			}
			if _, ok := s.Body.List[0].(*ast.ReturnStmt); ok {
				pass.Reportf(s.If, "redundant conditional return at end of function; preserve any side effects")
			}
		}
	}
	return nil, nil
}
