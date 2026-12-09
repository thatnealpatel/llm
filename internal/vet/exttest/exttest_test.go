package exttest_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
	"patel.codes/llm/internal/vet/exttest"
)

const flaggedSingle = `package security_test // want "external test package security_test is not sanctioned"

import "testing"

func TestVerify(t *testing.T) {}
`

const sanctionedByImport = `package nolatest_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

var _ = analysistest.Run

func TestAnalyzer(t *testing.T) {}
`

const sanctionedSibling = `package fixture_test

import "testing"

func TestMain(m *testing.M) { m.Run() }
`

const sanctionedPeer = `package fixture_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

var _ = analysistest.Run

func TestAnalyzer(t *testing.T) {}
`

const internalPkg = `package agent

import "testing"

func TestLoop(t *testing.T) {}
`

const analysistestStub = `package analysistest

func Run(t interface{}, dir string, a interface{}, pkgs ...string) {}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		// Stub for analysistest import resolution.
		"golang.org/x/tools/go/analysis/analysistest/analysistest.go": analysistestStub,

		// Flagged: external test with no analysistest.
		"example.com/m/internal/security/verify_test.go": flaggedSingle,

		// Sanctioned: imports analysistest directly.
		"example.com/m/internal/vet/nolatest/nolatest_test.go": sanctionedByImport,

		// Sanctioned via sibling: testmain_test.go is clean because peer
		// imports analysistest.
		"example.com/m/internal/vet/fixture/testmain_test.go": sanctionedSibling,
		"example.com/m/internal/vet/fixture/fixture_test.go":  sanctionedPeer,

		// Internal package: not external test, never flagged.
		"example.com/m/internal/agent/loop_test.go": internalPkg,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, exttest.Analyzer,
		"example.com/m/internal/security",
		"example.com/m/internal/vet/nolatest",
		"example.com/m/internal/vet/fixture",
		"example.com/m/internal/agent",
	)
}
