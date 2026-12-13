package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

type lifecycleContextPersister struct {
	recordingPersister
	snapshot        store.ContextSnapshot
	nextSeq         uint64
	active          uint64
	beginCalls      int
	endCalls        int
	snapshotEntered chan struct{}
	snapshotRelease chan struct{}
	endEntered      chan struct{}
	endRelease      chan struct{}
	snapshotErr     error
	beginErr        error
	endErr          error
	diagnosticErr   error
}

func newLifecycleContextPersister() *lifecycleContextPersister {
	suffix := []store.MessageRecord{
		{
			Seq:     2,
			Role:    llm.RoleUser,
			Message: llm.UserMessage("one"),
		},
		{
			Seq:     3,
			Role:    llm.RoleAssistant,
			Message: assistantMsg("two"),
		},
		{
			Seq:     4,
			Role:    llm.RoleUser,
			Message: llm.UserMessage("three"),
		},
		{
			Seq:     5,
			Role:    llm.RoleAssistant,
			Message: assistantMsg("four"),
		},
		{
			Seq:     6,
			Role:    llm.RoleUser,
			Message: llm.UserMessage("five"),
		},
		{
			Seq:     7,
			Role:    llm.RoleAssistant,
			Message: assistantMsg("six"),
		},
	}
	return &lifecycleContextPersister{nextSeq: 8, snapshot: store.ContextSnapshot{
		Projection: store.ContextProjection{
			StartSeq: 2,
			EndSeq:   7,
			Suffix:   suffix,
		},
	}}
}

func cloneLifecycleSnapshot(snapshot store.ContextSnapshot) *store.ContextSnapshot {
	clone := snapshot
	clone.Projection.Suffix = append([]store.MessageRecord(nil), snapshot.Projection.Suffix...)
	return &clone
}

func (p *lifecycleContextPersister) SnapshotContext() (*store.ContextSnapshot, error) {
	if p.snapshotErr != nil {
		return nil, p.snapshotErr
	}
	if p.snapshotEntered != nil {
		close(p.snapshotEntered)
		<-p.snapshotRelease
	}
	return cloneLifecycleSnapshot(p.snapshot), nil
}

func (p *lifecycleContextPersister) BeginContextCompaction(compactThrough uint64) (*store.ContextSnapshot, error) {
	p.beginCalls++
	if p.beginErr != nil {
		return nil, p.beginErr
	}
	if compactThrough == 0 {
		return nil, store.ErrStaleHead
	}
	p.active = p.nextSeq
	p.nextSeq++
	begun := cloneLifecycleSnapshot(p.snapshot)
	begun.StartSeq = p.active
	return begun, nil
}

func (p *lifecycleContextPersister) EndContextCompaction(start uint64, curator store.InferenceSettings, messages ...store.MessageInput) (*store.ContextSnapshot, error) {
	p.endCalls++
	if p.endErr != nil {
		return nil, p.endErr
	}
	if start != p.active {
		return nil, store.ErrStaleHead
	}
	if p.endEntered != nil {
		close(p.endEntered)
		<-p.endRelease
	}
	var suffix []store.MessageRecord
	for _, input := range messages {
		var message llm.Message
		if err := json.Unmarshal(input.Msg, &message); err != nil {
			return nil, err
		}
		suffix = append(suffix, store.MessageRecord{
			Seq:     p.nextSeq,
			Role:    input.Role,
			Msg:     input.Msg,
			Message: message,
		})
		p.nextSeq++
	}
	p.snapshot.Projection = store.ContextProjection{
		JournalPath: "/test/main.jsonl",
		StartSeq:    start,
		EndSeq:      p.nextSeq,
		Suffix:      append(suffix, p.snapshot.Projection.Suffix[len(p.snapshot.Projection.Suffix)-2:]...),
	}
	p.nextSeq++
	p.active = 0
	return cloneLifecycleSnapshot(p.snapshot), nil
}

func (p *lifecycleContextPersister) AppendDiagnostic(name string, data jsontext.Value) error {
	if p.diagnosticErr != nil {
		return p.diagnosticErr
	}
	return p.recordingPersister.AppendDiagnostic(name, data)
}

func (p *lifecycleContextPersister) AppendCompactionSetting(setting int) error {
	p.snapshot.CompactionOverride = new(setting)
	return nil
}

type lifecycleProvider struct {
	started   chan struct{}
	release   chan struct{}
	cancelled chan struct{}
	response  *llm.Response
	errs      []error
	calls     int
}

func (p *lifecycleProvider) respond(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
	p.calls++
	if p.started != nil {
		close(p.started)
	}
	if p.release != nil {
		select {
		case <-p.release:
		case <-ctx.Done():
			if p.cancelled != nil {
				close(p.cancelled)
			}
			return nil, context.Cause(ctx)
		}
	}
	if p.calls <= len(p.errs) && p.errs[p.calls-1] != nil {
		return nil, p.errs[p.calls-1]
	}
	return p.response, nil
}

func lifecycleTurnResponse() *llm.Response {
	return &llm.Response{
		Text:       "done",
		Message:    assistantMsg("done"),
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{In: 1, Out: 1},
	}
}

func lifecycleCompactionResponse() *llm.Response {
	const seed = "Objective: continue\nConstraints: preserve\nState: working\nDecisions: retain ordering\nNext: test\nOpen: none"
	return &llm.Response{
		Text:       seed,
		Message:    assistantMsg(seed),
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{In: 1, Out: 20},
	}
}

func newLifecycleOwner(t *testing.T, ordinary, curator http.Handler, persister *lifecycleContextPersister) *Agent {
	t.Helper()
	return newLifecycleOwnerWithSink(t, ordinary, curator, persister, nil)
}

func newLifecycleOwnerWithSink(t *testing.T, ordinary, curator http.Handler, persister *lifecycleContextPersister, sink func(Event)) *Agent {
	t.Helper()
	params := lifecycleOwnerParams(t, ordinary, curator, persister)
	params.Sink = sink
	return mustNew(t, &params)
}

func lifecycleOwnerParams(t *testing.T, ordinary, curator http.Handler, persister *lifecycleContextPersister) Params {
	t.Helper()
	model := *testModel
	model.ModelID = "ordinary"
	curatorModel := *testModel
	curatorModel.ModelID = "curator"
	curatorSettings := testInference(&curatorModel, "curate")
	curatorSettings.Effort = llm.EffortMedium
	params := testParams
	params.Inference = testInference(&model, "ordinary")
	params.Curator = curatorSettings
	params.HTTPClient = testClient(t, ordinary)
	setRoleClient(t, &params, curator, "curator")
	params.Persister = persister
	return params
}

func TestTurnTimeoutCancelsForegroundCompaction(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ordinary := scriptHandler{complete: func(context.Context, *llm.Request) (*llm.Response, error) {
			return nil, llm.ErrContextCapacity
		}}
		curator := &lifecycleProvider{
			response:  lifecycleCompactionResponse(),
			release:   make(chan struct{}),
			cancelled: make(chan struct{}),
		}
		params := lifecycleOwnerParams(t, ordinary, scriptHandler{complete: curator.respond}, newLifecycleContextPersister())
		params.TurnTimeout = time.Minute
		a := mustNew(t, &params)
		start := time.Now()
		if _, err := a.Chat(t.Context(), "capacity failure"); !errors.Is(err, errTurnTimeout) {
			t.Fatalf("Chat error = %v, want %v", err, errTurnTimeout)
		}
		if got, want := time.Since(start), time.Minute; got != want {
			t.Errorf("turn elapsed = %v, want %v", got, want)
		}
		<-curator.cancelled
	})
}

func TestFailedModelPreflightRemainsRequired(t *testing.T) {
	t.Parallel()
	errCurator := errors.New("curator failed")
	ordinary := &lifecycleProvider{response: lifecycleTurnResponse()}
	curator := &lifecycleProvider{
		response: lifecycleCompactionResponse(),
		errs:     []error{errCurator},
	}
	persister := newLifecycleContextPersister()
	persister.snapshot.Projection.Suffix[0].Message = llm.UserMessage(strings.Repeat("~^", 26_667))
	a := newLifecycleOwner(t, scriptHandler{complete: ordinary.respond}, scriptHandler{complete: curator.respond}, persister)
	if _, err := a.Chat(t.Context(), "measure before the model swap"); err != nil {
		t.Fatalf("Chat before model swap: %v", err)
	}

	model := *testModel
	model.ModelID = "ordinary"
	prompt := "ordinary"
	mutation := &journalMutation{
		model:        &model,
		provider:     a.provider,
		systemPrompt: &prompt,
		response:     make(chan journalCommit, 1),
	}
	if err := a.Ask(t.Context(), mutation); err != nil {
		t.Fatalf("arm model preflight: %v", err)
	}
	if result := <-mutation.response; result.err != nil {
		t.Fatalf("model mutation: %v", result.err)
	}

	if _, err := a.Chat(t.Context(), "first"); !errors.Is(err, ErrModelPreflight) {
		t.Errorf("first Chat error = %v, want %v", err, ErrModelPreflight)
	}
	if got, want := ordinary.calls, 1; got != want {
		t.Errorf("ordinary calls after failed preflight = %d, want %d", got, want)
	}
	result, err := a.Chat(t.Context(), "second")
	if err != nil {
		t.Fatalf("second Chat: %v", err)
	}
	if got, want := result.Text, "done"; got != want {
		t.Errorf("second Chat text = %q, want %q", got, want)
	}
	if got, want := curator.calls, 2; got != want {
		t.Errorf("curator calls = %d, want %d", got, want)
	}
	if got, want := ordinary.calls, 2; got != want {
		t.Errorf("ordinary calls = %d, want %d", got, want)
	}
}

func admitLifecycleCompaction(t *testing.T, a *Agent) *compactionOwnerRequest {
	t.Helper()
	request := &compactionOwnerRequest{
		request:    compactRequest{Kind: ContextAttemptCapacity, Force: true},
		background: true,
		response:   make(chan compactionResult, 1),
	}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("admit compaction: %v", err)
	}
	return request
}

func awaitLifecycleCompaction(t *testing.T, request *compactionOwnerRequest) {
	t.Helper()
	result := <-request.response
	if result.err != nil {
		t.Errorf("compaction error = %v, want nil", result.err)
	}
	if got, want := result.response.Outcome, ContextOutcomeCommitted; got != want {
		t.Errorf("compaction outcome = %v, want %v", got, want)
	}
}

func assertNoCompactionActuation(t *testing.T, events []ContextEvent, persister *lifecycleContextPersister, curator *lifecycleProvider) {
	t.Helper()
	if got, want := len(events), 0; got != want {
		t.Errorf("lifecycle events = %d, want %d", got, want)
	}
	if got, want := persister.beginCalls, 0; got != want {
		t.Errorf("begin calls = %d, want %d", got, want)
	}
	if got, want := persister.endCalls, 0; got != want {
		t.Errorf("end calls = %d, want %d", got, want)
	}
	if got, want := curator.calls, 0; got != want {
		t.Errorf("curator calls = %d, want %d", got, want)
	}
}

func TestBelowThresholdCompactionIsInvisible(t *testing.T) {
	t.Parallel()
	persister := newLifecycleContextPersister()
	curator := &lifecycleProvider{response: lifecycleCompactionResponse()}
	var events []ContextEvent
	params := lifecycleOwnerParams(t, scriptHandler{complete: (&lifecycleProvider{response: lifecycleTurnResponse()}).respond}, scriptHandler{complete: curator.respond}, persister)
	params.ID = "producer"
	params.Inference.Model.ModelID = llm.ORDeepSeekV41Flash.ModelID
	params.Models = testModels(t)
	params.Sink = func(event Event) {
		if event.Kind == EventContext {
			events = append(events, event.Context)
		}
	}
	a := mustNew(t, &params)

	committed := admitLifecycleCompaction(t, a)
	awaitLifecycleCompaction(t, committed)
	before := runtimeStatusForTest(t, a)
	if got, want := len(events), 2; got != want {
		t.Fatalf("eligible lifecycle events = %d, want %d", got, want)
	}
	for i, event := range events {
		if got, want := event.AgentID, "producer"; got != want {
			t.Errorf("event %d agent ID = %q, want %q", i, got, want)
		}
	}
	if got, want := events[0].Status, (CompactionStatus{Running: true}); got != want {
		t.Errorf("start status = %+v, want %+v", got, want)
	}
	if got, want := events[1].Status, (CompactionStatus{Outcome: ContextOutcomeCommitted}); got != want {
		t.Errorf("finish status = %+v, want %+v", got, want)
	}
	assertInvisible := func(label string) {
		t.Helper()
		status := runtimeStatusForTest(t, a)
		if got, want := status.Compaction, before.Compaction; got != want {
			t.Errorf("%s visible status = %+v, want %+v", label, got, want)
		}
		if got, want := status.Compactions, before.Compactions; got != want {
			t.Errorf("%s count = %d, want %d", label, got, want)
		}
		if got, want := len(events), 2; got != want {
			t.Errorf("%s lifecycle events = %d, want %d", label, got, want)
		}
		if got, want := curator.calls, 1; got != want {
			t.Errorf("%s curator calls = %d, want %d", label, got, want)
		}
		if got, want := persister.beginCalls, 1; got != want {
			t.Errorf("%s begin calls = %d, want %d", label, got, want)
		}
		if got, want := persister.endCalls, 1; got != want {
			t.Errorf("%s end calls = %d, want %d", label, got, want)
		}
	}

	response := make(chan compactionResult, 1)
	request := &compactionOwnerRequest{
		request:    compactRequest{Kind: ContextAttemptOpportunistic},
		background: true,
		response:   response,
	}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("admit opportunistic compaction: %v", err)
	}
	result := <-response
	if result.err != nil {
		t.Errorf("opportunistic compaction error = %v, want nil", result.err)
	}
	if got, want := result.response.Outcome, ContextOutcomeBelow; got != want {
		t.Errorf("opportunistic outcome = %q, want %q", got, want)
	}

	assertInvisible("below-threshold")

	suffix := persister.snapshot.Projection.Suffix
	persister.snapshot.Projection.Suffix = suffix[len(suffix)-1:]
	response = make(chan compactionResult, 1)
	request = &compactionOwnerRequest{
		request:  compactRequest{Kind: ContextAttemptCapacity, Force: true},
		response: response,
	}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("admit zero-retention compaction: %v", err)
	}
	result = <-response
	if result.err != nil {
		t.Errorf("zero-retention compaction error = %v, want nil", result.err)
	}
	if got, want := result.response.Outcome, ContextOutcomeBelow; got != want {
		t.Errorf("zero-retention outcome = %q, want %q", got, want)
	}
	assertInvisible("zero-retention")
}

func TestPreAdmissionCancellationIsInvisible(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		persister := newLifecycleContextPersister()
		curator := &lifecycleProvider{response: lifecycleCompactionResponse()}
		var events []ContextEvent
		a := newLifecycleOwnerWithSink(t, scriptHandler{complete: (&lifecycleProvider{response: lifecycleTurnResponse()}).respond}, scriptHandler{complete: curator.respond}, persister, func(event Event) {
			if event.Kind == EventContext {
				events = append(events, event.Context)
			}
		})
		persister.snapshotEntered = make(chan struct{})
		persister.snapshotRelease = make(chan struct{})

		compaction := admitLifecycleCompaction(t, a)
		<-persister.snapshotEntered
		if got := cancelLaneCompaction(t, a, context.Canceled); !got {
			t.Errorf("cancellation accepted = %t, want true", got)
		}
		select {
		case result := <-compaction.response:
			t.Errorf("compaction completed before preparation joined: %+v", result)
		default:
		}
		close(persister.snapshotRelease)
		result := <-compaction.response
		if !errors.Is(result.err, context.Canceled) {
			t.Errorf("compaction error = %v, want %v", result.err, context.Canceled)
		}
		if got, want := result.response.Outcome, ContextOutcomeCancelled; got != want {
			t.Errorf("compaction outcome = %q, want %q", got, want)
		}
		assertNoCompactionActuation(t, events, persister, curator)

		persister.snapshotEntered = nil
		persister.snapshotRelease = nil
		later := admitLifecycleCompaction(t, a)
		awaitLifecycleCompaction(t, later)
	})
}

func TestShutdownCancelsPreAdmissionCompactionInvisibly(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		persister := newLifecycleContextPersister()
		curator := &lifecycleProvider{response: lifecycleCompactionResponse()}
		var events []ContextEvent
		a := newLifecycleOwnerWithSink(t, scriptHandler{complete: (&lifecycleProvider{response: lifecycleTurnResponse()}).respond}, scriptHandler{complete: curator.respond}, persister, func(event Event) {
			if event.Kind == EventContext {
				events = append(events, event.Context)
			}
		})
		persister.snapshotEntered = make(chan struct{})
		persister.snapshotRelease = make(chan struct{})

		compaction := admitLifecycleCompaction(t, a)
		<-persister.snapshotEntered
		shutdown := &ShutdownRequest{
			Cancel:   true,
			Cause:    ErrClosed,
			Response: make(chan error, 1),
		}
		if err := a.Ask(t.Context(), shutdown); err != nil {
			t.Fatalf("admit shutdown: %v", err)
		}
		select {
		case err := <-shutdown.Response:
			t.Errorf("shutdown completed before preparation joined: %v", err)
		default:
		}
		close(persister.snapshotRelease)
		result := <-compaction.response
		if !errors.Is(result.err, ErrClosed) {
			t.Errorf("compaction error = %v, want %v", result.err, ErrClosed)
		}
		if got, want := result.response.Outcome, ContextOutcomeCancelled; got != want {
			t.Errorf("compaction outcome = %q, want %q", got, want)
		}
		if err := <-shutdown.Response; err != nil {
			t.Errorf("shutdown error = %v, want nil", err)
		}
		assertNoCompactionActuation(t, events, persister, curator)
	})
}

func TestShutdownCancelsActiveCompaction(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		curator := &lifecycleProvider{
			started:   make(chan struct{}),
			release:   make(chan struct{}),
			cancelled: make(chan struct{}),
		}
		a := newLifecycleOwner(t, scriptHandler{complete: (&lifecycleProvider{response: lifecycleTurnResponse()}).respond}, scriptHandler{complete: curator.respond}, newLifecycleContextPersister())
		compaction := admitLifecycleCompaction(t, a)
		<-curator.started
		shutdown := &ShutdownRequest{
			Cancel:   true,
			Cause:    ErrClosed,
			Response: make(chan error, 1),
		}
		if err := a.Ask(t.Context(), shutdown); err != nil {
			t.Fatalf("admit shutdown: %v", err)
		}
		<-curator.cancelled
		synctest.Wait()
		if result := <-compaction.response; !errors.Is(result.err, ErrClosed) {
			t.Errorf("compaction error = %v, want %v", result.err, ErrClosed)
		}
		if err := <-shutdown.Response; err != nil {
			t.Errorf("shutdown error = %v, want nil", err)
		}

	})
}

func TestCancelledActiveCompactionAllowsNextJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		persister := newLifecycleContextPersister()
		curator := &lifecycleProvider{
			started:   make(chan struct{}),
			release:   make(chan struct{}),
			cancelled: make(chan struct{}),
		}
		a := newLifecycleOwner(t, scriptHandler{complete: (&lifecycleProvider{response: lifecycleTurnResponse()}).respond}, scriptHandler{complete: curator.respond}, persister)
		first := admitLifecycleCompaction(t, a)
		<-curator.started
		if got := cancelLaneCompaction(t, a, context.Canceled); !got {
			t.Errorf("cancellation accepted = %t, want true", got)
		}
		<-curator.cancelled
		synctest.Wait()
		result := <-first.response
		if !errors.Is(result.err, context.Canceled) {
			t.Errorf("compaction error = %v, want %v", result.err, context.Canceled)
		}
		if got, want := result.response.Outcome, ContextOutcomeCancelled; got != want {
			t.Errorf("compaction outcome = %q, want %q", got, want)
		}
		if got, want := persister.endCalls, 0; got != want {
			t.Errorf("commits before retry = %d, want %d", got, want)
		}
		curator.started = nil
		curator.release = nil
		curator.response = lifecycleCompactionResponse()
		second := admitLifecycleCompaction(t, a)
		awaitLifecycleCompaction(t, second)
		if got, want := persister.endCalls, 1; got != want {
			t.Errorf("commits after retry = %d, want %d", got, want)
		}
	})
}

func TestCompactionCommitPrecedesLaterCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		persister := newLifecycleContextPersister()
		persister.endEntered = make(chan struct{})
		persister.endRelease = make(chan struct{})
		curator := &lifecycleProvider{response: lifecycleCompactionResponse()}
		a := newLifecycleOwner(t, scriptHandler{complete: (&lifecycleProvider{response: lifecycleTurnResponse()}).respond}, scriptHandler{complete: curator.respond}, persister)
		compaction := admitLifecycleCompaction(t, a)
		<-persister.endEntered
		shutdown := &ShutdownRequest{
			Cancel:   true,
			Cause:    ErrClosed,
			Response: make(chan error, 1),
		}
		delivered := make(chan error, 1)
		go func() { delivered <- a.Ask(t.Context(), shutdown) }()
		synctest.Wait()
		close(persister.endRelease)
		awaitLifecycleCompaction(t, compaction)
		if err := <-delivered; err != nil {
			t.Fatalf("admit shutdown: %v", err)
		}
		if err := <-shutdown.Response; err != nil {
			t.Errorf("shutdown error = %v, want nil", err)
		}
		if got, want := persister.endCalls, 1; got != want {
			t.Errorf("commits = %d, want %d", got, want)
		}
	})
}

func TestCapacityRecoveryFailureClassification(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		configure func(*lifecycleContextPersister)
		curator   *llm.Response
		want      error
	}{
		{
			name:      "Journal",
			configure: func(p *lifecycleContextPersister) { p.diagnosticErr = errTestDiskFull },
			want:      errTestDiskFull,
		},
		{
			name:      "Snapshot",
			configure: func(p *lifecycleContextPersister) { p.snapshotErr = os.ErrPermission },
			want:      os.ErrPermission,
		},
		{
			name:      "Begin",
			configure: func(p *lifecycleContextPersister) { p.beginErr = errTestDiskFull },
			want:      errTestDiskFull,
		},
		{
			name:      "End",
			configure: func(p *lifecycleContextPersister) { p.endErr = store.ErrStaleHead },
			want:      store.ErrStaleHead,
		},
		{name: "Planning", configure: func(p *lifecycleContextPersister) {
			p.snapshot.Projection.Suffix[0].Message = llm.UserMessage(strings.Repeat("~^", 100_000))
		}, want: ErrCompactionTooLarge},
		{
			name: "CuratorResponse",
			curator: &llm.Response{
				Text:       "invalid",
				Message:    assistantMsg("invalid"),
				StopReason: llm.StopEndTurn,
			},
			want: ErrCompactionInvalidResponse,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				persister := newLifecycleContextPersister()
				ordinary := scriptHandler{complete: func(context.Context, *llm.Request) (*llm.Response, error) {
					if tt.configure != nil {
						tt.configure(persister)
					}
					return nil, llm.ErrContextCapacity
				}}
				response := tt.curator
				if response == nil {
					response = lifecycleCompactionResponse()
				}
				curator := &lifecycleProvider{response: response}
				a := newLifecycleOwner(t, ordinary, scriptHandler{complete: curator.respond}, persister)
				_, err := a.Chat(t.Context(), "capacity failure")
				if !errors.Is(err, tt.want) {
					t.Errorf("Chat error = %v, want %v", err, tt.want)
				}
			})
		})
	}
}

func TestChildCompactionIgnoresHistoricalSettings(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		persister := newLifecycleContextPersister()
		persister.snapshot.CompactionOverride = new(100_000)
		curator := &lifecycleProvider{response: lifecycleCompactionResponse()}
		params := testParams
		params.ID = "child"
		params.Models = testModels(t)
		params.Catalog = stubCatalog()
		params.Persister = persister
		params.Curator = testInference(testModel, "curate")
		params.HTTPClient = testClient(t, scriptHandler{complete: curator.respond})
		params.Inference = testInference(testModel, "child")
		params.Inference.Model.ModelID = llm.ORDeepSeekV41Flash.ModelID
		params.Inference.Model.Compaction = 65_000
		a, err := New(t.Context(), &params)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		assertSetting := func(stage string) {
			t.Helper()
			if got, want := a.InitialRuntimeStatus().CompactionSetting, 262_144; got == nil || *got != want {
				t.Errorf("%s setting = %v, want token count %d", stage, got, want)
			}
		}
		assertSetting("Construction")
		raw, err := json.Marshal(llm.UserMessage("new message"))
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		mutation := &journalMutation{messages: []store.MessageInput{{Role: llm.RoleUser, Msg: raw}}, response: make(chan journalCommit, 1)}
		a.applyJournalMutation(mutation)
		if err := (<-mutation.response).err; err != nil {
			t.Fatalf("append message: %v", err)
		}
		assertSetting("Append")
		admission := compactionAdmission{
			request:    compactRequest{Kind: ContextAttemptCapacity, Force: true},
			view:       a.view,
			threshold:  a.compactionThreshold(),
			invocation: a.newTurnInput(),
			persister:  persister,
			curator:    *a.curator,
		}
		preparation := prepareCompaction(t.Context(), admission)
		if !preparation.ready {
			t.Fatalf("prepare ready = %t, want true: %v", preparation.ready, preparation.result.err)
		}
		begun, err := persister.BeginContextCompaction(preparation.compactThroughSeq)
		if err != nil {
			t.Fatalf("BeginContextCompaction: %v", err)
		}
		finished := executeCompaction(t.Context(), a, preparation, begun)
		if finished.result.err != nil {
			t.Fatalf("executeCompaction: %v", finished.result.err)
		}
		result := a.commitCompaction(t.Context(), finished)
		if result.err != nil {
			t.Fatalf("commitCompaction: %v", result.err)
		}
		a.view = result.view
		assertSetting("Compaction")
		resumed := mustNew(t, &params)
		response := make(chan error, 1)
		if err := resumed.Ask(t.Context(), &CompactionSettingRequest{Setting: 15_000, Response: response}); err != nil {
			t.Fatalf("Ask compaction setting: %v", err)
		}
		if err := <-response; !errors.Is(err, ErrCompactionImmutable) {
			t.Errorf("child setting error = %v, want %v", err, ErrCompactionImmutable)
		}
		if got, want := runtimeStatusForTest(t, resumed).CompactionSetting, 262_144; got == nil || *got != want {
			t.Errorf("resumed child setting = %v, want token count %d", got, want)
		}
	})
}

func TestMainCompactionUsesActiveModelAcrossSwapAndResume(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		inference := laneInference("baseline prompt")
		baseline := store.RuntimeBaseline{
			Inference: *inference,
		}
		journal, err := journals.CreateMain(testSessionID, baseline)
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		models := laneModels(t)
		a := startLaneAgent(t, Params{
			SessionID: testSessionID,
			Inference: inference,
			Models:    models,
			Persister: journal,
		}).agent
		const smallDefault, largeDefault = 32_000, 250_000
		largeModel := llm.OCGLM53
		assertState := func(stage, liveModel string, liveThreshold, resumedThreshold int, override *int) {
			t.Helper()
			live := runtimeStatusForTest(t, a)
			if got := live.Model.ModelID; got != liveModel {
				t.Errorf("%s live model = %q, want %q", stage, got, liveModel)
			}
			assertCompactionThreshold(t, stage+" live", live.CompactionSetting, liveThreshold)
			reopened, err := journals.OpenMain(testSessionID)
			if err != nil {
				t.Fatalf("OpenMain: %v", err)
			}
			snapshot, err := reopened.SnapshotContext()
			if err != nil {
				t.Fatalf("SnapshotContext: %v", err)
			}
			if got := snapshot.CompactionOverride; (got == nil) != (override == nil) {
				t.Errorf("%s journal has override = %t, want %t", stage, got != nil, override != nil)
			} else if got != nil && *got != *override {
				t.Errorf("%s journal override = %d, want %d tokens", stage, *got, *override)
			}
			replay, err := reopened.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			resumed, _, err := Resume(ResumeParams{Replay: replay, Models: models})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			resumedAgent, err := New(t.Context(), &Params{
				SessionID: testSessionID,
				Inference: &resumed.Inference,
				Models:    models,
				Catalog:   stubCatalog(),
				Persister: reopened,
			})
			if err != nil {
				t.Fatalf("New resumed: %v", err)
			}
			status := resumedAgent.InitialRuntimeStatus()
			if got, want := status.Model.ModelID, inference.Model.ModelID; got != want {
				t.Errorf("%s resumed model = %q, want baseline %q", stage, got, want)
			}
			if got, want := status.Model.ContextWindow, 128_000; got != want {
				t.Errorf("%s resumed window = %d, want %d tokens", stage, got, want)
			}
			assertCompactionThreshold(t, stage+" resumed", status.CompactionSetting, resumedThreshold)
		}
		reply := func(setting int) error {
			t.Helper()
			response := make(chan error, 1)
			if err := a.Ask(t.Context(), &CompactionSettingRequest{Setting: setting, Response: response}); err != nil {
				t.Fatalf("Ask compaction: %v", err)
			}
			return <-response
		}
		set := func(setting int) {
			t.Helper()
			if err := reply(setting); err != nil {
				t.Fatalf("set compaction to %d: %v", setting, err)
			}
		}
		assertState("Startup", inference.Model.ModelID, smallDefault, smallDefault, nil)
		set(0)
		assertState("BeforeSwap", inference.Model.ModelID, 0, 0, new(0))

		response := make(chan error, 1)
		if err := a.Ask(t.Context(), &ModelSwapRequest{Model: largeModel, Response: response}); err != nil {
			t.Fatalf("Ask model swap: %v", err)
		}
		if err := <-response; err != nil {
			t.Fatalf("model swap: %v", err)
		}
		assertState("AfterSwap", largeModel.ModelID, largeDefault, smallDefault, nil)
		set(-1)
		assertState("Negative", largeModel.ModelID, -1, -1, new(-1))
		set(0)
		assertState("Zero", largeModel.ModelID, 0, 0, new(0))
		cutoff := largeModel.ContextWindow
		if err := reply(cutoff); !errors.Is(err, ErrInvalidCompactionSetting) {
			t.Errorf("set compaction to %d: error = %v, want %v", cutoff, err, ErrInvalidCompactionSetting)
		}
		set(cutoff - 1)
		assertState("Positive", largeModel.ModelID, cutoff-1, cutoff-1, new(cutoff-1))
	})
}

func assertCompactionThreshold(t *testing.T, stage string, got *int, want int) {
	t.Helper()
	if got == nil {
		t.Errorf("%s threshold = nil, want %d tokens", stage, want)
	} else if *got != want {
		t.Errorf("%s threshold = %d, want %d tokens", stage, *got, want)
	}
}

func TestBackgroundCompactionPreservesMainSettingChanges(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		model *llm.Model
		want  int
	}{
		{name: "Override", want: 0},
		{
			name:  "ModelSwitch",
			model: llm.CodexGPT56Luna,
			want:  125_000,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				journal := newLaneCompactionJournal(t, strings.Repeat(" x", 36_000))
				curator := &lifecycleProvider{
					started:  make(chan struct{}),
					release:  make(chan struct{}),
					response: lifecycleCompactionResponse(),
				}
				a := startLaneAgent(t, Params{
					SessionID:      testSessionID,
					Inference:      testInference(testModel, "system"),
					Curator:        laneInference("curator"),
					Persister:      journal,
					StandingPolicy: "",
					HTTPClient: testClient(t, &fixtureRouter{
						primary: scriptHandler{complete: (&lifecycleProvider{response: lifecycleTurnResponse()}).respond},
						curator: scriptHandler{complete: curator.respond},
					}),
				}).agent
				if got, want := runtimeStatusForTest(t, a).CompactionSetting, testModel.Compaction; got == nil || *got != want {
					t.Fatalf("initial setting = %v, want token count %d", got, want)
				}
				compaction := &compactionOwnerRequest{
					request:    compactRequest{Kind: ContextAttemptOpportunistic, measurement: compactionMeasurement{input: 36_000}},
					background: true,
					response:   make(chan compactionResult, 1),
				}
				if err := a.Ask(t.Context(), compaction); err != nil {
					t.Fatalf("admit compaction: %v", err)
				}
				<-curator.started
				response := make(chan error, 1)
				var request any = &CompactionSettingRequest{Setting: tt.want, Response: response}
				if tt.model != nil {
					request = &ModelSwapRequest{Model: tt.model, Response: response}
				}
				if err := a.Ask(t.Context(), request); err != nil {
					t.Fatalf("Ask setting change: %v", err)
				}
				if err := <-response; err != nil {
					t.Fatalf("setting change: %v", err)
				}
				if got := runtimeStatusForTest(t, a).CompactionSetting; got == nil || *got != tt.want {
					t.Errorf("setting during compaction = %v, want token count %d", got, tt.want)
				}
				close(curator.release)
				awaitLifecycleCompaction(t, compaction)
				if got := runtimeStatusForTest(t, a).CompactionSetting; got == nil || *got != tt.want {
					t.Errorf("setting after compaction = %v, want token count %d", got, tt.want)
				}
				snapshot, err := journal.SnapshotContext()
				if err != nil {
					t.Fatalf("SnapshotContext: %v", err)
				}
				if got := snapshot.CompactionOverride; tt.model != nil {
					if got != nil {
						t.Errorf("journal has override after swap = true, want false")
					}
				} else if got == nil || *got != tt.want {
					t.Errorf("journal override = %v, want %d tokens", got, tt.want)
				}
			})
		})
	}
}

func TestOpportunisticCompactionUsesMeasuredInput(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		defaultSetting int
		input          int
		config         uint64
		override       *int
		force          bool
		want           ContextOutcome
		calls          int
	}{
		{name: "DifferentConfig", defaultSetting: 20_000, input: 22_000, config: 1, want: ContextOutcomeBelow},
		{name: "MissingUsage", defaultSetting: 20_000, want: ContextOutcomeBelow},
		{name: "Unset", input: 22_000, want: ContextOutcomeBelow},
		{
			name:  "ForcedWithoutDefault",
			force: true,
			want:  ContextOutcomeCommitted,
			calls: 1,
		},
		{
			name:           "JustBelowThreshold",
			input:          29_999,
			defaultSetting: 30_000,
			want:           ContextOutcomeBelow,
		},
		{
			name:           "DefaultBelowOrdinary",
			input:          22_000,
			defaultSetting: 20_000,
			want:           ContextOutcomeCommitted,
			calls:          1,
		},
		{
			name:           "ExplicitZero",
			input:          22_000,
			defaultSetting: 30_000,
			override:       new(0),
			want:           ContextOutcomeCommitted,
			calls:          1,
		},
		{
			name:           "Negative",
			input:          22_000,
			defaultSetting: 30_000,
			override:       new(-1),
			want:           ContextOutcomeCommitted,
			calls:          1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			persister := newLifecycleContextPersister()
			persister.snapshot.Projection.Suffix[0].Message = llm.UserMessage(strings.Repeat(" x", 22_000))
			curator := &lifecycleProvider{response: lifecycleCompactionResponse()}
			params := lifecycleOwnerParams(t, scriptHandler{complete: (&lifecycleProvider{response: lifecycleTurnResponse()}).respond}, scriptHandler{complete: curator.respond}, persister)
			params.Inference.Model.Compaction = test.defaultSetting
			persister.snapshot.CompactionOverride = test.override
			// The curator prompt alone exceeds the larger threshold. It
			// is not an ordinary input.
			params.Curator.SystemPrompt += strings.Repeat(" x", 32_000)
			a := mustNew(t, &params)
			kind := ContextAttemptOpportunistic
			if test.force {
				kind = ContextAttemptCapacity
			}
			request := &compactionOwnerRequest{
				request: compactRequest{
					Kind:        kind,
					Force:       test.force,
					measurement: compactionMeasurement{input: test.input, config: test.config, endSeq: persister.snapshot.Projection.EndSeq},
				},
				response: make(chan compactionResult, 1),
			}
			if err := a.Ask(t.Context(), request); err != nil {
				t.Fatalf("admit compaction: %v", err)
			}
			result := <-request.response
			if result.err != nil {
				t.Fatalf("compaction: %v", result.err)
			}
			if got := result.response.Outcome; got != test.want {
				t.Errorf("outcome = %v, want %v", got, test.want)
			}
			if got := curator.calls; got != test.calls {
				t.Errorf("curator calls = %d, want %d", got, test.calls)
			}
		})
	}
}
