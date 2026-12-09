package contextfield

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

const fieldCases = `package fieldcases

import (
	"context"
	ctxpkg "context"
)

type Alias = context.Context
type AliasChain = Alias
type Defined context.Context

type holder struct {
	ctx context.Context // want "do not store context.Context in a struct"
	aliasedImport ctxpkg.Context // want "do not store context.Context in a struct"
	alias Alias // want "do not store context.Context in a struct"
	aliasChain AliasChain // want "do not store context.Context in a struct"
	context.Context // want "do not store context.Context in a struct"
}

type clean struct {
	defined Defined
	pointer *context.Context
}
`

const unrelatedContextCases = `package unrelated

import context "example.com/m/other"

type Context interface {
	Unrelated()
}

type holder struct {
	local Context
	imported context.Context
}
`

const unrelatedContextPackage = `package other

type Context interface {
	Unrelated()
}
`

const testFileCases = `package testcases

import "context"

type testOnly struct {
	ctx context.Context
	context.Context
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/fieldcases/fieldcases.go":    fieldCases,
		"example.com/m/other/other.go":              unrelatedContextPackage,
		"example.com/m/unrelated/unrelated.go":      unrelatedContextCases,
		"example.com/m/testcases/testcases.go":      "package testcases\n",
		"example.com/m/testcases/testcases_test.go": testFileCases,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, Analyzer,
		"example.com/m/fieldcases",
		"example.com/m/unrelated",
		"example.com/m/testcases",
	)
}
