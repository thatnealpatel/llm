package agent

import (
	"encoding/json/jsontext"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func TestGlean(t *testing.T) {
	installCommandPrompt(t, "glean", "Investigate.")
	provider := &laneProvider{}
	f := newLaneSubagentFixture(t, scriptHandler{complete: provider.respond}, nil)
	created, err := store.NewUTCTime(time.Unix(1700000000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	child, lease, err := f.store.CreateDispatch(testSessionID, "Child01", store.DispatchBaseline{
		Session:         testSessionID,
		Slug:            "review",
		Intent:          "Inspect changes",
		Depth:           1,
		CreatedAt:       created,
		TimeoutSeconds:  60,
		Directory:       t.TempDir(),
		Inference:       *laneInference("Review"),
		Tools:           []string{tools.ReadName, "tool_yield"},
		EffortSelector:  "low",
		RequestedEffort: llm.EffortLow,
		EffectiveEffort: llm.EffortLow,
	}, "Review the new parser.")
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	provider.responses = []*llm.Response{
		nestedToolResponse(llm.ToolCall{
			ID:    "read",
			Name:  tools.ReadName,
			Input: jsontext.Value(fmt.Sprintf(`{"path":%q}`, child.Path())),
		}),
		nestedToolResponse(llm.ToolCall{
			ID:    "file",
			Name:  "tool_glean",
			Input: jsontext.Value(`{"finding":"Narrow the review assignment."}`),
		}),
		textResp("No evidence."),
	}
	a := f.running.agent
	const question = "Was review too broad?"
	got, file, err := a.Glean(t.Context(), question)
	if err != nil || !file || got != "Narrow the review assignment." {
		t.Fatalf("Glean = %q, %v, %v", got, file, err)
	}
	requests := provider.Requests()
	if len(requests) != 2 {
		t.Fatalf("got %d requests, want 2", len(requests))
	}
	first := requests[0]
	if first.SystemPrompt != "Investigate." || len(first.Tools) != 2 || !nestedRequestHasTool(first, tools.ReadName) || !nestedRequestHasTool(first, "tool_glean") {
		t.Errorf("got prompt %q and tools %v, want Investigate. with read and glean", first.SystemPrompt, first.Tools)
	}
	input := first.Messages[len(first.Messages)-1].Text
	if !strings.Contains(input, child.Path()) || !strings.Contains(input, question) {
		t.Fatalf("missing evidence or question: %s", input)
	}
	messages := requests[1].Messages
	if !strings.Contains(messages[len(messages)-1].Text, "Review the new parser.") {
		t.Fatalf("missing child evidence: %v", messages)
	}
	// Simulate a dispatch between file creation and
	// baseline publication.
	if err := os.Truncate(child.Path(), 0); err != nil {
		t.Fatal(err)
	}
	got, file, err = a.Glean(t.Context(), "Any further lessons?")
	if err != nil || file || got != "No evidence." {
		t.Fatalf("negative Glean = %q, %v, %v; want No evidence., false, nil", got, file, err)
	}
	last := provider.Requests()[2].Messages
	if !strings.Contains(last[len(last)-1].Text, "Subagent index unavailable") {
		t.Error("missing notice about unavailable subagent evidence")
	}
}
