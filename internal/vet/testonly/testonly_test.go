package testonly

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"

	"golang.org/x/tools/go/packages"

	"patel.codes/llm/internal/vet"
	"patel.codes/llm/internal/vet/module"
)

func TestRun(t *testing.T) {
	p := check(t, "example/a", map[string]string{
		"a.go": `package a
type T struct { Field int }
func (T) OnlyTest() {}
func (T) Unused() {}
func (T) Used() {}
func (T) main() {}
func (T) Error() string { return "" }
func (T) Match() int { return 0 }
func (T) Mismatch() int { return 0 }
type I interface { Match() int; Mismatch() string; OnlyTest(); Unused() }
type J interface { NeverCalled() }
const Zero = 0
const Empty = ""
const False = false
const Complex = 0i
const NonZero = 1
var OnlyTest = 1
var Unused = 2
var Used = 3
func UsedFunc() { _ = Used; T{}.Used() }
func main() { UsedFunc() }
func init() {}
func OnlyTestFunc() {}
func UnusedFunc() {}
func WithLocals() { type Local int; const LocalConst = 1; var local Local; _ = local; _ = LocalConst }
`,
		"a_test.go": `package a
func test() { _ = OnlyTest; OnlyTestFunc(); _ = NonZero; T{}.OnlyTest() }
type TestType int
`,
	})
	got := texts(Run(&module.Index{Pkgs: []*packages.Package{p, p}}))
	want := []string{
		"a.I has no production references",
		"a.I.Match has no production references",
		"a.I.Mismatch has no production references",
		"a.I.OnlyTest has no production references",
		"a.I.Unused has no production references",
		"a.J has no production references",
		"a.J.NeverCalled has no production references",
		"a.NonZero has no production references",
		"a.OnlyTest has no production references",
		"a.OnlyTestFunc has no production references",
		"a.T.Mismatch has no production references",
		"a.T.main has no production references",
		"a.Unused has no production references",
		"a.UnusedFunc has no production references",
		"a.WithLocals has no production references",
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("got findings %q, want %q", got, want)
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
	conf := types.Config{Importer: importerFunc(func(path string) (*types.Package, error) { return imports[path].Types, nil })}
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

func texts(findings []module.Finding) []string {
	var out []string
	for _, f := range findings {
		out = append(out, f.Text)
	}
	slices.Sort(out)
	return out
}

func TestPackageVariants(t *testing.T) {
	const prod = `package a
func Exported() {}
func Other() {}
func TestOnly() {}
func Unused() {}
`
	ordinary := check(t, "example/a", map[string]string{"a.go": prod})
	variant := check(t, "example/a", map[string]string{
		"a.go": prod,
		"a_test.go": `package a
func test() { TestOnly() }
`,
	})
	caller := check(t, "example/b", map[string]string{"b.go": `package b
import "example/a"
func init() { a.Exported() }
`}, ordinary)
	self := check(t, "patel.codes/llm/internal/vet/fixture", map[string]string{"self.go": `package fixture
import "example/a"
func init() { a.Other() }
func Ignored() {}
`}, ordinary)
	externalTest := check(t, "example/a_test", map[string]string{"external_test.go": `package a_test
import "example/a"
func test() { a.TestOnly() }
`}, ordinary)
	synthetic := check(t, "example/a.test", map[string]string{"generated.go": `package main
import "example/a"
func main() { a.Unused() }
`}, ordinary)
	idx := &module.Index{Pkgs: []*packages.Package{ordinary, variant, caller, self, externalTest, synthetic}}
	findings := Run(idx)
	got := texts(findings)
	want := []string{"a.TestOnly has no production references", "a.Unused has no production references"}
	if !slices.Equal(got, want) {
		t.Errorf("got findings %q, want %q", got, want)
	}
	if len(findings) == 2 {
		if got, want := findings[0].Pos.Line, 4; got != want {
			t.Errorf("got line %d, want %d", got, want)
		}
		if got, want := findings[1].Pos.Line, 5; got != want {
			t.Errorf("got line %d, want %d", got, want)
		}
	}
}

func TestExemption(t *testing.T) {
	p := check(t, "example/a", map[string]string{"a.go": `package a
func Kept() {} //yah:exempt intentional
func Reported() {}
`})
	ex := vet.NewExemptions([]*packages.Package{p})
	var visible []module.Finding
	for _, f := range Run(&module.Index{Pkgs: []*packages.Package{p}}) {
		if !ex.Suppress("testonly", f.Pos, f.Text) {
			visible = append(visible, f)
		}
	}
	got := texts(visible)
	want := []string{"a.Reported has no production references"}
	if !slices.Equal(got, want) {
		t.Errorf("got findings %q, want %q", got, want)
	}
}

func TestInterfaceVariants(t *testing.T) {
	const src = `package a
type Value struct{}
type T struct{}
func (T) Read() *Value { return nil }
`
	ordinary := check(t, "example/a", map[string]string{"a.go": src})
	variant := check(t, "example/a", map[string]string{
		"a.go":      src,
		"a_test.go": "package a\nvar _ = T{}\n",
	})
	caller := check(t, "example/b", map[string]string{"b.go": `package b
import "example/a"
type Reader interface { Read() *a.Value }
func init() { var r Reader; _ = r.Read() }
`}, ordinary)
	findings := Run(&module.Index{Pkgs: []*packages.Package{ordinary, variant, caller}})
	if got := texts(findings); len(got) != 0 {
		t.Errorf("got findings %q, want none", got)
	}
}
