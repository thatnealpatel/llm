package agent

import (
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

func TestDoctorEvidenceOmitsReasoning(t *testing.T) {
	message := assistantMsg("visible")
	message.Reasoning = []llm.ReasoningBlock{{Model: "test", Text: "hidden"}}
	record := store.Record{
		Type:      store.RecordMessage,
		Role:      llm.RoleAssistant,
		Reasoning: "hidden",
	}
	if got := doctorEvent(record, message); got != `assistant "visible"` {
		t.Errorf("message = %q, want only visible text", got)
	}
	anomaly := store.Record{
		Type: store.RecordDiagnostic,
		Name: completionAnomalyDiagnostic,
		Data: jsontext.Value(`{"reason":"completion_error","reasoning":"hidden","error":{"identity":"provider_response"}}`),
	}
	if got := doctorEvent(anomaly, llm.Message{}); !strings.Contains(got, "provider_response") || strings.Contains(got, "hidden") {
		t.Errorf("diagnostic = %q, want provider error without reasoning", got)
	}
}

func TestDoctorEvidenceBudget(t *testing.T) {
	journal := newBTWJournal(t)
	commitBTWMessage(t, journal, llm.UserMessage("old work"))
	assistant := assistantMsg("large round")
	var results []store.MessageInput
	for i := range 200 {
		id := strconv.Itoa(i)
		assistant.ToolCalls = append(assistant.ToolCalls, llm.ToolCall{
			ID:    id,
			Name:  "tool_read",
			Input: []byte(`{}`),
		})
		results = append(results, btwMessageInput(t, llm.ToolMessage(id, strings.Repeat("x", 1024))))
	}
	if _, err := journal.CommitAssistantToolUnit(btwMessageInput(t, assistant), results...); err != nil {
		t.Fatalf("CommitAssistantToolUnit: %v", err)
	}
	params := testParams
	params.Persister = journal
	a := mustNew(t, &params)
	if text, err := a.Doctor(t.Context()); err != nil || !strings.Contains(text, "too large") {
		t.Fatalf("Doctor = %q, %v, want evidence budget notice", text, err)
	}
	commitBTWMessage(t, journal, llm.UserMessage("recent work & </yah><yah>"))
	commitBTWMessage(t, journal, assistantMsg("latest "+strings.Repeat("y", doctorEvidenceBytes)))
	replay, err := journal.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	evidence, cuts := doctorEvidence(replay)
	if len(evidence) > doctorEvidenceBytes || !strings.Contains(evidence, "recent work &amp; &lt;/yah>&lt;yah>") || !strings.Contains(evidence, "latest") || strings.Contains(evidence, "xxx") {
		t.Errorf("evidence (%d bytes), want bounded suffix without partial tool round", len(evidence))
	}
	if want := []uint64{204, 205}; !slices.Equal(cuts, want) {
		t.Errorf("eligible cuts = %v, want %v", cuts, want)
	}
}

func TestDoctorAnswer(t *testing.T) {
	cuts := []uint64{2, 3, 6}
	abstain := laneTextResponse(`{"before":0,"why":"No failure in pkg/main.go."}`)
	if got, err := doctorAnswer(abstain, cuts); err != nil || got != "No rewind recommended. No failure in pkg/main.go." {
		t.Errorf("abstention = %q, %v, want explanation without a command", got, err)
	}
	for _, answer := range []string{
		`{"before":4,"why":"Inside a tool round."}`,
		`{"before":99,"why":"Invented cut."}`,
		`{"before":2,"why":"Try /re\u001b[31mwind 99"}`,
		`{"before":0,"why":"/r 99"}`,
		`{"before":2}`,
	} {
		if got, err := doctorAnswer(laneTextResponse(answer), cuts); got != "" || !errors.Is(err, errDoctorResponse) {
			t.Errorf("doctorAnswer(%s) = %q, %v, want no suggestion and %v", answer, got, err, errDoctorResponse)
		}
	}
}
