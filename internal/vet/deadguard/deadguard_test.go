package deadguard

import (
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

func TestParameterGuards(t *testing.T) {
	checkGuards(t, `package fixture

func take(p *int, n int, s []int, f func()) {
	if p == nil {} // want
	if 0 >= n {} // want
	if n == 4 {}
	if nil != s {} // want
	if f == nil {} // want
}
func callback() {}
func create() *int { return new(int) }
func call() {
	p := create()
	f := func() {}
	take(p, 4, make([]int, 0), callback)
	take(new(int), 2, []int{}, f)
}
`, `package fixture
func testCall() { take(nil, 0, nil, nil) }
`)
}

func TestPostErrorGuard(t *testing.T) {
	checkGuards(t, `package fixture

type failure struct{}
func (*failure) Error() string { return "" }

type registry struct{}
func build() *int { x := 1; return &x }
func (registry) lookup(fail bool) (*int, error) {
	if fail { return nil, &failure{} }
	return build(), nil
}
func check(r registry, fail bool) bool {
	p, err := r.lookup(fail)
	if err != nil { return false }
	if fail {
		return nil == p // want
	}
	return p == nil // want
}
func shortCircuit(r registry, fail bool) bool {
	p, err := r.lookup(fail)
	if err != nil || p == nil { return false } // want
	err = &failure{}
	_ = err
	return p == nil // want
}
func nonterm(r registry, fail bool) bool {
	p, err := r.lookup(fail)
	if err != nil || p == nil {} // want
	return p == nil
}
`, "")
}

func TestPostErrorGuardRequiresProof(t *testing.T) {
	const prelude = `package fixture

type failure struct{}
func (*failure) Error() string { return "" }
func lookup(fail bool) (*int, error) {
	if fail { return nil, &failure{} }
	return new(int), nil
}
`
	for _, tc := range []struct {
		name string
		code string
	}{
		{"UncheckedError", `
		func check() bool {
			p, _ := lookup(true)
			return p == nil
		}`},
		{"CheckDoesNotExit", `
		func check() bool {
			p, err := lookup(true)
			if err != nil { _ = err }
			return p == nil
		}`},
		{"CheckAfterComparison", `
		func check() bool {
			p, err := lookup(true)
			if p == nil || err != nil { return true }
			return false
		}`},
		{"AndDoesNotProveSuccess", `
		func check() bool {
			p, err := lookup(true)
			if err != nil && p == nil { return true }
			return false
		}`},
		{"CheckedDifferentError", `
		func check() bool {
			p, err := lookup(true)
			_ = err
			_, err2 := lookup(false)
			if err2 != nil { return false }
			return p == nil
		}`},
		{"CheckedShadowedError", `
		func check() bool {
			p, err := lookup(true)
			if err := error(nil); err != nil { return false }
			_ = err
			return p == nil
		}`},
		{"DynamicCall", `
		func other(bool) (*int, error) { return nil, nil }
		func check() bool {
			f := lookup
			f = other
			p, err := f(false)
			if err != nil { return false }
			return p == nil
		}`},
		{"ChangedResult", `
		func check(clear bool) bool {
			p, err := lookup(false)
			if err != nil { return false }
			if clear { p = nil }
			return p == nil
		}`},
		{"ChangedError", `
		func check() bool {
			p, err := lookup(true)
			err = nil
			if err != nil || p == nil { return false }
			return p == nil
		}`},
		{"ErrorAlias", `
		func check() bool {
			p, err := lookup(true)
			q := &(err)
			*q = nil
			if err != nil { return false }
			return p == nil
		}`},
		{"JumpOverCheck", `
		func check() bool {
			p, err := lookup(true)
			goto success
			if err != nil { return false }
			success:
			return p == nil
		}`},
		{"MayReturnNilOnSuccess", `
		func maybe(fail bool, cause error) (*int, error) {
			if fail { return nil, cause }
			return new(int), nil
		}
		func check() bool {
			p, err := maybe(true, nil)
			if err != nil { return false }
			return p == nil
		}`},
		{"RecoveredPanic", `
		func recoverLookup(fail bool) (*int, error) {
			defer func() { recover() }()
			if fail { panic("failed") }
			return new(int), nil
		}
		func check() bool {
			p, err := recoverLookup(true)
			if err != nil { return false }
			return p == nil
		}`},
		{"DeferredNamedResultWrite", `
		func resetLookup() (p *int, err error) {
			defer func() { p = nil }()
			return new(int), nil
		}
		func check() bool {
			p, err := resetLookup()
			if err != nil { return false }
			return p == nil
		}`},
		{"GenericResult", `
		func zero[T any]() (T, error) { var z T; return z, nil }
		func check() bool {
			p, err := zero[*int]()
			if err != nil { return false }
			return p == nil
		}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkGuards(t, prelude+tc.code, "")
		})
	}
}

func TestParameterGuardsRequireProof(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
	}{
		{"HandledFailureWithoutReturning", `
		type notFound struct{}
		func (notFound) Error() string { return "" }
		func open() (*int, error) {
			if missing { return nil, &notFound{} }
			return new(int), nil
		}
		var missing bool
		func configure(p *int) bool { return p == nil }
		func call() bool {
			p, err := open()
			if err != nil {
				if _, ok := err.(*notFound); !ok { return false }
			}
			return configure(p)
		}`},
		{"TupleArgument", `
		type notFound struct{}
		func (*notFound) Error() string { return "" }
		func open() (*int, error) { return nil, &notFound{} }
		func configure(p *int, err error) bool { return p == nil }
		func call() bool { return configure(open()) }
		`},
		{"PossiblyNilAlias", `
		func configure(p *int) bool { return p == nil }
		func call(ok bool) bool {
			p := new(int)
			q := &p
			if ok { *q = nil }
			return configure(p)
		}`},
		{"ChangedLocal", `
		func configure(p *int) bool { return p == nil }
		func call(ok bool) bool {
			p := new(int)
			if ok { p = nil }
			return configure(p)
		}`},
		{"ConditionalWrite", `
		func configure(p *int, reset bool) bool {
			if reset { (p) = nil }
			return p == nil
		}
		func call() bool { return configure(new(int), true) }
		`},
		{"ImplicitAddress", `
		type count int
		func (c *count) reset() { *c = 0 }
		func configure(c count) bool { c.reset(); return c == 0 }
		func call() bool { return configure(1) }
		`},
		{"RangeWrite", `
		func configure(n int) bool {
			for n = range 1 { }
			return n == 0
		}
		func call() bool { return configure(1) }
		`},
		{"InterfaceEquality", `
		func compare(x any) bool { return x == 1 }
		func call() bool { return compare(int8(1)) || compare(1) }
		`},
		{"Conversion", `
		func configure(p *[0]int) bool { return p == nil }
		func call() bool { return configure((*[0]int)([]int(nil))) }
		`},
		{"GenericParameter", `
		func configure[T ~int](n T) bool { return n == 1 }
		func call() bool { return configure(1) }
		`},
		{"EscapingFunction", `
		func configure(p *int) bool { return p == nil }
		func call() bool { f := configure; return configure(new(int)) || f(nil) }
		`},
		{"MatchingInterface", `
		type configurer interface { configure(*int) bool }
		type config struct{}
		func (config) configure(p *int) bool { return p == nil }
		func viaInterface(c configurer) bool { return c.configure(nil) }
		func call() bool { return config{}.configure(new(int)) || viaInterface(config{}) }
		`},
		{"Variadic", `
		func configure(p ...int) bool { return p == nil }
		func call() bool { return configure(1) || configure() }
		`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkGuards(t, "package fixture\n"+tc.code, "")
		})
	}
}

func checkGuards(t *testing.T, src, testSrc string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{file}
	if testSrc != "" {
		test, err := parser.ParseFile(fset, "fixture_test.go", testSrc, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, test)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	conf := types.Config{}
	pkg, err := conf.Check("example.com/fixture", fset, files, info)
	if err != nil {
		t.Fatal(err)
	}
	index := &module.Index{Pkgs: []*packages.Package{{
		ID: pkg.Path(), PkgPath: pkg.Path(), Fset: fset, Syntax: files, Types: pkg, TypesInfo: info,
	}}}
	var want []int
	for i, line := range strings.Split(src, "\n") {
		if strings.HasSuffix(line, "// want") {
			want = append(want, i+1)
		}
	}
	findings := Run(index, module.BuildCalls(index))
	var got []int
	for _, f := range findings {
		if f.Pos.Filename != "fixture.go" {
			t.Errorf("finding filename = %q, want fixture.go", f.Pos.Filename)
		}
		got = append(got, f.Pos.Line)
	}
	if !slices.Equal(got, want) {
		t.Errorf("finding lines = %v, want %v", got, want)
	}
}
