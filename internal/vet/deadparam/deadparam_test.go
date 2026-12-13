package deadparam

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"patel.codes/llm/internal/vet/module"
)

func parameterPackage(t *testing.T, sources ...string) *packages.Package {
	t.Helper()
	fset := token.NewFileSet()
	var files []*ast.File
	for i, source := range sources {
		name := "p.go"
		if i > 0 {
			name = "p_test.go"
		}
		file, err := parser.ParseFile(fset, name, source, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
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
	var config types.Config
	pkg, err := config.Check("example.com/p", fset, files, info)
	if err != nil {
		t.Fatalf("type check: %v", err)
	}
	return &packages.Package{
		PkgPath:   pkg.Path(),
		Fset:      fset,
		Types:     pkg,
		TypesInfo: info,
		Syntax:    files,
	}
}

func TestRun(t *testing.T) {
	const prod = `package p
func unread(unused int) {}
func written(p int) { p = 1 }
func rangeWritten(p int) { for p = range []int{} {} }
func blank(_ int) {}
func unnamed(int) {}
func blankZero(_ int) {}
func unnamedZero(int) {}
func empty(s string) { _ = s }
func nilArg(p *int) { _ = p }
func falseArg(b bool) { _ = b }
func zero(n int) { _ = n }
func nonzero(n int) { _ = n }
func namedConstant(n int) { _ = n }
func expressionZero(n int) { _ = n }
func convertedZero(n int) { _ = n }
func shadowedFalse(n int) { _ = n }
func mixed(s string) { _ = s }
func onlyTests(s string) { _ = s }
func variadic(xs ...int) { _ = xs }
func variadicZero(xs ...int) { _ = xs }
func spread(xs ...int) { _ = xs }
func tuple(x int, y string) { _, _ = x, y }
func pair() (int, string) { return 0, "" }
func generic[T any](x int, y T) { _, _ = x, y }
type T struct{}
func (T) method(x int) { _ = x }
type Contract interface { Contract(int) }
func (T) Contract(p int) {}
type Different interface { Other(string) }
func (T) Other(p int) {}
func escapes(p int) {}
var _ = escapes
func testEscape(p int) {}
func closure(p int) { f := func() { _ = p }; f() }
func shadowed(p int) { if true { p := 1; _ = p } }
func compound(p int) { p += 1 }
func increment(p int) { p++ }
func readAddress(p int) { _ = &p }
func run() {
	blankZero(0)
	unnamedZero(0)
	empty("")
	nilArg(nil)
	falseArg(false)
	zero((0))
	nonzero(64)
	const z = 0
	namedConstant(z)
	expressionZero(1-1)
	convertedZero(int(0))
	false := 0
	shadowedFalse(false)
	mixed("")
	mixed("used")
	variadic()
	variadicZero(0)
	spread([]int{}...)
	tuple(pair())
	(generic[int])(0, 1)
	(T.method)(T{}, 0)
}
`
	const tests = `package p
var saved = testEscape
func testCalls() {
	empty("test")
	nilArg(new(int))
	falseArg(true)
	zero(2)
	onlyTests("")
	variadic(1)
}
func testDeclaration(p int) {}
`
	base := parameterPackage(t, prod)
	variant := parameterPackage(t, prod, tests)
	index := &module.Index{Pkgs: []*packages.Package{base, variant}}
	findings := Run(index, module.BuildCalls(index))
	want := []string{
		"parameter unused of unread is never read",
		"parameter p of written is never read",
		"parameter p of rangeWritten is never read",
		"parameter #1 of blankZero is zero at every production call",
		"parameter #1 of unnamedZero is zero at every production call",
		"parameter s of empty is zero at every production call",
		"parameter p of nilArg is zero at every production call",
		"parameter b of falseArg is zero at every production call",
		"parameter n of zero is zero at every production call",
		"parameter xs of variadic is zero at every production call",
		"parameter x of generic is zero at every production call",
		"parameter x of method is zero at every production call",
		"parameter p of Other is never read",
		"parameter p of shadowed is never read",
	}
	if len(findings) != len(want) {
		t.Fatalf("findings = %+v, want %d findings", findings, len(want))
	}
	for i, finding := range findings {
		if finding.Text != want[i] {
			t.Errorf("finding %d text = %q, want %q", i, finding.Text, want[i])
		}
		if !finding.Pos.IsValid() || finding.Pos.Filename != "p.go" {
			t.Errorf("finding %d position = %v, want production parameter position", i, finding.Pos)
		}
		words := strings.Fields(want[i])
		fn := base.Types.Scope().Lookup(words[3])
		if fn == nil {
			continue // method
		}
		param := fn.Type().(*types.Signature).Params().At(0)
		if got, want := finding.Pos, base.Fset.Position(param.Pos()); got != want {
			t.Errorf("finding %d position = %v, want %v", i, got, want)
		}
	}
}

func TestRunLiteralsAndVariadics(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  string
		arg  string
		want bool
	}{
		{"Int", "int", "0", true},
		{"BoxedZero", "any", "0", false},
		{"NilInterface", "any", "nil", true},
		{"Hex", "int", "0x0", true},
		{"Float", "float64", "0.0", true},
		{"RawString", "string", "``", true},
		{"Rune", "rune", "'\\x00'", true},
		{"Nonzero", "int", "1", false},
		{"Unary", "int", "-0", false},
		{"ConstantExpr", "int", "0+0", false},
		{"Conversion", "int", "int(0)", false},
		{"VariadicAbsent", "...int", "", true},
		{"VariadicZero", "...int", "0", false},
		{"VariadicSpread", "...int", "[]int{}...", false},
		{"VariadicNilSpread", "...int", "nil...", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := parameterPackage(t, "package p\nfunc f(p "+tc.typ+") { _ = p }\nfunc run() { f("+tc.arg+") }")
			index := &module.Index{Pkgs: []*packages.Package{pkg}}
			findings := Run(index, module.BuildCalls(index))
			if got := len(findings) > 0; got != tc.want {
				t.Errorf("has finding = %v (%+v), want %v", got, findings, tc.want)
			}
		})
	}
}
