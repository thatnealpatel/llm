package testseam

import (
	"go/ast"
	"go/token"
	"regexp"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags explicitly test-only
// documentation on production struct
// fields and top-level declarations.
var Analyzer = &analysis.Analyzer{
	Name: "testseam",
	Doc:  "production configuration must express a production contract rather than a test-only injection seam",
	Run:  run,
}

var phrase = regexp.MustCompile(`(?i)\b(test\s+seam|(in|for|by|from)\s+tests|tests\s+(set|override|inject|use|need|substitute)|httptest)\b`)

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	report := func(pos token.Pos, doc *ast.CommentGroup) {
		if doc != nil && phrase.MatchString(doc.Text()) {
			pass.Reportf(pos, "%s", pass.Analyzer.Doc)
		}
	}
	for _, file := range pass.Files {
		if vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				report(decl.Pos(), decl.Doc)
			case *ast.GenDecl:
				if decl.Tok == token.IMPORT {
					continue
				}
				report(decl.Pos(), decl.Doc)
				for _, spec := range decl.Specs {
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						report(spec.Pos(), spec.Doc)
					case *ast.ValueSpec:
						report(spec.Pos(), spec.Doc)
					}
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			strct, ok := n.(*ast.StructType)
			if !ok {
				return true
			}
			for _, field := range strct.Fields.List {
				report(field.Pos(), field.Doc)
			}
			return true
		})
	}
	return nil, nil
}
