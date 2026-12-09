// Package deadguard finds comparisons with one outcome at production calls.
package deadguard

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/types/typeutil"

	"patel.codes/llm/internal/vet/module"
)

// Run uses the module's direct calls to check parameter and
// successful-result guards.
func Run(index *module.Index, calls *module.Calls) []module.Finding {
	a := analysis{
		targets: make(map[*ast.CallExpr]*module.Function),
		returns: make(map[*module.Function]returnFact),
		bodies:  make(map[*ast.BlockStmt]bodyFacts),
	}
	for _, fn := range calls.Funcs {
		for _, site := range calls.Sites[fn.Pos] {
			a.targets[site.Call] = fn
		}
	}
	for _, fn := range calls.Funcs {
		sig := fn.Func.Signature()
		if generic(sig) {
			continue
		}
		body := a.bodyFacts(fn.Pkg.TypesInfo, fn.Decl.Body)
		if !calls.Escapes[fn.Pos] && !index.MatchesInterface(fn.Func) {
			a.checkParams(fn, calls.Sites[fn.Pos], body.writes)
		}
		if !body.jumps {
			a.checkResults(fn, body.writes)
		}
	}
	slices.SortFunc(a.findings, func(x, y module.Finding) int {
		return cmp.Or(cmp.Compare(x.Pos.Filename, y.Pos.Filename), cmp.Compare(x.Pos.Offset, y.Pos.Offset), cmp.Compare(x.Text, y.Text))
	})
	return a.findings
}

type analysis struct {
	targets  map[*ast.CallExpr]*module.Function
	returns  map[*module.Function]returnFact
	bodies   map[*ast.BlockStmt]bodyFacts
	findings []module.Finding
}

func generic(sig *types.Signature) bool {
	return sig.TypeParams().Len() != 0 || sig.RecvTypeParams().Len() != 0
}

type bodyFacts struct {
	writes map[*types.Var]bool
	inits  map[*types.Var]ast.Expr
	jumps  bool
}

func (a *analysis) bodyFacts(info *types.Info, body *ast.BlockStmt) bodyFacts {
	if facts, ok := a.bodies[body]; ok {
		return facts
	}
	facts := bodyFacts{
		writes: make(map[*types.Var]bool),
		inits:  make(map[*types.Var]ast.Expr),
	}
	mark := func(expr ast.Expr) {
		if v := usedVar(info, expr); v != nil {
			facts.writes[v] = true
		}
	}
	ast.Inspect(body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				mark(lhs)
				if n.Tok == token.DEFINE && len(n.Lhs) == len(n.Rhs) {
					if v := definedVar(info, lhs); v != nil {
						facts.inits[v] = n.Rhs[i]
					}
				}
			}
		case *ast.IncDecStmt:
			mark(n.X)
		case *ast.RangeStmt:
			mark(n.Key)
			mark(n.Value)
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				mark(n.X)
			}
		case *ast.SelectorExpr:
			if sel := info.Selections[n]; sel != nil && sel.Kind() == types.MethodVal {
				recv := sel.Obj().(*types.Func).Signature().Recv().Type()
				_, wantPointer := recv.Underlying().(*types.Pointer)
				_, havePointer := sel.Recv().Underlying().(*types.Pointer)
				if wantPointer && !havePointer {
					mark(n.X)
				}
			}
		case *ast.BranchStmt:
			facts.jumps = facts.jumps || n.Tok == token.GOTO
		}
		return true
	})
	a.bodies[body] = facts
	return facts
}

func usedVar(info *types.Info, expr ast.Expr) *types.Var {
	id, _ := ast.Unparen(expr).(*ast.Ident)
	v, _ := info.Uses[id].(*types.Var)
	return v
}

func definedVar(info *types.Info, expr ast.Expr) *types.Var {
	id, _ := expr.(*ast.Ident)
	if id == nil || id.Name == "_" {
		return nil
	}
	v, _ := info.Defs[id].(*types.Var)
	return v
}

func (a *analysis) checkParams(fn *module.Function, sites []module.Site, writes map[*types.Var]bool) {
	sig := fn.Func.Signature()
	params := sig.Params()
	facts := make(map[*types.Var]paramFact)
	for i := range params.Len() {
		p := params.At(i)
		if p.Name() == "" || p.Name() == "_" || writes[p] || sig.Variadic() && i == params.Len()-1 {
			continue
		}
		allNonNil := nilable(p.Type())
		_, allConst := p.Type().Underlying().(*types.Basic)
		var consts []constant.Value
		var prod int
		for _, site := range sites {
			if site.Test {
				continue
			}
			if i >= len(site.Args) || site.Args[i] == nil {
				allConst, allNonNil = false, false
				break
			}
			prod++
			arg := site.Args[i]
			allNonNil = allNonNil && a.nonNilArg(site, arg)
			if allConst {
				v := typedConstant(site.Info, arg, p.Type())
				allConst = v != nil
				consts = append(consts, v)
			}
		}
		if prod == 0 {
			continue
		}
		if !allConst {
			consts = nil
		}
		if allNonNil || allConst {
			facts[p] = paramFact{nonNil: allNonNil, consts: consts}
		}
	}
	if len(facts) == 0 {
		return
	}
	info := fn.Pkg.TypesInfo
	ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
		be, ok := n.(*ast.BinaryExpr)
		if !ok || !comparison(be.Op) {
			return true
		}
		p, rhs, op := usedVar(info, be.X), be.Y, be.Op
		fact, ok := facts[p]
		if !ok {
			p, rhs, op = usedVar(info, be.Y), be.X, reverse(be.Op)
			fact, ok = facts[p]
		}
		if !ok {
			return true
		}
		if fact.nonNil && (op == token.EQL || op == token.NEQ) && isNil(info, rhs) {
			a.report(fn, be, fmt.Sprintf("%s %s nil is always %t: every production call passes a non-nil value", p.Name(), op, op == token.NEQ))
		} else if c := typedConstant(info, rhs, p.Type()); c != nil && len(fact.consts) != 0 {
			outcome := constant.Compare(fact.consts[0], op, c)
			for _, v := range fact.consts[1:] {
				if constant.Compare(v, op, c) != outcome {
					return true
				}
			}
			a.report(fn, be, fmt.Sprintf("%s %s %s is always %t at production calls", p.Name(), op, c, outcome))
		}
		return true
	})
}

type paramFact struct {
	nonNil bool
	consts []constant.Value
}

func nilable(t types.Type) bool {
	if t == nil {
		return false
	}
	switch t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
		return true
	}
	return false
}

func (a *analysis) nonNilArg(site module.Site, expr ast.Expr) bool {
	if a.nonNil(site.Info, expr) {
		return true
	}
	if local := usedVar(site.Info, expr); local != nil && site.Body != nil {
		facts := a.bodyFacts(site.Info, site.Body)
		if init := facts.inits[local]; init != nil && !facts.writes[local] {
			return a.nonNil(site.Info, init)
		}
	}
	return false
}

func (a *analysis) nonNil(info *types.Info, expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			switch ast.Unparen(e.X).(type) {
			case *ast.Ident, *ast.CompositeLit:
				return true
			}
		}
	case *ast.CompositeLit:
		switch info.TypeOf(e).Underlying().(type) {
		case *types.Map, *types.Slice:
			return true
		}
	case *ast.FuncLit:
		return true
	case *ast.Ident:
		fn, ok := info.Uses[e].(*types.Func)
		return ok && !generic(fn.Signature())
	case *ast.SelectorExpr:
		fn, ok := info.Uses[e.Sel].(*types.Func)
		return ok && !generic(fn.Signature())
	case *ast.CallExpr:
		switch callee := typeutil.Callee(info, e).(type) {
		case *types.Builtin:
			return callee.Name() == "make" || callee.Name() == "new"
		case *types.Func:
			return a.returnFact(a.targets[e]).always
		}
	}
	return false
}

type returnFact struct {
	always    bool
	onSuccess bool
}

func (a *analysis) returnFact(fn *module.Function) returnFact {
	if fn == nil {
		return returnFact{}
	}
	if fact, seen := a.returns[fn]; seen {
		return fact
	}
	// Cycles do not establish a proof.
	a.returns[fn] = returnFact{}
	results := fn.Func.Signature().Results()
	if generic(fn.Func.Signature()) || !((results.Len() == 1 || results.Len() == 2) && nilable(results.At(0).Type())) {
		return returnFact{}
	}
	withError := results.Len() == 2 && isError(results.At(1).Type())
	if results.Len() == 2 && !withError {
		return returnFact{}
	}
	info := fn.Pkg.TypesInfo
	var sawReturn, sawSuccess, invalid bool
	fact := returnFact{always: true, onSuccess: withError}
	ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
		if invalid {
			return false
		}
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			// A defer may recover a panic into
			// zero results or change named
			// results.
			invalid = true
		case *ast.ReturnStmt:
			if len(n.Results) != results.Len() {
				invalid = true
				return false
			}
			sawReturn = true
			nonNil := a.nonNil(info, n.Results[0])
			fact.always = fact.always && nonNil
			if withError && !a.nonNilError(info, n.Results[1]) {
				sawSuccess = true
				fact.onSuccess = fact.onSuccess && nonNil
			}
			return false
		}
		return true
	})
	if invalid {
		return returnFact{}
	}
	fact.always = fact.always && sawReturn
	fact.onSuccess = fact.onSuccess && sawSuccess
	a.returns[fn] = fact
	return fact
}

func isError(t types.Type) bool {
	return types.Identical(t, types.Universe.Lookup("error").Type())
}

func (a *analysis) nonNilError(info *types.Info, expr ast.Expr) bool {
	if a.nonNil(info, expr) {
		return true
	}
	if call, ok := ast.Unparen(expr).(*ast.CallExpr); ok {
		if fn := typeutil.StaticCallee(info, call); fn != nil && fn.Pkg() != nil && fn.Signature().Recv() == nil {
			return fn.Pkg().Path() == "errors" && fn.Name() == "New" || fn.Pkg().Path() == "fmt" && fn.Name() == "Errorf"
		}
	}
	return false
}

func typedConstant(info *types.Info, expr ast.Expr, want types.Type) constant.Value {
	tv := info.Types[expr]
	if tv.Value != nil && tv.Value.Kind() != constant.Unknown && types.Identical(tv.Type, want) {
		return tv.Value
	}
	return nil
}

func comparison(op token.Token) bool {
	switch op {
	case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
		return true
	}
	return false
}

func reverse(op token.Token) token.Token {
	switch op {
	case token.LSS:
		return token.GTR
	case token.LEQ:
		return token.GEQ
	case token.GTR:
		return token.LSS
	case token.GEQ:
		return token.LEQ
	}
	return op
}

func isNil(info *types.Info, expr ast.Expr) bool {
	id, _ := ast.Unparen(expr).(*ast.Ident)
	_, ok := info.Uses[id].(*types.Nil)
	return ok
}

func (a *analysis) report(fn *module.Function, node ast.Node, text string) {
	a.findings = append(a.findings, module.Finding{Pos: fn.Pkg.Fset.Position(node.Pos()), Text: text})
}

func (a *analysis) checkResults(fn *module.Function, writes map[*types.Var]bool) {
	info := fn.Pkg.TypesInfo
	ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
		block, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}
		var proven map[*types.Var]*module.Function
		for i, stmt := range block.List {
			if len(proven) != 0 {
				a.checkResultComparisons(fn, stmt, proven)
			}
			guard, ok := stmt.(*ast.IfStmt)
			if !ok || i == 0 || guard.Init != nil || guard.Else != nil {
				continue
			}
			assignment, ok := block.List[i-1].(*ast.AssignStmt)
			if !ok {
				continue
			}
			// Adjacency makes the newly bound error the value tested
			// by the first comparison, regardless of subsequent
			// writes to err.
			err, binding := a.resultBinding(info, assignment, writes)
			if err == nil {
				continue
			}
			cond := guard.Cond
			var right ast.Expr
			if or, ok := ast.Unparen(cond).(*ast.BinaryExpr); ok && or.Op == token.LOR {
				cond, right = or.X, or.Y
			}
			if comparedToNil(info, cond, token.NEQ) != err {
				continue
			}
			if right != nil {
				a.checkResultComparisons(fn, right, map[*types.Var]*module.Function{binding.result: binding.target})
			}
			if len(guard.Body.List) != 0 {
				if _, ok := guard.Body.List[len(guard.Body.List)-1].(*ast.ReturnStmt); ok {
					if proven == nil {
						proven = make(map[*types.Var]*module.Function)
					}
					proven[binding.result] = binding.target
				}
			}
		}
		return true
	})
}

func (a *analysis) checkResultComparisons(fn *module.Function, node ast.Node, proven map[*types.Var]*module.Function) {
	info := fn.Pkg.TypesInfo
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BinaryExpr:
			if v := comparedToNil(info, n, token.EQL); v != nil {
				if target := proven[v]; target != nil {
					a.report(fn, n, fmt.Sprintf("%s == nil is always false after checking the error from %s", v.Name(), target.Func.Name()))
				}
			}
		}
		return true
	})
}

type resultBinding struct {
	result *types.Var
	target *module.Function
}

func (a *analysis) resultBinding(info *types.Info, as *ast.AssignStmt, writes map[*types.Var]bool) (*types.Var, resultBinding) {
	if as.Tok != token.DEFINE || len(as.Lhs) != 2 || len(as.Rhs) != 1 {
		return nil, resultBinding{}
	}
	x := definedVar(info, as.Lhs[0])
	err := definedVar(info, as.Lhs[1])
	if x == nil || err == nil || writes[x] || !isError(err.Type()) {
		return nil, resultBinding{}
	}
	call, _ := ast.Unparen(as.Rhs[0]).(*ast.CallExpr)
	target := a.targets[call]
	if !a.returnFact(target).onSuccess {
		return nil, resultBinding{}
	}
	return err, resultBinding{result: x, target: target}
}

func comparedToNil(info *types.Info, expr ast.Expr, op token.Token) *types.Var {
	b, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok || b.Op != op {
		return nil
	}
	if isNil(info, b.X) {
		return usedVar(info, b.Y)
	}
	if isNil(info, b.Y) {
		return usedVar(info, b.X)
	}
	return nil
}
