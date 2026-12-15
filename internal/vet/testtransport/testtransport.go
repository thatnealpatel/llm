package testtransport

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"
	"patel.codes/llm/internal/vet"
)

var Analyzer = &analysis.Analyzer{
	Name: "testtransport",
	Doc:  "use httptest for test RoundTrippers that return canned HTTP responses",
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
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Recv != nil && n.Name.Name == "RoundTrip" && n.Body != nil {
					recv := pass.TypesInfo.Defs[n.Name].(*types.Func).Signature().Recv().Type()
					check(pass, n.Name.Pos(), recv, n.Body)
				}
			case *ast.CallExpr:
				if len(n.Args) != 1 || !pass.TypesInfo.Types[n.Fun].IsType() {
					break
				}
				if lit, ok := ast.Unparen(n.Args[0]).(*ast.FuncLit); ok {
					check(pass, lit.Pos(), pass.TypesInfo.TypeOf(n.Fun), lit.Body)
				}
			}
			return true
		})
	}
	return nil, nil
}

func check(pass *analysis.Pass, pos token.Pos, transport types.Type, body *ast.BlockStmt) {
	info := pass.TypesInfo
	n := len(body.List)
	if n == 0 {
		return
	}
	locals := make(map[types.Object]ast.Expr)
	for _, stmt := range body.List[:n-1] {
		bind, ok := stmt.(*ast.AssignStmt)
		if !ok || bind.Tok != token.DEFINE || len(bind.Lhs) != 1 || len(bind.Rhs) != 1 {
			return
		}
		locals[info.Defs[bind.Lhs[0].(*ast.Ident)]] = bind.Rhs[0]
	}
	resolve := func(expr ast.Expr) ast.Expr {
		for {
			id, ok := ast.Unparen(expr).(*ast.Ident)
			if !ok || locals[info.Uses[id]] == nil {
				return ast.Unparen(expr)
			}
			expr = locals[info.Uses[id]]
		}
	}
	ret, ok := body.List[n-1].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 2 || !info.Types[ret.Results[1]].IsNil() {
		return
	}
	addr, ok := resolve(ret.Results[0]).(*ast.UnaryExpr)
	if !ok || addr.Op != token.AND {
		return
	}
	lit, ok := ast.Unparen(addr.X).(*ast.CompositeLit)
	if !ok {
		return
	}
	typ, ok := types.Unalias(info.TypeOf(lit)).(*types.Named)
	if !ok || typ.Obj().Name() != "Response" || typ.Obj().Pkg().Path() != "net/http" {
		return
	}
	var status int64
	var respBody ast.Expr
	for _, elt := range lit.Elts {
		field, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return
		}
		switch field.Key.(*ast.Ident).Name {
		case "StatusCode":
			v := info.Types[resolve(field.Value)].Value
			if v == nil {
				return
			}
			status, _ = constant.Int64Val(v)
		case "Header":
			if !fixed(info, resolve, field.Value) {
				return
			}
		case "Body":
			respBody = resolve(field.Value)
		default:
			return
		}
	}
	if status < 200 || status > 599 || respBody == nil {
		return
	}
	if sel, ok := respBody.(*ast.SelectorExpr); ok {
		obj := info.Uses[sel.Sel]
		if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "net/http" || obj.Name() != "NoBody" {
			return
		}
	} else if status == 204 || status == 304 || !fixed(info, resolve, respBody) {
		return
	}
	iface := typ.Obj().Pkg().Scope().Lookup("RoundTripper").Type().Underlying().(*types.Interface)
	if types.Implements(transport, iface) {
		pass.Reportf(pos, "use httptest.NewTestServer(t, h).Client() rather than a RoundTripper that returns a canned HTTP response")
	}
}

func fixed(info *types.Info, resolve func(ast.Expr) ast.Expr, expr ast.Expr) bool {
	expr = resolve(expr)
	if info.Types[expr].Value != nil {
		return true
	}
	switch x := expr.(type) {
	case *ast.CallExpr:
		if len(x.Args) != 1 {
			return false
		}
		if !info.Types[x.Fun].IsType() {
			fn := typeutil.StaticCallee(info, x)
			if fn == nil {
				return false
			}
			switch fn.FullName() {
			case "io.NopCloser", "bytes.NewReader", "strings.NewReader", "bytes.NewBuffer", "bytes.NewBufferString":
			default:
				return false
			}
		}
		return fixed(info, resolve, x.Args[0])
	case *ast.CompositeLit:
		if _, ok := info.TypeOf(x).Underlying().(*types.Struct); ok {
			return false
		}
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if !fixed(info, resolve, kv.Key) {
					return false
				}
				elt = kv.Value
			}
			if !fixed(info, resolve, elt) {
				return false
			}
		}
		return true
	}
	return false
}
