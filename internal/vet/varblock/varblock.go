package varblock

import (
	"go/ast"
	"go/token"
	"strings"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags consecutive ungrouped
// var or const declarations.
var Analyzer = &analysis.Analyzer{
	Name: "varblock",
	Doc:  "group consecutive declarations of the same kind",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	for _, file := range pass.Files {
		if !strings.HasSuffix(pass.Fset.File(file.Pos()).Name(), ".go") {
			continue
		}
		reportRuns(pass, file.Decls)
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BlockStmt:
				reportStatements(pass, n.List)
			case *ast.CaseClause:
				reportStatements(pass, n.Body)
			case *ast.CommClause:
				reportStatements(pass, n.Body)
			}
			return true
		})
	}
	return nil, nil
}

func reportStatements(pass *analysis.Pass, statements []ast.Stmt) {
	decls := make([]ast.Decl, len(statements))
	for i, stmt := range statements {
		if stmt, ok := stmt.(*ast.DeclStmt); ok {
			decls[i] = stmt.Decl
		}
	}
	reportRuns(pass, decls)
}

func reportRuns(pass *analysis.Pass, decls []ast.Decl) {
	var first *ast.GenDecl
	count := 0
	flush := func() {
		if count >= 2 {
			pass.Reportf(first.Pos(), "group consecutive %s declarations", first.Tok)
		}
	}
	for _, decl := range decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Lparen.IsValid() || (gen.Tok != token.VAR && gen.Tok != token.CONST) {
			flush()
			first, count = nil, 0
			continue
		}
		if first == nil || first.Tok != gen.Tok {
			flush()
			first, count = gen, 1
		} else {
			count++
		}
	}
	flush()
}
