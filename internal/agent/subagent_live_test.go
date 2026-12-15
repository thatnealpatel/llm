package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func TestAcceptedChildWaitsForOrdinaryCompaction(t *testing.T) {
	home, workspace, location := newLaneYFSWorkspace(t)
	synctest.Test(t, func(t *testing.T) {
		provider := &laneMidturnProvider{
			inputTokens: 265_000,
			continued:   make(chan struct{}),
			release:     make(chan struct{}),
			toolName:    tools.TaskName,
			toolInput:   jsontext.Value(`{"op":"message","target":"parent","body":"progress"}`),
		}
		compactionRelease := make(chan struct{})
		curator := &laneCompactionProvider{
			gates:   []<-chan struct{}{compactionRelease},
			started: make(chan int, 1),
		}
		events := make(chan Event, 32)
		finished := make(chan struct{}, 1)
		ordinaryRequests := make(chan *llm.Request, 8)
		curatorRequests := make(chan *llm.Request, 4)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
			ordinaryRequests <- request
			if provider.calls >= 2 {
				return laneTextResponse("resumed turn complete"), nil
			}
			return provider.respond(ctx, request)
		}}, scriptHandler{complete: func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
			curatorRequests <- request
			return curator.respond(ctx, request)
		}}, func(event Event) {
			events <- event
			if event.Kind == EventSubagent && event.Subagent.Phase == SubagentFinished {
				finished <- struct{}{}
			}
		}, &laneSubagentFixture{root: home})
		harness, err := cortex.HarnessContext(fixture.running.agent.runtime, workspace, location, false)
		if err != nil {
			t.Fatalf("render workspace context: %v", err)
		}
		result := runLaneSubagent(t, fixture, map[string]any{"directory": workspace, "intent": "Complete the assignment", "slug": "worker", "message": "report progress"})
		if result.Error != nil {
			t.Fatalf("start subagent: %v", result.Error)
		}
		if got, want := <-curator.started, 1; got != want {
			t.Errorf("curator call = %d, want %d", got, want)
		}
		assertHarnessRequest(t, <-ordinaryRequests, harness)
		assertHarnessRequest(t, <-curatorRequests, harness)
		<-provider.continued
		receiveTestMessage(t, fixture.running.agent)
		close(provider.release)
		waitLaneSubagentEventFor(t, events, SubagentUpdated, "", SubagentFinalizing)
		time.Sleep(childFinalizationTimeout + time.Second)
		synctest.Wait()
		select {
		case <-finished:
			t.Errorf("child finished before curator release")
		default:
		}
		if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 1; got != want {
			t.Errorf("subagents during compaction = %d, want %d", got, want)
		}

		resumeInput := map[string]any{"slug": "worker", "message": "continue", "resume": true}
		resumed := runLaneSubagent(t, fixture, resumeInput)
		if got, want := errors.Is(resumed.Error, errSubagentNotResumable), true; got != want {
			t.Errorf("resume readiness error = %v, want %v: %v", got, want, resumed.Error)
		}
		if got, want := errors.Is(resumed.Error, store.ErrLeaseBusy), false; got != want {
			t.Errorf("resume lease busy error = %v, want %v", got, want)
		}

		close(compactionRelease)
		waitLaneSubagentEventFor(t, events, SubagentCompacted, "", "")
		waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		<-finished
		synctest.Wait()
		journal, replay, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "worker")
		if err := lease.Close(); err != nil {
			t.Fatalf("close child lease before resume: %v", err)
		}
		if replay.Terminal == nil || replay.Terminal.Outcome != store.DispatchOK {
			t.Fatalf("persisted terminal = %+v, want successful terminal", replay.Terminal)
		}
		message := waitLaneSubagentHandoff(t, fixture)
		if got, want := strings.Contains(message.Content, "Finalization error:"), false; got != want {
			t.Errorf("parent finalization error = %t, want %t", got, want)
		}
		if got, want := dispatchTerminalCount(replay), 1; got != want {
			t.Errorf("initial terminal records = %d, want %d", got, want)
		}
		resumed = runLaneSubagent(t, fixture, resumeInput)
		if resumed.Error != nil {
			t.Fatalf("resume after finished notification: %v", resumed.Error)
		}
		if got, want := laneSubagentID(resumed.Output), journal.Dispatch(); got != want {
			t.Errorf("resumed agent ID = %q, want %q", got, want)
		}
		waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		waitLaneSubagentHandoff(t, fixture)
		_, replay = replayLaneChild(t, fixture, "worker")
		if replay.Terminal == nil || replay.Terminal.Outcome != store.DispatchOK {
			t.Fatalf("resumed terminal = %+v, want successful terminal", replay.Terminal)
		}
		if got, want := dispatchTerminalCount(replay), 2; got != want {
			t.Errorf("terminal records after resume = %d, want %d", got, want)
		}
	})
}

func TestAcceptedChildPersistsTerminalAfterSlowDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &finalizationDeadlineProvider{
			firstStarted:  make(chan struct{}),
			releaseFirst:  make(chan struct{}),
			queuedStarted: make(chan struct{}),
			releaseQueued: make(chan struct{}),
		}
		events := make(chan Event, 32)
		finished := make(chan struct{}, 1)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: provider.respond}, nil, func(event Event) {
			events <- event
			if event.Kind == EventSubagent && event.Subagent.Phase == SubagentFinished {
				finished <- struct{}{}
			}
		}, nil)
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "start"})
		if result.Error != nil {
			t.Fatalf("start subagent: %v", result.Error)
		}
		<-provider.firstStarted
		request := &childrenRequest{response: make(chan []*Agent, 1), slug: "worker"}
		if err := fixture.running.agent.Ask(t.Context(), request); err != nil {
			t.Fatalf("request child owner: %v", err)
		}
		children := <-request.response
		if got, want := len(children), 1; got != want {
			t.Fatalf("child owners = %d, want %d", got, want)
		}
		queued := &SubmitTurnRequest{
			Input:    []BusMessage{{Role: llm.RoleUser, Content: "queued owner turn"}},
			Response: make(chan SubmitTurnResponse, 1), Done: make(chan TurnCompletion, 1),
		}
		if err := children[0].Ask(t.Context(), queued); err != nil {
			t.Fatalf("queue owner turn: %v", err)
		}
		if admission := <-queued.Response; admission.Err != nil {
			t.Fatalf("queue owner turn: %v", admission.Err)
		}
		close(provider.releaseFirst)
		<-provider.queuedStarted
		synctest.Wait()
		time.Sleep(childFinalizationTimeout + time.Second)
		synctest.Wait()
		select {
		case <-finished:
			t.Errorf("child finished before queued work release")
		default:
		}
		close(provider.releaseQueued)
		waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		if completion := <-queued.Done; completion.Err != nil {
			t.Fatalf("queued owner turn: %v", completion.Err)
		}
		message := waitLaneSubagentHandoff(t, fixture)
		if got, want := strings.Contains(message.Content, "Finalization error:"), false; got != want {
			t.Errorf("handoff contains finalization error = %t, want %t", got, want)
		}
		if got, want := strings.Contains(message.Content, "accepted final"), true; got != want {
			t.Errorf("handoff contains accepted output = %t, want %t", got, want)
		}
		_, replay := replayLaneChild(t, fixture, "worker")
		if replay.Terminal == nil || replay.Terminal.Outcome != store.DispatchOK {
			t.Errorf("persisted terminal = %+v, want successful durable output", replay.Terminal)
		}
	})
}

func TestYieldedChildContinuesOnSameOwner(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		yieldCall := llm.ToolCall{
			ID:    "yield",
			Name:  yieldName,
			Input: jsontext.Value(`{}`),
		}
		provider := &laneProvider{responses: []*llm.Response{
			{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{yieldCall}}, ToolCalls: []llm.ToolCall{yieldCall}, StopReason: llm.StopToolUse, Usage: llm.Usage{In: 1, Out: 1}},
			laneTextResponse("continued answer"),
		}}
		events := make(chan Event, 32)
		fixture := newLaneSubagentFixture(t, scriptHandler{complete: provider.respond}, func(event Event) { events <- event })
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "start"})
		if result.Error != nil {
			t.Fatalf("start subagent: %v", result.Error)
		}
		id := laneSubagentID(result.Output)
		if id == "" {
			t.Fatalf("agent ID missing from %q", result.Output)
		}
		waitLaneSubagentEventFor(t, events, SubagentUpdated, "", SubagentWaiting)
		if delivered, err := fixture.running.agent.askMessage(t.Context(), "worker", "continue"); err != nil {
			t.Fatalf("steer subagent: %v", err)
		} else if delivered != 1 {
			t.Errorf("steering deliveries = %d, want 1", delivered)
		}
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		if got, want := finished.Subagent.ID, id; got != want {
			t.Errorf("finished agent ID = %q, want %q", got, want)
		}
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalNormalCompletion; got != want {
			t.Errorf("terminal reason = %q, want %q", got, want)
		}
		if got, want := len(provider.Requests()), 2; got != want {
			t.Errorf("provider requests = %d, want %d", got, want)
		}
		synctest.Wait()
		if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 0; got != want {
			t.Errorf("live subagents = %d, want %d", got, want)
		}
		_, replay := replayLaneChild(t, fixture, "worker")
		if replay.Terminal == nil || replay.Terminal.Outcome != store.DispatchOK {
			t.Errorf("persisted terminal = %+v, want %v", replay.Terminal, store.DispatchOK)
		}
	})
}

func TestCancelledChildPersistsTerminalBeforeHandoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		yieldCall := llm.ToolCall{
			ID:    "yield",
			Name:  yieldName,
			Input: jsontext.Value(`{}`),
		}
		provider := &laneProvider{responses: []*llm.Response{{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{yieldCall}}, ToolCalls: []llm.ToolCall{yieldCall}, StopReason: llm.StopToolUse}}}
		events := make(chan Event, 32)
		releaseTerminal := make(chan struct{})
		defer func() {
			select {
			case <-releaseTerminal:
			default:
				close(releaseTerminal)
			}
		}()
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: provider.respond}, nil, func(event Event) {
			events <- event
			if event.Kind == EventSubagent && event.Subagent.Phase == SubagentFinished {
				<-releaseTerminal
			}
		}, nil)
		directory := t.TempDir()
		result := runLaneSubagent(t, fixture, map[string]any{"directory": directory, "intent": "Complete the assignment", "slug": "cancelled", "message": "wait"})
		if result.Error != nil {
			t.Fatalf("start subagent: %v", result.Error)
		}
		id := laneSubagentID(result.Output)
		waitLaneSubagentEventFor(t, events, SubagentUpdated, "", SubagentWaiting)
		if got, want := waitLaneSubagentHandoff(t, fixture).SenderSlug, "cancelled"; got != want {
			t.Errorf("waiting notification sender = %q, want %q", got, want)
		}
		if response := fixture.running.agent.taskHandler(t.Context(), tools.TaskRequest{Op: "cancel", Target: "cancelled"}); response.Error != nil {
			t.Fatalf("cancel subagent: %v", response.Error)
		}
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalCancellation; got != want {
			t.Errorf("terminal reason = %q, want %q", got, want)
		}
		if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 1; got != want {
			t.Errorf("subagents during terminal handoff = %d, want %d", got, want)
		}
		inspect := fixture.running.agent.taskHandler(t.Context(), tools.TaskRequest{Op: "inspect", Target: "cancelled"})
		if inspect.Error != nil {
			t.Fatalf("inspect finalizing subagent: %v", inspect.Error)
		}
		var snapshot struct {
			Children []tools.TaskInspection `json:"children"`
		}
		if err := json.Unmarshal([]byte(inspect.Output), &snapshot); err != nil {
			t.Fatalf("decode finalizing inspection: %v", err)
		}
		if got, want := len(snapshot.Children), 1; got != want {
			t.Fatalf("inspected children = %d, want %d", got, want)
		}
		child := snapshot.Children[0]
		if got, want := child.ID, id; got != want {
			t.Errorf("inspected child ID = %q, want %q", got, want)
		}
		if got, want := child.State, string(SubagentFinalizing); got != want {
			t.Errorf("inspected child state = %q, want %q", got, want)
		}
		if child.ToolCall != nil {
			t.Errorf("inspected active tool call = %#v, want nil", child.ToolCall)
		}
		journal, replay, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "cancelled")
		if err := lease.Close(); err != nil {
			t.Fatalf("close child lease before handoff: %v", err)
		}
		if got, want := journal.Dispatch(), id; got != want {
			t.Errorf("journal agent ID = %q, want %q", got, want)
		}
		if got, want := dispatchTerminalCount(replay), 1; got != want {
			t.Errorf("terminal records = %d, want %d", got, want)
		}
		if replay.Terminal == nil || replay.Terminal.Outcome != store.DispatchCancelled {
			t.Fatalf("persisted terminal = %+v, want cancelled", replay.Terminal)
		}

		close(releaseTerminal)
		message := waitLaneSubagentHandoff(t, fixture)
		if got, want := message.SenderSlug, "cancelled"; got != want {
			t.Errorf("terminal notification sender = %q, want %q", got, want)
		}
		if got, want := strings.Contains(message.Content, "Finalization error:"), false; got != want {
			t.Errorf("handoff contains finalization error = %t, want %t", got, want)
		}
		if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 0; got != want {
			t.Errorf("subagents after handoff = %d, want %d", got, want)
		}
		inspect = fixture.running.agent.taskHandler(t.Context(), tools.TaskRequest{Op: "inspect", Target: "cancelled"})
		if inspect.Error != nil {
			t.Fatalf("inspect after subagent handoff: %v", inspect.Error)
		}
		snapshot = struct {
			Children []tools.TaskInspection `json:"children"`
		}{}
		if err := json.Unmarshal([]byte(inspect.Output), &snapshot); err != nil {
			t.Fatalf("decode post-handoff inspection: %v", err)
		}
		if got, want := len(snapshot.Children), 0; got != want {
			t.Errorf("post-handoff inspected children = %d, want %d", got, want)
		}
		_, afterHandoff := replayLaneChild(t, fixture, "cancelled")
		if got, want := dispatchTerminalCount(afterHandoff), 1; got != want {
			t.Errorf("terminal records after handoff = %d, want %d", got, want)
		}
		synctest.Wait()
		for len(events) > 0 {
			if event := <-events; event.Kind == EventSubagent && event.Subagent.Phase == SubagentFinished {
				t.Errorf("duplicate finished event for agent %q", event.Subagent.ID)
			}
		}
	})
}

func TestParkedGrandchildCompletesBeforeChildFinal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &parkedDescendantProvider{
			coordinationStarted: make(chan struct{}),
			releaseCoordination: make(chan struct{}),
		}
		events := make(chan Event, 128)
		finished := make(chan Event, 8)
		root := t.TempDir()
		directory := filepath.Join(root, "child", "nested")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatalf("prepare nested directory: %v", err)
		}
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: provider.respond}, nil, func(event Event) {
			events <- event
			if event.Kind == EventSubagent && event.Subagent.Phase == SubagentFinished {
				finished <- event
			}
		}, &laneSubagentFixture{
			root:       root,
			childTools: []tools.Tool{tools.WriteTool()},
		})
		settingReply := make(chan error, 1)
		if err := fixture.running.agent.Ask(t.Context(), &CompactionSettingRequest{Setting: 85_000, Response: settingReply}); err != nil {
			t.Fatalf("Ask compaction setting: %v", err)
		}
		if err := <-settingReply; err != nil {
			t.Fatalf("set compaction: %v", err)
		}
		fixture.selector.selected["reviewerchild prompt"] = dispatch.Spec{
			Message:   "child prompt",
			Model:     laneModel().ModelID,
			Effort:    "low",
			Recursive: true,
		}
		result := runLaneSubagent(t, fixture, map[string]any{"directory": "child", "slug": "child", "intent": "reviewer", "message": "child prompt"})
		if result.Error != nil {
			t.Fatalf("start child: %v", result.Error)
		}
		childID := laneSubagentID(result.Output)
		if childID == "" {
			t.Fatalf("child ID missing from %q", result.Output)
		}
		waitLaneSubagentEventFor(t, events, SubagentStarted, "child", "")
		grandchildStarted := waitLaneSubagentEventFor(t, events, SubagentStarted, "grandchild", "")
		grandchildID := grandchildStarted.Subagent.ID
		waitLaneSubagentEventFor(t, events, SubagentUpdated, "grandchild", SubagentWaiting)
		<-provider.coordinationStarted
		if body, err := os.ReadFile(filepath.Join(directory, "grandchild.txt")); err != nil || string(body) != "nested tool ran" {
			t.Errorf("nested tool output = %q, %v; want nested tool ran, nil", body, err)
		}

		if got, want := busPendingForTest(t, fixture.running.agent), 0; got != want {
			t.Errorf("parent pending messages before coordination = %d, want %d", got, want)
		}
		select {
		case event := <-finished:
			t.Errorf("descendant finished before grandchild wake: %+v", event.Subagent)
		default:
		}

		close(provider.releaseCoordination)
		finishedOrder := make([]Event, 0, 2)
		for len(finishedOrder) < 2 {
			select {
			case event := <-finished:
				finishedOrder = append(finishedOrder, event)
			case <-t.Context().Done():
				t.Fatalf("wait for descendant completion: %v", context.Cause(t.Context()))
			}
		}
		if got, want := finishedOrder[0].Subagent.ID, grandchildID; got != want {
			t.Errorf("first finished descendant = %q, want grandchild %q", got, want)
		}
		if got, want := finishedOrder[1].Subagent.ID, childID; got != want {
			t.Errorf("second finished descendant = %q, want child %q", got, want)
		}
		synctest.Wait()
		select {
		case event := <-finished:
			t.Errorf("duplicate descendant finished event: %+v", event.Subagent)
		default:
		}

		childJournal, childReplay := replayLaneChild(t, fixture, "child")
		if got, want := dispatchTerminalCount(childReplay), 1; got != want {
			t.Errorf("child terminal records = %d, want %d", got, want)
		}
		if childReplay.Terminal == nil || childReplay.Terminal.Outcome != store.DispatchOK {
			t.Errorf("child persisted terminal = %+v, want %v", childReplay.Terminal, store.DispatchOK)
		}
		_, grandchildReplay := replayLaneNestedChild(t, fixture, childJournal, "grandchild")
		if got, want := dispatchTerminalCount(grandchildReplay), 1; got != want {
			t.Errorf("grandchild terminal records = %d, want %d", got, want)
		}
		if grandchildReplay.Terminal == nil || grandchildReplay.Terminal.Outcome != store.DispatchOK {
			t.Errorf("grandchild persisted terminal = %+v, want %v", grandchildReplay.Terminal, store.DispatchOK)
		}
		messages := laneTakeBus(t, fixture.running.agent)
		if got, want := len(messages), 1; got != want {
			t.Fatalf("parent child results = %d, want %d", got, want)
		}
		if got, want := messages[0].Role, llm.RoleSystem; got != want {
			t.Errorf("parent child result role = %q, want %q", got, want)
		}
		if !strings.Contains(messages[0].Content, "child final") {
			t.Errorf("parent child result contains final text = false, want true")
		}
	})
}

func waitLaneSubagentHandoff(t *testing.T, fixture *laneSubagentFixture) BusMessage {
	t.Helper()
	select {
	case <-fixture.running.agent.Ready():
	case <-t.Context().Done():
		t.Fatalf("wait for child handoff: %v", context.Cause(t.Context()))
	}
	return receiveTestMessage(t, fixture.running.agent)
}

func TestHostedChildUsesCallerDirectoryOnLaunchAndResume(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		directory := filepath.Join(root, "prepared")
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatalf("create caller directory: %v", err)
		}
		events := make(chan Event, 128)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(_ context.Context, request *llm.Request) (*llm.Response, error) {
			last := request.Messages[len(request.Messages)-1]
			if last.Role == llm.RoleTool {
				return laneTextResponse("write completed"), nil
			}
			data, err := json.Marshal(struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}{Path: "result.txt", Content: last.Text})
			if err != nil {
				return nil, err
			}
			return nestedToolResponse(llm.ToolCall{
				ID:    last.Text,
				Name:  tools.WriteName,
				Input: data,
			}), nil
		}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{
			root:       root,
			childTools: []tools.Tool{tools.WriteTool()},
		})
		fixture.selector.selected["Write resultlaunch"] = dispatch.Spec{
			Message: "initial", Model: laneModel().ModelID, Effort: "low",
		}
		initial := runLaneSubagent(t, fixture, map[string]any{"directory": "prepared", "intent": "Write result", "slug": "writer", "message": "launch"})
		if initial.Error != nil {
			t.Fatalf("launch writer: %v", initial.Error)
		}
		waitLaneSubagentEventFor(t, events, SubagentFinished, "writer", "")
		waitLaneSubagentHandoff(t, fixture)
		select {
		case request := <-fixture.selector.requests:
			if got, want := request.Metadata.Repository, directory; got != want {
				t.Errorf("selector repository = %q, want %q", got, want)
			}
		default:
			t.Error("selector did not receive the launch request")
		}
		marker := filepath.Join(directory, "result.txt")
		if body, err := os.ReadFile(marker); err != nil || string(body) != "initial" {
			t.Errorf("initial child write = %q, %v; want initial, nil", body, err)
		}
		absent := runLaneSubagent(t, fixture, map[string]any{"directory": "absent", "intent": "Write result", "slug": "absent", "message": "launch"})
		if absent.Error != nil {
			t.Fatalf("admit launch for preparation: %v", absent.Error)
		}
		waitLaneSubagentEventFor(t, events, SubagentFinished, "absent", "")
		waitLaneSubagentHandoff(t, fixture)
		select {
		case request := <-fixture.selector.requests:
			t.Errorf("selection for missing directory = %+v, want none", request)
		default:
		}
		resumed := runLaneSubagent(t, fixture, map[string]any{"slug": "writer", "message": "continued", "resume": true})
		if resumed.Error != nil {
			t.Fatalf("resume writer: %v", resumed.Error)
		}
		if got, want := laneSubagentID(resumed.Output), laneSubagentID(initial.Output); got != want {
			t.Errorf("resumed dispatch = %q, want %q", got, want)
		}
		waitLaneSubagentEventFor(t, events, SubagentFinished, "writer", "")
		waitLaneSubagentHandoff(t, fixture)
		if body, err := os.ReadFile(marker); err != nil || string(body) != "continued" {
			t.Errorf("resumed child write = %q, %v; want continued, nil", body, err)
		}
		_, replay, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "writer")
		if err := lease.Close(); err != nil {
			t.Fatalf("close writer lease: %v", err)
		}
		if got, want := replay.EffectiveBaseline.Directory, directory; got != want {
			t.Errorf("recorded directory = %q, want %q", got, want)
		}
		if got, want := dispatchTerminalCount(replay), 2; got != want {
			t.Errorf("terminal records = %d, want %d", got, want)
		}
		if err := os.RemoveAll(directory); err != nil {
			t.Fatalf("remove recorded directory: %v", err)
		}
		missing := runLaneSubagent(t, fixture, map[string]any{"slug": "writer", "message": "missing directory", "resume": true})
		if missing.Error != nil {
			t.Fatalf("admit resume for preparation: %v", missing.Error)
		}
		waitLaneSubagentHandoff(t, fixture)
		_, afterMissing := replayLaneChild(t, fixture, "writer")
		if got, want := len(afterMissing.Records), len(replay.Records); got != want {
			t.Errorf("record count after missing directory = %d, want %d", got, want)
		}
	})
}

func TestChildTerminalFailureIsLocalToChild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &laneMidturnProvider{
			inputTokens: 265_000,
			continued:   make(chan struct{}),
			release:     make(chan struct{}),
			toolName:    tools.TaskName,
			toolInput:   jsontext.Value(`{"op":"message","target":"parent","body":"progress"}`),
		}
		compactionRelease := make(chan struct{})
		curator := &laneCompactionProvider{gates: []<-chan struct{}{compactionRelease}, started: make(chan int, 1)}
		events := make(chan Event, 64)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
			if request.Messages[len(request.Messages)-1].Text == "continue parent" {
				return laneTextResponse("parent final"), nil
			}
			return provider.respond(ctx, request)
		}}, scriptHandler{complete: curator.respond}, func(event Event) { events <- event }, nil)
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "report progress"})
		if result.Error != nil {
			t.Fatalf("start subagent: %v", result.Error)
		}
		<-curator.started
		<-provider.continued
		waitLaneSubagentHandoff(t, fixture)
		close(provider.release)
		waitLaneSubagentEventFor(t, events, SubagentUpdated, "worker", SubagentFinalizing)
		id := laneSubagentID(result.Output)
		if err := os.Remove(filepath.Join(fixture.store.Root(), testSessionID, "agents", id+".jsonl")); err != nil {
			t.Errorf("remove child journal: %v", err)
		}
		close(compactionRelease)
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalError; got != want {
			t.Errorf("terminal reason = %q, want %q", got, want)
		}
		message := waitLaneSubagentHandoff(t, fixture)
		if got, want := message.SenderSlug, "worker"; got != want {
			t.Errorf("handoff sender = %q, want %q", got, want)
		}
		if strings.Contains(message.Content, "turn complete") {
			t.Error("parent received child result without a durable terminal")
		}
		if result, err := fixture.running.agent.Chat(t.Context(), "continue parent"); err != nil {
			t.Errorf("parent Chat: %v", err)
		} else if got, want := result.Text, "parent final"; got != want {
			t.Errorf("parent final = %q, want %q", got, want)
		}
	})
}
