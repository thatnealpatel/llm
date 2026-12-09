package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/tools"
)

func mutationTool(name string, run func(context.Context, jsontext.Value) tools.Result) *testTool {
	return &testTool{
		Name:    name,
		Schema:  tools.Parameters{},
		RunFunc: run,
	}
}

func readMutationLog(t *testing.T) []mutationRecord {
	t.Helper()
	path := filepath.Join(security.SessionOutDir, mutationLogFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", mutationLogFile, err)
	}
	var recs []mutationRecord
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var rec mutationRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode mutation record: %v", err)
		}
		recs = append(recs, rec)
	}
	return recs
}

func TestMutationRecordAppended(t *testing.T) {
	testArtifactSession(t, "sess-mut-append")

	mt := mutationTool(tools.EditName, func(_ context.Context, _ jsontext.Value) tools.Result {
		return tools.Result{
			Output: "applied 1 edits",
			Mutation: &tools.MutationReport{
				Format: "literal", EditCount: 1,
				SourceBytes: 10, ReplBytes: 12,
				Success: true, CanonicalPath: "/tmp/f.go",
			},
		}
	})

	provider := &fakeProvider{responses: []*llm.Response{
		{
			ToolCalls: []llm.ToolCall{{
				ID:    "c1",
				Name:  tools.EditName,
				Input: jsontext.Value(`{}`),
			}},
			Message:    assistantMsg(""),
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{In: 10, Out: 5},
		},
		{
			Text:       "done",
			Message:    assistantMsg("done"),
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{In: 8, Out: 3},
		},
	}}

	a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{mt})
	defer shutdownTestAgent(t, a)
	if _, err := a.Chat(t.Context(), "edit"); err != nil {
		t.Fatalf("Chat: %v", err)
	}

	recs := readMutationLog(t)
	if got, want := len(recs), 1; got != want {
		t.Fatalf("got %d records, want %d", got, want)
	}
	r := recs[0]
	if got, want := r.Tool, tools.EditName; got != want {
		t.Errorf("tool = %q, want %q", got, want)
	}
	if got, want := r.Format, "literal"; got != want {
		t.Errorf("format = %q, want %q", got, want)
	}
	if got, want := r.EditCount, 1; got != want {
		t.Errorf("edit_count = %d, want %d", got, want)
	}
	if got, want := r.SourceBytes, 10; got != want {
		t.Errorf("source_bytes = %d, want %d", got, want)
	}
	if got, want := r.ReplBytes, 12; got != want {
		t.Errorf("repl_bytes = %d, want %d", got, want)
	}
	if got, want := r.Success, true; got != want {
		t.Errorf("success = %v, want %v", got, want)
	}
	if got, want := r.Time.IsZero(), false; got != want {
		t.Errorf("time.IsZero = %v, want %v", got, want)
	}
}

func TestMutationRecordFailedThenSuccess(t *testing.T) {
	testArtifactSession(t, "sess-mut-recover")

	callN := 0
	mt := mutationTool(tools.EditName, func(_ context.Context, _ jsontext.Value) tools.Result {
		callN++
		if callN == 1 {
			return tools.Result{
				Error: &tools.EditError{Code: tools.CodeNoMatch},
				Mutation: &tools.MutationReport{
					Format: "literal", EditCount: 1, Success: false,
					FailReason: "NO_MATCH", CanonicalPath: "/tmp/recover.go",
				},
			}
		}
		return tools.Result{
			Output: "ok",
			Mutation: &tools.MutationReport{
				Format: "literal", EditCount: 1, Success: true,
				CanonicalPath: "/tmp/recover.go",
			},
		}
	})

	provider := &fakeProvider{responses: []*llm.Response{
		{
			ToolCalls: []llm.ToolCall{{
				ID:    "c1",
				Name:  tools.EditName,
				Input: jsontext.Value(`{}`),
			}},
			Message:    assistantMsg(""),
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{In: 10, Out: 5},
		},
		{
			ToolCalls: []llm.ToolCall{{
				ID:    "c2",
				Name:  tools.EditName,
				Input: jsontext.Value(`{}`),
			}},
			Message:    assistantMsg(""),
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{In: 10, Out: 5},
		},
		{
			Text:       "done",
			Message:    assistantMsg("done"),
			StopReason: llm.StopEndTurn,
		},
	}}

	a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{mt})
	defer shutdownTestAgent(t, a)
	if _, err := a.Chat(t.Context(), "fix"); err != nil {
		t.Fatalf("Chat: %v", err)
	}

	recs := readMutationLog(t)
	if got, want := len(recs), 2; got != want {
		t.Fatalf("got %d records, want %d", got, want)
	}
	if got, want := recs[0].Success, false; got != want {
		t.Errorf("first record success = %v, want %v", got, want)
	}
	if got, want := recs[0].FirstAttempt, false; got != want {
		t.Errorf("first record first_attempt = %v, want %v", got, want)
	}
	ep := recs[0].EpisodeID
	if ep == "" {
		t.Fatalf("first record episode_id is empty")
	}
	if got, want := recs[1].EpisodeID, ep; got != want {
		t.Errorf("second record episode_id = %q, want %q", got, want)
	}
	if got, want := recs[1].Success, true; got != want {
		t.Errorf("second record success = %v, want %v", got, want)
	}
	if got, want := recs[1].FirstAttempt, false; got != want {
		t.Errorf("second record first_attempt = %v, want %v", got, want)
	}
}

func TestMutationRecordIndependentPaths(t *testing.T) {
	testArtifactSession(t, "sess-mut-indep")

	callN := 0
	mt := mutationTool(tools.EditName, func(_ context.Context, _ jsontext.Value) tools.Result {
		callN++
		paths := []string{"/tmp/a.go", "/tmp/b.go"}
		return tools.Result{
			Output: "ok",
			Mutation: &tools.MutationReport{
				Format: "literal", EditCount: 1, Success: true,
				CanonicalPath: paths[callN-1],
			},
		}
	})

	provider := &fakeProvider{responses: []*llm.Response{
		{
			ToolCalls: []llm.ToolCall{
				{
					ID:    "c1",
					Name:  tools.EditName,
					Input: jsontext.Value(`{}`),
				},
				{
					ID:    "c2",
					Name:  tools.EditName,
					Input: jsontext.Value(`{}`),
				},
			},
			Message:    assistantMsg(""),
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{In: 10, Out: 5},
		},
		{
			Text:       "done",
			Message:    assistantMsg("done"),
			StopReason: llm.StopEndTurn,
		},
	}}

	a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{mt})
	defer shutdownTestAgent(t, a)
	if _, err := a.Chat(t.Context(), "edit"); err != nil {
		t.Fatalf("Chat: %v", err)
	}

	recs := readMutationLog(t)
	if got, want := len(recs), 2; got != want {
		t.Fatalf("got %d records, want %d", got, want)
	}
	if recs[0].EpisodeID == recs[1].EpisodeID {
		t.Errorf("independent paths share episode ID %q", recs[0].EpisodeID)
	}
	if got, want := recs[0].FirstAttempt, true; got != want {
		t.Errorf("first path first_attempt = %v, want %v", got, want)
	}
	if got, want := recs[1].FirstAttempt, true; got != want {
		t.Errorf("second path first_attempt = %v, want %v", got, want)
	}
}
