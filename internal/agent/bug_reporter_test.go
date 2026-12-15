package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"
)

func installCommandPrompt(t *testing.T, command, prompt string) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "y", "lib", "internal", "agent", "templates")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, command+".md"), []byte(prompt), 0600); err != nil {
		t.Fatal(err)
	}
	if err := LoadCommandPrompts(home); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(commandCatalog.UseBuiltins)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}

func TestReportBugReturnsReporterText(t *testing.T) {
	const prompt = "Report this incident.\n"
	installCommandPrompt(t, "bug_reporter", prompt)
	const reply = "Updated thatnealpatel/yah#42 with the new evidence."
	p := testParams
	p.Root = t.TempDir()
	p.Runtime = "/session"
	p.Persister, p.InitialRecords = newFinalOrderingJournal(t)
	p.Models = testModels(t)
	provider := &laneProvider{responses: []*llm.Response{textResp(reply)}}
	p.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
	a := mustNew(t, &p)
	got, err := a.ReportBug(t.Context(), "The issue recurred.")
	if err != nil || got != reply {
		t.Fatalf("ReportBug = %q, %v; want %q, nil", got, err, reply)
	}
	requests := provider.Requests()
	if len(requests) != 1 {
		t.Fatalf("reporter requests = %d, want 1", len(requests))
	}
	if requests[0].SystemPrompt != prompt {
		t.Fatalf("reporter prompt = %q", requests[0].SystemPrompt)
	}
	assertHarnessRequest(t, requests[0], a.harnessContext)
	var names []string
	for _, tool := range requests[0].Tools {
		names = append(names, tool.Name)
	}
	if want := []string{tools.BashName, tools.BugReportName}; !slices.Equal(names, want) {
		t.Errorf("reporter tools = %v, want %v", names, want)
	}
}
