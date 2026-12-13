package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func TestEmitNudgeRecordsEnvelopeAndProvenance(t *testing.T) {
	t.Parallel()
	journal, _ := newFinalOrderingJournal(t)
	appendNudgeTestMessage(t, journal, "evidence")
	a := newNudgeTestAgent(t, journal)
	builtin, err := a.emitDeterministicNudge(t.Context(), activeNudgeTestTurn(), "loop", "Budget hint.", store.NudgeOriginLoop, 0.8, "test")
	if err != nil {
		t.Fatalf("emit built-in: %v", err)
	}
	model := *laneModel()
	provenance := &llm.Provenance{Provider: "openrouter", GenerationID: "generation-1"}
	evidence := &nudgeEvidence{
		from:       2,
		through:    2,
		model:      &model,
		provenance: provenance,
	}
	policy, err := a.emitNudge(t.Context(), activeNudgeTestTurn(), "review", "Review the evidence.", store.NudgeOriginModel, store.NudgeFacts{}, evidence)
	if err != nil {
		t.Fatalf("emit model: %v", err)
	}
	if got, want := []string{builtin.Text, policy.Text}, []string{llm.YahHarness("Budget hint."), llm.YahExternal("nudge:review", "Review the evidence.")}; !slices.Equal(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
	replay, err := journal.Replay()
	if err != nil {
		t.Fatalf("replay journal: %v", err)
	}
	messages := replay.Messages[len(replay.Messages)-2:]
	if got, want := []string{messages[0].Message.Text, messages[1].Message.Text}, []string{builtin.Text, policy.Text}; !slices.Equal(got, want) {
		t.Errorf("recorded messages = %q, want %q", got, want)
	}
	wantEmission := store.NudgeEmission{
		Name: "review", Origin: store.NudgeOriginModel, From: 2, Through: 2,
		Model: &model, Provenance: provenance,
	}
	if got := messages[1].NudgeEmission; got == nil || !reflect.DeepEqual(*got, wantEmission) {
		t.Errorf("recorded provenance = %+v, want %+v", got, wantEmission)
	}
}

func TestNudgeCommitRejectsCanceledTurn(t *testing.T) {
	t.Parallel()
	persisted := &recordingPersister{}
	a := newNudgeTestAgent(t, persisted)
	turn := activeNudgeTestTurn()
	turn.request.cancelRequested = true
	turn.request.cancelCause = context.Canceled
	model := *laneModel()
	_, err := a.emitNudge(t.Context(), turn, "review", "Review the evidence.", store.NudgeOriginModel, store.NudgeFacts{}, &nudgeEvidence{
		from:    1,
		through: 1,
		model:   &model,
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("emit error = %v, want context canceled", err)
	}
	if got := len(persisted.roles); got != 0 {
		t.Errorf("persisted messages = %d, want 0", got)
	}
}

func TestNudgeRejectsInvalidUTF8BeforeCommit(t *testing.T) {
	t.Parallel()
	persisted := &recordingPersister{}
	a := newNudgeTestAgent(t, persisted)
	_, err := a.emitDeterministicNudge(t.Context(), activeNudgeTestTurn(), "loop", string([]byte{0xff}), store.NudgeOriginLoop, 0, "test")
	if !errors.Is(err, errNudgeInput) {
		t.Errorf("emit error = %v, want errNudgeInput", err)
	}
	if got := len(persisted.roles); got != 0 {
		t.Errorf("persisted messages = %d, want 0", got)
	}
}

type nudgeProjectionPersister struct {
	*lifecycleContextPersister
}

func (p *nudgeProjectionPersister) CommitMessage(input store.MessageInput) (*store.ContextSnapshot, error) {
	if _, err := p.recordingPersister.CommitMessage(input); err != nil {
		return nil, err
	}
	var message llm.Message
	if err := json.Unmarshal(input.Msg, &message); err != nil {
		return nil, err
	}
	seq := p.nextSeq
	p.nextSeq++
	p.snapshot.Projection.EndSeq = seq
	p.snapshot.Projection.Suffix = append(p.snapshot.Projection.Suffix, store.MessageRecord{
		Seq:           seq,
		Role:          input.Role,
		Message:       message,
		NudgeEmission: input.NudgeEmission,
	})
	return cloneLifecycleSnapshot(p.snapshot), nil
}

func TestActiveProjectionIncludesCommittedNudgeInImmediateRetry(t *testing.T) {
	t.Parallel()
	calls := 0
	provider := &scriptedProvider{fn: func(context.Context, *llm.Request) (*llm.Response, error) {
		calls++
		if calls == 1 {
			return nil, llm.ErrGeneratedLoop
		}
		return textResp("done"), nil
	}}
	persisted := &nudgeProjectionPersister{lifecycleContextPersister: newLifecycleContextPersister()}
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
	params.Persister = persisted
	a := mustNew(t, &params)
	if _, err := streamChat(t, a, "continue"); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got, want := countMessageText(provider.requests[1].Messages, "degenerated into repetitive output"), 1; got != want {
		t.Errorf("retry nudge count = %d, want %d", got, want)
	}
}

func TestCommittedNudgeAppearsInEveryLaterRequest(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{responses: []*llm.Response{textResp("first"), textResp("second")}}
	a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil)
	if _, err := a.emitDeterministicNudge(t.Context(), activeNudgeTestTurn(), "reactive", "Inspect the boundary.", "future-origin", 0, "test"); err != nil {
		t.Fatalf("emitDeterministicNudge: %v", err)
	}
	if _, err := a.Chat(t.Context(), "one"); err != nil {
		t.Fatalf("first Chat: %v", err)
	}
	if _, err := a.Chat(t.Context(), "two"); err != nil {
		t.Fatalf("second Chat: %v", err)
	}
	for i, request := range provider.requests {
		if got, want := countMessageText(request.Messages, "Inspect the boundary."), 1; got != want {
			t.Errorf("request %d nudge count = %d, want %d", i, got, want)
		}
	}
}

func activeNudgeTestTurn() *turn {
	return &turn{request: &chatRequest{state: turnRunning}}
}

func appendNudgeTestMessage(t *testing.T, journal *store.Journal, text string) {
	t.Helper()
	raw, err := json.Marshal(llm.UserMessage(text))
	if err != nil {
		t.Fatalf("Marshal message: %v", err)
	}
	if _, err := journal.CommitMessage(store.MessageInput{Role: llm.RoleUser, Msg: raw}); err != nil {
		t.Fatalf("CommitMessage: %v", err)
	}
}

func acceptedNudgeResponse(_ string, text string) *llm.Response {
	raw, err := json.Marshal(nudgeToolInput{Text: text})
	if err != nil {
		panic(err)
	}
	return nudgeResponseWithRaw(raw)
}

func nudgeResponseWithRaw(raw jsontext.Value) *llm.Response {
	call := llm.ToolCall{
		ID:     "call-1",
		ItemID: "item-1",
		Name:   tools.NudgeName,
		Input:  raw,
	}
	return &llm.Response{
		ToolCalls:  []llm.ToolCall{call},
		Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		StopReason: llm.StopToolUse,
	}
}

func nudgeCompactionRecords(t *testing.T) []store.Record {
	t.Helper()
	journal, _ := newFinalOrderingJournal(t)
	if _, err := journal.CommitMessage(store.MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"After compaction, remind me to review."}`)}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	started, err := journal.BeginContextCompaction(2)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	seed := store.MessageInput{
		Role: llm.RoleAssistant,
		Msg:  jsontext.Value(`{"role":"assistant","text":"summary"}`),
	}
	if _, err := journal.EndContextCompaction(started.StartSeq, *testInference(testModel, "curator"), seed); err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	records, err := journal.Records()
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	return records
}

func countMessageText(messages []llm.Message, text string) int {
	count := 0
	for _, message := range messages {
		if strings.Contains(message.Text, text) {
			count++
		}
	}
	return count
}

type scriptedProvider struct {
	mu       sync.Mutex
	fn       func(context.Context, *llm.Request) (*llm.Response, error)
	requests []*llm.Request
}

func (s *scriptedProvider) respond(ctx context.Context, request *llm.Request) (*llm.Response, error) {
	s.mu.Lock()
	s.requests = append(s.requests, request)
	s.mu.Unlock()
	return s.fn(ctx, request)
}

func (s *scriptedProvider) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func TestNudgeToolAcceptsExactlyOneTextOnlyCall(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response *llm.Response
		want     bool
	}{
		{
			name:     "Valid",
			response: acceptedNudgeResponse("", "review"),
			want:     true,
		},
		{name: "None", response: textResp("no")},
		{name: "ExtraField", response: nudgeResponseWithRaw(jsontext.Value(`{"text":"review","name":"other"}`))},
		{name: "MissingText", response: nudgeResponseWithRaw(jsontext.Value(`{}`))},
		{name: "Multiple", response: func() *llm.Response {
			r := acceptedNudgeResponse("", "review")
			r.ToolCalls = append(r.ToolCalls, r.ToolCalls[0])
			return r
		}()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, got := acceptedNudgeCall(test.response)
			if got != test.want {
				t.Errorf("accepted = %t, want %t", got, test.want)
			}
		})
	}
}

func newNudgeTestAgent(t *testing.T, persisted store.Persister) *Agent {
	t.Helper()
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: (&fakeProvider{}).respond})
	params.Models = testModels(t)
	params.Catalog = stubCatalog()
	params.Persister = persisted
	if reader, ok := persisted.(nudgeRecordReader); ok {
		var err error
		params.InitialRecords, err = reader.Records()
		if err != nil {
			t.Fatalf("Records: %v", err)
		}
	}
	return mustNew(t, &params)
}

func TestNudgeWindowIncludesEveryJournalRecord(t *testing.T) {
	t.Parallel()
	records := nudgeCompactionRecords(t)
	encoded, err := json.Marshal(nudgeWindow(records[1:]))
	if err != nil {
		t.Fatalf("Marshal window: %v", err)
	}
	var got []struct {
		Type store.RecordType `json:"type"`
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatalf("Unmarshal window: %v", err)
	}
	var gotTypes []store.RecordType
	for _, record := range got {
		gotTypes = append(gotTypes, record.Type)
	}
	if !slices.Equal(gotTypes, []store.RecordType{store.RecordMessage, store.RecordCompactionStart, store.RecordMessage, store.RecordCompactionEnd}) {
		t.Errorf("window types = %v, want all interval records", gotTypes)
	}
}
