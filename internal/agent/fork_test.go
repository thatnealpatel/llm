package agent

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"uuid"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func TestForkRejectsInferenceAndFinalCommit(t *testing.T) {
	t.Parallel()
	for _, final := range []bool{false, true} {
		name := "Inference"
		if final {
			name = "FinalCommit"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &drainGateProvider{started: make(chan struct{}), release: make(chan struct{})}
				persister := &blockingFinalPersister{entered: make(chan struct{}), release: make(chan struct{})}
				if final {
					close(provider.release)
				} else {
					close(persister.release)
				}
				a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil, persister)
				done := make(chan error, 1)
				go func() { _, err := a.Chat(t.Context(), "complete"); done <- err }()
				if final {
					<-persister.entered
				} else {
					<-provider.started
				}
				synctest.Wait()
				if _, err := a.Fork(t.Context()); !errors.Is(err, ErrAdmissionBusy) {
					t.Errorf("Fork error = %v, want %v", err, ErrAdmissionBusy)
				}
				if final {
					close(persister.release)
				} else {
					close(provider.release)
				}
				if err := <-done; err != nil {
					t.Errorf("Chat: %v", err)
				}
			})
		})
	}
}

func TestForkRejectsActiveTool(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		tool := &testTool{Name: "echo", Description: "gated tool", Verb: "echo", Schema: tools.Parameters{}, RunFunc: func(context.Context, jsontext.Value) tools.Result {
			close(entered)
			<-release
			return tools.Result{Output: "complete"}
		}}
		a := newTestAgent(t, scriptHandler{complete: toolLoopProvider().respond}, []tools.Tool{tool})
		done := make(chan error, 1)
		go func() { _, err := a.Chat(t.Context(), "execute"); done <- err }()
		<-entered
		synctest.Wait()
		if _, err := a.Fork(t.Context()); !errors.Is(err, ErrAdmissionBusy) {
			t.Errorf("Fork error = %v, want %v", err, ErrAdmissionBusy)
		}
		close(release)
		if err := <-done; err != nil {
			t.Errorf("Chat: %v", err)
		}
	})
}

func TestForkRejectsReservedDescendantAndDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := newTestAgent(t, scriptHandler{complete: (&fakeProvider{responses: []*llm.Response{textResp("ready")}}).respond}, nil)
		release, err := a.reserveSubagent(t.Context())
		if err != nil {
			t.Fatalf("reserveSubagent: %v", err)
		}
		synctest.Wait()
		if _, err := a.Fork(t.Context()); !errors.Is(err, ErrAdmissionBusy) {
			t.Errorf("reserved Fork error = %v, want %v", err, ErrAdmissionBusy)
		}
		release()
		depositTestMessage(t, a, BusMessage{Role: llm.RoleSystem, Content: "undelivered"})
		synctest.Wait()
		if _, err := a.Fork(t.Context()); !errors.Is(err, ErrAdmissionBusy) {
			t.Errorf("delivery Fork error = %v, want %v", err, ErrAdmissionBusy)
		}
	})
}

func TestForkCancellationAndShutdownBeforeDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal, before := newFinalOrderingJournal(t)
		running := startLaneAgent(t, Params{
			SessionID: testSessionID,
			Settings:  &store.Runtime{Inference: *testInference(testModel, "system")},
			Persister: journal,
		})
		a := running.agent
		query := &lifecycleSnapshotRequest{Response: make(chan LifecycleSnapshot)}
		if err := a.Ask(t.Context(), query); err != nil {
			t.Fatalf("Ask lifecycle: %v", err)
		}
		release := sync.OnceFunc(func() { <-query.Response })
		defer release()
		synctest.Wait()

		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		forked := make(chan forkResult, 1)
		go func() {
			id, err := a.Fork(ctx)
			forked <- forkResult{session: id, err: err}
		}()
		synctest.Wait()
		if got, want := len(forked), 0; got != want {
			t.Errorf("Fork replies before cancellation = %d, want %d", got, want)
		}
		cancel(errTurnCancelled)
		result := <-forked
		if !errors.Is(result.err, errTurnCancelled) {
			t.Errorf("waiting Fork error = %v, want %v", result.err, errTurnCancelled)
		}
		if got, want := result.session, ""; got != want {
			t.Errorf("canceled Fork session = %q, want %q", got, want)
		}
		if _, err := a.Fork(ctx); !errors.Is(err, errTurnCancelled) {
			t.Errorf("pre-canceled Fork error = %v, want %v", err, errTurnCancelled)
		}
		release()
		running.stop(t, false)
		if _, err := a.Fork(t.Context()); !errors.Is(err, ErrClosed) {
			t.Errorf("closed Fork error = %v, want %v", err, ErrClosed)
		}
		after, err := journal.Records()
		if err != nil {
			t.Fatalf("Records: %v", err)
		}
		if !reflect.DeepEqual(after, before) {
			t.Errorf("source records = %#v, want unchanged %#v", after, before)
		}
	})
}

func TestRewindRejectsPendingInput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal, before := newFinalOrderingJournal(t)
		a := startLaneAgent(t, Params{
			SessionID: testSessionID,
			Settings:  &store.Runtime{Inference: *testInference(testModel, "system")},
			Persister: journal,
		}).agent
		depositTestMessage(t, a, BusMessage{Role: llm.RoleSystem, Content: "undelivered"})
		synctest.Wait()
		if err := a.Rewind(t.Context(), 1); !errors.Is(err, ErrAdmissionBusy) {
			t.Errorf("Rewind error = %v, want %v", err, ErrAdmissionBusy)
		}
		after, err := journal.Records()
		if err != nil {
			t.Fatalf("Records: %v", err)
		}
		if !reflect.DeepEqual(after, before) {
			t.Errorf("records after rejected rewind = %#v, want unchanged %#v", after, before)
		}
	})
}

func TestForkCapturesConfigurationAndKeepsSourceUsable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		inference := laneInference("launch prompt")
		journal, err := journals.CreateMain(testSessionID, store.Runtime{Inference: *inference})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		arm := make(chan struct{}, 1)
		entered, releaseGate := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseGate) })
		defer release()
		a := mustNewConfigured(t, &Params{
			SessionID: testSessionID,
			Settings:  &store.Runtime{Inference: *inference},
			Persister: journal,
			Models:    laneModels(t),
		}, nil, func(a *Agent) {
			a.provider = &forkStatusProvider{Provider: a.provider, beforeSampling: func() {
				select {
				case <-arm:
					close(entered)
					<-releaseGate
				default:
				}
			}}
		})
		edited := "exact edited prompt with historical " + testSessionID
		request := &SystemPromptRequest{Prompt: edited, Response: make(chan error, 1)}
		if err := a.Ask(t.Context(), request); err != nil {
			t.Fatalf("Ask prompt: %v", err)
		}
		if err := <-request.Response; err != nil {
			t.Fatalf("prompt response: %v", err)
		}
		const input = "source history"
		if _, err := a.Chat(t.Context(), input); err != nil {
			t.Fatalf("initial Chat: %v", err)
		}
		// A final Chat may leave an
		// opportunistic compaction check in
		// flight.
		synctest.Wait()
		if state := lifecycleForTest(t, a); !state.LatestFinal || state.Working || state.PendingWork {
			t.Fatalf("source lifecycle = %+v, want a final turn and no pending work", state)
		}
		// Fork also reads Sampling; gate only the poll.
		arm <- struct{}{}
		query := &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
		if err := a.Ask(t.Context(), query); err != nil {
			t.Fatalf("Ask runtime status: %v", err)
		}
		select {
		case <-entered:
		case <-query.Response:
			t.Fatal("runtime status replied without entering the sampling gate")
		}
		forked := make(chan forkResult, 1)
		go func() {
			id, err := a.Fork(t.Context())
			forked <- forkResult{session: id, err: err}
		}()
		synctest.Wait()
		select {
		case result := <-forked:
			t.Fatalf("Fork while runtime status is in flight = (%q, %v), want it to wait", result.session, result.err)
		default:
		}
		release()
		if got, want := (<-query.Response).SystemPrompt, edited; got != want {
			t.Errorf("polled prompt = %q, want %q", got, want)
		}
		result := <-forked
		id, err := result.session, result.err
		if err != nil {
			t.Fatalf("Fork: %v", err)
		}
		fork, err := journals.OpenMain(id)
		if err != nil {
			t.Fatalf("OpenMain: %v", err)
		}
		rep, err := fork.Replay()
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}
		history := []llm.Message{llm.UserMessage(input), assistantMsg("done")}
		if got, want := len(rep.Messages), len(history); got < want {
			t.Fatalf("fork replay has %d messages, want at least %d", got, want)
		}
		for i, want := range history {
			if got := rep.Messages[i].Message; !reflect.DeepEqual(got, want) {
				t.Errorf("fork replay message %d = %#v, want %#v", i, got, want)
			}
		}
		baseline, parts, err := Resume(ResumeParams{
			Replay: rep,
			Models: laneModels(t),
		})
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if got, want := baseline.Inference.SystemPrompt, edited; got != want {
			t.Errorf("resumed prompt = %q, want %q", got, want)
		}
		if got, want := parts.String(), edited; got != want {
			t.Errorf("prompt parts = %q, want %q", got, want)
		}
		branched := *baseline
		branched.Inference.SystemPrompt = "branch edit"
		if _, err := fork.CommitRuntime(&branched, ""); err != nil {
			t.Fatalf("branch prompt: %v", err)
		}
		if got, want := runtimeStatusForTest(t, a).SystemPrompt, edited; got != want {
			t.Errorf("source prompt = %q, want %q", got, want)
		}
		continued, err := a.Chat(t.Context(), "continue original")
		if err != nil || continued == nil {
			t.Fatalf("source Chat = (%+v, %v), want a completed turn", continued, err)
		}
		if got, want := continued.Outcome, TurnFinal; got != want {
			t.Errorf("source Chat outcome = %v, want %v", got, want)
		}
		rep, err = fork.Replay()
		if err != nil {
			t.Fatalf("replay edited fork: %v", err)
		}
		baseline, _, err = Resume(ResumeParams{Replay: rep, Models: laneModels(t)})
		if err != nil {
			t.Fatalf("resume edited fork: %v", err)
		}
		if got, want := baseline.Inference.SystemPrompt, "branch edit"; got != want {
			t.Errorf("later prompt = %q, want %q", got, want)
		}
		if err := fork.Rewind(rep.RewindCuts[0]); err != nil {
			t.Fatalf("rewind fork: %v", err)
		}
		rep, err = fork.Replay()
		if err != nil {
			t.Fatalf("replay rewound fork: %v", err)
		}
		rewound, _, err := Resume(ResumeParams{Replay: rep, Models: laneModels(t)})
		if err != nil {
			t.Fatalf("resume rewound fork: %v", err)
		}
		if rewound.PromptPolicy != "" || rewound.Inference.SystemPrompt == edited {
			t.Errorf("rewound fork resume = (%q, %q), want guided current guidance", rewound.PromptPolicy, rewound.Inference.SystemPrompt)
		}
	})
}

type forkStatusProvider struct {
	llm.Provider
	beforeSampling func()
}

func (p *forkStatusProvider) Sampling() llm.Sampling {
	p.beforeSampling()
	return p.Provider.Sampling()
}

func (*forkStatusProvider) Complete(context.Context, *llm.Request) (*llm.Response, error) {
	return laneTextResponse("done"), nil
}

func TestForkRetainsOnlyExplicitCompactionOverride(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		inference := laneInference("baseline prompt")
		journal, err := journals.CreateMain(testSessionID, store.Runtime{Inference: *inference})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		models := laneModels(t)
		source := startLaneAgent(t, Params{
			SessionID: testSessionID,
			Settings:  &store.Runtime{Inference: *inference},
			Models:    models,
			Persister: journal,
		}).agent
		response := make(chan error, 1)
		swap := func(a *Agent, model *llm.Model) {
			t.Helper()
			if err := a.Ask(t.Context(), &ModelSwapRequest{Model: model, Response: response}); err != nil {
				t.Fatalf("Ask model swap: %v", err)
			}
			if err := <-response; err != nil {
				t.Fatalf("swap to %s: %v", model.ModelID, err)
			}
		}
		resumeBranch := func(id string, fork *store.Journal, replay *store.Replay) *laneRunningAgent {
			t.Helper()
			baseline, _, err := Resume(ResumeParams{Replay: replay, Models: models})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			return startLaneAgent(t, Params{
				SessionID: id,
				Settings:  baseline,
				Models:    models,
				Persister: fork,
			})
		}
		assertBranch := func(stage string, from *Agent, model *llm.Model, override *int, threshold int) *laneRunningAgent {
			t.Helper()
			synctest.Wait()
			id, err := from.Fork(t.Context())
			if err != nil {
				t.Fatalf("%s Fork: %v", stage, err)
			}
			fork, err := journals.OpenMain(id)
			if err != nil {
				t.Fatalf("%s OpenMain: %v", stage, err)
			}
			replay, err := fork.Replay()
			if err != nil {
				t.Fatalf("%s Replay: %v", stage, err)
			}
			if got := replay.Runtime.CompactionOverride; (got == nil) != (override == nil) {
				t.Errorf("%s fork runtime has override = %t, want %t", stage, got != nil, override != nil)
			} else if got != nil && *got != *override {
				t.Errorf("%s fork runtime override = %d, want %d tokens", stage, *got, *override)
			}
			branch := resumeBranch(id, fork, replay)
			status := runtimeStatusForTest(t, branch.agent)
			if got, want := status.Model.ModelID, model.ModelID; got != want {
				t.Errorf("%s fork model = %q, want %q", stage, got, want)
			}
			assertCompactionThreshold(t, stage, status.CompactionSetting, threshold)
			return branch
		}

		model := llm.OCGLM53
		swap(source, model)
		assertBranch("ModelDefault", source, model, nil, 250_000)
		var branch *laneRunningAgent
		for _, test := range []struct {
			name     string
			override int
		}{
			{name: "ExplicitPositive", override: 18_000},
			{name: "ExplicitZero", override: 0},
			{name: "Negative", override: -1},
		} {
			if err := source.Ask(t.Context(), &CompactionSettingRequest{Setting: test.override, Response: response}); err != nil {
				t.Fatalf("%s Ask compaction setting: %v", test.name, err)
			}
			if err := <-response; err != nil {
				t.Fatalf("%s set compaction: %v", test.name, err)
			}
			branch = assertBranch(test.name, source, model, &test.override, test.override)
		}

		smaller := llm.PIUltramarine1Flash
		swap(branch.agent, smaller)
		branch.stop(t, false)
		id := branch.agent.session
		fork, err := journals.OpenMain(id)
		if err != nil {
			t.Fatalf("open swapped fork: %v", err)
		}
		replay, err := fork.Replay()
		if err != nil {
			t.Fatalf("replay swapped fork: %v", err)
		}
		resumedBranch := resumeBranch(id, fork, replay).agent
		status := runtimeStatusForTest(t, resumedBranch)
		if got, want := status.Model.ModelID, smaller.ModelID; got != want {
			t.Errorf("resumed fork model = %q, want %q", got, want)
		}
		assertCompactionThreshold(t, "ResumedForkAfterSwap", status.CompactionSetting, 32_768)
		assertBranch("ForkOfSwappedFork", resumedBranch, smaller, nil, 32_768)
	})
}

func TestForkAnnouncementLifecycle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		inference := laneInference("system")
		journal, err := journals.CreateMain(testSessionID, store.Runtime{Inference: *inference})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		provider := &laneProvider{}
		client := testClient(t, scriptHandler{complete: provider.respond})
		source := startLaneAgent(t, Params{
			SessionID:  testSessionID,
			Settings:   &store.Runtime{Inference: *inference},
			Persister:  journal,
			HTTPClient: client,
		}).agent
		if _, err := source.Chat(t.Context(), "source history"); err != nil {
			t.Fatalf("source Chat: %v", err)
		}
		sourceHistory := []llm.Message{llm.UserMessage("source history"), {Role: llm.RoleAssistant, Text: "done"}}
		history := slices.Clone(sourceHistory)
		notice := llm.Message{Role: llm.RoleSystem, Text: llm.YahHarness("This session is a fork. Conversation and dispatch journals were copied, but live operations and the contents of caller directories were not. Tools are rebuilt on resume. Explicitly resuming a hosted child uses its recorded directory on this host.")}
		parent := source
		for generation := range 2 {
			synctest.Wait()
			before := len(provider.Requests())
			id, err := parent.Fork(t.Context())
			if err != nil {
				t.Fatalf("Fork: %v", err)
			}
			history = append(history, notice)
			childJournal, err := journals.OpenMain(id)
			if err != nil {
				t.Fatalf("OpenMain: %v", err)
			}
			replay, err := childJournal.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			var messages []llm.Message
			for _, message := range replay.Messages {
				messages = append(messages, message.Message)
			}
			if got, want := messages, history; !reflect.DeepEqual(got, want) {
				t.Errorf("generation %d replay before child input = %#v, want %#v", generation, got, want)
			}
			baseline, _, err := Resume(ResumeParams{Replay: replay, Models: laneModels(t)})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			child := startLaneAgent(t, Params{
				SessionID:  id,
				Settings:   baseline,
				Persister:  childJournal,
				HTTPClient: client,
			}).agent
			synctest.Wait()
			if got, want := len(provider.Requests()), before; got != want {
				t.Fatalf("requests after fork and resume = %d, want %d", got, want)
			}
			for _, input := range []string{"first child message", "next child message"} {
				history = append(history, llm.UserMessage(input))
				if _, err := child.Chat(t.Context(), input); err != nil {
					t.Fatalf("child Chat: %v", err)
				}
				requests := provider.Requests()
				want := []llm.Message{llm.UserMessage(child.harnessContext)}
				for _, message := range history {
					if message.Text == notice.Text {
						message.Role = llm.RoleUser
					}
					want = append(want, message)
				}
				if got := requests[len(requests)-1].Messages; !reflect.DeepEqual(got, want) {
					t.Errorf("generation %d %s request = %#v, want %#v", generation, input, got, want)
				}
				history = append(history, llm.Message{Role: llm.RoleAssistant, Text: "done"})
			}
			parent = child
		}
		if _, err := source.Chat(t.Context(), "continue source"); err != nil {
			t.Fatalf("source Chat after forks: %v", err)
		}
		requests := provider.Requests()
		want := append([]llm.Message{llm.UserMessage(source.harnessContext)}, sourceHistory...)
		want = append(want, llm.UserMessage("continue source"))
		if got := requests[len(requests)-1].Messages; !reflect.DeepEqual(got, want) {
			t.Errorf("source request after forks = %#v, want %#v", got, want)
		}
		replay, err := journal.Replay()
		if err != nil {
			t.Fatalf("source Replay: %v", err)
		}
		for _, record := range replay.Records {
			if record.Announcement != "" {
				t.Errorf("source has fork announcement at sequence %d, want none", record.Seq)
			}
		}
	})
}

func TestRuntimeRestoredFromActiveJournal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		models := laneModels(t)
		provider := &laneProvider{}
		client := testClient(t, scriptHandler{complete: provider.respond})
		journal, err := journals.CreateMain(testSessionID, store.Runtime{Inference: *laneInference("")})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		start := func(id string, j *store.Journal) *Agent {
			t.Helper()
			replay, err := j.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			baseline, _, err := Resume(ResumeParams{Replay: replay, Models: models})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			return startLaneAgent(t, Params{
				SessionID:  id,
				Settings:   baseline,
				Persister:  j,
				Models:     models,
				HTTPClient: client,
			}).agent
		}
		lastCut := func(j *store.Journal) uint64 {
			t.Helper()
			replay, err := j.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			return replay.RewindCuts[len(replay.RewindCuts)-1]
		}
		// check resumes a copy of j kept through cut and compares the model and
		// effort of its first inference request.
		check := func(stage string, j *store.Journal, through uint64, wantModel *llm.Model, wantEffort llm.Effort) {
			t.Helper()
			id := uuid.NewV7().String()
			copied, err := j.PublishRewind(through, id)
			if err != nil {
				t.Fatalf("%s PublishRewind(%d): %v", stage, through, err)
			}
			a := start(id, copied)
			before := len(provider.Requests())
			if _, err := a.Chat(t.Context(), "probe"); err != nil {
				t.Fatalf("%s Chat: %v", stage, err)
			}
			requests := provider.Requests()
			if len(requests) != before+1 {
				t.Fatalf("%s requests = %d, want %d", stage, len(requests), before+1)
			}
			model, effort := runtimeStatusForTest(t, a).Model.ModelID, requests[before].ReasoningEffort
			if model != wantModel.ModelID || effort != wantEffort {
				t.Errorf("%s first request = (%s, %q), want (%s, %q)", stage, model, effort, wantModel.ModelID, wantEffort)
			}
		}

		source := start(testSessionID, journal)
		if _, err := source.Chat(t.Context(), "one"); err != nil {
			t.Fatalf("Chat one: %v", err)
		}
		cutOne := lastCut(journal)
		large := llm.OCGLM53
		response := make(chan error, 1)
		if err := source.Ask(t.Context(), &ModelSwapRequest{Model: large, Response: response}); err != nil {
			t.Fatalf("Ask swap: %v", err)
		}
		if err := <-response; err != nil {
			t.Fatalf("swap: %v", err)
		}
		cutSwap := lastCut(journal)
		if _, err := source.Chat(t.Context(), "two"); err != nil {
			t.Fatalf("Chat two: %v", err)
		}
		if err := source.Ask(t.Context(), &EffortRequest{Effort: llm.EffortHigh, Response: response}); err != nil {
			t.Fatalf("Ask effort: %v", err)
		}
		if err := <-response; err != nil {
			t.Fatalf("effort: %v", err)
		}
		cutHigh := lastCut(journal)
		if _, err := source.Chat(t.Context(), "three"); err != nil {
			t.Fatalf("Chat three: %v", err)
		}
		synctest.Wait()

		launch := laneModel()
		check("PlainResume", journal, lastCut(journal), large, llm.EffortHigh)
		check("RewindBeforeEffort", journal, cutSwap, large, large.Effort)
		check("RewindThroughEffort", journal, cutHigh, large, llm.EffortHigh)
		check("RewindBeforeSwap", journal, cutOne, launch, llm.EffortLow)

		id, err := source.Fork(t.Context())
		if err != nil {
			t.Fatalf("Fork: %v", err)
		}
		fork, err := journals.OpenMain(id)
		if err != nil {
			t.Fatalf("OpenMain fork: %v", err)
		}
		check("ForkResume", fork, lastCut(fork), large, llm.EffortHigh)
		check("ForkRewindBeforeForkPoint", fork, cutSwap, large, large.Effort)

		if err := fork.Rewind(cutSwap); err != nil {
			t.Fatalf("Rewind fork: %v", err)
		}
		branch := start(id, fork)
		if _, err := branch.Chat(t.Context(), "branch work"); err != nil {
			t.Fatalf("Chat branch: %v", err)
		}
		cutWork := lastCut(fork)
		if err := branch.Ask(t.Context(), &EffortRequest{Effort: llm.EffortMedium, Response: response}); err != nil {
			t.Fatalf("Ask branch effort: %v", err)
		}
		if err := <-response; err != nil {
			t.Fatalf("branch effort: %v", err)
		}
		check("AfterNewWork", fork, lastCut(fork), large, llm.EffortMedium)
		synctest.Wait()
		if err := fork.Rewind(cutWork); err != nil {
			t.Fatalf("second Rewind fork: %v", err)
		}
		check("SecondRewindDiscardsAbandoned", fork, lastCut(fork), large, large.Effort)
	})
}

func TestYieldBlocksForkButNotRewind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		inference := laneInference("system")
		journal, err := journals.CreateMain(testSessionID, store.Runtime{Inference: *inference})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		call := llm.ToolCall{
			ID:    "yield",
			Name:  yieldName,
			Input: jsontext.Value(`{}`),
		}
		provider := &fakeProvider{responses: []*llm.Response{{
			ToolCalls: []llm.ToolCall{call},
			Message:   llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		}}}
		a := startLaneAgent(t, Params{
			SessionID:  testSessionID,
			Settings:   &store.Runtime{Inference: *inference},
			Persister:  journal,
			HTTPClient: testClient(t, scriptHandler{complete: provider.respond}),
			Tools:      []tools.Tool{namedYieldTestTool(tools.TaskName)},
		}).agent
		result, err := a.Chat(t.Context(), "wait")
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if got, want := result.Outcome, TurnYielded; got != want {
			t.Fatalf("outcome = %v, want %v", got, want)
		}
		synctest.Wait()
		if _, err := a.Fork(t.Context()); !errors.Is(err, ErrAdmissionBusy) {
			t.Errorf("Fork after yield error = %v, want %v", err, ErrAdmissionBusy)
		}
		// A journal rejection must leave the owner open.
		if err := a.Rewind(t.Context(), 99); !errors.Is(err, store.ErrBoundary) {
			t.Errorf("Rewind(99) error = %v, want %v", err, store.ErrBoundary)
		}
		if err := a.Rewind(t.Context(), 1); err != nil {
			t.Fatalf("Rewind after yield: %v", err)
		}
		<-a.Done()
		replay, err := journal.Replay()
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if got := len(replay.Messages); got != 0 {
			t.Errorf("active messages after rewind = %d, want 0", got)
		}
	})
}

func TestLiteralModelSwapAndLiveFork(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		text string
	}{
		{name: "Text", text: "verbatim\n\n# literal policy"},
		{name: "Empty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				journals, err := store.NewStore(t.TempDir())
				if err != nil {
					t.Fatalf("NewStore: %v", err)
				}
				inference := laneInference("initial")
				inference.SystemPrompt = tt.text
				runtime := &store.Runtime{Inference: *inference, PromptPolicy: store.PromptLiteral}
				journal, err := journals.CreateMain(testSessionID, *runtime)
				if err != nil {
					t.Fatalf("CreateMain: %v", err)
				}
				running := startLaneAgent(t, Params{
					SessionID:      testSessionID,
					Settings:       runtime,
					Persister:      journal,
					StandingPolicy: "must not append",
				})
				a := running.agent
				response := make(chan error, 1)
				if err := a.Ask(t.Context(), &ModelSwapRequest{Model: llm.ORDeepSeekV4Pro0813, Response: response}); err != nil {
					t.Fatalf("Ask model swap: %v", err)
				}
				if err := <-response; err != nil {
					t.Fatalf("model swap: %v", err)
				}
				if got, want := runtimeStatusForTest(t, a).SystemPrompt, tt.text; got != want {
					t.Errorf("swapped prompt = %q, want %q", got, want)
				}
				synctest.Wait()
				id, err := a.Fork(t.Context())
				if err != nil {
					t.Fatalf("Fork: %v", err)
				}
				for _, id := range []string{testSessionID, id} {
					journal, err := journals.OpenMain(id)
					if err != nil {
						t.Fatalf("OpenMain: %v", err)
					}
					replay, err := journal.Replay()
					if err != nil {
						t.Fatalf("Replay: %v", err)
					}
					baseline, parts, err := Resume(ResumeParams{
						Replay: replay,
						Models: laneModels(t),
					})
					if err != nil {
						t.Fatalf("Resume: %v", err)
					}
					if got, want := baseline.PromptPolicy, store.PromptLiteral; got != want {
						t.Errorf("resumed policy = %q, want %q", got, want)
					}
					if got, want := parts.String(), tt.text; got != want {
						t.Errorf("resumed parts = %q, want %q", got, want)
					}
				}
				running.stop(t, false)
			})
		})
	}
}
