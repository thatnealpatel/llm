package gotwant

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"
	"unicode"

	"golang.org/x/tools/go/analysis"
	"patel.codes/llm/internal/vet"
)

// Analyzer flags expected/should wording
// in testing formatted failures.
var Analyzer = &analysis.Analyzer{
	Name: "gotwant",
	Doc:  "use got/want formats for testing assertions",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if vet.IsSelfPkg(pass) {
		return nil, nil
	}
	for _, file := range pass.Files {
		if !vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			index := formatIndex(pass, call)
			if index < 0 || len(call.Args) <= index {
				return true
			}
			value := pass.TypesInfo.Types[call.Args[index]].Value
			if value == nil || value.Kind() != constant.String {
				return true
			}
			for _, word := range strings.FieldsFunc(strings.ToLower(constant.StringVal(value)), func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
			}) {
				if word == "expected" || word == "should" {
					pass.Reportf(call.Pos(), "use got/want formats for testing assertions")
					break
				}
			}
			return true
		})
	}
	return nil, nil
}

func formatIndex(pass *analysis.Pass, call *ast.CallExpr) int {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Errorf" && sel.Sel.Name != "Fatalf") {
		return -1
	}
	selection := pass.TypesInfo.Selections[sel]
	if selection == nil || selection.Obj().Pkg() == nil || selection.Obj().Pkg().Path() != "testing" {
		return -1
	}
	typ := types.Unalias(selection.Recv())
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = types.Unalias(ptr.Elem())
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "testing" || (named.Obj().Name() != "T" && named.Obj().Name() != "B") {
		return -1
	}
	if selection.Kind() == types.MethodExpr {
		return 1
	}
	return 0
}
