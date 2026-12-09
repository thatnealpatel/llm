package tablerow

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"

	"patel.codes/llm/internal/vet"
)

// Analyzer flags unread fields and
// duplicate rows in subtest tables.
var Analyzer = &analysis.Analyzer{
	Name: "tablerow",
	Doc:  "flag unread fields and duplicate rows in subtest tables",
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
		info := pass.TypesInfo
		var loops []*ast.RangeStmt
		lits := map[types.Object]*ast.CompositeLit{}
		structs := map[types.Object]*ast.StructType{}
		uses := map[types.Object]int{}
		ast.Inspect(file, func(n ast.Node) bool {
			var id *ast.Ident
			var rhs ast.Expr
			switch n := n.(type) {
			case *ast.RangeStmt:
				loops = append(loops, n)
			case *ast.Ident:
				if obj := info.Uses[n]; obj != nil {
					uses[obj]++
				}
			case *ast.TypeSpec:
				if st, ok := ast.Unparen(n.Type).(*ast.StructType); ok && !n.Assign.IsValid() {
					structs[info.Defs[n.Name]] = st
				}
			case *ast.AssignStmt:
				if len(n.Lhs) == 1 && len(n.Rhs) == 1 {
					id, _ = n.Lhs[0].(*ast.Ident)
					rhs = n.Rhs[0]
				}
			case *ast.ValueSpec:
				if len(n.Names) == 1 && len(n.Values) == 1 {
					id, rhs = n.Names[0], n.Values[0]
				}
			}
			if obj := info.Defs[id]; obj != nil && obj.Parent() != pass.Pkg.Scope() {
				if lit, ok := ast.Unparen(rhs).(*ast.CompositeLit); ok {
					lits[obj] = lit
				}
			}
			return true
		})
		for _, loop := range loops {
			checkRange(pass, loop, lits, structs, uses)
		}
	}
	return nil, nil
}

func checkRange(pass *analysis.Pass, loop *ast.RangeStmt, lits map[types.Object]*ast.CompositeLit, structs map[types.Object]*ast.StructType, uses map[types.Object]int) {
	info := pass.TypesInfo
	id, _ := loop.Value.(*ast.Ident)
	row := info.Defs[id]
	if row == nil || row.Name() == "_" {
		return
	}
	lit, _ := ast.Unparen(loop.X).(*ast.CompositeLit)
	if id, ok := ast.Unparen(loop.X).(*ast.Ident); ok {
		// A second reference could observe, alias,
		// or replace the table.
		if obj := info.Uses[id]; uses[obj] == 1 {
			lit = lits[obj]
		}
	}
	if lit == nil {
		return
	}
	st, ok := row.Type().Underlying().(*types.Struct)
	if !ok {
		return
	}
	name, nameIndex := subtestName(info, loop.Body, row)
	if name == nil {
		return
	}
	read := make([]bool, st.NumFields())
	whole, nameUsed := false, false
	ast.Inspect(loop.Body, func(n ast.Node) bool {
		if whole {
			return false
		}
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if index := rowField(info, n, row); index >= 0 {
				read[index] = true
				nameUsed = nameUsed || index == nameIndex && n != name
				return false
			}
		case *ast.Ident:
			whole = info.Uses[n] == row
		}
		return true
	})
	if whole {
		return
	}
	if ownStruct := privateRowType(pass, lit, structs, uses); ownStruct == st {
		for i, used := range read {
			field := st.Field(i)
			if !used && field.Name() != "_" && !field.Embedded() && st.Tag(i) == "" {
				pass.Reportf(field.Pos(), "table field %s is never read", field.Name())
			}
		}
	}
	key, _ := loop.Key.(*ast.Ident)
	if !nameUsed && uses[info.Defs[key]] == 0 {
		switch info.TypeOf(lit).Underlying().(type) {
		case *types.Array, *types.Slice:
			reportDuplicates(pass, lit, st, nameIndex)
		}
	}
}

func subtestName(info *types.Info, body *ast.BlockStmt, row types.Object) (*ast.SelectorExpr, int) {
	for _, stmt := range body.List {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := ast.Unparen(expr.X).(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			continue
		}
		fn := typeutil.StaticCallee(info, call)
		if fn == nil || fn.Name() != "Run" || fn.Pkg() == nil || fn.Pkg().Path() != "testing" {
			continue
		}
		recv, testType := fn.Signature().Recv(), fn.Pkg().Scope().Lookup("T")
		if recv == nil || testType == nil || !types.Identical(recv.Type(), types.NewPointer(testType.Type())) {
			continue
		}
		if sel, ok := ast.Unparen(call.Args[0]).(*ast.SelectorExpr); ok {
			if i := rowField(info, sel, row); i >= 0 && len(info.Selections[sel].Index()) == 1 {
				return sel, i
			}
		}
	}
	return nil, -1
}

func rowField(info *types.Info, sel *ast.SelectorExpr, row types.Object) int {
	id, _ := ast.Unparen(sel.X).(*ast.Ident)
	if s := info.Selections[sel]; info.Uses[id] == row && s != nil && s.Kind() == types.FieldVal {
		return s.Index()[0]
	}
	return -1
}

// A shared row type can have aggregate consumers outside this table.
func privateRowType(pass *analysis.Pass, lit *ast.CompositeLit, structs map[types.Object]*ast.StructType, uses map[types.Object]int) *types.Struct {
	var elem ast.Expr
	switch t := ast.Unparen(lit.Type).(type) {
	case *ast.ArrayType:
		elem = t.Elt
	case *ast.MapType:
		elem = t.Value
	}
	var decl *ast.StructType
	info := pass.TypesInfo
	switch elem := ast.Unparen(elem).(type) {
	case *ast.StructType:
		decl = elem
	case *ast.Ident:
		if obj := info.Uses[elem]; obj != nil && obj.Parent() != pass.Pkg.Scope() && uses[obj] == 1 {
			decl = structs[obj]
		}
	}
	if decl == nil {
		return nil
	}
	st, _ := info.TypeOf(decl).(*types.Struct)
	return st
}

func reportDuplicates(pass *analysis.Pass, table *ast.CompositeLit, st *types.Struct, name int) {
	if st.NumFields() < 2 {
		return
	}
	fields := make(map[string]int, st.NumFields())
	for i := range st.NumFields() {
		fields[st.Field(i).Name()] = i
	}
	seen := map[string]*ast.CompositeLit{}
	for _, elt := range table.Elts {
		if at, ok := elt.(*ast.KeyValueExpr); ok {
			elt = at.Value
		}
		row, ok := ast.Unparen(elt).(*ast.CompositeLit)
		if !ok {
			continue
		}
		key, ok := rowKey(pass.TypesInfo, row, st, fields, name)
		if !ok {
			continue
		}
		if prev := seen[key]; prev != nil {
			pass.Reportf(row.Pos(), "duplicate table row (apart from the subtest name); first at line %d", pass.Fset.Position(prev.Pos()).Line)
		} else {
			seen[key] = row
		}
	}
}

func rowKey(info *types.Info, row *ast.CompositeLit, st *types.Struct, fields map[string]int, name int) (string, bool) {
	values := make([]ast.Expr, st.NumFields())
	for i, elt := range row.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			i, elt = fields[kv.Key.(*ast.Ident).Name], kv.Value
		}
		values[i] = elt
	}
	var key strings.Builder
	for i, expr := range values {
		// The name may differ, but evaluating it must not
		// have effects either.
		value, ok := valueKey(info, expr, st.Field(i).Type())
		if !ok {
			return "", false
		}
		if i != name {
			key.WriteString(strconv.Quote(value))
		}
	}
	return key.String(), true
}

func valueKey(info *types.Info, expr ast.Expr, typ types.Type) (string, bool) {
	if expr == nil {
		return "", true
	}
	expr = ast.Unparen(expr)
	tv := info.Types[expr]
	if tv.IsNil() {
		return "", true
	}
	if slice, ok := typ.Underlying().(*types.Slice); ok && types.Identical(slice.Elem(), types.Typ[types.Byte]) {
		return byteSliceKey(info, expr, slice)
	}
	// Reject other runtime expressions, including reads of mutable state.
	// A non-nil interface also has a dynamic type.
	if _, ok := typ.Underlying().(*types.Basic); !ok || tv.Value == nil {
		return "", false
	}
	v := tv.Value
	switch v.Kind() {
	case constant.Bool:
		if !constant.BoolVal(v) {
			return "", true
		}
	case constant.String:
		if constant.StringVal(v) == "" {
			return "", true
		}
	case constant.Int, constant.Float, constant.Complex:
		if constant.Sign(v) == 0 {
			return "", true
		}
	default:
		return "", false
	}
	return v.ExactString(), true
}

func byteSliceKey(info *types.Info, expr ast.Expr, slice *types.Slice) (string, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return "", false
	}
	conversion := info.Types[call.Fun]
	if !conversion.IsType() || !types.Identical(conversion.Type.Underlying(), slice) {
		return "", false
	}
	v := info.Types[ast.Unparen(call.Args[0])].Value
	if v == nil || v.Kind() != constant.String {
		return "", false
	}
	// Conversion always yields a non-nil slice,
	// even for an empty string.
	return "bytes:" + constant.StringVal(v), true
}
