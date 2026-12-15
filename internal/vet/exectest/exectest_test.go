package exectest

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

const commandSrc = `package flagged

import (
	"os/exec"
	"testing"
)

func TestCommand(t *testing.T) {
	cmd := exec.Command("echo", "hello") // want "avoid subprocesses"
	_ = cmd
}
`

const commandContextSrc = `package ctx

import (
	c "context"
	"os/exec"
	"testing"
)

func TestCommandContext(t *testing.T) {
	_ = exec.CommandContext(c.Background(), "git", "status") // want "avoid subprocesses"
	_ = exec.Command("git", "status") // want "avoid subprocesses"
	_ = exec.CommandContext(t.Context(), "curl", "https://example.com") // want "avoid subprocesses"
	program := "git"
	_ = exec.CommandContext(t.Context(), program) // want "avoid subprocesses"
	const git = "git"
	_ = exec.CommandContext(t.Context(), git, "status")
	_ = exec.CommandContext(t.Context(), "git", "status")
}
`

const cleanSrc = `package clean

import "testing"

func TestClean(t *testing.T) {
}
`

const nonTestSrc = `package prod

import "os/exec"

func Run() {
	cmd := exec.Command("echo", "hello")
	_ = cmd
}
`

const aliasedImportSrc = `package aliased

import (
	x "os/exec"
	"testing"
)

func TestAliased(t *testing.T) {
	cmd := x.Command("echo") // want "avoid subprocesses"
	_ = cmd
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/flagged/flagged_test.go": commandSrc,
		"example.com/m/ctx/ctx_test.go":         commandContextSrc,
		"example.com/m/clean/clean_test.go":     cleanSrc,
		"example.com/m/prod/prod.go":            nonTestSrc,
		"example.com/m/aliased/aliased_test.go": aliasedImportSrc,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, Analyzer,
		"example.com/m/flagged",
		"example.com/m/ctx",
		"example.com/m/clean",
		"example.com/m/prod",
		"example.com/m/aliased",
	)
}
