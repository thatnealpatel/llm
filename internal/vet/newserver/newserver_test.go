package newserver_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
	"patel.codes/llm/internal/vet/newserver"
)

const flaggedSrc = `package flagged

import (
	"net/http/httptest"
	"testing"
)

func TestFoo(t *testing.T) {
	srv := httptest.NewServer(nil) // want "httptest.NewServer is banned"
	_ = srv
}
`

const cleanTestServerSrc = `package clean

import (
	"net/http/httptest"
	"testing"
)

func TestBar(t *testing.T) {
	srv := httptest.NewTestServer(t, nil)
	_ = srv
}
`

const nonTestSrc = `package prod

import "net/http/httptest"

func Setup() {
	srv := httptest.NewServer(nil)
	_ = srv
}
`

const aliasedImportSrc = `package aliased

import (
	ht "net/http/httptest"
	"testing"
)

func TestAliased(t *testing.T) {
	srv := ht.NewServer(nil) // want "httptest.NewServer is banned"
	_ = srv
}
`

const dotImportSrc = `package dotimport

import (
	. "net/http/httptest"
	"testing"
)

func TestDot(t *testing.T) {
	srv := NewServer(nil) // want "httptest.NewServer is banned"
	_ = srv
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/flagged/flagged_test.go":     flaggedSrc,
		"example.com/m/clean/clean_test.go":         cleanTestServerSrc,
		"example.com/m/prod/prod.go":                nonTestSrc,
		"example.com/m/aliased/aliased_test.go":     aliasedImportSrc,
		"example.com/m/dotimport/dotimport_test.go": dotImportSrc,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, newserver.Analyzer,
		"example.com/m/flagged",
		"example.com/m/clean",
		"example.com/m/prod",
		"example.com/m/aliased",
		"example.com/m/dotimport",
	)
}
