// Package testonly reports production declarations without production
// references in the module. Like the gopls unusedfunc analyzer, it can
// flag an unreferenced unexported declaration. Unlike unusedfunc, it
// also checks exported declarations and ignores references from tests.
package testonly

import (
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"patel.codes/llm/internal/vet"
	"patel.codes/llm/internal/vet/module"
)

// Run joins declarations and direct references
// by source position, not object identity:
// go/packages creates distinct objects for
// ordinary and test variants.
func Run(idx *module.Index) []module.Finding {
	decls := make(map[token.Position]string)
	used := make(map[token.Position]bool)
	for _, p := range idx.Pkgs {
		if p.Module == nil || !p.Module.Main || p.TypesInfo == nil || strings.HasSuffix(p.PkgPath, ".test") {
			continue
		}
		for id, obj := range p.TypesInfo.Uses {
			if obj.Pkg() != nil && !vet.IsTestFile(p.Fset, id.Pos()) {
				used[p.Fset.Position(obj.Pos())] = true
			}
		}
		if vet.IsSelfPath(p.PkgPath) || p.PkgPath == "patel.codes/llm/cmd/yet" {
			continue
		}
		for id, obj := range p.TypesInfo.Defs {
			if obj == nil || obj.Name() == "_" || vet.IsTestFile(p.Fset, id.Pos()) || !candidate(obj) {
				continue
			}
			if fn, ok := obj.(*types.Func); ok {
				if fn.Signature().Recv() == nil && (fn.Name() == "init" || fn.Name() == "main") || idx.MatchesInterface(fn) {
					continue
				}
			}
			if c, ok := obj.(*types.Const); ok && isZero(c.Val()) {
				continue
			}
			decls[p.Fset.Position(obj.Pos())] = qualifiedName(obj)
		}
	}
	var findings []module.Finding
	for pos, name := range decls {
		if !used[pos] {
			findings = append(findings, module.Finding{
				Pos:  pos,
				Text: name + " has no production references",
			})
		}
	}
	slices.SortFunc(findings, func(a, b module.Finding) int {
		if n := strings.Compare(a.Pos.Filename, b.Pos.Filename); n != 0 {
			return n
		}
		if a.Pos.Offset != b.Pos.Offset {
			return a.Pos.Offset - b.Pos.Offset
		}
		return strings.Compare(a.Text, b.Text)
	})
	return findings
}

func candidate(obj types.Object) bool {
	if obj.Pkg() == nil {
		return false
	}
	switch obj := obj.(type) {
	case *types.Func:
		return obj.Signature().Recv() != nil || obj.Parent() == obj.Pkg().Scope()
	case *types.TypeName, *types.Const:
		return obj.Parent() == obj.Pkg().Scope()
	case *types.Var:
		return !obj.IsField() && obj.Parent() == obj.Pkg().Scope()
	}
	return false
}

func isZero(v constant.Value) bool {
	switch v.Kind() {
	case constant.Bool:
		return !constant.BoolVal(v)
	case constant.String:
		return constant.StringVal(v) == ""
	case constant.Int, constant.Float, constant.Complex:
		return constant.Sign(v) == 0
	}
	return false
}

func qualifiedName(obj types.Object) string {
	name := obj.Name()
	if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
		t := fn.Signature().Recv().Type()
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if named, ok := t.(*types.Named); ok {
			name = named.Obj().Name() + "." + name
		}
	}
	return obj.Pkg().Name() + "." + name
}
