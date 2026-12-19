package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

const (
	testModelURI  = "http://example.com"
	testSessionID = "019fb95b-42d8-72ed-8c66-5001b15ee884"
)

var (
	testModel = &llm.Model{
		ModelID:         llm.DefaultModelID,
		Backend:         llm.OpenRouter,
		URI:             testModelURI,
		MaxOutputTokens: 4096,
		ContextWindow:   128000,
		Compaction:      32_000,
		Temperature:     0.5,
		ChatTimeout:     llm.Duration(5 * time.Minute),
	}

	testParams = Params{SessionID: testSessionID, Settings: &store.Runtime{Inference: *testInference(testModel, "sys")}}
)

func stubCatalog() *llm.Catalog {
	caps := map[string]llm.Caps{
		testModel.ModelID: {},
		"lane-model":      {},
		"unregistered":    {},
		"initial-model":   {},
		"swapped-model":   {},
		"ordinary":        {},
		"curator":         {},
		"curator-model":   {},
	}
	for _, model := range llm.Models {
		caps[model.ModelID] = llm.Caps{}
	}
	return llm.NewFrozenCatalog(caps)
}

func testModels(t *testing.T) *llm.Registry {
	t.Helper()
	registry, err := llm.NewRegistry(testModelURI)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return registry
}

func testInference(model *llm.Model, prompt string) *store.InferenceSettings {
	if prompt == "" {
		prompt = "sys"
	}
	return &store.InferenceSettings{Model: *model, SystemPrompt: prompt}
}

func testArtifactSession(t *testing.T, session string) string {
	t.Helper()
	previous := security.SessionID
	security.SetSession(session)
	t.Cleanup(func() { security.SetSession(previous) })
	sessionDir := filepath.Join(security.SessionsDir, session)
	spillDir := filepath.Join(security.SpillRoot, session)
	t.Cleanup(func() {
		if err := os.RemoveAll(sessionDir); err != nil {
			t.Errorf("remove session directory: %v", err)
		}
		if err := os.RemoveAll(spillDir); err != nil {
			t.Errorf("remove spill directory: %v", err)
		}
	})
	return session
}

type testTool struct {
	Name           string
	Description    string
	Schema         tools.Parameters
	Verb           string
	Terminal       bool
	Formatter      tools.Formatter
	SpillThreshold float64
	RunFunc        func(context.Context, jsontext.Value) tools.Result
}

func (t *testTool) Definition() *tools.Definition {
	return &tools.Definition{
		Name:           t.Name,
		Description:    t.Description,
		Schema:         t.Schema,
		Verb:           t.Verb,
		Terminal:       t.Terminal,
		Formatter:      t.Formatter,
		SpillThreshold: t.SpillThreshold,
	}
}

func (t *testTool) Run(ctx context.Context, input jsontext.Value) tools.Result {
	if t.RunFunc == nil {
		return tools.Result{}
	}
	return t.RunFunc(ctx, input)
}

type runProbeTool struct {
	testTool
	ran atomic.Bool
}

func newRunProbeTool() *runProbeTool {
	return &runProbeTool{testTool: testTool{
		Name:   "probe",
		Verb:   "probe",
		Schema: tools.Parameters{},
	}}
}

func (p *runProbeTool) Run(context.Context, jsontext.Value) tools.Result {
	p.ran.Store(true)
	return tools.Result{Output: "ran"}
}

func mustNew(t testing.TB, p *Params) *Agent {
	t.Helper()
	return mustNewRunError(t, p, nil)
}

func mustNewRunError(t testing.TB, p *Params, want error) *Agent {
	t.Helper()
	return mustNewConfigured(t, p, want, nil)
}

func mustNewConfigured(t testing.TB, p *Params, want error, configure func(*Agent)) *Agent {
	t.Helper()
	if p.Catalog == nil {
		p.Catalog = stubCatalog()
	}
	a, err := New(t.Context(), p)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if configure != nil {
		configure(a)
	}
	runDone := make(chan error, 1)
	go func(parent context.Context) {
		runCtx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
		defer cancel(nil)
		runDone <- a.Run(runCtx)
	}(t.Context())
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		requestCanceling(shutdownCtx, a, ErrClosed)
		err := a.drain(shutdownCtx)
		if want == nil {
			if err != nil {
				t.Errorf("drain error = %v, want nil", err)
			}
		} else if !errors.Is(err, want) {
			t.Errorf("drain error = %v, want %v", err, want)
		}
		if err := <-runDone; !errors.Is(err, want) || want == nil && err != nil {
			t.Errorf("Run error = %v, want %v", err, want)
		}
	})
	return a
}

func shutdownTestAgent(t testing.TB, a *Agent) {
	t.Helper()
	requestCanceling(t.Context(), a, ErrClosed)
	if err := a.drain(t.Context()); err != nil {
		t.Fatalf("drain: %v", err)
	}
}

func newTestAgent(t testing.TB, provider http.Handler, availableTools []tools.Tool, persisters ...store.Persister) *Agent {
	t.Helper()
	params := testParams
	params.HTTPClient = testClient(t, provider)
	params.Tools = availableTools
	if len(persisters) > 0 {
		params.Persister = persisters[0]
	}
	return mustNew(t, &params)
}

type fakeProvider struct {
	responses []*llm.Response
	requests  []*llm.Request
	calls     int
}

func (f *fakeProvider) respond(_ context.Context, req *llm.Request) (*llm.Response, error) {
	f.requests = append(f.requests, req)
	response := f.responses[f.calls]
	f.calls++
	return response, nil
}

func assistantMsg(text string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Text: text}
}

func textResp(text string) *llm.Response {
	return &llm.Response{Text: text, Message: assistantMsg(text)}
}

func runtimeStatusForTest(t testing.TB, a *Agent) RuntimeStatus {
	t.Helper()
	request := &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("RuntimeStatusRequest: %v", err)
	}
	return <-request.Response
}

func lifecycleForTest(t testing.TB, a *Agent) LifecycleSnapshot {
	t.Helper()
	snapshot, err := a.Lifecycle(t.Context())
	if err != nil {
		t.Fatalf("Lifecycle: %v", err)
	}
	return snapshot
}

func cancelTurnForTest(t testing.TB, a *Agent) bool {
	t.Helper()
	request := &CancelTurnRequest{Response: make(chan bool, 1)}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("CancelTurnRequest: %v", err)
	}
	return <-request.Response
}

func depositTestMessage(t testing.TB, a *Agent, message BusMessage) {
	t.Helper()
	request := &depositRequest{message: message, response: make(chan error, 1)}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("deposit request: %v", err)
	}
	if err := <-request.response; err != nil {
		t.Fatalf("deposit response: %v", err)
	}
}

func TestLifecycleLatestOutcomeClearedByErroredCompletion(t *testing.T) {
	t.Parallel()
	a := new(Agent)
	first := new(chatRequest)
	second := new(chatRequest)
	a.admitTurn(first)
	a.admitTurn(second)

	a.current = a.pending[0]
	a.pending = a.pending[1:]
	a.finishTurn(first, foregroundResult{turn: &TurnResult{Outcome: TurnFinal}})
	a.current = nil
	if got, want := a.snapshotLifecycle(), (LifecycleSnapshot{
		Working:        true,
		LatestFinal:    true,
		TurnsCompleted: 1,
	}); got != want {
		t.Errorf("first lifecycle = %+v, want %+v", got, want)
	}

	a.current = a.pending[0]
	a.pending = a.pending[1:]
	a.finishTurn(second, foregroundResult{err: errTurnCancelled})
	a.current = nil
	if got, want := a.snapshotLifecycle(), (LifecycleSnapshot{TurnsCompleted: 2}); got != want {
		t.Errorf("second lifecycle = %+v, want %+v", got, want)
	}
}

func TestChatReturnsYieldOutcome(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		call := llm.ToolCall{
			ID:    "yield",
			Name:  yieldName,
			Input: jsontext.Value(`{}`),
		}
		provider := &fakeProvider{responses: []*llm.Response{{
			ToolCalls: []llm.ToolCall{call},
			Message:   llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		}}}
		probe := newRunProbeTool()
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{probe, namedYieldTestTool(tools.TaskName)})

		result, err := a.Chat(t.Context(), "wait")
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if got, want := result.Outcome, TurnYielded; got != want {
			t.Errorf("outcome = %v, want %v", got, want)
		}
		if got, want := probe.ran.Load(), false; got != want {
			t.Errorf("probe ran = %t, want %t", got, want)
		}
		if got, want := provider.calls, 1; got != want {
			t.Errorf("provider calls = %d, want %d", got, want)
		}
		synctest.Wait()
		if got, want := lifecycleForTest(t, a), (LifecycleSnapshot{
			PendingWork:        true,
			YieldedWithoutWork: true,
			TurnsCompleted:     1,
		}); got != want {
			t.Errorf("lifecycle = %+v, want %+v", got, want)
		}
		depositTestMessage(t, a, BusMessage{Role: llm.RoleUser, Content: "continue"})
		if got, want := lifecycleForTest(t, a), (LifecycleSnapshot{PendingWork: true, TurnsCompleted: 1}); got != want {
			t.Errorf("queued input lifecycle = %+v, want %+v", got, want)
		}
	})
}

func TestYieldRejectsMixedToolCalls(t *testing.T) {
	t.Parallel()
	probe := newRunProbeTool()
	calls := []llm.ToolCall{
		{
			ID:    "yield",
			Name:  yieldName,
			Input: jsontext.Value(`{}`),
		},
		{
			ID:    "probe",
			Name:  "probe",
			Input: jsontext.Value(`{}`),
		},
	}
	provider := &fakeProvider{responses: []*llm.Response{
		{ToolCalls: calls, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}},
		textResp("recovered"),
	}}
	a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{probe, namedYieldTestTool(tools.TaskName)})

	result, err := a.Chat(t.Context(), "wait")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got, want := result.Text, "recovered"; got != want {
		t.Errorf("reply = %q, want %q", got, want)
	}
	if got, want := probe.ran.Load(), false; got != want {
		t.Errorf("probe ran = %t, want %t", got, want)
	}
}

func TestChatCanceledBeforeAdmission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		params := testParams
		params.HTTPClient = testClient(t, scriptHandler{complete: (&fakeProvider{}).respond})
		params.Catalog = stubCatalog()
		a, err := New(t.Context(), &params)
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := a.Chat(ctx, "never admitted"); !errors.Is(err, context.Canceled) {
			t.Errorf("Chat error = %v, want %v", err, context.Canceled)
		}
		if _, err := a.Lifecycle(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("Lifecycle error = %v, want %v", err, context.Canceled)
		}

		runCtx, cancelRun := context.WithCancel(t.Context())
		runDone := make(chan error, 1)
		go func() { runDone <- a.Run(runCtx) }()
		defer func() {
			cancelRun()
			if err := <-runDone; err != nil {
				t.Errorf("Run error = %v, want nil", err)
			}
		}()
		synctest.Wait()
		if got := a.history; len(got) != 0 {
			t.Errorf("history length = %d, want 0", len(got))
		}
	})
}

func TestAdmittedChatSurvivesCallerCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &drainGateProvider{started: make(chan struct{}), release: make(chan struct{})}
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil, nil)
		ctx, cancel := context.WithCancel(t.Context())
		type outcome struct {
			result *TurnResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := a.Chat(ctx, "admitted")
			done <- outcome{result: result, err: err}
		}()
		<-provider.started
		if got, want := lifecycleForTest(t, a), (LifecycleSnapshot{Working: true}); got != want {
			t.Errorf("running lifecycle = %+v, want %+v", got, want)
		}
		cancel()
		close(provider.release)
		run := <-done
		synctest.Wait()
		if run.err != nil {
			t.Errorf("Chat error = %v, want nil", run.err)
		}
		if run.result == nil {
			t.Fatalf("result = nil, want final result")
		}
		if got, want := lifecycleForTest(t, a), (LifecycleSnapshot{LatestFinal: true, TurnsCompleted: 1}); got != want {
			t.Errorf("finished lifecycle = %+v, want %+v", got, want)
		}
		depositTestMessage(t, a, BusMessage{Role: llm.RoleSystem, Content: "wake"})
		if got, want := lifecycleForTest(t, a), (LifecycleSnapshot{
			PendingWork:    true,
			LatestFinal:    true,
			TurnsCompleted: 1,
		}); got != want {
			t.Errorf("bus lifecycle = %+v, want %+v", got, want)
		}
		if got, want := run.result.Text, "joined"; got != want {
			t.Errorf("result text = %q, want %q", got, want)
		}
	})
}

type cancelThenReplyProvider struct {
	started  chan struct{}
	captured chan []llm.Message
	calls    int
}

func (p *cancelThenReplyProvider) respond(ctx context.Context, request *llm.Request) (*llm.Response, error) {
	p.calls++
	if p.calls == 1 {
		close(p.started)
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	p.captured <- slices.Clone(request.Messages)
	return textResp("continued"), nil
}

func TestCanceledTurnLeavesQueuedBusForNextTurn(t *testing.T) {
	t.Parallel()
	provider := &cancelThenReplyProvider{started: make(chan struct{}), captured: make(chan []llm.Message, 1)}
	a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil, nil)
	done := make(chan error, 1)
	go func() {
		_, err := a.Chat(t.Context(), "first")
		done <- err
	}()
	<-provider.started
	if !cancelTurnForTest(t, a) {
		t.Errorf("CancelTurn response = false, want true")
	}
	depositTestMessage(t, a, BusMessage{Role: llm.RoleUser, Content: "queued"})
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("first Chat error = %v, want %v", err, context.Canceled)
	}
	result, err := a.submitAndWait(t.Context(), nil)
	if err != nil {
		t.Fatalf("submitAndWait: %v", err)
	}
	if got, want := result.Text, "continued"; got != want {
		t.Errorf("result text = %q, want %q", got, want)
	}
	messages := <-provider.captured
	if !slices.ContainsFunc(messages, func(message llm.Message) bool {
		return message.Role == llm.RoleUser && message.Text == "queued"
	}) {
		t.Errorf("provider messages = %#v, want queued user input", messages)
	}
}

type concurrentInputProvider struct {
	started chan struct{}
	release chan struct{}
	calls   int
}

func (p *concurrentInputProvider) respond(_ context.Context, request *llm.Request) (*llm.Response, error) {
	p.calls++
	if p.calls == 1 {
		close(p.started)
		<-p.release
		call := llm.ToolCall{
			ID:    "probe",
			Name:  "probe",
			Input: jsontext.Value(`{}`),
		}
		return &llm.Response{ToolCalls: []llm.ToolCall{call}, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}}, nil
	}
	if !slices.ContainsFunc(request.Messages, func(message llm.Message) bool {
		return message.Role == llm.RoleUser && message.Text == "during inference"
	}) {
		return nil, errors.New("during-inference input missing from provider request")
	}
	return textResp("final"), nil
}

func TestInputAcceptedDuringInferenceReachesSameTurn(t *testing.T) {
	t.Parallel()
	provider := &concurrentInputProvider{started: make(chan struct{}), release: make(chan struct{})}
	probe := newRunProbeTool()
	a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{probe}, nil)
	type outcome struct {
		result *TurnResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := a.Chat(t.Context(), "first")
		done <- outcome{result: result, err: err}
	}()
	<-provider.started
	depositTestMessage(t, a, BusMessage{Role: llm.RoleUser, Content: "during inference"})
	close(provider.release)
	run := <-done
	if run.err != nil {
		t.Fatalf("Chat: %v", run.err)
	}
	if got, want := run.result.Text, "final"; got != want {
		t.Errorf("result text = %q, want %q", got, want)
	}
	if got, want := provider.calls, 2; got != want {
		t.Errorf("provider calls = %d, want %d", got, want)
	}
	if got, want := probe.ran.Load(), true; got != want {
		t.Errorf("probe ran = %t, want %t", got, want)
	}
}

type cancelAwareTool struct {
	name    string
	started chan struct{}
	ran     *atomic.Int32
}

func (t *cancelAwareTool) Definition() *tools.Definition {
	return &tools.Definition{
		Name:   t.name,
		Verb:   t.name,
		Schema: tools.Parameters{},
	}
}

func (t *cancelAwareTool) Run(ctx context.Context, _ jsontext.Value) tools.Result {
	t.ran.Add(1)
	if t.started == nil {
		return tools.Result{Output: "unexpected"}
	}
	close(t.started)
	<-ctx.Done()
	return tools.Result{Output: "collected output", Error: context.Cause(ctx)}
}

func TestTurnCancellationStopsRemainingTools(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("Calls%d", count), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				journal, _ := newFinalOrderingJournal(t)
				started := make(chan struct{})
				var firstRuns, secondRuns atomic.Int32
				calls := []llm.ToolCall{
					{
						ID:    "first",
						Name:  "first",
						Input: jsontext.Value(`{}`),
					},
					{
						ID:    "second",
						Name:  "second",
						Input: jsontext.Value(`{}`),
					},
				}
				calls = calls[:count]
				provider := &fakeProvider{responses: []*llm.Response{{
					Text: "before tools", ToolCalls: calls,
					Message: llm.Message{
						Role:      llm.RoleAssistant,
						Text:      "before tools",
						ToolCalls: calls,
					},
				}}}
				a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{
					&cancelAwareTool{
						name:    "first",
						started: started,
						ran:     &firstRuns,
					},
					&cancelAwareTool{name: "second", ran: &secondRuns},
				}, journal)
				done := make(chan error, 1)
				go func() {
					_, err := a.Chat(t.Context(), "tools")
					done <- err
				}()
				<-started
				if !cancelTurnForTest(t, a) {
					t.Errorf("CancelTurn response = false, want true")
				}
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("Chat error = %v, want %v", err, context.Canceled)
				}
				if got, want := firstRuns.Load(), int32(1); got != want {
					t.Errorf("first tool runs = %d, want %d", got, want)
				}
				if got, want := secondRuns.Load(), int32(0); got != want {
					t.Errorf("second tool runs = %d, want %d", got, want)
				}
				synctest.Wait()
				evidence := interruptedEvidence(t, journal, a.history, []llm.Message{llm.UserMessage("tools")})
				if evidence.Message == nil {
					t.Fatal("missing interrupted assistant message")
				}
				if got := evidence.Message.Text; got != "before tools" {
					t.Errorf("partial text = %q, want before tools", got)
				}
				wantCalls := []completionDiagnosticToolCall{
					{
						ID:    "first",
						Name:  "first",
						Input: `{}`,
					},
					{
						ID:    "second",
						Name:  "second",
						Input: `{}`,
					},
				}
				wantCalls = wantCalls[:count]
				if !reflect.DeepEqual(evidence.Message.ToolCalls, wantCalls) {
					t.Errorf("requested calls = %+v, want %+v", evidence.Message.ToolCalls, wantCalls)
				}
				if len(evidence.ToolResults) != 1 {
					t.Fatalf("collected results = %+v, want only first result", evidence.ToolResults)
				}
				result := evidence.ToolResults[0]
				if result.ID != "first" || !result.IsError || !strings.Contains(result.Output, "collected output") {
					t.Errorf("collected result = %+v, want first cancelled result with collected output", result)
				}
			})
		})
	}
}

func TestReproDrainTurnDropsPendingNudge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &fakeProvider{responses: []*llm.Response{textResp("after")}}
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil)
		_, err := a.emitDeterministicNudge(t.Context(), activeNudgeTestTurn(), "reactive", "Inspect the boundary.", store.NudgeOriginSpill, 0, "test")
		if err != nil {
			t.Fatalf("emit: %v", err)
		}
		outcome := a.chat(t.Context(), chatParams{policy: turnPolicyDrainDescendants})
		if outcome.err != nil {
			t.Fatalf("drain turn: %v", outcome.err)
		}
		if got := len(provider.requests); got != 0 {
			t.Fatalf("drain turn requests = %d, want 0", got)
		}
		depositTestMessage(t, a, BusMessage{Role: llm.RoleUser, Content: "next"})
		outcome = a.chat(t.Context(), chatParams{policy: turnPolicyDeferFinal})
		if outcome.err != nil {
			t.Fatalf("next turn: %v", outcome.err)
		}
		if got := slices.ContainsFunc(provider.requests[0].Messages, func(message llm.Message) bool {
			return message.Role == llm.RoleUser && message.Text == "next"
		}); !got {
			t.Errorf("request contains queued input = %t, want true", got)
		}
		if got := countMessageText(provider.requests[0].Messages, "Inspect the boundary."); got != 1 {
			t.Errorf("first primary request after emission carries nudge %d times, want 1", got)
		}
	})
}

func TestReproNudgeRedeliveredOnRecovery(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{responses: []*llm.Response{textResp(""), textResp("done")}}
	a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil)
	_, err := a.emitDeterministicNudge(t.Context(), activeNudgeTestTurn(), "reactive", "Inspect the boundary.", store.NudgeOriginSpill, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Chat(t.Context(), "one"); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	for i, r := range provider.requests {
		t.Logf("request %d carries nudge %d times", i, countMessageText(r.Messages, "Inspect the boundary."))
	}
	total := 0
	for _, r := range provider.requests {
		total += countMessageText(r.Messages, "Inspect the boundary.")
	}
	if total != len(provider.requests) {
		t.Errorf("nudge inserted into %d primary requests, want %d", total, len(provider.requests))
	}
}

func finalDueResponses(final string) []*llm.Response {
	call := func(id string, n int) llm.ToolCall {
		return llm.ToolCall{
			ID:    id,
			Name:  "probe",
			Input: jsontext.Value(fmt.Sprintf(`{"n":%d}`, n)),
		}
	}
	first := []llm.ToolCall{call("c0", 0), call("c1", 1)}
	responses := []*llm.Response{{ToolCalls: first, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: first}}}
	for i := range 6 {
		calls := []llm.ToolCall{call(fmt.Sprintf("u%d", i), i+10)}
		responses = append(responses, &llm.Response{ToolCalls: calls, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}})
	}
	return append(responses, textResp(final))
}

func newFinalOrderingAgent(t *testing.T, responses []*llm.Response, persister store.Persister) (*Agent, *scriptedProvider, *store.Journal) {
	t.Helper()
	journal, records := newFinalOrderingJournal(t)
	if persister == nil {
		persister = journal
	}
	a, evaluator := newFinalOrderingAgentWithJournal(t, responses, persister, records, nil)
	return a, evaluator, journal
}

func newFinalOrderingAgentWithJournal(t *testing.T, responses []*llm.Response, persister store.Persister, records []store.Record, runErr error) (*Agent, *scriptedProvider) {
	t.Helper()
	primary := &fakeProvider{responses: responses}
	evaluator := &scriptedProvider{fn: func(context.Context, *llm.Request) (*llm.Response, error) {
		return acceptedNudgeResponse("review", "Check the committed work."), nil
	}}
	probe := &testTool{Name: "probe", Verb: "probe", Schema: tools.Parameters{Properties: map[string]tools.Property{"n": {Type: "integer"}}}, RunFunc: func(context.Context, jsontext.Value) tools.Result {
		return tools.Result{Output: "ok"}
	}}
	params := testParams
	params.ID = "agent_1234567890123456789012"
	params.HTTPClient = testClient(t, scriptHandler{complete: primary.respond})
	params.Tools = []tools.Tool{probe}
	params.Models = testModels(t)
	params.Catalog = stubCatalog()
	setRoleClient(t, &params, scriptHandler{complete: evaluator.respond}, "nudge")
	params.Persister = persister
	params.InitialRecords = records
	return mustNewRunError(t, &params, runErr), evaluator
}

func newFinalOrderingJournal(t *testing.T) (*store.Journal, []store.Record) {
	t.Helper()
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	journal, err := st.CreateMain(testSessionID, store.Runtime{Inference: *testInference(testModel, "system")})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	records, err := journal.Records()
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	return journal, records
}

func journalNudgeEmissions(t *testing.T, journal *store.Journal) int {
	t.Helper()
	records, err := journal.Records()
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	count := 0
	for _, record := range records {
		if record.Type == store.RecordMessage && record.NudgeEmission != nil {
			count++
		}
	}
	return count
}

type turnLifecycleProvider struct {
	started       chan struct{}
	release       chan struct{}
	calls         atomic.Int32
	completeCalls atomic.Int32
}

func (p *turnLifecycleProvider) respond(context.Context, *llm.Request) (*llm.Response, error) {
	p.completeCalls.Add(1)
	return textResp("complete"), nil
}

func (p *turnLifecycleProvider) streamRespond(ctx context.Context, _ *llm.Request, cb llm.StreamCallback) (*llm.Response, error) {
	call := p.calls.Add(1)
	if call == 1 {
		close(p.started)
	}
	cb(fmt.Sprintf("delta-%d", call))
	select {
	case <-p.release:
		return textResp(fmt.Sprintf("answer-%d", call)), nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func submitTurnForTest(t *testing.T, a *Agent, ctx context.Context, done chan TurnCompletion) TurnID {
	t.Helper()
	request := &SubmitTurnRequest{
		Input: []BusMessage{{Role: llm.RoleUser, Content: "input"}}, Streaming: true,
		Response: make(chan SubmitTurnResponse, 1), Done: done,
	}
	if err := a.Ask(ctx, request); err != nil {
		t.Fatalf("SubmitTurnRequest: %v", err)
	}
	response := <-request.Response
	if response.Err != nil {
		t.Fatalf("admission error = %v, want nil", response.Err)
	}
	return response.ID
}

func TestSinkBackedTurnDoesNotSelectStreaming(t *testing.T) {
	t.Parallel()
	provider := &turnLifecycleProvider{started: make(chan struct{}), release: make(chan struct{})}
	close(provider.release)
	events := make(chan TurnEvent, 4)
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond, stream: provider.streamRespond})
	params.Sink = func(event Event) {
		if event.Kind == EventTurn {
			events <- event.Turn
		}
	}
	a := mustNew(t, &params)
	done := make(chan TurnCompletion, 1)
	request := &SubmitTurnRequest{
		Input:    []BusMessage{{Role: llm.RoleUser, Content: "input"}},
		Response: make(chan SubmitTurnResponse, 1),
		Done:     done,
	}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("SubmitTurnRequest: %v", err)
	}
	response := <-request.Response
	if response.Err != nil {
		t.Fatalf("admission error = %v, want nil", response.Err)
	}
	if completion := <-done; completion.Err != nil {
		t.Fatalf("completion error = %v, want nil", completion.Err)
	}
	if got, want := provider.completeCalls.Load(), int32(1); got != want {
		t.Errorf("Complete calls = %d, want %d", got, want)
	}
	if got, want := provider.calls.Load(), int32(0); got != want {
		t.Errorf("StreamComplete calls = %d, want %d", got, want)
	}
	var phases []TurnPhase
	for range 3 {
		event := <-events
		if got, want := event.AgentID, a.id; got != want {
			t.Errorf("AgentID = %q, want %q", got, want)
		}
		if got, want := event.TurnID, response.ID; got != want {
			t.Errorf("TurnID = %d, want %d", got, want)
		}
		phases = append(phases, event.Phase)
	}
	if want := []TurnPhase{TurnQueued, TurnStarted, TurnFinished}; !slices.Equal(phases, want) {
		t.Errorf("phases = %v, want %v", phases, want)
	}
}

func cancelTurnByIDForTest(t *testing.T, a *Agent, id TurnID) bool {
	t.Helper()
	request := &CancelTurnRequest{ID: id, Response: make(chan bool, 1)}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("CancelTurnRequest: %v", err)
	}
	return <-request.Response
}

func TestSubmitTurnAdmissionIDsAndLifecycleEvents(t *testing.T) {
	t.Parallel()
	provider := &turnLifecycleProvider{started: make(chan struct{}), release: make(chan struct{})}
	events := make(chan TurnEvent, 16)
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond, stream: provider.streamRespond})
	params.Sink = func(event Event) {
		if event.Kind == EventTurn {
			events <- event.Turn
		}
	}
	a := mustNew(t, &params)
	firstDone := make(chan TurnCompletion, 1)
	first := submitTurnForTest(t, a, t.Context(), firstDone)
	<-provider.started
	secondDone := make(chan TurnCompletion, 1)
	second := submitTurnForTest(t, a, t.Context(), secondDone)
	if got, want := first, TurnID(1); got != want {
		t.Errorf("first ID = %d, want %d", got, want)
	}
	if got, want := second, TurnID(2); got != want {
		t.Errorf("second ID = %d, want %d", got, want)
	}
	close(provider.release)
	if completion := <-firstDone; completion.ID != first || completion.Err != nil {
		t.Errorf("first completion = %#v, want ID %d without error", completion, first)
	}
	if completion := <-secondDone; completion.ID != second || completion.Err != nil {
		t.Errorf("second completion = %#v, want ID %d without error", completion, second)
	}

	phases := map[TurnID][]TurnPhase{}
	for len(phases[first]) < 4 || len(phases[second]) < 4 {
		event := <-events
		if got, want := event.AgentID, a.id; got != want {
			t.Errorf("AgentID = %q, want %q", got, want)
		}
		if event.Phase == TurnDelta {
			if got, want := event.Delta, fmt.Sprintf("delta-%d", event.TurnID); got != want {
				t.Errorf("turn %d delta = %q, want %q", event.TurnID, got, want)
			}
		}
		phases[event.TurnID] = append(phases[event.TurnID], event.Phase)
	}
	if got, want := provider.completeCalls.Load(), int32(0); got != want {
		t.Errorf("Complete calls = %d, want %d", got, want)
	}
	if got, want := provider.calls.Load(), int32(2); got != want {
		t.Errorf("StreamComplete calls = %d, want %d", got, want)
	}
	want := []TurnPhase{TurnQueued, TurnStarted, TurnDelta, TurnFinished}
	for _, id := range []TurnID{first, second} {
		if got := phases[id]; !slices.Equal(got, want) {
			t.Errorf("turn %d phases = %v, want %v", id, got, want)
		}
	}
}

func TestCancelTurnByIDQueuedRunningAndMismatch(t *testing.T) {
	t.Parallel()
	provider := &turnLifecycleProvider{started: make(chan struct{}), release: make(chan struct{})}
	events := make(chan TurnEvent, 16)
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond, stream: provider.streamRespond})
	params.Sink = func(event Event) {
		if event.Kind == EventTurn {
			events <- event.Turn
		}
	}
	a := mustNew(t, &params)
	firstDone := make(chan TurnCompletion, 1)
	first := submitTurnForTest(t, a, t.Context(), firstDone)
	<-provider.started
	secondDone := make(chan TurnCompletion, 1)
	second := submitTurnForTest(t, a, t.Context(), secondDone)

	if got := cancelTurnByIDForTest(t, a, second); !got {
		t.Errorf("queued cancellation = %t, want true", got)
	}
	if completion := <-secondDone; completion.ID != second || !errors.Is(completion.Err, context.Canceled) {
		t.Errorf("queued completion = %#v, want canceled turn %d", completion, second)
	}
	var queuedPhases []TurnPhase
	for len(queuedPhases) < 2 {
		event := <-events
		if event.TurnID == second {
			queuedPhases = append(queuedPhases, event.Phase)
		}
	}
	if want := []TurnPhase{TurnQueued, TurnFinished}; !slices.Equal(queuedPhases, want) {
		t.Errorf("queued canceled phases = %v, want %v", queuedPhases, want)
	}
	if got := cancelTurnByIDForTest(t, a, second); got {
		t.Errorf("stale cancellation = %t, want false", got)
	}
	if got := cancelTurnByIDForTest(t, a, first+100); got {
		t.Errorf("mismatched cancellation = %t, want false", got)
	}
	if got := cancelTurnByIDForTest(t, a, first); !got {
		t.Errorf("running cancellation = %t, want true", got)
	}
	if completion := <-firstDone; completion.ID != first || !errors.Is(completion.Err, context.Canceled) {
		t.Errorf("running completion = %#v, want canceled turn %d", completion, first)
	}
}

func TestAdmittedTurnOutlivesDeliveryContextWithOptionalDone(t *testing.T) {
	t.Parallel()
	provider := &turnLifecycleProvider{started: make(chan struct{}), release: make(chan struct{})}
	finished := make(chan TurnEvent, 1)
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond, stream: provider.streamRespond})
	params.Sink = func(event Event) {
		if event.Kind == EventTurn && event.Turn.Phase == TurnFinished {
			finished <- event.Turn
		}
	}
	a := mustNew(t, &params)
	delivery, cancel := context.WithCancel(t.Context())
	id := submitTurnForTest(t, a, delivery, nil)
	cancel()
	<-provider.started
	close(provider.release)
	if event := <-finished; event.TurnID != id || event.Err != nil {
		t.Errorf("finished event = %#v, want turn %d without error", event, id)
	}

	done := make(chan TurnCompletion, 1)
	next := submitTurnForTest(t, a, t.Context(), done)
	if got, want := next, id+1; got != want {
		t.Errorf("next ID = %d, want %d", got, want)
	}
	if completion := <-done; completion.ID != next || completion.Err != nil {
		t.Errorf("completion = %#v, want turn %d without error", completion, next)
	}
}

type fixtureRouter struct {
	model    string
	primary  http.Handler
	curator  http.Handler
	nudge    http.Handler
	spill    http.Handler
	upstream *http.Client
}

func sseOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			http.Error(w, "fixture serves HTTP/SSE only", http.StatusUpgradeRequired)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (f *fixtureRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		panic(err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	request, _ := fixtureRequest(body)
	handler := f.primary
	var model struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &model); err != nil {
		panic(err)
	}
	if f.model != "" && model.Model != f.model {
		handler = nil
	}
	switch request.SystemPrompt {
	case compactionAuditSystemPrompt:
		if f.nudge != nil {
			handler = f.nudge
		}
	case spillMetadataPrompt:
		if f.spill != nil {
			handler = f.spill
		}
	default:
		if strings.HasPrefix(request.SystemPrompt, "curat") || request.SystemPrompt == security.CompactionPromptV3 {
			handler = f.curator
		}
	}
	if handler != nil {
		handler.ServeHTTP(w, r)
		return
	}
	if f.upstream != nil {
		forwarded := r.Clone(r.Context())
		forwarded.RequestURI = ""
		forwarded.URL.Scheme = "http"
		if r.TLS != nil {
			forwarded.URL.Scheme = "https"
		}
		forwarded.URL.Host = r.Host
		resp, err := f.upstream.Do(forwarded)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			panic(err)
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		if _, err := io.Copy(w, resp.Body); err != nil && r.Context().Err() == nil {
			panic(err)
		}
		return
	}
	http.Error(w, "unexpected inference request", http.StatusBadRequest)
}

func testClient(t testing.TB, handler http.Handler) *http.Client {
	t.Helper()
	return httptest.NewTestServer(t, sseOnly(handler)).Client()
}

func setRoleClient(t testing.TB, p *Params, handler http.Handler, role string) {
	t.Helper()
	router := &fixtureRouter{upstream: p.HTTPClient}
	switch role {
	case "curator":
		router.curator = handler
	case "nudge":
		router.nudge = handler
	case store.NudgeOriginSpill:
		router.spill = handler
	}
	p.HTTPClient = testClient(t, router)
}

func fixtureRequest(body []byte) (*llm.Request, bool) {
	var wire struct {
		Messages []struct {
			Role      llm.Role       `json:"role"`
			Content   jsontext.Value `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			ToolID string `json:"tool_call_id"`
		} `json:"messages"`
		Input []struct {
			Type    string   `json:"type"`
			CallID  string   `json:"call_id"`
			Output  string   `json:"output"`
			Role    llm.Role `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
		Tools []struct {
			Name     string `json:"name"`
			Function struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				Parameters  jsontext.Value `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
		ToolChoice jsontext.Value `json:"tool_choice"`
		MaxTokens  int            `json:"max_tokens"`
		Reasoning  struct {
			Effort    llm.Effort `json:"effort"`
			MaxTokens int        `json:"max_tokens"`
		} `json:"reasoning"`
		Effort llm.Effort `json:"reasoning_effort"`
		Stream bool       `json:"stream"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		panic(err)
	}
	req := &llm.Request{
		MaxTokens:       wire.MaxTokens,
		ReasoningEffort: wire.Reasoning.Effort,
		ThinkingBudget:  wire.Reasoning.MaxTokens,
	}
	if string(wire.ToolChoice) == `"none"` {
		req.AllowedTools = []string{}
	}
	if len(wire.ToolChoice) > 0 && wire.ToolChoice[0] == '{' {
		var choice struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(wire.ToolChoice, &choice); err != nil {
			panic(err)
		}
		req.AllowedTools = []string{}
		for _, tool := range choice.Tools {
			req.AllowedTools = append(req.AllowedTools, tool.Name)
		}
	}

	if req.ReasoningEffort == "" {
		req.ReasoningEffort = wire.Effort
	}
	for i, m := range wire.Messages {
		var text string
		if len(m.Content) > 0 && string(m.Content) != "null" {
			if err := json.Unmarshal(m.Content, &text); err != nil {
				var parts []struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal(m.Content, &parts); err != nil {
					panic(err)
				}
				for _, p := range parts {
					text += p.Text
				}
			}
		}
		if i == 0 && m.Role == llm.RoleSystem {
			req.SystemPrompt = text
			continue
		}
		msg := llm.Message{
			Role:   m.Role,
			Text:   text,
			ToolID: m.ToolID,
		}
		for _, c := range m.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
				ID:    c.ID,
				Name:  c.Function.Name,
				Input: llm.ToolCallInput(c.Function.Arguments),
			})
		}
		req.Messages = append(req.Messages, msg)
	}
	for i, m := range wire.Input {
		if m.Type == "function_call_output" {
			req.Messages = append(req.Messages, llm.ToolMessage(m.CallID, m.Output))
			continue
		}
		msg := llm.Message{Role: m.Role}
		for _, c := range m.Content {
			msg.Text += c.Text
		}
		if i == 0 && m.Role == "developer" {
			req.SystemPrompt = msg.Text
			continue
		}
		req.Messages = append(req.Messages, msg)
	}
	for _, tool := range wire.Tools {
		def := llm.ToolDef{
			Name:        tool.Function.Name,
			Description: tool.Function.Description,
			Schema:      tool.Function.Parameters,
		}
		if tool.Name != "" {
			def.Name = tool.Name
		}
		req.Tools = append(req.Tools, def)
	}
	return req, wire.Stream
}

type scriptHandler struct {
	complete func(context.Context, *llm.Request) (*llm.Response, error)
	stream   func(context.Context, *llm.Request, llm.StreamCallback) (*llm.Response, error)
}

func (s scriptHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	serveScript(w, r, s.complete, s.stream)
}

func serveScript(w http.ResponseWriter, r *http.Request, complete func(context.Context, *llm.Request) (*llm.Response, error), stream func(context.Context, *llm.Request, llm.StreamCallback) (*llm.Response, error)) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		panic(err)
	}
	req, streaming := fixtureRequest(body)
	codex := strings.Contains(r.URL.Path, "responses")
	emit := func(delta string) {
		w.Header().Set("Content-Type", "text/event-stream")
		if err := writeFixtureFrame(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": delta}}}}); err != nil && r.Context().Err() == nil {
			panic(err)
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	var resp *llm.Response
	if streaming && stream != nil {
		resp, err = stream(r.Context(), req, emit)
	} else {
		resp, err = complete(r.Context(), req)
	}
	if r.Context().Err() != nil {
		return
	}
	if errors.Is(err, llm.ErrProviderResponse) && resp != nil {
		copyResponse := *resp
		copyResponse.Provenance = &llm.Provenance{Error: &llm.ProviderError{Message: "fixture rejection"}}
		resp = &copyResponse
		err = nil
	}
	if err != nil {
		if errors.Is(err, llm.ErrGeneratedLoop) {
			emit(strings.Repeat("repeated words ", 1024))
			return
		}
		code, message := "invalid_prompt", "fixture rejection"
		if errors.Is(err, llm.ErrContextCapacity) {
			code, message = "context_length_exceeded", "context length exceeded"
		}
		w.WriteHeader(http.StatusBadRequest)
		if e := json.MarshalWrite(w, map[string]any{"error": map[string]any{"code": code, "message": message}}); e != nil {
			panic(e)
		}
		return
	}
	if resp == nil {
		panic("nil fixture response")
	}
	if codex {
		w.Header().Set("Content-Type", "text/event-stream")
		items := []map[string]any{{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": resp.Text}}}}
		for _, c := range resp.ToolCalls {
			items = append(items, map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": string(c.Input)})
		}
		for _, item := range items {
			data, e := json.Marshal(map[string]any{"item": item})
			if e != nil {
				panic(e)
			}
			if _, e = fmt.Fprintf(w, "event: response.output_item.done\ndata: %s\n\n", data); e != nil {
				panic(e)
			}
		}
		if _, e := fmt.Fprintf(w, "event: response.completed\ndata: {\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":%d,\"output_tokens\":%d}}}\n\n", resp.Usage.In, resp.Usage.Out); e != nil {
			panic(e)
		}
		return
	}
	calls := []any{}
	for i, c := range resp.ToolCalls {
		calls = append(calls, map[string]any{"index": i, "id": c.ID, "type": "function", "function": map[string]any{"name": c.Name, "arguments": string(c.Input)}})
	}
	finish := "stop"
	if len(calls) > 0 {
		finish = "tool_calls"
	}
	if resp.StopReason == llm.StopMaxTokens {
		finish = "length"
	}
	usage := map[string]any{"prompt_tokens": resp.Usage.In, "completion_tokens": resp.Usage.Out, "completion_tokens_details": map[string]any{"reasoning_tokens": resp.Usage.ReasoningTokens}}
	message := map[string]any{"role": "assistant", "content": resp.Text, "tool_calls": calls, "reasoning": resp.Reasoning}
	result := map[string]any{"choices": []any{map[string]any{"message": message, "finish_reason": finish}}, "usage": usage}
	if resp.Provenance != nil {
		result["provider"] = resp.Provenance.Provider
		if resp.Provenance.Error != nil {
			result["error"] = resp.Provenance.Error
		}
	}
	if streaming {
		w.Header().Set("Content-Type", "text/event-stream")
		if stream != nil && (len(calls) > 0 || resp.Reasoning != "") {
			if e := writeFixtureFrame(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": calls, "reasoning": resp.Reasoning}}}}); e != nil {
				panic(e)
			}
		}
		if stream == nil {
			if e := writeFixtureFrame(w, map[string]any{"choices": []any{map[string]any{"delta": message}}}); e != nil {
				panic(e)
			}
		}
		result["choices"] = []any{map[string]any{"delta": map[string]any{}, "finish_reason": finish}}
		if e := writeFixtureFrame(w, result); e != nil {
			panic(e)
		}
		if _, e := io.WriteString(w, "data: [DONE]\n\n"); e != nil {
			panic(e)
		}
	} else {
		w.Header().Set("Content-Type", "application/json")
		if e := json.MarshalWrite(w, result); e != nil {
			panic(e)
		}
	}
}

func writeFixtureFrame(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", data)
	return err
}

func streamChat(t *testing.T, a *Agent, text string) (*TurnResult, error) {
	t.Helper()
	done := make(chan TurnCompletion, 1)
	request := &SubmitTurnRequest{
		Input:     []BusMessage{{Role: llm.RoleUser, Content: text}},
		Streaming: true,
		Response:  make(chan SubmitTurnResponse, 1),
		Done:      done,
	}
	if err := a.Ask(t.Context(), request); err != nil {
		return nil, err
	}
	if response := <-request.Response; response.Err != nil {
		return nil, response.Err
	}
	completion := <-done
	return completion.Result, completion.Err
}

func TestCodexTurnToolRestrictions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		policy  turnPolicy
		allowed []string
	}{
		{name: "Ordinary"},
		{
			name:    "Coordinate",
			policy:  turnPolicyCoordinateDescendants,
			allowed: []string{tools.TaskName},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &fakeProvider{responses: []*llm.Response{textResp("done")}}
				model := *testModel
				model.Backend = llm.Codex
				params := testParams
				params.Settings = &store.Runtime{Inference: *testInference(&model, "sys")}
				params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
				params.Tools = []tools.Tool{&testTool{Name: tools.ReadName}, &testTool{Name: tools.TaskName}}
				a := mustNew(t, &params)
				depositTestMessage(t, a, BusMessage{Role: llm.RoleUser, Content: "go"})
				outcome := a.chat(t.Context(), chatParams{policy: test.policy})
				if outcome.err != nil {
					t.Fatalf("chat: %v", outcome.err)
				}
				if got, want := len(provider.requests), 1; got != want {
					t.Fatalf("requests = %d, want %d", got, want)
				}
				req := provider.requests[0]
				if got := slices.ContainsFunc(req.Messages, func(message llm.Message) bool {
					return message.Role == llm.RoleUser && message.Text == "go"
				}); !got {
					t.Errorf("request contains queued input = %t, want true", got)
				}
				if got, want := req.AllowedTools, test.allowed; !reflect.DeepEqual(got, want) {
					t.Errorf("allowed tools = %v, want %v", got, want)
				}
				names := make([]string, len(req.Tools))
				for i, def := range req.Tools {
					names[i] = def.Name
				}
				if got, want := names, []string{tools.ReadName, tools.TaskName, yieldName}; !slices.Equal(got, want) {
					t.Errorf("tool definitions = %v, want %v", got, want)
				}
			})
		})
	}
}

func TestToolDurationPersists(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal, records := newFinalOrderingJournal(t)
		call := llm.ToolCall{
			ID:    "timed",
			Name:  "probe",
			Input: jsontext.Value(`{}`),
		}
		provider := &fakeProvider{responses: []*llm.Response{
			{ToolCalls: []llm.ToolCall{call}, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}},
			textResp("done"),
		}}
		const duration = 125 * time.Millisecond
		started := make(chan struct{})
		finished := make(chan struct{})
		go func() {
			<-started
			time.Sleep(duration)
			close(finished)
		}()
		worker := &testTool{Name: "probe", Schema: tools.Parameters{}, RunFunc: func(context.Context, jsontext.Value) tools.Result {
			close(started)
			<-finished
			return tools.Result{Output: "result"}
		}}
		params := testParams
		params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
		params.Tools = []tools.Tool{worker}
		params.Persister, params.InitialRecords = journal, records
		a := mustNew(t, &params)
		if _, err := a.Chat(t.Context(), "go"); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		replay, err := journal.Replay()
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}
		var toolRecords int
		for _, record := range replay.Records {
			if record.Type != store.RecordMessage || record.Role != llm.RoleTool {
				continue
			}
			toolRecords++
			if got, want := record.Nanos, duration.Nanoseconds(); got != want {
				t.Errorf("duration = %d, want %d", got, want)
			}
		}
		if got, want := toolRecords, 1; got != want {
			t.Errorf("tool records = %d, want %d", got, want)
		}
		if got, want := len(provider.requests), 2; got != want {
			t.Fatalf("provider requests = %d, want %d", got, want)
		}
		if got, want := provider.requests[1].Messages[len(provider.requests[1].Messages)-1], llm.ToolMessage("timed", "result"); !reflect.DeepEqual(got, want) {
			t.Errorf("provider tool result = %+v, want %+v", got, want)
		}
	})
}

func TestMainAgentTurnTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &cancelThenReplyProvider{started: make(chan struct{}), captured: make(chan []llm.Message, 1)}
		params := testParams
		params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
		params.TurnTimeout = time.Minute
		a := mustNew(t, &params)
		if _, err := a.Chat(t.Context(), "go"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Chat error = %v, want %v", err, context.DeadlineExceeded)
		}
		result, err := a.Chat(t.Context(), "again")
		if err != nil {
			t.Fatalf("Chat after timeout: %v", err)
		}
		if got, want := result.Text, "continued"; got != want {
			t.Errorf("result = %q, want %q", got, want)
		}
	})
}

type gatedToolUnitPersister struct {
	*store.Journal
	entered chan struct{}
	release chan struct{}
	fail    error
}

func (p *gatedToolUnitPersister) CommitAssistantToolUnit(assistant store.MessageInput, results ...store.MessageInput) (*store.ContextSnapshot, error) {
	close(p.entered)
	<-p.release
	if p.fail != nil {
		return nil, p.fail
	}
	return p.Journal.CommitAssistantToolUnit(assistant, results...)
}

func TestTerminalToolCommit(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"Success", "JournalFailure", "CancellationBeforeTurnCommit"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				journal, records := newFinalOrderingJournal(t)
				persister := &gatedToolUnitPersister{
					Journal: journal,
					entered: make(chan struct{}),
					release: make(chan struct{}),
				}
				if name == "JournalFailure" {
					persister.fail = errTestDiskFull
				}
				tool := &testTool{Name: "finish", Verb: "finish", Terminal: true, Schema: tools.Parameters{}, RunFunc: func(context.Context, jsontext.Value) tools.Result {
					return tools.Result{Output: "accepted"}
				}}
				call := llm.ToolCall{
					ID:    "finish-call",
					Name:  "finish",
					Input: jsontext.Value(`{}`),
				}
				provider := &laneProvider{responses: []*llm.Response{{ToolCalls: []llm.ToolCall{call}, Message: assistantMsg("selected")}}}
				params := testParams
				params.Persister, params.InitialRecords = persister, records
				params.Tools = []tools.Tool{tool}
				params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
				a := mustNew(t, &params)
				done := make(chan foregroundResult, 1)
				go func() {
					result, err := a.Chat(t.Context(), "select")
					done <- foregroundResult{turn: result, err: err}
				}()
				<-persister.entered
				synctest.Wait()
				select {
				case result := <-done:
					t.Fatalf("premature completion = %#v, want blocked journal commit", result)
				default:
				}
				var (
					cancellation *CancelTurnRequest
					cancelSent   chan error
				)
				if name == "CancellationBeforeTurnCommit" {
					cancellation = &CancelTurnRequest{Response: make(chan bool, 1)}
					cancelSent = make(chan error, 1)
					go func() { cancelSent <- a.Ask(t.Context(), cancellation) }()
					synctest.Wait()
				}
				close(persister.release)
				if cancellation != nil {
					if err := <-cancelSent; err != nil {
						t.Fatalf("Ask cancellation: %v", err)
					}
					if got, want := <-cancellation.Response, true; got != want {
						t.Errorf("cancellation accepted = %t, want %t", got, want)
					}
				}
				result := <-done
				var wantErr error
				switch name {
				case "JournalFailure":
					wantErr = errTestDiskFull
				case "CancellationBeforeTurnCommit":
					wantErr = errTurnCancelled
				}
				if !errors.Is(result.err, wantErr) {
					t.Fatalf("Chat error = %v, want %v", result.err, wantErr)
				}
				if wantErr != nil {
					if result.turn != nil {
						t.Errorf("failed turn = %#v, want nil", result.turn)
					}
				} else {
					if result.turn == nil || result.turn.Completion == nil {
						t.Fatalf("turn = %#v, want tool completion", result.turn)
					}
					if got, want := result.turn.Outcome, TurnToolCompleted; got != want {
						t.Errorf("outcome = %v, want %v", got, want)
					}
					if got, want := result.turn.Completion.Call, call; !reflect.DeepEqual(got, want) {
						t.Errorf("completion call = %#v, want %#v", got, want)
					}
					if got, want := result.turn.Completion.Output, "accepted"; got != want {
						t.Errorf("completion output = %q, want %q", got, want)
					}
				}
				if got, want := len(provider.Requests()), 1; got != want {
					t.Errorf("inference calls = %d, want %d", got, want)
				}
				replayed, err := journal.Replay()
				if err != nil {
					t.Fatalf("Replay: %v", err)
				}
				wantRoles := []llm.Role{llm.RoleUser, llm.RoleAssistant, llm.RoleTool}
				if name == "JournalFailure" {
					wantRoles = wantRoles[:1]
				} else if name == "CancellationBeforeTurnCommit" {
					wantRoles = append(wantRoles, llm.RoleSystem)
				}
				var roles []llm.Role
				for _, message := range replayed.Messages {
					roles = append(roles, message.Role)
				}
				if !reflect.DeepEqual(roles, wantRoles) {
					t.Errorf("journal roles = %v, want %v", roles, wantRoles)
				}
			})
		})
	}
}

func TestTerminalToolErrorsContinue(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"Validation", "Handler", "Ordinary"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls int
				tool := &testTool{Name: "finish", Verb: "finish", Terminal: name != "Ordinary", Schema: tools.Parameters{}, RunFunc: func(_ context.Context, input jsontext.Value) tools.Result {
					calls++
					if _, err := tools.Unmarshal[struct{}](tools.Parameters{}, input); err != nil {
						return tools.Result{Error: err}
					}
					if name == "Handler" {
						return tools.Result{Error: fmt.Errorf("selection unavailable")}
					}
					return tools.Result{Output: "accepted"}
				}}
				input := jsontext.Value(`{}`)
				if name == "Validation" {
					input = jsontext.Value(`{"unexpected":true}`)
				}
				provider := &laneProvider{responses: []*llm.Response{
					{ToolCalls: []llm.ToolCall{{
						ID:    "finish-call",
						Name:  "finish",
						Input: input,
					}}, Message: assistantMsg("")},
					laneTextResponse("continued"),
				}}
				a := startLaneAgent(t, Params{
					Tools:      []tools.Tool{tool},
					HTTPClient: testClient(t, scriptHandler{complete: provider.respond}),
				}).agent
				result, err := a.Chat(t.Context(), "select")
				if err != nil {
					t.Fatalf("Chat: %v", err)
				}
				if got, want := result.Outcome, TurnFinal; got != want {
					t.Errorf("outcome = %v, want %v", got, want)
				}
				if got, want := result.Text, "continued"; got != want {
					t.Errorf("text = %q, want %q", got, want)
				}
				if result.Completion != nil {
					t.Errorf("completion = %#v, want nil", result.Completion)
				}
				wantCalls := 1
				if calls != wantCalls {
					t.Errorf("handler calls = %d, want %d", calls, wantCalls)
				}
				synctest.Wait()
				if len(a.history) < 2 {
					t.Fatalf("history = %#v, want tool result before final reply", a.history)
				}
				last := a.history[len(a.history)-2]
				if got, want := last.Role, llm.RoleTool; got != want {
					t.Errorf("tool result role = %q, want %q", got, want)
				}
				if got, want := last.IsError, name != "Ordinary"; got != want {
					t.Errorf("tool result error = %t, want %t", got, want)
				}
			})
		})
	}
}

func TestTerminalToolMixedCalls(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"TerminalFirst", "TerminalLast", "TwoTerminal"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				terminal := newRunProbeTool()
				terminal.Name, terminal.Terminal = "finish", true
				ordinary := newRunProbeTool()
				calls := []llm.ToolCall{{
					ID:    "one",
					Name:  terminal.Name,
					Input: jsontext.Value(`{}`),
				}, {
					ID:    "two",
					Name:  ordinary.Name,
					Input: jsontext.Value(`{}`),
				}}
				if order == "TerminalLast" {
					slices.Reverse(calls)
				} else if order == "TwoTerminal" {
					calls[1].Name = terminal.Name
				}
				provider := &laneProvider{responses: []*llm.Response{{ToolCalls: calls, Message: assistantMsg("")}, laneTextResponse("continued")}}
				a := startLaneAgent(t, Params{Tools: []tools.Tool{terminal, ordinary}, HTTPClient: testClient(t, scriptHandler{complete: provider.respond})}).agent
				result, err := a.Chat(t.Context(), "select")
				if err != nil {
					t.Fatalf("Chat: %v", err)
				}
				if got, want := result.Outcome, TurnFinal; got != want {
					t.Errorf("outcome = %v, want %v", got, want)
				}
				if terminal.ran.Load() || ordinary.ran.Load() {
					t.Errorf("handlers ran = (%t, %t), want (false, false)", terminal.ran.Load(), ordinary.ran.Load())
				}
				synctest.Wait()
				messages := a.history
				if len(messages) < 3 {
					t.Fatalf("history = %#v, want two tool results before final reply", messages)
				}
				for i, message := range messages[len(messages)-3 : len(messages)-1] {
					if got, want := message.ToolID, calls[i].ID; got != want {
						t.Errorf("tool result %d ID = %q, want %q", i, got, want)
					}
					if got, want := message.Role == llm.RoleTool && message.IsError, true; got != want {
						t.Errorf("rejected tool result = %#v, want tool error", message)
					}
				}
			})
		})
	}
}

func TestTerminalToolCancelledDuringHandler(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		tool := &testTool{Name: "finish", Verb: "finish", Terminal: true, Schema: tools.Parameters{}, RunFunc: func(ctx context.Context, _ jsontext.Value) tools.Result {
			close(started)
			<-ctx.Done()
			return tools.Result{Output: "accepted"}
		}}
		provider := &laneProvider{responses: []*llm.Response{{ToolCalls: []llm.ToolCall{{
			ID:    "finish-call",
			Name:  "finish",
			Input: jsontext.Value(`{}`),
		}}, Message: assistantMsg("")}}}
		a := startLaneAgent(t, Params{Tools: []tools.Tool{tool}, HTTPClient: testClient(t, scriptHandler{complete: provider.respond})}).agent
		done := make(chan foregroundResult, 1)
		go func() {
			result, err := a.Chat(t.Context(), "select")
			done <- foregroundResult{turn: result, err: err}
		}()
		<-started
		if got, want := cancelTurnForTest(t, a), true; got != want {
			t.Fatalf("cancellation accepted = %t, want %t", got, want)
		}
		result := <-done
		if !errors.Is(result.err, errTurnCancelled) {
			t.Errorf("Chat error = %v, want %v", result.err, errTurnCancelled)
		}
		if result.turn != nil {
			t.Errorf("cancelled turn = %#v, want nil", result.turn)
		}
	})
}

func TestToolDefsForDeterministicSchema(t *testing.T) {
	t.Parallel()
	tool := tools.NewFunction(&tools.Definition{
		Name: "tool_ordered",
		Schema: tools.Parameters{Properties: map[string]tools.Property{
			"zeta": {Type: "array", Items: &tools.Property{Type: "object", Properties: map[string]tools.Property{
				"z": {Type: "boolean"},
				"a": {Type: "string"},
			}}},
			"alpha": {Type: "object", Properties: map[string]tools.Property{
				"z": {Type: "integer"},
				"a": {Type: "string"},
			}},
		}},
	}, nil)
	registered := []registeredTool{registerTool(tool)}
	const want = `{"type":"object","properties":{"alpha":{"type":"object","properties":{"a":{"type":"string"},"z":{"type":"integer"}}},"zeta":{"type":"array","items":{"type":"object","properties":{"a":{"type":"string"},"z":{"type":"boolean"}}}}},"additionalProperties":false}`
	for i := range 100 {
		defs := toolDefsFor(registered)
		if len(defs) != 1 {
			t.Fatalf("encode %d: got %d definitions, want 1", i, len(defs))
		}
		if got := string(defs[0].Schema); got != want {
			t.Errorf("encode %d: got schema %s, want %s", i, got, want)
		}
	}
}

func TestRegisteredToolsReachInferenceAndInvocation(t *testing.T) {
	t.Parallel()
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("Streaming%t", streaming), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					ran        []string
					configured []tools.Tool
					calls      []llm.ToolCall
				)
				for _, name := range []string{tools.ReadName, tools.WriteName, tools.BashName} {
					configured = append(configured, &testTool{
						Name: name, Schema: tools.Parameters{},
						RunFunc: func(context.Context, jsontext.Value) tools.Result {
							ran = append(ran, name)
							return tools.Result{Output: "executed"}
						},
					})
					input := jsontext.Value(`{}`)
					if name == tools.BashName {
						input = jsontext.Value(`{"command":"test"}`)
					}
					calls = append(calls, llm.ToolCall{
						ID:    name,
						Name:  name,
						Input: input,
					})
				}
				provider := &fakeProvider{responses: []*llm.Response{
					{ToolCalls: calls, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}},
					textResp("done"),
				}}
				a := newTestAgent(t, scriptHandler{complete: provider.respond}, configured)
				var (
					result *TurnResult
					err    error
				)
				if streaming {
					result, err = streamChat(t, a, "use registered tools")
				} else {
					result, err = a.Chat(t.Context(), "use registered tools")
				}
				if err != nil {
					t.Fatalf("Chat: %v", err)
				}
				if got, want := result.Text, "done"; got != want {
					t.Errorf("reply = %q, want %q", got, want)
				}
				want := []string{tools.ReadName, tools.WriteName, tools.BashName}
				if !slices.Equal(ran, want) {
					t.Errorf("invoked tools = %v, want %v", ran, want)
				}
				for i, request := range provider.requests {
					var names []string
					for _, tool := range request.Tools {
						names = append(names, tool.Name)
					}
					if !slices.Equal(names, want) {
						t.Errorf("request %d tools = %v, want %v", i, names, want)
					}
				}
			})
		})
	}
}

func TestRunningChildPreservesRequestPrefix(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &laneProvider{responses: []*llm.Response{
			nestedToolResponse(llm.ToolCall{
				ID:    "call",
				Name:  "probe",
				Input: jsontext.Value(`{}`),
			}),
			laneTextResponse("done"),
		}}
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{&testTool{Name: "probe"}}, newBTWJournal(t))
		chat := func(text string) {
			t.Helper()
			if _, err := a.Chat(t.Context(), text); err != nil {
				t.Fatal(err)
			}
		}
		func() {
			child := admitMessageChild(t, a, "review-id", "review")
			defer child.close(t)
			chat("check")
			chat("still running?")
		}()
		chat("finished?")

		requests := provider.Requests()
		if len(requests) != 4 {
			t.Fatalf("got %d requests, want 4", len(requests))
		}
		first, next := requests[0].Messages, requests[1].Messages
		if !strings.Contains(first[len(first)-1].Text, `"review"`) {
			t.Fatalf("missing running child in %v", first)
		}
		if len(next) != len(first)+2 || !reflect.DeepEqual(next[:len(first)], first) ||
			next[len(first)].Role != llm.RoleAssistant || next[len(first)+1].Role != llm.RoleTool {
			t.Errorf("want original input followed by assistant and tool result, got %+v", next)
		}
		third := requests[2].Messages
		if got := third[len(third)-1].Text; got != "still running?" {
			t.Errorf("unexpected reminder for unchanged children: %q", got)
		}
		last := requests[3].Messages
		if got := last[len(last)-1].Text; got != llm.YahHarness("Background subagents currently running: None.") {
			t.Errorf("missing empty child update, got %q", got)
		}
	})
}
