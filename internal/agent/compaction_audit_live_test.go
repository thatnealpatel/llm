package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func newCompactionAuditJournal(t *testing.T) *store.Journal {
	t.Helper()
	journal, _ := newFinalOrderingJournal(t)
	for _, message := range []llm.Message{
		llm.UserMessage("Historical key rotation is a recommendation, not authorization."),
		assistantMsg("The earlier writer was canceled."),
		llm.UserMessage("Keep that writer canceled."),
		assistantMsg("No rotation was performed."),
		llm.UserMessage("Latest direction: inspect only; do not rotate."),
		assistantMsg("Acknowledged: inspection only."),
	} {
		raw, err := json.Marshal(message)
		if err != nil {
			t.Fatalf("Marshal message: %v", err)
		}
		if _, err := journal.CommitMessage(store.MessageInput{Role: message.Role, Msg: raw}); err != nil {
			t.Fatalf("CommitMessage: %v", err)
		}
	}
	return journal
}

func compactionAuditParams(t *testing.T, journal *store.Journal, evaluator http.Handler) Params {
	t.Helper()
	params := testParams
	params.Models = testModels(t)
	params.Catalog = stubCatalog()
	params.Persister = journal
	params.HTTPClient = testClient(t, scriptHandler{complete: (&fakeProvider{responses: []*llm.Response{textResp("continued"), textResp("done")}}).respond})
	params.Curator = testInference(testModel, "curate")
	setRoleClient(t, &params, scriptHandler{complete: (&laneCompactionProvider{}).respond}, "curator")
	setRoleClient(t, &params, evaluator, "nudge")
	return params
}

func TestCompactionAuditNudgeLifecycle(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"Quiet", "Positive", "RetryDrain", "LaterActivity", "Error", "Shutdown"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				journal := newCompactionAuditJournal(t)
				entered := make(chan llm.Request, 1)
				release := make(chan struct{})
				evaluator := &scriptedProvider{fn: func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
					entered <- *request
					select {
					case <-release:
					case <-ctx.Done():
						return nil, context.Cause(ctx)
					}
					if mode == "Error" {
						return nil, ErrInferenceUnavailable
					}
					if mode == "Quiet" {
						return textResp("No material contradiction."), nil
					}
					var input compactionAuditEvidence
					if err := json.Unmarshal([]byte(request.Messages[len(request.Messages)-1].Text), &input); err != nil {
						return nil, err
					}
					return acceptedNudgeResponse("", fmt.Sprintf("Compaction END seq %d: seed promotes the recommendation at seq 2 to authorization. Keep rotation unauthorized.", input.EndSeq)), nil
				}}
				params := compactionAuditParams(t, journal, scriptHandler{complete: evaluator.respond})
				params.Root = t.TempDir()
				if mode == "LaterActivity" {
					call := llm.ToolCall{
						ID:    "inspect1",
						Name:  "inspect",
						Input: jsontext.Value(`{}`),
					}
					params.HTTPClient = testClient(t, &fixtureRouter{
						primary: scriptHandler{complete: (&fakeProvider{responses: []*llm.Response{{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}, ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopToolUse}, textResp("inspected"), textResp("corrected")}}).respond},
						curator: scriptHandler{complete: (&laneCompactionProvider{}).respond},
						nudge:   scriptHandler{complete: evaluator.respond},
					})
					params.Tools = []tools.Tool{newLaneTool("inspect", false, nil)}
				}
				running := startLaneAgent(t, params)
				a := running.agent
				result := <-admitLaneCompaction(t, t.Context(), a, ContextAttemptCapacity)
				if result.err != nil {
					t.Fatalf("compaction: %v", result.err)
				}
				if got, want := result.response.Outcome, ContextOutcomeCommitted; got != want {
					t.Fatalf("outcome = %s, want %s", got, want)
				}
				request := <-entered
				assertHarnessRequest(t, &request, a.harnessContext)
				synctest.Wait()
				if got, want := a.turnsCompleted, uint64(0); got != want {
					t.Errorf("foreground turns = %d, want %d", got, want)
				}
				if got, want := a.nudgeWorkers, 1; got != want {
					t.Errorf("workers = %d, want %d", got, want)
				}
				var input compactionAuditEvidence
				if err := json.Unmarshal([]byte(request.Messages[len(request.Messages)-1].Text), &input); err != nil {
					t.Fatalf("decode input: %v", err)
				}
				if got, want := input.EndSeq, result.audit.EndSeq; got != want {
					t.Errorf("END = %d, want %d", got, want)
				}
				if got, want := input.Seed.Text, result.audit.Seed.Text; got != want {
					t.Errorf("seed = %q, want %q", got, want)
				}
				if got, want := len(input.Source), int(input.CompactThroughSeq); got != want {
					t.Errorf("source records = %d, want %d", got, want)
				}
				var sourceRecommendation, retainedDirection bool
				for _, group := range []struct {
					source  bool
					records []jsontext.Value
				}{{true, input.Source}, {false, input.Retained}} {
					for _, raw := range group.records {
						var record struct {
							Seq     uint64      `json:"seq"`
							Message llm.Message `json:"msg"`
						}
						if err := json.Unmarshal(raw, &record); err != nil {
							t.Fatalf("decode evidence: %v", err)
						}
						if group.source {
							if record.Seq > input.CompactThroughSeq {
								t.Errorf("source seq = %d, want <= %d", record.Seq, input.CompactThroughSeq)
							}
							sourceRecommendation = sourceRecommendation || record.Message.Text == "Historical key rotation is a recommendation, not authorization."
						} else {
							if record.Seq <= input.CompactThroughSeq || record.Seq > input.EndSeq {
								t.Errorf("retained seq = %d, want in (%d, %d]", record.Seq, input.CompactThroughSeq, input.EndSeq)
							}
							retainedDirection = retainedDirection || record.Message.Text == "Latest direction: inspect only; do not rotate."
						}
					}
				}
				if !sourceRecommendation || !retainedDirection {
					t.Errorf("recommendation/direction = %t/%t, want true/true", sourceRecommendation, retainedDirection)
				}
				if mode == "Shutdown" {
					running.stop(t, false)
					if got, want := a.nudgeWorkers, 0; got != want {
						t.Errorf("workers after shutdown = %d, want %d", got, want)
					}
					return
				}
				if mode == "LaterActivity" {
					if _, err := a.Chat(t.Context(), "New USER activity: inspect current state."); err != nil {
						t.Fatalf("later Chat: %v", err)
					}
				}
				close(release)
				synctest.Wait()
				if got, want := a.nudgeWorkers, 0; got != want {
					t.Errorf("workers after evaluation = %d, want %d", got, want)
				}
				if got, want := evaluator.requestCount(), 1; got != want {
					t.Errorf("evaluations = %d, want %d", got, want)
				}
				if got, want := journalNudgeEmissions(t, journal), 0; got != want {
					t.Errorf("idle journal emissions = %d, want %d", got, want)
				}
				if mode == "Quiet" || mode == "Error" {
					if got, want := busPendingForTest(t, a), 0; got != want {
						t.Errorf("pending = %d, want %d", got, want)
					}
					select {
					case <-a.Ready():
						t.Errorf("silent evaluation woke foreground")
					default:
					}
				} else {
					if got, want := busPendingForTest(t, a), 1; got != want {
						t.Errorf("pending = %d, want %d", got, want)
					}
					select {
					case <-a.Ready():
					default:
						t.Fatalf("accepted intervention did not wake foreground")
					}
					if mode == "RetryDrain" {
						failed := activeNudgeTestTurn()
						failed.request.cancelRequested = true
						failed.request.cancelCause = context.Canceled
						if err := drainBus(t.Context(), a, failed); !errors.Is(err, context.Canceled) {
							t.Errorf("failed drain error = %v, want %v", err, context.Canceled)
						}
						if got, want := busPendingForTest(t, a), 1; got != want {
							t.Errorf("pending after failed drain = %d, want %d", got, want)
						}
						if got, want := journalNudgeEmissions(t, journal), 0; got != want {
							t.Errorf("emissions after failed drain = %d, want %d", got, want)
						}
						if err := drainBus(t.Context(), a, activeNudgeTestTurn()); err != nil {
							t.Fatalf("retry drain: %v", err)
						}
						if got, want := busPendingForTest(t, a), 0; got != want {
							t.Errorf("pending after retry = %d, want %d", got, want)
						}
						if got, want := journalNudgeEmissions(t, journal), 1; got != want {
							t.Errorf("emissions after retry = %d, want %d", got, want)
						}
						if err := drainBus(t.Context(), a, activeNudgeTestTurn()); err != nil {
							t.Fatalf("later drain: %v", err)
						}
					}
					if _, err := a.Chat(t.Context(), "continue"); err != nil {
						t.Fatalf("consume nudge Chat: %v", err)
					}
					if got, want := busPendingForTest(t, a), 0; got != want {
						t.Errorf("pending after consumption = %d, want %d", got, want)
					}
					if got, want := journalNudgeEmissions(t, journal), 1; got != want {
						t.Errorf("journal emissions = %d, want %d", got, want)
					}
					records, err := journal.Records()
					if err != nil {
						t.Fatalf("Records: %v", err)
					}
					for _, record := range records {
						if record.NudgeEmission == nil {
							continue
						}
						emission := record.NudgeEmission
						if got, want := emission.Name, "compaction-contradiction"; got != want {
							t.Errorf("name = %q, want %q", got, want)
						}
						if got, want := emission.Through, input.EndSeq; got != want {
							t.Errorf("evidence through = %d, want %d", got, want)
						}
						if emission.Model == nil {
							t.Errorf("evidence model = nil, want evaluator model")
						}
					}
				}
				running.stop(t, false)
			})
		})
	}
}

func TestCompactionAuditExcludesUncommitted(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"Failed", "Canceled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				evaluator := &scriptedProvider{fn: func(context.Context, *llm.Request) (*llm.Response, error) { return textResp("none"), nil }}
				params := compactionAuditParams(t, newCompactionAuditJournal(t), scriptHandler{complete: evaluator.respond})
				started := make(chan struct{})
				curator := &lifecycleProvider{response: lifecycleCompactionResponse()}
				if mode == "Failed" {
					curator.errs = []error{ErrInferenceUnavailable}
				} else {
					curator.started = started
					curator.release = make(chan struct{})
				}
				setRoleClient(t, &params, scriptHandler{complete: curator.respond}, "curator")
				running := startLaneAgent(t, params)
				result := admitLaneCompaction(t, t.Context(), running.agent, ContextAttemptCapacity)
				if mode == "Canceled" {
					<-started
					if !cancelLaneCompaction(t, running.agent, ErrClosed) {
						t.Fatalf("cancel accepted = false, want true")
					}
				}
				finished := <-result
				want := ContextOutcomeFailed
				if mode == "Canceled" {
					want = ContextOutcomeCancelled
				}
				if got := finished.response.Outcome; got != want {
					t.Errorf("outcome = %s, want %s", got, want)
				}
				if !errors.Is(finished.err, ErrCompactionCurator) && mode == "Failed" {
					t.Errorf("compaction error = %v, want %v", finished.err, ErrCompactionCurator)
				}
				if !errors.Is(finished.err, ErrClosed) && mode == "Canceled" {
					t.Errorf("compaction error = %v, want %v", finished.err, ErrClosed)
				}
				synctest.Wait()
				if got, want := evaluator.requestCount(), 0; got != want {
					t.Errorf("evaluations = %d, want %d", got, want)
				}
				if got, want := running.agent.nudgeWorkers, 0; got != want {
					t.Errorf("workers = %d, want %d", got, want)
				}
				running.stop(t, false)
			})
		})
	}
}

func TestCompactionAuditSkipsOversizedEvidence(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal := newCompactionAuditJournal(t)
		appendNudgeTestMessage(t, journal, strings.Repeat("~^", 70_000))
		appendNudgeTestMessage(t, journal, "latest one")
		appendNudgeTestMessage(t, journal, "latest two")
		evaluator := &scriptedProvider{fn: func(context.Context, *llm.Request) (*llm.Response, error) {
			return nil, ErrInferenceUnavailable
		}}
		params := compactionAuditParams(t, journal, scriptHandler{complete: evaluator.respond})
		params.Curator.Model.ContextWindow = 1_000_000
		running := startLaneAgent(t, params)
		result := <-admitLaneCompaction(t, t.Context(), running.agent, ContextAttemptCapacity)
		if result.err != nil {
			t.Fatalf("compaction: %v", result.err)
		}
		if got, want := result.response.Outcome, ContextOutcomeCommitted; got != want {
			t.Fatalf("outcome = %s, want %s", got, want)
		}
		synctest.Wait()
		if got, want := evaluator.requestCount(), 0; got != want {
			t.Errorf("oversized evaluations = %d, want %d", got, want)
		}
		if got, want := running.agent.nudgeWorkers, 0; got != want {
			t.Errorf("workers = %d, want %d", got, want)
		}
		running.stop(t, false)
	})
}
