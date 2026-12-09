package bindall

import (
	"go/ast"
	"go/token"
	"go/types"
	"regexp"
	"strconv"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

var hostlessPort = regexp.MustCompile(`^:[0-9]+$`)

var Analyzer = &analysis.Analyzer{
	Name:     "bindall",
	Doc:      "flag host-less bind addresses (e.g. \":8080\") that bind INADDR_ANY",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	filter := []ast.Node{
		(*ast.CallExpr)(nil),
		(*ast.CompositeLit)(nil),
		(*ast.AssignStmt)(nil),
	}
	insp.Preorder(filter, func(n ast.Node) {
		switch n := n.(type) {
		case *ast.CallExpr:
			checkCall(pass, n)
		case *ast.CompositeLit:
			checkCompositeLit(pass, n)
		case *ast.AssignStmt:
			checkAssign(pass, n)
		}
	})
	return nil, nil
}

func checkCall(pass *analysis.Pass, call *ast.CallExpr) {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn == nil || fn.Pkg() == nil {
		return
	}
	pkg := fn.Pkg().Path()
	name := fn.Name()

	switch {
	case pkg == "net" && name == "Listen" && len(call.Args) >= 2:
		reportIfHostless(pass, call.Args[1])
	case pkg == "net/http" && name == "ListenAndServe" && len(call.Args) >= 1:
		reportIfHostless(pass, call.Args[0])
	}
}

func checkCompositeLit(pass *analysis.Pass, lit *ast.CompositeLit) {
	if !isHTTPServerType(pass, lit.Type) {
		return
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		id, ok := kv.Key.(*ast.Ident)
		if !ok || id.Name != "Addr" {
			continue
		}
		reportIfHostless(pass, kv.Value)
	}
}

func checkAssign(pass *analysis.Pass, assign *ast.AssignStmt) {
	for i, lhs := range assign.Lhs {
		sel, ok := lhs.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Addr" {
			continue
		}
		recv := pass.TypesInfo.TypeOf(sel.X)
		if recv == nil {
			continue
		}
		recv = deref(recv)
		named, ok := recv.(*types.Named)
		if !ok {
			continue
		}
		obj := named.Obj()
		if obj.Pkg() == nil || obj.Pkg().Path() != "net/http" || obj.Name() != "Server" {
			continue
		}
		if i < len(assign.Rhs) {
			reportIfHostless(pass, assign.Rhs[i])
		}
	}
}

func isHTTPServerType(pass *analysis.Pass, expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	tv := pass.TypesInfo.TypeOf(expr)
	if tv == nil {
		return false
	}
	tv = deref(tv)
	named, ok := tv.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == "net/http" && obj.Name() == "Server"
}

func deref(t types.Type) types.Type {
	if p, ok := t.(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

func reportIfHostless(pass *analysis.Pass, expr ast.Expr) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return
	}
	if hostlessPort.MatchString(val) {
		pass.Reportf(lit.Pos(), "host-less bind address %q binds INADDR_ANY; use an explicit host", val)
	}
}
