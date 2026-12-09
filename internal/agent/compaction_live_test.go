package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func TestCompactionSnapshotsChildrenAtCommit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		curator := &laneCompactionProvider{gates: []<-chan struct{}{release}, started: make(chan int, 1)}
		journal := newLaneCompactionJournal(t)
		ordinary := &laneProvider{}
		running := startLaneCompactionAgent(t, journal, scriptHandler{complete: ordinary.respond}, scriptHandler{complete: curator.respond}, nil)
		active := make(map[string]bool)
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
			for id := range active {
				finishCompactionChild(t, running.agent, id)
			}
		}()
		admitCompactionChild(t, running.agent, "agent_1234567890123456789012", "first")
		active["agent_1234567890123456789012"] = true

		response := admitLaneCompaction(t, t.Context(), running.agent, ContextAttemptCapacity)
		<-curator.started
		finishCompactionChild(t, running.agent, "agent_1234567890123456789012")
		delete(active, "agent_1234567890123456789012")
		admitCompactionChild(t, running.agent, "agent_2234567890123456789012", "second")
		active["agent_2234567890123456789012"] = true
		admission := &childAdmission{
			id: "agent_3234567890123456789012",
			background: &backgroundChild{
				id: "agent_3234567890123456789012", slug: "claude-review",
			},
			start: func(context.Context) {}, response: make(chan error, 1),
		}
		if err := running.agent.Ask(t.Context(), admission); err != nil {
			t.Fatalf("admit Claude child: %v", err)
		}
		if err := <-admission.response; err != nil {
			t.Fatalf("admit Claude child: %v", err)
		}
		active[admission.id] = true
		close(release)
		result := <-response
		if result.err != nil || result.response.Outcome != ContextOutcomeCommitted {
			t.Fatalf("compaction result = %+v, want committed", result)
		}
		replay, err := journal.Replay()
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}
		rider := replay.Messages[len(replay.Messages)-1].Message
		want := llm.Message{
			Role: llm.RoleSystem,
			Text: llm.YahHarness("Results from these children will be delivered by the harness. Do not start them again.\n- id=agent_2234567890123456789012 slug=second\n- id=agent_3234567890123456789012 slug=claude-review\n"),
		}
		if !reflect.DeepEqual(rider, want) {
			t.Errorf("committed rider = %#v, want %#v", rider, want)
		}

		if _, err := running.agent.Chat(t.Context(), "continue"); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		requests := ordinary.Requests()
		if got, want := len(requests), 1; got != want {
			t.Fatalf("ordinary requests = %d, want %d", got, want)
		}
		wantRider := "<yah type=\"harness\">Results from these children will be delivered by the harness. Do not start them again.\n- id=agent_2234567890123456789012 slug=second\n- id=agent_3234567890123456789012 slug=claude-review\n</yah>"
		messages := requests[0].Messages
		if len(messages) < 4 {
			t.Fatalf("ordinary messages = %+v, missing compacted history", messages)
		}
		notice, seed, rider := messages[1], messages[2], messages[3]
		if notice.Role != llm.RoleUser || !strings.Contains(notice.Text, journal.Path()) {
			t.Errorf("recovery notice = %+v, want user message naming %q", notice, journal.Path())
		}
		if seed.Role != llm.RoleAssistant || seed.Text != llm.YahCompaction(laneModel().ModelID, laneCompactionSeed) {
			t.Errorf("seed = %+v, want tagged assistant seed", seed)
		}
		if rider.Role != llm.RoleUser || rider.Text != wantRider {
			t.Errorf("rider = %+v, want user message %q", rider, wantRider)
		}
	})
}

func TestOrdinaryCompactionStartsAfterToolUnitDuringActiveTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		finalRelease := make(chan struct{})
		curatorRelease := make(chan struct{})
		ordinary := &laneMidturnProvider{continued: make(chan struct{}), release: finalRelease}
		curator := &laneCompactionProvider{
			gates:   []<-chan struct{}{curatorRelease},
			started: make(chan int, 1),
		}
		tool := newLaneTool("work", false, func(context.Context, jsontext.Value) tools.Result {
			return tools.Result{Output: strings.Repeat(" x", 4_000)}
		})
		tool.SpillThreshold = 0.1
		respond := func(ctx context.Context, req *llm.Request) (*llm.Response, error) {
			resp, err := ordinary.respond(ctx, req)
			if err == nil && resp.StopReason == llm.StopToolUse {
				resp.Usage.In = 30_000
			}
			return resp, err
		}
		running := startLaneAgent(t, Params{
			SessionID: testSessionID,
			Inference: laneInference("system"),
			Curator:   laneInference("curator"),
			Tools:     []tools.Tool{tool},
			Persister: newLaneCompactionJournal(t),
			HTTPClient: testClient(t, &fixtureRouter{
				primary: scriptHandler{complete: respond},
				curator: scriptHandler{complete: curator.respond},
				nudge:   scriptHandler{complete: (&laneProvider{}).respond},
			}),
		})

		chatDone := make(chan foregroundResult, 1)
		go func() {
			response, err := running.agent.Chat(t.Context(), "use the tool and continue")
			chatDone <- foregroundResult{turn: response, err: err}
		}()
		if got, want := <-curator.started, 1; got != want {
			t.Errorf("curator call = %d, want %d", got, want)
		}
		<-ordinary.continued
		select {
		case result := <-chatDone:
			t.Errorf("turn completed before final inference release: %+v", result)
		default:
		}

		close(finalRelease)
		result := <-chatDone
		if result.err != nil {
			t.Fatalf("Chat: %v", result.err)
		}
		if result.turn == nil {
			t.Fatalf("turn result = nil, want non-nil")
		}
		if got, want := result.turn.Text, "turn complete"; got != want {
			t.Errorf("turn text = %q, want %q", got, want)
		}
		close(curatorRelease)
	})
}

func TestCapacityRecoveryWithQueuedConfiguration(t *testing.T) {
	t.Parallel()
	for _, cancel := range []bool{false, true} {
		name := "Completes"
		if cancel {
			name = "TurnCancelled"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				capacityRelease := make(chan struct{})
				compactionRelease := make(chan struct{})
				ordinary := &laneCapacityRecoveryProvider{capacity: make(chan struct{}), capacityRelease: capacityRelease}
				curator := &laneCompactionProvider{gates: []<-chan struct{}{compactionRelease}, started: make(chan int, 1)}
				running := startLaneAgent(t, Params{
					SessionID: testSessionID,
					Inference: laneInference("system"),
					Curator:   laneInference("curator"),
					Tools:     []tools.Tool{newLaneTool("work", false, nil)},
					Persister: newLaneCompactionJournal(t),
					HTTPClient: testClient(t, &fixtureRouter{
						primary: scriptHandler{complete: ordinary.respond},
						curator: scriptHandler{complete: curator.respond},
						nudge:   scriptHandler{complete: (&laneProvider{}).respond},
					}),
				})

				chatDone := make(chan foregroundResult, 1)
				go func() {
					response, err := running.agent.Chat(t.Context(), "work, then recover capacity")
					chatDone <- foregroundResult{turn: response, err: err}
				}()
				<-ordinary.capacity
				configuration := &SystemPromptRequest{Prompt: "queued prompt", Response: make(chan error, 1)}
				if err := running.agent.Ask(t.Context(), configuration); err != nil {
					t.Fatalf("admit configuration: %v", err)
				}
				close(capacityRelease)
				<-curator.started
				if cancel {
					request := &CancelTurnRequest{Response: make(chan bool, 1)}
					if err := running.agent.Ask(t.Context(), request); err != nil {
						t.Fatalf("cancel turn: %v", err)
					}
					if cancelled := <-request.Response; !cancelled {
						t.Errorf("cancelled = false, want true")
					}
				}
				close(compactionRelease)

				result := <-chatDone
				if cancel {
					if !errors.Is(result.err, errTurnCancelled) {
						t.Errorf("turn error = %v, want %v", result.err, errTurnCancelled)
					}
				} else if result.err != nil || result.turn == nil || result.turn.Text != "recovered" {
					t.Errorf("capacity recovery = %+v, want recovered", result)
				}
				if err := <-configuration.Response; err != nil {
					t.Errorf("configuration: %v", err)
				}
			})
		})
	}
}

func TestCapacityRecoveryWaitsForActiveBackgroundCompaction(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backgroundRelease := make(chan struct{})
		ordinary := &laneCapacityRecoveryProvider{capacity: make(chan struct{})}
		curator := &laneCompactionProvider{
			gates:   []<-chan struct{}{backgroundRelease},
			started: make(chan int, 2),
		}
		journal := newLaneCompactionJournal(t)
		running := startLaneAgent(t, Params{
			SessionID: testSessionID,
			Inference: laneInference("system"),
			Curator:   laneInference("curator"),
			Tools:     []tools.Tool{newLaneTool("work", false, nil)},
			Persister: journal,
			HTTPClient: testClient(t, &fixtureRouter{
				primary: scriptHandler{complete: ordinary.respond},
				curator: scriptHandler{complete: curator.respond},
				nudge:   scriptHandler{complete: (&laneProvider{}).respond},
			}),
		})

		background := make(chan compactionResult, 1)
		if err := running.agent.Ask(t.Context(), &compactionOwnerRequest{
			request:    compactRequest{Kind: ContextAttemptOpportunistic, Force: true},
			background: true,
			response:   background,
		}); err != nil {
			t.Fatalf("admit background compaction: %v", err)
		}
		if got, want := <-curator.started, 1; got != want {
			t.Errorf("background curator call = %d, want %d", got, want)
		}

		chatDone := make(chan foregroundResult, 1)
		go func() {
			response, err := running.agent.Chat(t.Context(), "work, then recover capacity")
			chatDone <- foregroundResult{turn: response, err: err}
		}()
		<-ordinary.capacity
		synctest.Wait()
		turnCompleted := false
		select {
		case result := <-chatDone:
			turnCompleted = true
			t.Errorf("turn completed while background compaction active: %v", result.err)
		default:
		}
		select {
		case call := <-curator.started:
			t.Errorf("foreground curator call before background finished = %d, want pending", call)
		default:
		}

		close(backgroundRelease)
		if result := <-background; result.err != nil || result.response.Outcome != ContextOutcomeCommitted {
			t.Errorf("background result = %+v, want committed", result)
		}
		if turnCompleted {
			return
		}
		if got, want := <-curator.started, 2; got != want {
			t.Errorf("foreground curator call = %d, want %d", got, want)
		}
		result := <-chatDone
		if result.err != nil {
			t.Fatalf("capacity recovery: %v", result.err)
		}
		if result.turn == nil {
			t.Fatalf("response = nil, want non-nil")
		}
		if got, want := result.turn.Text, "recovered"; got != want {
			t.Errorf("response text = %q, want %q", got, want)
		}
	})
}

func TestCompactionFIFOAndAdmission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		turnRelease := make(chan struct{})
		ordinary := &laneCompactionProvider{
			response: laneTextResponse("turn complete"),
			gates:    []<-chan struct{}{turnRelease},
			started:  make(chan int, 1),
		}
		firstRelease, secondRelease := make(chan struct{}), make(chan struct{})
		curator := &laneCompactionProvider{
			gates:    []<-chan struct{}{firstRelease, secondRelease},
			started:  make(chan int, 2),
			requests: make(chan llm.Request, 2),
		}
		journal := newLaneCompactionJournal(t)
		running := startLaneCompactionAgent(t, journal, scriptHandler{complete: ordinary.respond}, scriptHandler{complete: curator.respond}, nil)

		chatDone := make(chan error, 1)
		go func() {
			_, err := running.agent.Chat(t.Context(), "hold the foreground")
			chatDone <- err
		}()
		if got, want := <-ordinary.started, 1; got != want {
			t.Errorf("ordinary calls = %d, want %d", got, want)
		}
		first := admitLaneCompaction(t, t.Context(), running.agent, ContextAttemptCapacity)
		callerCtx, cancelCaller := context.WithCancel(t.Context())
		second := admitLaneCompaction(t, callerCtx, running.agent, ContextAttemptModelSwap)
		cancelCaller()
		close(turnRelease)
		if err := <-chatDone; err != nil {
			t.Fatalf("foreground turn: %v", err)
		}
		if got, want := <-curator.started, 1; got != want {
			t.Errorf("first curator call = %d, want %d", got, want)
		}

		select {
		case result := <-second:
			t.Errorf("second result before first release = %+v, want pending", result)
		default:
		}

		close(firstRelease)
		if got, want := <-curator.started, 2; got != want {
			t.Errorf("second curator call = %d, want %d", got, want)
		}
		if result := <-first; result.err != nil || result.response.Outcome != ContextOutcomeCommitted {
			t.Errorf("first result = %+v, want committed", result)
		}
		<-curator.requests
		request := <-curator.requests
		transcript := request.Messages[len(request.Messages)-1].Text
		if !strings.Contains(transcript, `{"role":"system","text":"\u003cyah type=\"harness\"\u003eCompaction journal:`) {
			t.Errorf("curator transcript = %s, want harness provenance for the notice", transcript)
		}
		priorSeed, err := json.Marshal(transcriptMessage{Role: llm.RoleAssistant, Text: llm.YahCompaction(laneModel().ModelID, laneCompactionSeed)}, jsontext.EscapeForHTML(true))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(transcript, string(priorSeed)) {
			t.Errorf("curator transcript = %s, want prior tagged seed %s", transcript, priorSeed)
		}
		select {
		case result := <-second:
			t.Errorf("second result before second release = %+v, want pending", result)
		default:
		}
		close(secondRelease)
		if result := <-second; result.err != nil || result.response.Outcome != ContextOutcomeCommitted {
			t.Errorf("second result = %+v, want committed", result)
		}
	})
}

func TestOrdinaryCompactionDoesNotReestimateMeasuredHistory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal := newLaneCompactionJournal(t, strings.Repeat(" x", 36_000))
		ordinary := &laneProvider{}
		curator := &laneCompactionProvider{}
		running := startLaneCompactionAgent(t, journal, scriptHandler{complete: ordinary.respond}, scriptHandler{complete: curator.respond}, nil)

		if _, err := running.agent.Chat(t.Context(), "continue with the large history"); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		running.stop(t, false)
		if got := curator.calls; got != 0 {
			t.Errorf("curator calls = %d, want 0", got)
		}
	})
}

func TestOrdinaryCompactionDiscardsMeasurementFromPriorEpoch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		curatorRelease := make(chan struct{})
		curator := &laneCompactionProvider{
			gates:   []<-chan struct{}{curatorRelease},
			started: make(chan int, 2),
		}
		calls := []llm.ToolCall{
			{
				ID:    "one",
				Name:  "work",
				Input: jsontext.Value(`{}`),
			},
			{
				ID:    "two",
				Name:  "work",
				Input: jsontext.Value(`{}`),
			},
			{
				ID:    "three",
				Name:  "work",
				Input: jsontext.Value(`{}`),
			},
		}
		ordinary := &laneProvider{responses: []*llm.Response{{
			Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: calls},
			ToolCalls:  calls,
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{In: 36_000},
		}}}
		ordinaryStarted, ordinaryRelease := make(chan struct{}), make(chan struct{})
		respond := func(ctx context.Context, req *llm.Request) (*llm.Response, error) {
			resp, err := ordinary.respond(ctx, req)
			if resp != nil && len(resp.ToolCalls) > 0 {
				close(ordinaryStarted)
				select {
				case <-ordinaryRelease:
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				}
			}
			return resp, err
		}
		running := startLaneAgent(t, Params{
			SessionID: testSessionID,
			Inference: laneInference("system"),
			Curator:   laneInference("curator"),
			Tools:     []tools.Tool{newLaneTool("work", false, nil)},
			Persister: newLaneCompactionJournal(t),
			HTTPClient: testClient(t, &fixtureRouter{
				primary: scriptHandler{complete: respond},
				curator: scriptHandler{complete: curator.respond},
				nudge:   scriptHandler{complete: (&laneProvider{}).respond},
			}),
		})
		background := make(chan compactionResult, 1)
		if err := running.agent.Ask(t.Context(), &compactionOwnerRequest{
			request:    compactRequest{Kind: ContextAttemptOpportunistic, Force: true},
			background: true,
			response:   background,
		}); err != nil {
			t.Fatalf("admit background compaction: %v", err)
		}
		<-curator.started
		chatDone := make(chan error, 1)
		go func() {
			_, err := running.agent.Chat(t.Context(), "continue during compaction")
			chatDone <- err
		}()
		<-ordinaryStarted
		close(curatorRelease)
		if result := <-background; result.err != nil || result.response.Outcome != ContextOutcomeCommitted {
			t.Fatalf("background result = %+v, want committed", result)
		}
		close(ordinaryRelease)
		if err := <-chatDone; err != nil {
			t.Fatalf("Chat: %v", err)
		}
		running.stop(t, false)
		if got := curator.calls; got != 1 {
			t.Errorf("curator calls = %d, want 1", got)
		}
	})
}

func TestOrdinaryCompactionPreservesOverlappingTurns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		journal := newLaneCompactionJournal(t, strings.Repeat(" x", 36_000))
		trigger := laneTextResponse("trigger")
		trigger.Usage.In = 0
		ordinary := &laneProvider{responses: []*llm.Response{trigger}}
		curator := &laneCompactionProvider{gates: []<-chan struct{}{release}, started: make(chan int, 1)}
		finished := make(chan struct{}, 1)
		running := startLaneAgent(t, Params{SessionID: testSessionID, Inference: laneInference("system"), Curator: laneInference("curator"), Persister: journal, HTTPClient: testClient(t, &fixtureRouter{
			primary: scriptHandler{complete: ordinary.respond},
			curator: scriptHandler{complete: curator.respond},
			nudge:   scriptHandler{complete: (&laneProvider{}).respond},
		}), Sink: func(event Event) {
			if event.Kind == EventContext && event.Context.Status.Outcome == ContextOutcomeCommitted {
				finished <- struct{}{}
			}
		}})

		if _, err := running.agent.Chat(t.Context(), "trigger ordinary compaction"); err != nil {
			t.Fatalf("trigger Chat: %v", err)
		}
		<-curator.started
		configuration := &SystemPromptRequest{Prompt: "queued prompt", Response: make(chan error, 1)}
		if err := running.agent.Ask(t.Context(), configuration); err != nil {
			t.Fatalf("admit configuration: %v", err)
		}
		if err := <-configuration.Response; err != nil {
			t.Fatalf("configuration during background compaction: %v", err)
		}
		chatWithoutBlocking := func(text string) {
			t.Helper()
			done := make(chan error, 1)
			go func() {
				_, err := running.agent.Chat(t.Context(), text)
				done <- err
			}()
			synctest.Wait()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Chat %q: %v", text, err)
				}
			default:
				t.Fatalf("Chat %q blocked on ordinary compaction", text)
			}
		}
		chatWithoutBlocking("during curator one")
		chatWithoutBlocking("during curator two")
		close(release)
		<-finished

		contains := func(records []store.MessageRecord, text string) bool {
			for _, record := range records {
				if record.Message.Text == text {
					return true
				}
			}
			return false
		}
		for _, text := range []string{"during curator one", "during curator two"} {
			snapshot, err := journal.SnapshotContext()
			if err != nil {
				t.Fatalf("SnapshotContext: %v", err)
			}
			if !contains(snapshot.Projection.Suffix, text) {
				t.Errorf("durable suffix contains %q = false, want true", text)
			}
			if !contains(running.agent.view.projection.Suffix, text) {
				t.Errorf("owner context contains %q = false, want true", text)
			}
		}

		if _, err := running.agent.Chat(t.Context(), "next request"); err != nil {
			t.Fatalf("next Chat: %v", err)
		}
		requests := ordinary.Requests()
		if got, want := len(requests), 4; got != want {
			t.Fatalf("ordinary requests = %d, want %d", got, want)
		}
		for _, request := range requests {
			assertHarnessRequest(t, request, running.agent.harnessContext)
		}
		thresholdRequest := compactionRequestFor(running.agent.newTurnInput(), running.agent.view.projection)
		assertHarnessRequest(t, thresholdRequest, running.agent.harnessContext)
		if got, want := requests[1].SystemPrompt, "queued prompt"; got != want {
			t.Errorf("overlapping turn system prompt = %q, want %q", got, want)
		}
		for _, text := range []string{"during curator one", "during curator two"} {
			used := false
			for _, message := range requests[3].Messages {
				used = used || message.Text == text
			}
			if !used {
				t.Errorf("next request contains %q = false, want true", text)
			}
		}
	})
}

func TestCompactionPersistenceWinsLaterCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		journal := newLaneCompactionJournal(t)
		blocking := &laneBlockingCompactionJournal{
			Journal:    journal,
			endStarted: make(chan struct{}),
			endRelease: release,
		}
		running := startLaneCompactionAgent(t, blocking, scriptHandler{complete: (&laneProvider{}).respond}, scriptHandler{complete: (&laneCompactionProvider{}).respond}, nil)
		response := admitLaneCompaction(t, t.Context(), running.agent, ContextAttemptCapacity)
		<-blocking.endStarted
		cancelled := make(chan bool, 1)
		go func() { cancelled <- cancelLaneCompaction(t, running.agent, errors.New("too late")) }()
		synctest.Wait()
		select {
		case got := <-cancelled:
			t.Errorf("cancellation completed before End release with %t", got)
		default:
		}
		close(release)
		result := <-response
		if result.err != nil || result.response.Outcome != ContextOutcomeCommitted {
			t.Errorf("result = %+v, want committed", result)
		}
		if got := <-cancelled; got {
			t.Errorf("late cancellation accepted = true, want false")
		}
		snapshot, err := journal.SnapshotContext()
		if err != nil {
			t.Fatalf("SnapshotContext: %v", err)
		}
		if snapshot.Projection.EndSeq == 0 {
			t.Errorf("persisted compaction = false, want true")
		}
	})
}

func TestCompactionJournalPrecedesFinishPublication(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		journal := newLaneCompactionJournal(t)
		observed := make(chan bool, 1)
		release := make(chan struct{})
		sink := func(event Event) {
			if event.Kind != EventContext || event.Context.Status.Running {
				return
			}
			snapshot, err := journal.SnapshotContext()
			observed <- err == nil && snapshot.Projection.EndSeq != 0
			<-release
		}
		running := startLaneCompactionAgent(t, journal, scriptHandler{complete: (&laneProvider{}).respond}, scriptHandler{complete: (&laneCompactionProvider{}).respond}, sink)
		response := admitLaneCompaction(t, t.Context(), running.agent, ContextAttemptCapacity)
		if got := <-observed; !got {
			t.Errorf("journal committed at finish publication = false, want true")
		}
		select {
		case result := <-response:
			t.Errorf("owner replied before finish publication returned: %+v", result)
		default:
		}
		close(release)
		result := <-response
		if result.err != nil || result.response.Outcome != ContextOutcomeCommitted {
			t.Errorf("result = %+v, want committed", result)
		}
	})
}
