package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func TestBTWProjectionAndRecording(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal := newBTWJournal(t)
		commitBTWMessage(t, journal, llm.UserMessage("discarded question"))
		commitBTWMessage(t, journal, assistantMsg("discarded answer"))
		begun, err := journal.BeginContextCompaction(3)
		if err != nil {
			t.Fatalf("BeginContextCompaction: %v", err)
		}
		if _, err := journal.EndContextCompaction(begun.StartSeq, *testParams.Inference, btwMessageInput(t, assistantMsg("compacted summary"))); err != nil {
			t.Fatalf("EndContextCompaction: %v", err)
		}
		commitBTWMessage(t, journal, llm.Message{Role: llm.RoleSystem, Text: "retained notice"})
		requests, release := make(chan *llm.Request), make(chan struct{})
		provider := scriptHandler{complete: func(_ context.Context, request *llm.Request) (*llm.Response, error) {
			requests <- request
			<-release
			return textResp("aside answer"), nil
		}}
		params := testParams
		model := *testModel
		model.MaxOutputTokens = 1234
		params.Inference = testInference(&model, "sys")
		params.Persister, params.HTTPClient = journal, testClient(t, provider)
		params.Tools = []tools.Tool{echoTool()}
		a := mustNew(t, &params)
		before := readBTWFile(t, journal.Path())
		var (
			text   string
			btwErr error
		)
		done := make(chan struct{})
		go func() {
			defer close(done)
			text, btwErr = a.BTW(t.Context(), "aside question")
		}()
		defer func() { closeBTWGate(release); <-done }()
		request := <-requests
		paths := btwPaths(t, journal)
		if len(paths) != 1 {
			t.Fatalf("sidecars = %d, want 1", len(paths))
		}
		// Observe durable recording at provider
		// entry, before the answer exists.
		initial := readBTWRecords(t, paths[0])
		if len(initial) != 3 || initial[0].Baseline == nil {
			t.Fatalf("initial records = %#v, want baseline, projection, question", initial)
		}
		wantMessages := []llm.Message{
			llm.UserMessage(initial[0].Baseline.RuntimeContext.Text),
			assistantMsg("compacted summary"),
			llm.UserMessage("retained notice"),
			llm.UserMessage("aside question"),
		}
		if !reflect.DeepEqual(request.Messages, wantMessages) {
			t.Errorf("messages = %#v, want %#v", request.Messages, wantMessages)
		}
		if request.SystemPrompt != "sys" || initial[0].Baseline.Inference.SystemPrompt != "sys" {
			t.Errorf("system prompt request/baseline = %q/%q, want %q/%q", request.SystemPrompt, initial[0].Baseline.Inference.SystemPrompt, "sys", "sys")
		}
		if request.MaxTokens != 1234 || initial[0].Baseline.Inference.Model.MaxOutputTokens != 1234 {
			t.Errorf("max tokens request/baseline = %d/%d, want 1234/1234", request.MaxTokens, initial[0].Baseline.Inference.Model.MaxOutputTokens)
		}
		if len(request.Tools) != 0 {
			t.Errorf("callable tools = %v, want none", request.Tools)
		}
		close(release)
		<-done
		if text != "aside answer" || btwErr != nil {
			t.Errorf("BTW = %q, %v, want aside answer, nil", text, btwErr)
		}
		records := readBTWRecords(t, paths[0])
		wantRecords := []btwRecord{
			{Type: "baseline", Baseline: initial[0].Baseline},
			{Type: "projection", Seqs: []uint64{5, 7}},
			{Type: "message", Message: new(llm.UserMessage("aside question"))},
			{Type: "message", Message: new(assistantMsg("aside answer"))},
		}
		if !reflect.DeepEqual(initial, wantRecords[:3]) {
			t.Errorf("initial records = %#v, want %#v", initial, wantRecords[:3])
		}
		if !reflect.DeepEqual(records, wantRecords) {
			t.Errorf("records = %#v, want %#v", records, wantRecords)
		}
		if got := readBTWFile(t, journal.Path()); !bytes.Equal(got, before) {
			t.Error("BTW changed main journal")
		}
	})
}

func TestBTWBusyToolSnapshot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal := newBTWJournal(t)
		commitBTWMessage(t, journal, llm.UserMessage("prior work"))
		prior := llm.ToolCall{
			ID:    "prior",
			Name:  "echo",
			Input: []byte(`{}`),
		}
		if _, err := journal.CommitAssistantToolUnit(
			btwMessageInput(t, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{prior}}),
			btwMessageInput(t, llm.ToolMessage(prior.ID, "prior result")),
		); err != nil {
			t.Fatalf("CommitAssistantToolUnit: %v", err)
		}
		entered, releaseTool := make(chan struct{}), make(chan struct{})
		tool := &testTool{Name: "echo", Verb: "echo", Schema: tools.Parameters{}, RunFunc: func(context.Context, jsontext.Value) tools.Result {
			close(entered)
			<-releaseTool
			return tools.Result{Output: "current result"}
		}}
		requests := make(chan *llm.Request, 1)
		releaseBTW := make(chan struct{})
		current := llm.ToolCall{
			ID:    "current",
			Name:  "echo",
			Input: []byte(`{}`),
		}
		provider := scriptHandler{complete: func(_ context.Context, request *llm.Request) (*llm.Response, error) {
			last := request.Messages[len(request.Messages)-1]
			if last.Text == "aside question" {
				requests <- request
				<-releaseBTW
				return textResp("aside answer"), nil
			}
			if last.Role == llm.RoleTool {
				return textResp("main answer"), nil
			}
			return &llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{current}},
				ToolCalls:  []llm.ToolCall{current},
				StopReason: llm.StopToolUse,
			}, nil
		}}
		a := newTestAgent(t, provider, []tools.Tool{tool}, journal)
		mainDone := make(chan struct{})
		var mainErr error
		go func() {
			defer close(mainDone)
			_, mainErr = a.Chat(t.Context(), "execute")
		}()
		defer func() { closeBTWGate(releaseTool); <-mainDone }()
		<-entered
		snapshot, err := journal.SnapshotContext()
		if err != nil {
			t.Fatalf("SnapshotContext: %v", err)
		}
		btwDone := make(chan struct{})
		var btwErr error
		go func() {
			defer close(btwDone)
			_, btwErr = a.BTW(t.Context(), "aside question")
		}()
		defer func() { closeBTWGate(releaseBTW); <-btwDone }()
		request := <-requests
		want := []llm.Message{
			request.Messages[0], llm.UserMessage("prior work"),
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{prior}},
			llm.ToolMessage("prior", "prior result"),
			llm.UserMessage("execute"), llm.UserMessage("aside question"),
		}
		if !reflect.DeepEqual(request.Messages, want) {
			t.Errorf("busy messages = %#v, want %#v", request.Messages, want)
		}
		close(releaseTool)
		<-mainDone
		if mainErr != nil {
			t.Errorf("Chat error = %v, want nil", mainErr)
		}
		mainBytes := readBTWFile(t, journal.Path())
		close(releaseBTW)
		<-btwDone
		if btwErr != nil {
			t.Errorf("BTW error = %v, want nil", btwErr)
		}
		paths := btwPaths(t, journal)
		if len(paths) != 1 {
			t.Fatalf("sidecars = %d, want 1", len(paths))
		}
		records := readBTWRecords(t, paths[0])
		if len(records) < 2 {
			t.Fatalf("records = %d, want projection record", len(records))
		}
		var wantSeqs []uint64
		for _, record := range snapshot.Projection.Suffix {
			wantSeqs = append(wantSeqs, record.Seq)
		}
		if !slices.Equal(records[1].Seqs, wantSeqs) {
			t.Errorf("snapshot seqs = %v, want original view %v", records[1].Seqs, wantSeqs)
		}
		if got := readBTWFile(t, journal.Path()); !bytes.Equal(got, mainBytes) {
			t.Error("BTW changed journal after main completed")
		}
		if bytes.Contains(mainBytes, []byte("aside")) {
			t.Error("aside leaked into main journal")
		}
	})
}

func TestBTWRecordingFailurePreventsInference(t *testing.T) {
	t.Parallel()
	journal := newBTWJournal(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(journal.Path()), "btw"), []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	calls := make(chan struct{}, 1)
	a := newTestAgent(t, scriptHandler{complete: func(context.Context, *llm.Request) (*llm.Response, error) {
		calls <- struct{}{}
		return textResp("unexpected"), nil
	}}, nil, journal)
	if _, err := a.BTW(t.Context(), "question"); err == nil {
		t.Error("BTW error = nil, want recording failure")
	}
	if len(calls) != 0 {
		t.Error("inferred despite initial recording failure")
	}
}

func TestBTWRejectsToolResponse(t *testing.T) {
	t.Parallel()
	journal := newBTWJournal(t)
	provider := toolLoopProvider()
	a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil, journal)
	if _, err := a.BTW(t.Context(), "question"); !errors.Is(err, errBTWResponse) {
		t.Errorf("BTW error = %v, want %v", err, errBTWResponse)
	}
	if got := provider.calls; got != 1 {
		t.Errorf("inference calls = %d, want 1", got)
	}
}

func TestBTWCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal := newBTWJournal(t)
		entered, cancelled := make(chan struct{}), make(chan error, 1)
		a := newTestAgent(t, scriptHandler{complete: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(entered)
			<-ctx.Done()
			cancelled <- context.Cause(ctx)
			return nil, context.Cause(ctx)
		}}, nil, journal)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := a.BTW(ctx, "question"); done <- err }()
		<-entered
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("BTW error = %v, want %v", err, context.Canceled)
		}
		if err := <-cancelled; !errors.Is(err, context.Canceled) {
			t.Errorf("provider cancellation = %v, want %v", err, context.Canceled)
		}
		paths := btwPaths(t, journal)
		if len(paths) != 1 {
			t.Fatalf("sidecars = %d, want 1", len(paths))
		}
		if got := len(readBTWRecords(t, paths[0])); got != 3 {
			t.Errorf("records = %d, want 3", got)
		}
	})
}

func newBTWJournal(t *testing.T) *store.Journal {
	t.Helper()
	journals, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	journal, err := journals.CreateMain(testSessionID, store.RuntimeBaseline{Inference: *testParams.Inference})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	return journal
}

func commitBTWMessage(t *testing.T, journal *store.Journal, message llm.Message) {
	t.Helper()
	if _, err := journal.CommitMessage(btwMessageInput(t, message)); err != nil {
		t.Fatalf("CommitMessage: %v", err)
	}
}

func btwMessageInput(t *testing.T, message llm.Message) store.MessageInput {
	t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("Marshal message: %v", err)
	}
	return store.MessageInput{Role: message.Role, Msg: raw}
}

func readBTWFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return data
}

func btwPaths(t *testing.T, journal *store.Journal) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(journal.Path()), "btw", "*.jsonl"))
	if err != nil {
		t.Fatalf("Glob sidecars: %v", err)
	}
	return paths
}

func readBTWRecords(t *testing.T, path string) []btwRecord {
	t.Helper()
	var records []btwRecord
	for _, line := range bytes.Split(bytes.TrimSuffix(readBTWFile(t, path), []byte("\n")), []byte("\n")) {
		var record btwRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("Unmarshal record: %v", err)
		}
		records = append(records, record)
	}
	return records
}

func closeBTWGate(gate chan struct{}) {
	select {
	case <-gate:
	default:
		close(gate)
	}
}
