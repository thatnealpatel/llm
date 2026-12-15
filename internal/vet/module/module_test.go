package module

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestMatchesInterface(t *testing.T) {
	const src = `package a
type Named interface { Match(int) string }
type Embedded interface { Named }
type T struct{}
func (T) Match(int) string { return "" }
func (T) Wrong(int) string { return "" }
func (T) Anonymous() {}
func (T) Error() string { return "" }
func (T) Variadic(...int) {}
func (T) Slice([]int) {}
var _ interface { Anonymous(); Wrong(string) string; Variadic(...int); Slice(...int) }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "a.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info := &types.Info{
		Defs:  make(map[*ast.Ident]types.Object),
		Types: make(map[ast.Expr]types.TypeAndValue),
	}
	conf := types.Config{}
	pkg, err := conf.Check("example/a", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	dep := &packages.Package{
		Types:     pkg,
		TypesInfo: info,
		Fset:      fset,
	}
	idx := &Index{Pkgs: []*packages.Package{{Imports: map[string]*packages.Package{"example/a": dep}}}}
	named := pkg.Scope().Lookup("T").Type().(*types.Named)
	for i := range named.NumMethods() {
		fn := named.Method(i)
		want := fn.Name() == "Match" || fn.Name() == "Anonymous" || fn.Name() == "Error" || fn.Name() == "Variadic"
		if got := idx.MatchesInterface(fn); got != want {
			t.Errorf("got %s match %v, want %v", fn.Name(), got, want)
		}
	}
	iface := pkg.Scope().Lookup("Named").Type().Underlying().(*types.Interface)
	if got := idx.MatchesInterface(iface.Method(0)); got {
		t.Errorf("got interface declaration match %v, want false", got)
	}
}
