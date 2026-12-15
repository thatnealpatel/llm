package module

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/packages"
)

type callSource struct {
	name string
	text string
}

func callPackage(t *testing.T, fset *token.FileSet, path string, imports map[string]*types.Package, sources ...callSource) *packages.Package {
	t.Helper()
	var files []*ast.File
	for _, source := range sources {
		file, err := parser.ParseFile(fset, source.name, source.text, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", source.name, err)
		}
		files = append(files, file)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Instances:  make(map[*ast.Ident]types.Instance),
	}
	conf := types.Config{Importer: callImporter(imports)}
	pkg, err := conf.Check(path, fset, files, info)
	if err != nil {
		t.Fatalf("type check %s: %v", path, err)
	}
	return &packages.Package{
		PkgPath:   path,
		Fset:      fset,
		Types:     pkg,
		TypesInfo: info,
		Syntax:    files,
	}
}

type callImporter map[string]*types.Package

func (i callImporter) Import(path string) (*types.Package, error) {
	return i[path], nil
}

func TestBuildCallsAlignment(t *testing.T) {
	pkg := callPackage(t, token.NewFileSet(), "example.com/p", nil, callSource{
		name: "p.go",
		text: `package p
func F[T any](x T) {}
func G[T, U any](x T, y U) {}
type T struct{}
func (T) M(x int, rest ...string) {}
func tuple() (int, string) { return 0, "" }
func pair(x int, y string) {}
func run(t T) {
	(F[int])(0)
	((G[int, string]))(0, "")
	t.M(1)
	(T.M)(t, 2, "arg")
	pair(tuple())
	go F(3)
	defer F(4)
	func() { F(5) }()
}
var _ = func() int { F(6); return 0 }()
`,
	})
	calls := BuildCalls(&Index{Pkgs: []*packages.Package{pkg}})
	var f, g, method, pair *Function
	for _, fn := range calls.Funcs {
		switch fn.Func.Name() {
		case "F":
			f = fn
		case "G":
			g = fn
		case "M":
			method = fn
		case "pair":
			pair = fn
		}
	}
	if f == nil || g == nil || method == nil || pair == nil {
		t.Fatal("missing function declarations")
	}
	for _, tc := range []struct {
		fn   *Function
		want int
	}{{f, 5}, {g, 1}, {method, 2}, {pair, 1}} {
		if got := len(calls.Sites[tc.fn.Pos]); got != tc.want {
			t.Errorf("%s site count = %d, want %d", tc.fn.Func.Name(), got, tc.want)
		}
		if calls.Escapes[tc.fn.Pos] {
			t.Errorf("%s escapes = true, want false", tc.fn.Func.Name())
		}
	}
	methodSites := calls.Sites[method.Pos]
	if len(methodSites) != 2 {
		t.Fatalf("method site count = %d, want 2", len(methodSites))
	}
	for i, want := range []int{1, 2} {
		if got := len(methodSites[i].Args); got != want {
			t.Errorf("method site %d argument count = %d, want %d", i, got, want)
		}
		arg := methodSites[i].Args[0]
		if got := methodSites[i].Info.Types[arg].Value.ExactString(); got != []string{"1", "2"}[i] {
			t.Errorf("method site %d first parameter = %s, want %d", i, got, i+1)
		}
	}
	pairSites := calls.Sites[pair.Pos]
	if len(pairSites) != 1 || len(pairSites[0].Args) != 2 {
		t.Fatalf("tuple call not expanded: %+v", pairSites)
	}
	for i, arg := range pairSites[0].Args {
		if arg != nil {
			t.Errorf("tuple argument %d = %v, want unknown (nil)", i, arg)
		}
	}
	fSites := calls.Sites[f.Pos]
	if len(fSites) != 5 {
		t.Fatalf("F site count = %d, want 5", len(fSites))
	}
	for _, site := range fSites {
		if site.Body == nil || site.Call.Pos() < site.Body.Pos() || site.Call.End() > site.Body.End() {
			t.Errorf("site %s body = %v, want containing function body", site.Pos, site.Body)
		}
	}
	if fSites[0].Body == fSites[3].Body {
		t.Error("nested call body = outer body, want innermost function body")
	}
}

func TestBuildCallsVariantsAndValueUses(t *testing.T) {
	const prod = `package p
func direct(x int) {}
func callback[T, U any](x T, y U) {}
func run() { (direct)(0) }
`
	const tests = `package p
var saved = (callback[int, string])
func testCaller() { direct(1) }
`
	base := callPackage(t, token.NewFileSet(), "example.com/p", nil, callSource{"p.go", prod})
	variant := callPackage(t, token.NewFileSet(), "example.com/p", nil, callSource{"p.go", prod}, callSource{"p_test.go", tests})
	calls := BuildCalls(&Index{Pkgs: []*packages.Package{base, variant}})
	if got, want := len(calls.Funcs), 3; got != want {
		t.Errorf("declaration count = %d, want %d", got, want)
	}
	for _, fn := range calls.Funcs {
		switch fn.Func.Name() {
		case "direct":
			sites := calls.Sites[fn.Pos]
			if len(sites) != 2 {
				t.Fatalf("direct site count = %d, want 2", len(sites))
			}
			if sites[0].Test || !sites[1].Test {
				t.Errorf("test flags = (%v, %v), want (false, true)", sites[0].Test, sites[1].Test)
			}
			if calls.Escapes[fn.Pos] {
				t.Error("direct escapes = true, want false")
			}
		case "callback":
			if !calls.Escapes[fn.Pos] {
				t.Error("test callback escapes = false, want true")
			}
		case "run":
			var bodyCall *ast.CallExpr
			ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					bodyCall = call
				}
				return true
			})
			key := base.Fset.Position(base.Types.Scope().Lookup("direct").Pos())
			if got := calls.Sites[key][0].Call; got != bodyCall {
				t.Errorf("canonical call = %p, want body AST %p", got, bodyCall)
			}
		}
	}
}

func TestBuildCallsCrossPackageAndExclusions(t *testing.T) {
	fset := token.NewFileSet()
	lib := callPackage(t, fset, "example.com/lib", nil, callSource{
		name: "lib.go",
		text: `package lib
func F[T, U any](x T, y U) int { return 0 }
func Spread(xs ...int) {}
`,
	})
	for _, path := range []string{"patel.codes/llm/internal/vet", "patel.codes/llm/internal/vet/fixture"} {
		t.Run(path, func(t *testing.T) {
			caller := callPackage(t, fset, path, map[string]*types.Package{"example.com/lib": lib.Types}, callSource{
				name: path + "/caller.go",
				text: `package caller
import "example.com/lib"
var _ = (lib.F[int, string])(0, "")
func hidden() { lib.Spread([]int{}...) }
`,
			})
			calls := BuildCalls(&Index{Pkgs: []*packages.Package{lib, caller}})
			if got, want := len(calls.Funcs), 2; got != want {
				t.Errorf("declaration count = %d, want %d", got, want)
			}
			for _, fn := range calls.Funcs {
				sites := calls.Sites[fn.Pos]
				if len(sites) != 1 {
					t.Fatalf("%s site count = %d, want 1", fn.Func.Name(), len(sites))
				}
				if calls.Escapes[fn.Pos] {
					t.Errorf("%s escapes = true, want false", fn.Func.Name())
				}
				if fn.Func.Name() == "F" && sites[0].Body != nil {
					t.Errorf("initializer body = %v, want nil", sites[0].Body)
				}
				if fn.Func.Name() == "Spread" && !sites[0].Spread {
					t.Error("spread = false, want true")
				}
			}
		})
	}
}

func TestBuildCallsSignatures(t *testing.T) {
	pkg := callPackage(t, token.NewFileSet(), "example.com/p", map[string]*types.Package{"unsafe": types.Unsafe}, callSource{
		name: "p.go",
		text: `package p
import "unsafe"
func F(x int) int { return x }
func declaration(x [unsafe.Sizeof(F(0))]byte) {}
var literal = func(x [unsafe.Sizeof(F(1))]byte) {}
`,
	})
	calls := BuildCalls(&Index{Pkgs: []*packages.Package{pkg}})
	for _, fn := range calls.Funcs {
		if fn.Func.Name() != "F" {
			continue
		}
		if got := len(calls.Sites[fn.Pos]); got != 2 {
			t.Errorf("signature call count = %d, want 2", got)
		}
		if calls.Escapes[fn.Pos] {
			t.Errorf("F escapes = true, want false")
		}
		for _, site := range calls.Sites[fn.Pos] {
			if site.Body != nil {
				t.Errorf("signature call body = %v, want nil", site.Body)
			}
		}
		return
	}
	t.Fatal("missing F declaration")
}

func TestNestedMethodCallSites(t *testing.T) {
	const src = `package p
 type T struct{}
 func makeT(i int) T { return T{} }
 func (T) use() {}
 func run() { makeT(1).use() }`
	pkg := callPackage(t, token.NewFileSet(), "example.com/p", nil, callSource{"p.go", src})
	calls := BuildCalls(&Index{Pkgs: []*packages.Package{pkg}})
	for _, fn := range calls.Funcs {
		if fn.Func.Name() != "run" && len(calls.Sites[fn.Pos]) != 1 {
			t.Errorf("%s sites = %v, want one", fn.Func.Name(), calls.Sites[fn.Pos])
		}
	}
}
