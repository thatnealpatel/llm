// Package testsleep flags time.Sleep
// calls in test files that are not
// lexically enclosed in a synctest.Test
// func literal. Wall-clock sleeps in
// tests are timing hazards; synctest's
// fake clock is the alternative.
//
// A sleep inside the bubble is still
// flagged when its enclosing closure
// escapes — stored in a struct field,
// assigned through a selector, or
// passed as an argument — because the
// invoker is code defined outside the
// bubble; the lexical position launders
// the sleep. Pace such tests with a
// channel-gated hook and an in-bubble
// goroutine. See #506.
package testsleep

import (
	"go/ast"
	"go/types"
	"slices"

	"golang.org/x/tools/go/analysis"

	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "testsleep",
	Doc:  "flag time.Sleep in test files outside a synctest.Test func literal, or inside one only via an escaping closure",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		if !vet.IsTestFile(pass.Fset, file.Pos()) {
			continue
		}
		bubbles := vet.SynctestBubbles(pass, file)
		ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if !isTimeSleep(pass, call) {
				return true
			}
			bubble := enclosingBubble(stack, bubbles)
			if bubble == nil {
				pass.Reportf(call.Pos(), "time.Sleep in test outside synctest.Test bubble")
				return true
			}
			if escapes(stack, bubble) {
				pass.Reportf(call.Pos(), "time.Sleep in closure escaping its synctest.Test bubble; pace with an in-bubble goroutine")
			}
			return true
		})
	}
	return nil, nil
}

func isTimeSleep(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Sleep" {
		return false
	}
	obj := pass.TypesInfo.Uses[sel.Sel]
	if obj == nil {
		return false
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	return fn.Pkg() != nil && fn.Pkg().Path() == "time" && fn.Name() == "Sleep"
}

// Lexical enclosure is transitive: nested func literals inherit bubble
// membership.
func enclosingBubble(stack []ast.Node, bubbles []*ast.FuncLit) *ast.FuncLit {
	for _, s := range slices.Backward(stack) {
		lit, ok := s.(*ast.FuncLit)
		if !ok {
			continue
		}
		for _, b := range bubbles {
			if lit == b {
				return b
			}
		}
	}
	return nil
}

// escapes reports whether any func literal between the
// sleep and its bubble leaves its definition site instead
// of being invoked in place. Assignment to a plain local
// (`f := func() {...}`) is not an escape; the invoker
// stays in the bubble.
func escapes(stack []ast.Node, bubble *ast.FuncLit) bool {
	for i, s := range slices.Backward(stack) {
		lit, ok := s.(*ast.FuncLit)
		if !ok {
			continue
		}
		if lit == bubble {
			return false
		}
		if litEscapes(lit, parentOf(stack, i)) {
			return true
		}
	}
	return false
}

// parentOf skips ParenExpr wrappers so `(func()
// {...})()` classifies like a bare invocation.
func parentOf(stack []ast.Node, i int) ast.Node {
	for i--; i >= 0; i-- {
		if _, ok := stack[i].(*ast.ParenExpr); ok {
			continue
		}
		return stack[i]
	}
	return nil
}

func litEscapes(lit *ast.FuncLit, parent ast.Node) bool {
	switch p := parent.(type) {
	case *ast.CallExpr:
		return ast.Unparen(p.Fun) != ast.Expr(lit)
	case *ast.AssignStmt:
		for _, lhs := range p.Lhs {
			if _, ok := lhs.(*ast.Ident); !ok {
				return true
			}
		}
		return false
	case *ast.ValueSpec:
		return false
	}
	return true
}
