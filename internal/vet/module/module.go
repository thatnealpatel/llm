// Package module holds the loaded module shared by whole-module rules.
package module

import (
	"go/token"
	"go/types"
	"path/filepath"

	"golang.org/x/tools/go/packages"
)

// Index contains all module package
// variants, including tests, from one
// load. Its packages and import graph
// must not change after first use.
type Index struct {
	Pkgs    []*packages.Package
	matches map[*types.Func]bool
}

type Finding struct {
	Pos  token.Position
	Text string
}

// MatchesInterface reports whether fn matches any
// interface method in the import graph (or builtin
// error) by name and receiver-free signature. It does
// not require the receiver to implement the entire
// interface. Interface method declarations themselves
// return false, so rules can inspect their direct uses.
func (idx *Index) MatchesInterface(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	if recv == nil {
		return false
	}
	if _, ok := recv.Type().Underlying().(*types.Interface); ok {
		return false
	}
	if idx.matches == nil {
		idx.indexInterfaces()
	}
	return idx.matches[fn.Origin()]
}

func (idx *Index) indexInterfaces() {
	methods := make(map[string][]*types.Signature)
	positions := make(map[*types.Func]token.Position)
	seen := make(map[*types.Interface]bool)
	add := func(t types.Type) {
		if t == nil {
			return
		}
		it, ok := t.Underlying().(*types.Interface)
		if !ok || seen[it] {
			return
		}
		seen[it] = true
		for i := range it.NumMethods() {
			m := it.Method(i)
			methods[m.Name()] = append(methods[m.Name()], withoutReceiver(m.Signature()))
		}
	}
	add(types.Universe.Lookup("error").Type())
	packages.Visit(idx.Pkgs, func(p *packages.Package) bool {
		if p.Types != nil {
			for _, name := range p.Types.Scope().Names() {
				if tn, ok := p.Types.Scope().Lookup(name).(*types.TypeName); ok {
					add(tn.Type())
				}
			}
		}
		if p.TypesInfo != nil {
			for _, obj := range p.TypesInfo.Defs {
				if fn, ok := obj.(*types.Func); ok {
					positions[fn.Origin()] = p.Fset.Position(fn.Pos())
				}
			}
			for _, tv := range p.TypesInfo.Types {
				add(tv.Type)
			}
		}
		return true
	}, nil)
	// A test variant may recompile named
	// signature types without also
	// recompiling the interface's package.
	// Preserve matches from any variant of
	// a declaration rather than treating
	// that split identity as a mismatch.
	matched := make(map[token.Position]bool)
	for fn, pos := range positions {
		if fn.Signature().Recv() == nil {
			continue
		}
		for _, sig := range methods[fn.Name()] {
			if types.Identical(sig, withoutReceiver(fn.Signature())) {
				matched[pos] = true
				break
			}
		}
	}
	idx.matches = make(map[*types.Func]bool)
	for fn, pos := range positions {
		idx.matches[fn] = matched[pos]
	}
}

func withoutReceiver(sig *types.Signature) *types.Signature {
	return types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())
}

// FullRun reports whether the selection covers the main module, rather than
// a subtree or an explicitly selected set of packages.
func FullRun(dir string, patterns []string, pkgs []*packages.Package) bool {
	if len(patterns) != 1 || patterns[0] != "./..." {
		return false
	}
	for _, p := range pkgs {
		if p.Module != nil && p.Module.Main && filepath.Clean(p.Module.Dir) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}
