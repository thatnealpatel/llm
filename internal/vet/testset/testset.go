// Package testset reports fields that production reads but only tests set.
package testset

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/packages"

	"patel.codes/llm/internal/vet"
	"patel.codes/llm/internal/vet/module"
)

// Run finds untagged production fields that are
// read in production, written in tests, and never
// written in production.
func Run(index *module.Index) []module.Finding {
	fields := make(fieldSet)
	for _, pkg := range index.Pkgs {
		if vet.IsSelfPath(pkg.PkgPath) || pkg.PkgPath == "patel.codes/llm/cmd/yet" {
			continue
		}
		if pkg.TypesInfo != nil {
			collectFields(pkg, fields)
		}
	}
	for _, pkg := range index.Pkgs {
		if pkg.TypesInfo != nil {
			collectReferences(pkg, fields)
		}
	}

	var findings []module.Finding
	for pos, field := range fields {
		if field.prodRead && !field.prodWrite && field.testWrite {
			findings = append(findings, module.Finding{Pos: pos, Text: field.name + " is read in production but only set in tests"})
		}
	}
	slices.SortFunc(findings, func(a, b module.Finding) int {
		return cmp.Or(cmp.Compare(a.Pos.Filename, b.Pos.Filename), cmp.Compare(a.Pos.Line, b.Pos.Line),
			cmp.Compare(a.Pos.Column, b.Pos.Column), cmp.Compare(a.Pos.Offset, b.Pos.Offset))
	})
	return findings
}

type field struct {
	name      string
	prodRead  bool
	prodWrite bool
	testWrite bool
}

// Key by declaration position so normal
// and test package variants agree.
type fieldSet map[token.Position]*field

func collectFields(pkg *packages.Package, fields fieldSet) {
	for _, file := range pkg.Syntax {
		if vet.IsTestFile(pkg.Fset, file.Pos()) {
			continue
		}
		names := make(map[*ast.StructType]string)
		for node := range ast.Preorder(file) {
			switch node := node.(type) {
			case *ast.TypeSpec:
				if st, ok := ast.Unparen(node.Type).(*ast.StructType); ok {
					names[st] = node.Name.Name
				}
			case *ast.StructType:
				st, ok := pkg.TypesInfo.TypeOf(node).(*types.Struct)
				if !ok {
					continue
				}
				idx := 0
				for _, decl := range node.Fields.List {
					for range max(1, len(decl.Names)) {
						v := st.Field(idx)
						idx++
						if decl.Tag != nil || v.Name() == "_" {
							continue
						}
						pos := pkg.Fset.Position(v.Pos())
						name := v.Name()
						if owner := names[node]; owner != "" {
							name = owner + "." + name
						}
						fields[pos] = &field{name: name}
					}
				}
			}
		}
	}
}

func collectReferences(pkg *packages.Package, fields fieldSet) {
	info := pkg.TypesInfo
	writes := make(map[*ast.Ident]bool)
	for _, file := range pkg.Syntax {
		inTest := vet.IsTestFile(pkg.Fset, file.Pos())
		for node := range ast.Preorder(file) {
			switch node := node.(type) {
			case *ast.AssignStmt:
				for _, lhs := range node.Lhs {
					markTarget(lhs, writes)
				}
			case *ast.RangeStmt:
				if node.Tok == token.ASSIGN {
					markTarget(node.Key, writes)
					markTarget(node.Value, writes)
				}
			case *ast.IncDecStmt:
				markTarget(node.X, writes)
			case *ast.UnaryExpr:
				if node.Op == token.AND {
					markTarget(node.X, writes)
				}
			case *ast.KeyValueExpr:
				if id, ok := node.Key.(*ast.Ident); ok {
					writes[id] = true
				}
			case *ast.CompositeLit:
				markPositionalLiteral(pkg, fields, node, inTest)
			case *ast.CallExpr:
				markPointerReceiver(info, node, writes)
				if !inTest {
					excludeInterfaceArgs(pkg, fields, node)
				}
			}
		}
	}
	for id, obj := range info.Uses {
		v, ok := obj.(*types.Var)
		if !ok || !v.IsField() {
			continue
		}
		if f := fields[pkg.Fset.Position(v.Origin().Pos())]; f != nil {
			if writes[id] {
				f.write(vet.IsTestFile(pkg.Fset, id.Pos()))
			} else if !vet.IsTestFile(pkg.Fset, id.Pos()) {
				f.prodRead = true
			}
		}
	}
}

func markTarget(expr ast.Expr, writes map[*ast.Ident]bool) {
	for {
		switch exprNode := ast.Unparen(expr).(type) {
		case *ast.SelectorExpr:
			writes[exprNode.Sel] = true
			expr = exprNode.X
		case *ast.IndexExpr:
			expr = exprNode.X
		case *ast.StarExpr:
			expr = exprNode.X
		default:
			return
		}
	}
}

func markPositionalLiteral(pkg *packages.Package, fields fieldSet, lit *ast.CompositeLit, inTest bool) {
	if len(lit.Elts) == 0 {
		return
	}
	if _, keyed := lit.Elts[0].(*ast.KeyValueExpr); keyed {
		return
	}
	t := deref(pkg.TypesInfo.TypeOf(lit))
	if t == nil {
		return
	}
	if st, ok := t.Underlying().(*types.Struct); ok {
		for v := range st.Fields() {
			if f := fields[pkg.Fset.Position(v.Origin().Pos())]; f != nil {
				f.write(inTest)
			}
		}
	}
}

func deref(t types.Type) types.Type {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		return types.Unalias(ptr.Elem())
	}
	return t
}

func (f *field) write(inTest bool) {
	if inTest {
		f.testWrite = true
	} else {
		f.prodWrite = true
	}
}

func markPointerReceiver(info *types.Info, call *ast.CallExpr, writes map[*ast.Ident]bool) {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}
	selection := info.Selections[sel]
	if selection == nil || selection.Kind() == types.FieldVal {
		return
	}
	method := selection.Obj().(*types.Func)
	if _, ok := types.Unalias(method.Signature().Recv().Type()).(*types.Pointer); !ok {
		return
	}
	if selection.Kind() == types.MethodVal {
		markTarget(sel.X, writes)
	} else if len(call.Args) != 0 {
		markTarget(call.Args[0], writes)
	}
}

// A production call through an interface parameter may write exported fields
// via reflection.
func excludeInterfaceArgs(pkg *packages.Package, fields fieldSet, call *ast.CallExpr) {
	t := pkg.TypesInfo.TypeOf(call.Fun)
	if t == nil {
		return
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return
	}
	params := sig.Params()
	for i, arg := range call.Args {
		var param types.Type
		if sig.Variadic() && i >= params.Len()-1 && !call.Ellipsis.IsValid() {
			param = params.At(params.Len() - 1).Type().(*types.Slice).Elem()
		} else if i < params.Len() {
			param = params.At(i).Type()
		}
		if param == nil || !types.IsInterface(param) {
			continue
		}
		named, ok := deref(pkg.TypesInfo.TypeOf(arg)).(*types.Named)
		if !ok {
			continue
		}
		if st, ok := named.Underlying().(*types.Struct); ok {
			for v := range st.Fields() {
				if v.Exported() {
					delete(fields, pkg.Fset.Position(v.Origin().Pos()))
				}
			}
		}
	}
}
