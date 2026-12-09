package agent

import (
	"encoding/json/jsontext"
	"errors"
	"os"
	"testing"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func TestSealedJournalStopsChatBeforeInferenceOrTools(t *testing.T) {
	t.Parallel()
	journal, records := newFinalOrderingJournal(t)
	call := llm.ToolCall{
		ID:    "call",
		Name:  "probe",
		Input: jsontext.Value(`{}`),
	}
	provider := &fakeProvider{responses: []*llm.Response{{
		ToolCalls:  []llm.ToolCall{call},
		Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		StopReason: llm.StopToolUse,
	}}}
	probe := newRunProbeTool()
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
	params.Tools = []tools.Tool{probe}
	params.Persister = journal
	params.InitialRecords = records
	a := mustNew(t, &params)
	if err := os.WriteFile(journal.Path(), []byte("corrupt\n"), 0o600); err != nil {
		t.Fatalf("corrupt journal: %v", err)
	}
	message := store.MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"seal"}`)}
	if _, err := journal.CommitMessage(message); !errors.Is(err, store.ErrPoisoned) {
		t.Fatalf("CommitMessage error = %v, want ErrPoisoned", err)
	}
	if _, err := a.Chat(t.Context(), "do not run"); !errors.Is(err, store.ErrPoisoned) {
		t.Errorf("Chat error = %v, want ErrPoisoned", err)
	}
	if got := provider.calls; got != 0 {
		t.Errorf("provider calls = %d, want 0", got)
	}
	if got := probe.ran.Load(); got {
		t.Errorf("tool ran = %t, want false", got)
	}
}
