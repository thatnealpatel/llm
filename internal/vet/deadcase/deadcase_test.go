package deadcase

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
	"patel.codes/llm/internal/vet/module"
)

func TestReferences(t *testing.T) {
	for _, tt := range []struct {
		name string
		use  string
		want bool
	}{
		{"case", "switch x { case C: }", true},
		{"parenthesized case", "switch x { case (C): }", true},
		{"equal", "_ = x == C", true},
		{"unequal", "_ = (C) != x", true},
		{"tagless equality", "switch { case x == C: }", true},
		{"return", "_ = x == C; _ = func() T { return C }", false},
		{"assignment", "_ = x == C; x = C", false},
		{"argument", "_ = x == C; consume(C)", false},
		{"composite", "_ = x == C; _ = []T{C}", false},
		{"alias", "const Alias = C; _ = x == C", false},
		{"arithmetic operand", "_ = x == C + 1", false},
		{"call operand", "_ = x == identity(C)", false},
		{"case body", "switch x { case 0: consume(C) }", false},
		{"case arithmetic", "switch x { case C + 1: }", false},
		{"switch tag", "switch C { case x: }", false},
		{"ordering", "_ = x < C", false},
		{"unused", "_ = x == 1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := check(t, "example/a", map[string]string{"a.go": `package a
 type T int
 const C T = 1
 func consume(T) {}
 func identity(x T) T { return x }
 func f(x T) { ` + tt.use + ` }
`})
			got := Run(&module.Index{Pkgs: []*packages.Package{p}})
			want := 0
			if tt.want {
				want = 1
			}
			if len(got) != want {
				t.Errorf("got findings %v, want count %d", got, want)
			}
			if len(got) == 1 {
				if want := "a.C referenced only by production case/equality matches; check whether persisted data or a peer supplies it."; got[0].Text != want {
					t.Errorf("got text %q, want %q", got[0].Text, want)
				}
			}
		})
	}
}

func check(t *testing.T, path string, sources map[string]string, deps ...*packages.Package) *packages.Package {
	t.Helper()
	fset := token.NewFileSet()
	if len(deps) > 0 {
		fset = deps[0].Fset
	}
	var files []*ast.File
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		file, err := parser.ParseFile(fset, name, sources[name], parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, file)
	}
	info := &types.Info{
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
		Types: make(map[ast.Expr]types.TypeAndValue),
	}
	imports := make(map[string]*packages.Package)
	for _, p := range deps {
		imports[p.PkgPath] = p
	}
	conf := types.Config{Importer: importerFunc(func(path string) (*types.Package, error) {
		if p := imports[path]; p != nil {
			return p.Types, nil
		}
		return nil, fmt.Errorf("unknown import %q", path)
	})}
	pkg, err := conf.Check(path, fset, files, info)
	if err != nil {
		t.Fatalf("check %s: %v", path, err)
	}
	return &packages.Package{
		PkgPath:   path,
		Types:     pkg,
		TypesInfo: info,
		Fset:      fset,
		Syntax:    files,
		Imports:   imports,
		Module: &packages.Module{
			Main: true,
			Dir:  "/module",
		},
	}
}

type importerFunc func(string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func TestCandidates(t *testing.T) {
	p := check(t, "example/a", map[string]string{"a.go": `package a
 type T int
 type S string
 type B bool
 type Alias = T
 const (
  Zero T = 0
  Untyped = 1
  Builtin int = 2
  Empty S = ""
  False B = false
  Unused T = 3
  TestOnly T = 4
  Named Alias = 5
  Text S = "text"
  True B = true
 )
 func f(x T, s S, b B) {
  const Local T = 6
  _ = x == Zero; _ = x == Untyped; _ = int(x) == Builtin
  _ = s == Empty; _ = b == False; _ = x == Local
  _ = x == Named; _ = s != Text; _ = b == True
 }
`, "a_test.go": `package a
 const TestDecl T = 7
 func test(x T) { _ = x == TestOnly; _ = x == TestDecl; _ = Named }
`})
	assertNames(t, Run(&module.Index{Pkgs: []*packages.Package{p}}), []string{"a.Builtin", "a.Named", "a.Text", "a.True"})
}

func assertNames(t *testing.T, findings []module.Finding, want []string) {
	t.Helper()
	var got []string
	for _, f := range findings {
		name, _, _ := strings.Cut(f.Text, " ")
		got = append(got, name)
	}
	if !slices.Equal(got, want) {
		t.Errorf("got names %q, want %q", got, want)
	}
}

func TestPackageVariants(t *testing.T) {
	const prod = `package a
 type T int
 const Match T = 1
 const Other T = 2
 const TestOnly T = 3
 func f(x T) { _ = x == Match; _ = x == Other }
`
	ordinary := check(t, "example/a", map[string]string{"a.go": prod})
	variant := check(t, "example/a", map[string]string{"a.go": prod, "a_test.go": `package a
 func test() { _ = Match; _ = TestOnly }
`})
	caller := check(t, "example/b", map[string]string{"b.go": `package b
 import "example/a"
 func f(x a.T) { switch x { case a.Match: }; _ = x != (a.Match); _ = a.Other }
`}, variant)
	external := check(t, "example/a_test", map[string]string{"external_test.go": `package a_test
 import "example/a"
 var _ = a.Match
`}, ordinary)
	synthetic := check(t, "example/a.test", map[string]string{"generated.go": `package main
 import "example/a"
 var _ = a.Match
`}, ordinary)
	self := check(t, "patel.codes/llm/internal/vet/fixture", map[string]string{"self.go": `package fixture
 type T int
 const Ignored T = 1
 func f(x T) { _ = x == Ignored }
`})
	yet := check(t, "patel.codes/llm/cmd/yet", map[string]string{"yet.go": `package main
 type T int
 const Ignored T = 1
 func f(x T) { _ = x == Ignored }
`})
	idx := &module.Index{Pkgs: []*packages.Package{caller, variant, self, ordinary, yet, external, synthetic}}
	assertNames(t, Run(idx), []string{"a.Match"})
	slices.Reverse(idx.Pkgs)
	assertNames(t, Run(idx), []string{"a.Match"})
}

func TestPersistedShapes(t *testing.T) {
	store := check(t, "example/store", map[string]string{"store.go": `package store
 type RecordType string
 const RecordSampling RecordType = "sampling"
 type Record struct { Type RecordType; Sampling int }
 func decode(r Record) { switch r.Type { case RecordSampling: } }
 func encode(r Record) { switch r.Type { case RecordSampling: } }
`})
	agent := check(t, "example/agent", map[string]string{"agent.go": `package agent
 import "example/store"
 func replay(record store.Record) int {
  switch record.Type { case store.RecordSampling: return record.Sampling }
  return 0
 }
`}, store)
	yogs := check(t, "example/yogs", map[string]string{"yogs.go": `package yogs
 type Level int
 const ( LevelDebug Level = iota; LevelInfo; LevelWarn; LevelError; LevelFatal )
 func glyph(l Level) string { switch l { case LevelFatal: return "F" }; return "?" }
 func style(l Level) string { switch l { case LevelFatal: return "bold red" }; return "" }
`})
	assertNames(t, Run(&module.Index{Pkgs: []*packages.Package{yogs, agent, store}}), []string{"store.RecordSampling", "yogs.LevelFatal"})
}
