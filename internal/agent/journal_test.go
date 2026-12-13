package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

func interruptedEvidence(t *testing.T, journal *store.Journal, history, wantHistory []llm.Message) completionAnomaly {
	t.Helper()
	replay, err := journal.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var evidence []completionAnomaly
	for _, rec := range replay.Records {
		if rec.Type != store.RecordDiagnostic || rec.Name != "completion_anomaly" {
			continue
		}
		var anomaly completionAnomaly
		if err := json.Unmarshal(rec.Data, &anomaly); err != nil {
			t.Fatal(err)
		}
		evidence = append(evidence, anomaly)
	}
	if len(evidence) != 1 {
		t.Fatalf("completion diagnostics = %+v, want one cancellation record", evidence)
	}
	if got := evidence[0]; !got.Partial || !got.ExcludedFromHistory {
		t.Errorf("diagnostic = %+v, want partial evidence excluded from history", got)
	}
	wantHistory = append(wantHistory, llm.Message{Role: llm.RoleSystem, Text: llm.YahHarness("The previous turn was interrupted. Available partial response/tool evidence is recorded in this agent's harness transcript as completion_anomaly diagnostics. Inspect the latest such record under the supplied runtime directory if needed.")})
	if !reflect.DeepEqual(history, wantHistory) {
		t.Errorf("model history = %+v, want %+v", history, wantHistory)
	}
	snapshot, err := journal.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	var projected []llm.Message
	for _, message := range snapshot.Projection.Suffix {
		projected = append(projected, message.Message)
	}
	if !reflect.DeepEqual(projected, wantHistory) {
		t.Errorf("resume projection = %+v, want %+v", projected, wantHistory)
	}
	return evidence[0]
}

type interruptedProvider struct {
	llm.Provider
	started  chan struct{}
	stream   string
	response *llm.Response
	requests []*llm.Request
}

func (p *interruptedProvider) Complete(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	return p.StreamComplete(ctx, req, nil)
}

func (p *interruptedProvider) StreamComplete(ctx context.Context, req *llm.Request, cb llm.StreamCallback) (*llm.Response, error) {
	p.requests = append(p.requests, req)
	if len(p.requests) > 1 {
		return textResp("finished"), nil
	}
	if cb != nil {
		cb(p.stream)
	}
	close(p.started)
	<-ctx.Done()
	return p.response, context.Cause(ctx)
}

func TestCancellationPersistsEvidence(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		stream    string
		response  *llm.Response
		timeout   time.Duration
		failure   string
		noJournal bool
	}{
		{name: "NoEvidence"},
		{name: "Stream", stream: "interrupted text"},
		{name: "PartialResponse", response: &llm.Response{Text: "partial response", Message: assistantMsg("partial response")}},
		{name: "TurnDeadline", timeout: time.Minute},
		{name: "DiagnosticFailure", failure: "diagnostic"},
		{name: "NoticeFailure", failure: "notice"},
		{name: "NoJournal", noJournal: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				journal, _ := newFinalOrderingJournal(t)
				started := make(chan struct{})
				params := testParams
				params.Persister = journal
				params.TurnTimeout = tt.timeout
				if tt.failure != "" {
					params.Persister = &failedInterruptionPersister{Journal: journal, notice: tt.failure == "notice"}
				}
				if tt.noJournal {
					params.Persister = nil
				}
				var (
					finishedErr      error
					recordedAtFinish bool
					noticeAtFinish   bool
				)
				params.Sink = func(ev Event) {
					if ev.Kind == EventTurn && ev.Turn.Phase == TurnFinished {
						replay, err := journal.Replay()
						if err == nil {
							recordedAtFinish = slices.ContainsFunc(replay.Records, func(record store.Record) bool {
								return record.Type == store.RecordDiagnostic && record.Name == completionAnomalyDiagnostic
							})
							noticeAtFinish = len(replay.Messages) == 2 && replay.Messages[1].Role == llm.RoleSystem
						}
						finishedErr = ev.Turn.Err
					}
				}
				provider := &interruptedProvider{
					started:  started,
					stream:   tt.stream,
					response: tt.response,
				}
				a := mustNewConfigured(t, &params, nil, func(a *Agent) {
					provider.Provider = a.provider
					a.provider = provider
				})
				done := make(chan TurnCompletion, 1)
				submitTurnForTest(t, a, t.Context(), done)
				<-started
				if tt.timeout == 0 && !cancelTurnForTest(t, a) {
					t.Error("CancelTurn response = false, want true")
				}
				wantErr := context.Canceled
				if tt.timeout != 0 {
					wantErr = context.DeadlineExceeded
				}
				completion := <-done
				synctest.Wait()
				for _, got := range []error{completion.Err, finishedErr} {
					if !errors.Is(got, wantErr) {
						t.Errorf("terminal error = %v, want %v", got, wantErr)
					}
					if tt.failure != "" && !errors.Is(got, errTestDiskFull) {
						t.Errorf("terminal error = %v, want %v", got, errTestDiskFull)
					}
				}
				if got, want := recordedAtFinish, tt.failure != "diagnostic" && !tt.noJournal; got != want {
					t.Errorf("diagnostic persisted at TurnFinished = %t, want %t", got, want)
				}
				if got, want := noticeAtFinish, tt.failure == "" && !tt.noJournal; got != want {
					t.Errorf("notice persisted at TurnFinished = %t, want %t", got, want)
				}
				if tt.failure != "" || tt.noJournal {
					if got, want := a.history, []llm.Message{llm.UserMessage("input")}; !reflect.DeepEqual(got, want) {
						t.Errorf("history without persisted notice = %+v, want %+v", got, want)
					}
					return
				}
				evidence := interruptedEvidence(t, journal, a.history, []llm.Message{llm.UserMessage("input")})
				wantReason := completionCancelled
				if errors.Is(wantErr, context.DeadlineExceeded) {
					wantReason = completionDeadline
				}
				if evidence.Reason != wantReason {
					t.Errorf("reason = %q, want %q", evidence.Reason, wantReason)
				}
				if evidence.StreamText != tt.stream {
					t.Errorf("stream evidence = %q, want %q", evidence.StreamText, tt.stream)
				}
				if tt.response != nil && evidence.Text != tt.response.Text {
					t.Errorf("response evidence = %q, want %q", evidence.Text, tt.response.Text)
				}
				if tt.name == "Stream" {
					before := slices.Clone(a.history)
					if len(before) != 2 {
						t.Fatalf("history after interruption = %#v, want input and interruption notice", before)
					}
					want := []llm.Message{
						llm.UserMessage(a.harnessContext),
						llm.UserMessage("input"),
						llm.UserMessage(before[1].Text),
						llm.UserMessage("continue"),
					}
					if _, err := a.Chat(t.Context(), "continue"); err != nil {
						t.Fatalf("next Chat: %v", err)
					}
					synctest.Wait()
					if got, want := len(provider.requests), 2; got != want {
						t.Fatalf("provider requests = %d, want %d", got, want)
					}
					if got := provider.requests[1].Messages; !reflect.DeepEqual(got, want) {
						t.Errorf("next inference messages = %+v, want %+v", got, want)
					}
					want = append(before, llm.UserMessage("continue"), assistantMsg("finished"))
					if got := a.history; !reflect.DeepEqual(got, want) {
						t.Errorf("history after successful turn = %+v, want %+v", got, want)
					}
				}
			})
		})
	}
}

func TestQueuedCancellationDoesNotPersistEvidence(t *testing.T) {
	t.Parallel()
	journal, initial := newFinalOrderingJournal(t)
	a := &Agent{persister: journal}
	request := &chatRequest{initial: []BusMessage{{Content: "never started"}}}
	a.admitTurn(request)
	if got := a.cancelTurn(request.id, errTurnCancelled); !got {
		t.Fatalf("queued cancellation = %t, want true", got)
	}
	records, err := journal.Records()
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	if got, want := len(records), len(initial); got != want {
		t.Errorf("journal records = %d, want %d without unstarted turn evidence", got, want)
	}
}

type failedInterruptionPersister struct {
	*store.Journal
	notice bool
}

func (p *failedInterruptionPersister) CommitMessage(message store.MessageInput) (*store.ContextSnapshot, error) {
	if p.notice && message.Role == llm.RoleSystem {
		return nil, errTestDiskFull
	}
	return p.Journal.CommitMessage(message)
}

func (p *failedInterruptionPersister) AppendDiagnostic(name string, data jsontext.Value) error {
	if !p.notice && name == completionAnomalyDiagnostic {
		return errTestDiskFull
	}
	return p.Journal.AppendDiagnostic(name, data)
}

func TestJournalPreservesProviderJSONStrings(t *testing.T) {
	t.Parallel()
	message := llm.Message{
		Role: llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{{
			ID:    "call",
			Name:  "tool",
			Input: jsontext.Value(`{"text":"\u0061","number":9007199254740993}`),
		}},
		Reasoning:   []llm.ReasoningBlock{{Model: "openrouter", Detail: jsontext.Value(`{"type":"reasoning.encrypted","data":"\u0061"}`)}},
		CodexOutput: &llm.CodexOutput{Model: "codex", Items: []jsontext.Value{jsontext.Value(`{"type":"reasoning","encrypted_content":"\u0061"}`)}},
		AntOutput: &llm.AntOutput{
			Model:  "ant",
			Digest: "digest-bound-to-tool-input",
			Blocks: []llm.AntBlock{{Type: "tool_use"}},
		},
	}
	for _, test := range []struct {
		name     string
		toolUnit bool
	}{{name: "Assistant"}, {name: "AssistantToolUnit", toolUnit: true}} {
		t.Run(test.name, func(t *testing.T) {
			persisted := &recordingPersister{}
			a := startLaneAgent(t, Params{Persister: persisted}).agent
			before := len(persisted.msgs)
			turn := activeNudgeTestTurn()
			var err error
			if test.toolUnit {
				err = appendAssistantToolUnit(t.Context(), a, turn, message, "", nil, []llm.ToolResult{{ID: "call", Output: "done"}})
			} else {
				err = appendTurnAssistant(t.Context(), a, turn, message, "", nil, true)
			}
			if err != nil {
				t.Fatalf("append assistant: %v", err)
			}
			if len(persisted.msgs) <= before {
				t.Fatal("no assistant persisted")
			}
			var got llm.Message
			if err := json.Unmarshal(persisted.msgs[before], &got); err != nil {
				t.Fatalf("decode persisted assistant: %v", err)
			}
			// Byte identity matters for opaque
			// provider data and Anthropic's input
			// digest.
			if !reflect.DeepEqual(got, message) {
				t.Errorf("got persisted message %+v, want %+v", got, message)
			}
		})
	}
}
