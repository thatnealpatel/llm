package testset

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"

	"golang.org/x/tools/go/packages"

	"patel.codes/llm/internal/vet/module"
)

func TestRunWriteForms(t *testing.T) {
	const src = `package fixture

type counter int
func (*counter) touch() {}
type nested struct{ Leaf counter }
type config struct {
	Target %s
}
func readConfig(c config) { _ = c.Target }
`
	for _, tc := range []struct {
		name  string
		typ   string
		write string
	}{
		{"KeyedLiteral", "int", "_ = config{Target: 1}"},
		{"PositionalLiteral", "int", "_ = []*config{{1}}"},
		{"Assignment", "int", "c.Target, _ = 1, 2"},
		{"NestedAssignment", "*[1]*nested", "((*(c.Target))[0]).Leaf = 1"},
		{"RangeAssignment", "int", "for c.Target = range []int{1} {}"},
		{"Increment", "int", "(c.Target)++"},
		{"Address", "int", "_ = &(c.Target)"},
		{"PointerReceiver", "counter", "(c.Target.touch)()"},
		{"PointerReceiverExpression", "*counter", "(*counter).touch(c.Target)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prod := fixtureFile{"config.go", fmt.Sprintf(src, tc.typ)}
			test := fixtureFile{"config_test.go", "package fixture\nfunc setInTest(c config) { " + tc.write + " }\n"}
			pkg := checkPackage(t, token.NewFileSet(), "example.com/fixture", nil, prod, test)
			assertFindings(t, []*packages.Package{pkg}, "config.go:7:2: config.Target")

			prod.src += "func setInProd(c config) { " + tc.write + " }\n"
			pkg = checkPackage(t, token.NewFileSet(), "example.com/fixture", nil, prod, test)
			assertFindings(t, []*packages.Package{pkg})
		})
	}
}

func TestRunFieldEligibility(t *testing.T) {
	prod := fixtureFile{"config.go", `package fixture

type counter int
func (*counter) touch() {}
func (counter) value() {}
type config struct {
	Tagged int ` + "`json:\"tagged\"`" + `
	EmptyTag int ""
	OnlyTestRead int
	OnlyProdRead int
	NoProdRead int
	ValueReceiver counter
	MethodValue counter
	Index int
	LiteralValue int
}
func observe(c config, data []int) {
	_ = c.Tagged + c.EmptyTag + c.OnlyProdRead
	c.NoProdRead++
	c.ValueReceiver.value()
	_ = c.MethodValue.touch
	data[c.Index] = 0
	_ = config{}
	_ = config{Tagged: c.LiteralValue}
}
`}
	test := fixtureFile{"config_test.go", `package fixture
func set(c config) {
	c.Tagged, c.EmptyTag, c.NoProdRead = 1, 1, 1
	c.ValueReceiver, c.MethodValue, c.Index, c.LiteralValue = 1, 1, 1, 1
	_ = c.OnlyTestRead + c.OnlyProdRead
	c.OnlyTestRead = 1
}
`}
	pkg := checkPackage(t, token.NewFileSet(), "example.com/fixture", nil, prod, test)
	assertFindings(t, []*packages.Package{pkg},
		"config.go:12:2: config.ValueReceiver",
		"config.go:13:2: config.MethodValue",
		"config.go:14:2: config.Index",
		"config.go:15:2: config.LiteralValue",
	)
}

func TestRunInterfaceArguments(t *testing.T) {
	prod := fixtureFile{"config.go", `package fixture

type Escaped struct{ Public, private int }
type Expanded struct{ Public int }
type Alias = Expanded
type Typed struct{ Public int }
type TestEscape struct{ Public int }

func iface(any) {}
func variadic(...any) {}
func concrete(Typed) {}
func consume(e *Escaped, v Alias, c Typed, d TestEscape) {
	_ = e.Public + e.private + v.Public + c.Public + d.Public
	iface(e)
	variadic(nil, v)
	concrete(c)
}
`}
	test := fixtureFile{"config_test.go", `package fixture
func set() {
	_ = Escaped{Public: 1, private: 1}
	_ = Expanded{Public: 1}
	_ = Typed{Public: 1}
	v := TestEscape{Public: 1}
	iface(v)
}
`}
	pkg := checkPackage(t, token.NewFileSet(), "example.com/fixture", nil, prod, test)
	assertFindings(t, []*packages.Package{pkg},
		"config.go:3:30: Escaped.private",
		"config.go:6:20: Typed.Public",
		"config.go:7:25: TestEscape.Public",
	)
}

func TestRunModuleReferences(t *testing.T) {
	const modelPath = "patel.codes/llm/internal/model"
	const vetPath = "patel.codes/llm/internal/vet/sub"
	const rootPath = "patel.codes/llm/internal/vet"
	prod := fixtureFile{"model/model.go", `package model

type Config[T any] struct {
	VetRead, RootRead T
	VetWrite, RootWrite T
	CrossRead, CrossWrite T
	Duplicate T
}
func observe(c Config[int]) {
	_ = c.VetWrite + c.RootWrite + c.CrossWrite + c.Duplicate
}
`}
	test := fixtureFile{"model/model_test.go", `package model
func set(c Config[int]) {
	c.VetWrite, c.RootWrite, c.CrossRead, c.CrossWrite, c.Duplicate = 1, 1, 1, 1, 1
}
`}
	// The package views have distinct field
	// objects and token positions.
	normalSet := token.NewFileSet()
	normalSet.AddFile("padding.go", -1, 100)
	normal := checkPackage(t, normalSet, modelPath, nil, prod)
	testSet := token.NewFileSet()
	variant := checkPackage(t, testSet, modelPath, nil, prod, test)
	normalImports := fixtureImporter{modelPath: normal.Types}
	variantImports := fixtureImporter{modelPath: variant.Types}
	vetPkg := checkPackage(t, normalSet, vetPath, normalImports, fixtureFile{"vet/use.go", `package sub
import "patel.codes/llm/internal/model"
type own struct{ Value int }
func observe(c model.Config[int], a own) {
	_ = c.VetRead + a.Value
	c.VetWrite = 1
}
`}, fixtureFile{"vet/use_test.go", `package sub
import "patel.codes/llm/internal/model"
func set(c model.Config[int]) {
	c.RootRead = 1
	_ = own{Value: 1}
}
`})
	rootPkg := checkPackage(t, testSet, rootPath, variantImports, fixtureFile{"root/use.go", `package vet
import "patel.codes/llm/internal/model"
type own struct{ Value int }
func observe(c model.Config[int], a own) {
	_ = c.RootRead + a.Value
	c.RootWrite = 1
}
`}, fixtureFile{"root/use_test.go", `package vet
import "patel.codes/llm/internal/model"
func set(c model.Config[int]) {
	c.VetRead = 1
	_ = own{Value: 1}
}
`})
	consumer := checkPackage(t, normalSet, "patel.codes/llm/internal/consumer", normalImports, fixtureFile{"consumer/use.go", `package consumer
import "patel.codes/llm/internal/model"
func observe(c model.Config[int]) {
	_ = c.CrossRead
	c.CrossWrite = 1
}
`}, fixtureFile{"consumer/use_test.go", `package consumer
import "patel.codes/llm/internal/model"
func set(c model.Config[int]) { c.Duplicate = 1 }
`})
	assertFindings(t, []*packages.Package{rootPkg, consumer, variant, vetPkg, normal},
		"model/model.go:4:2: Config.VetRead",
		"model/model.go:4:11: Config.RootRead",
		"model/model.go:6:2: Config.CrossRead",
		"model/model.go:7:2: Config.Duplicate",
	)
}

type fixtureImporter map[string]*types.Package

func (i fixtureImporter) Import(path string) (*types.Package, error) {
	if p := i[path]; p != nil {
		return p, nil
	}
	return nil, fmt.Errorf("unknown fixture import %q", path)
}

type fixtureFile struct {
	name string
	src  string
}

func checkPackage(t *testing.T, fset *token.FileSet, path string, imports fixtureImporter, files ...fixtureFile) *packages.Package {
	t.Helper()
	var syntax []*ast.File
	for _, f := range files {
		file, err := parser.ParseFile(fset, f.name, f.src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f.name, err)
		}
		syntax = append(syntax, file)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	conf := types.Config{Importer: imports}
	pkg, err := conf.Check(path, fset, syntax, info)
	if err != nil {
		t.Fatalf("type-check %s: %v", path, err)
	}
	return &packages.Package{PkgPath: path, Fset: fset, Types: pkg, TypesInfo: info, Syntax: syntax}
}

func assertFindings(t *testing.T, pkgs []*packages.Package, want ...string) {
	t.Helper()
	var got []string
	for _, finding := range Run(&module.Index{Pkgs: pkgs}) {
		got = append(got, finding.Pos.String()+": "+finding.Text)
	}
	for i := range want {
		want[i] += " is read in production but only set in tests"
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings = %q, want %q", got, want)
	}
}
