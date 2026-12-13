package agent

import (
	"testing"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"
	"slices"
)

func TestReportBugReturnsReporterText(t *testing.T) {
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
	assertHarnessRequest(t, requests[0], a.harnessContext)
	var names []string
	for _, tool := range requests[0].Tools {
		names = append(names, tool.Name)
	}
	if want := []string{tools.BashName, tools.BugReportName}; !slices.Equal(names, want) {
		t.Errorf("reporter tools = %v, want %v", names, want)
	}
}
