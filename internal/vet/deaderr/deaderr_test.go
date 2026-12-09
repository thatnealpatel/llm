package deaderr

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

type importError struct{ path string }

func (e *importError) Error() string { return "unknown import: " + e.path }

func buildErrorsPkg() *types.Package {
	errType := types.Universe.Lookup("error").Type()
	pkg := types.NewPackage("errors", "errors")

	// func New(text string) error
	pkg.Scope().Insert(types.NewFunc(0, pkg, "New", types.NewSignatureType(
		nil, nil, nil,
		types.NewTuple(types.NewParam(0, nil, "text", types.Typ[types.String])),
		types.NewTuple(types.NewParam(0, nil, "", errType)),
		false,
	)))

	// func Is(err, target error) bool
	pkg.Scope().Insert(types.NewFunc(0, pkg, "Is", types.NewSignatureType(
		nil, nil, nil,
		types.NewTuple(
			types.NewParam(0, nil, "err", errType),
			types.NewParam(0, nil, "target", errType),
		),
		types.NewTuple(types.NewParam(0, nil, "", types.Typ[types.Bool])),
		false,
	)))

	// func As(err error, target any) bool
	pkg.Scope().Insert(types.NewFunc(0, pkg, "As", types.NewSignatureType(
		nil, nil, nil,
		types.NewTuple(
			types.NewParam(0, nil, "err", errType),
			types.NewParam(0, nil, "target", types.NewInterfaceType(nil, nil)),
		),
		types.NewTuple(types.NewParam(0, nil, "", types.Typ[types.Bool])),
		false,
	)))

	pkg.MarkComplete()
	return pkg
}

func buildFmtPkg() *types.Package {
	errType := types.Universe.Lookup("error").Type()
	pkg := types.NewPackage("fmt", "fmt")

	// func Errorf(format string, a ...any) error
	pkg.Scope().Insert(types.NewFunc(0, pkg, "Errorf", types.NewSignatureType(
		nil, nil, nil,
		types.NewTuple(
			types.NewParam(0, nil, "format", types.Typ[types.String]),
			types.NewParam(0, nil, "a", types.NewSlice(types.NewInterfaceType(nil, nil))),
		),
		types.NewTuple(types.NewParam(0, nil, "err", errType)),
		true,
	)))

	pkg.MarkComplete()
	return pkg
}

func stdImporter() types.Importer {
	errorsPkg := buildErrorsPkg()
	fmtPkg := buildFmtPkg()
	return importerFunc(func(path string) (*types.Package, error) {
		switch path {
		case "errors":
			return errorsPkg, nil
		case "fmt":
			return fmtPkg, nil
		}
		return nil, &importError{path: path}
	})
}

func typecheck(t *testing.T, fset *token.FileSet, path, filename, src string) (*types.Package, *types.Info, []*ast.File) {
	t.Helper()
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", filename, err)
	}
	return typecheckFiles(t, fset, path, []*ast.File{f})
}

func typecheckFiles(t *testing.T, fset *token.FileSet, path string, files []*ast.File) (*types.Package, *types.Info, []*ast.File) {
	t.Helper()
	info := &types.Info{
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
		Types: make(map[ast.Expr]types.TypeAndValue),
	}
	conf := types.Config{Importer: stdImporter()}
	pkg, err := conf.Check(path, fset, files, info)
	if err != nil {
		t.Fatalf("typecheck %s: %v", path, err)
	}
	return pkg, info, files
}

func TestSentinelMatchedInProd(t *testing.T) {
	const src = `package a

import "errors"

var ErrNotFound = errors.New("not found")

func Check(err error) bool {
	return errors.Is(err, ErrNotFound)
}
`
	fset := token.NewFileSet()
	pkg, info, files := typecheck(t, fset, "example.com/a", "a.go", src)
	facts := Extract(fset, pkg, info, files)
	findings := Report([]*Facts{facts})
	if got, want := len(findings), 0; got != want {
		t.Errorf("findings count = %d, want %d", got, want)
	}
}

func TestUnusedSentinel(t *testing.T) {
	const src = `package a

import "errors"

var ErrOrphan = errors.New("orphan")

func Wrap(err error) error {
	return err
}
`
	fset := token.NewFileSet()
	pkg, info, files := typecheck(t, fset, "example.com/a", "a.go", src)
	facts := Extract(fset, pkg, info, files)
	findings := Report([]*Facts{facts})
	if got, want := len(findings), 1; got != want {
		t.Fatalf("findings count = %d, want %d", got, want)
	}
	if got, want := findings[0].Name, "ErrOrphan"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	if got, want := findings[0].Text(), "sentinel ErrOrphan is unused"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

func TestReturnedSentinelIsUsed(t *testing.T) {
	const src = `package a

import "errors"

var ErrFailure = errors.New("failure")

func Fail() error {
	return ErrFailure
}
`
	fset := token.NewFileSet()
	pkg, info, files := typecheck(t, fset, "example.com/a", "a.go", src)
	facts := Extract(fset, pkg, info, files)
	findings := Report([]*Facts{facts})
	if got, want := len(findings), 0; got != want {
		t.Errorf("findings count = %d, want %d", got, want)
	}
}

func TestSentinelMatchedInTest(t *testing.T) {
	const prod = `package a

import "errors"

var ErrClosed = errors.New("closed")
`
	const test = `package a

import "errors"

func TestFoo() {
	errors.Is(nil, ErrClosed)
}
`
	fset := token.NewFileSet()
	prodFile, err := parser.ParseFile(fset, "a.go", prod, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse prod: %v", err)
	}
	testFile, err := parser.ParseFile(fset, "a_test.go", test, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse test: %v", err)
	}
	pkg, info, files := typecheckFiles(t, fset, "example.com/a", []*ast.File{prodFile, testFile})
	facts := Extract(fset, pkg, info, files)
	findings := Report([]*Facts{facts})
	if got, want := len(findings), 0; got != want {
		t.Errorf("findings count = %d, want %d", got, want)
	}
}

func TestEqualityCountsAsUse(t *testing.T) {
	const src = `package a

import "errors"

var ErrMissing = errors.New("missing")

func Check(err error) bool {
	return err == ErrMissing
}
`
	fset := token.NewFileSet()
	pkg, info, files := typecheck(t, fset, "example.com/a", "a.go", src)
	facts := Extract(fset, pkg, info, files)
	findings := Report([]*Facts{facts})
	if got, want := len(findings), 0; got != want {
		t.Errorf("findings count = %d, want %d", got, want)
	}
}

func TestCrossPackageUse(t *testing.T) {
	const srcA = `package a

import "errors"

var ErrShared = errors.New("shared")
`
	const srcB = `package b

import "example.com/a"

func Use() error {
	return a.ErrShared
}
`
	fset := token.NewFileSet()
	pkgA, infoA, filesA := typecheck(t, fset, "example.com/a", "a.go", srcA)
	factsA := Extract(fset, pkgA, infoA, filesA)

	fileB, err := parser.ParseFile(fset, "b.go", srcB, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse b: %v", err)
	}
	infoB := &types.Info{
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
		Types: make(map[ast.Expr]types.TypeAndValue),
	}
	imp := stdImporter()
	confB := types.Config{Importer: importerFunc(func(path string) (*types.Package, error) {
		if path == "example.com/a" {
			return pkgA, nil
		}
		return imp.Import(path)
	})}
	_, err = confB.Check("example.com/b", fset, []*ast.File{fileB}, infoB)
	if err != nil {
		t.Fatalf("typecheck b: %v", err)
	}
	factsB := &Facts{Uses: ExtractUses(fset, infoB)}

	findings := Report([]*Facts{factsA, factsB})
	if got, want := len(findings), 0; got != want {
		t.Errorf("findings count = %d, want %d", got, want)
	}
}

func TestErrorsAsNamedTypeProd(t *testing.T) {
	const src = `package a

import "errors"

type ValidationError struct {
	Field string
}

func (e *ValidationError) Error() string { return e.Field }

func Check(err error) {
	var ve *ValidationError
	errors.As(err, &ve)
}
`
	fset := token.NewFileSet()
	pkg, info, files := typecheck(t, fset, "example.com/a", "a.go", src)
	facts := Extract(fset, pkg, info, files)
	findings := Report([]*Facts{facts})
	if got, want := len(findings), 0; got != want {
		t.Errorf("findings count = %d, want %d", got, want)
	}
}

func TestErrorsAsNamedTypeInTest(t *testing.T) {
	const prod = `package a

type ParseError struct {
	Msg string
}

func (e *ParseError) Error() string { return e.Msg }
`
	const test = `package a

import "errors"

func TestParse() {
	var pe *ParseError
	errors.As(nil, &pe)
}
`
	fset := token.NewFileSet()
	prodFile, err := parser.ParseFile(fset, "a.go", prod, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse prod: %v", err)
	}
	testFile, err := parser.ParseFile(fset, "a_test.go", test, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse test: %v", err)
	}
	pkg, info, files := typecheckFiles(t, fset, "example.com/a", []*ast.File{prodFile, testFile})
	facts := Extract(fset, pkg, info, files)
	findings := Report([]*Facts{facts})
	if got, want := len(findings), 0; got != want {
		t.Errorf("findings count = %d, want %d", got, want)
	}
}

func TestFmtErrorfSentinel(t *testing.T) {
	const src = `package a

import "fmt"

var ErrWrapped = fmt.Errorf("wrapped: %w", nil)
`
	fset := token.NewFileSet()
	pkg, info, files := typecheck(t, fset, "example.com/a", "a.go", src)
	facts := Extract(fset, pkg, info, files)
	if got, want := len(facts.Sentinels), 1; got != want {
		t.Fatalf("sentinels count = %d, want %d", got, want)
	}
	if got, want := facts.Sentinels[0].Name, "ErrWrapped"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
}

func TestDuplicateVariantJoinByPosition(t *testing.T) {
	const prod = `package a

import "errors"

var ErrDup = errors.New("dup")
`
	const test = `package a

import "errors"

func TestDup() {
	errors.Is(nil, ErrDup)
}
`
	fset := token.NewFileSet()

	prodFile1, err := parser.ParseFile(fset, "a.go", prod, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse variant1 prod: %v", err)
	}
	pkg1, info1, _ := typecheckFiles(t, fset, "example.com/a", []*ast.File{prodFile1})
	facts1 := Extract(fset, pkg1, info1, []*ast.File{prodFile1})

	prodFile2, err := parser.ParseFile(fset, "a.go", prod, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse variant2 prod: %v", err)
	}
	testFile2, err := parser.ParseFile(fset, "a_test.go", test, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse variant2 test: %v", err)
	}
	pkg2, info2, _ := typecheckFiles(t, fset, "example.com/a", []*ast.File{prodFile2, testFile2})
	facts2 := Extract(fset, pkg2, info2, []*ast.File{prodFile2, testFile2})

	findings := Report([]*Facts{facts1, facts2})
	if got, want := len(findings), 0; got != want {
		for _, f := range findings {
			t.Logf("  %s %s", f.Pos, f.Name)
		}
		t.Errorf("findings count = %d, want %d", got, want)
	}
}
