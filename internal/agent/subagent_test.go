package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/yfs"
)

type laneSubagentFixture struct {
	selectionGate      <-chan struct{}
	childTools         []tools.Tool
	root               string
	runClaude          func(context.Context, claude.Input) (*claude.Output, error)
	dispatchTools      bool
	mainTools          []tools.Tool
	standingPolicy     string
	hostPolicy         string
	recursiveSpeedMode llm.SpeedMode
	running            *laneRunningAgent
	tool               tools.Tool
	store              *store.Store
	selector           *laneSelectionFixture
	journal            *store.Journal
}

type laneSelectionFixture struct {
	gate      <-chan struct{}
	mu        sync.Mutex
	selected  map[string]dispatch.Spec
	requests  chan dispatch.Request
	responses map[string]dispatch.Response
	err       error
	blocked   *dispatch.BlockedError
}

func newLaneSelectionFixture(t *testing.T) *laneSelectionFixture {
	t.Helper()
	return &laneSelectionFixture{
		selected:  make(map[string]dispatch.Spec),
		requests:  make(chan dispatch.Request, 256),
		responses: make(map[string]dispatch.Response),
	}
}

func (f *laneSelectionFixture) Select(ctx context.Context, request dispatch.Request) (*dispatch.Response, error) {
	f.requests <- request
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blocked != nil {
		return &dispatch.Response{Selector: "claude", Blocked: f.blocked}, nil
	}
	if f.err != nil {
		return nil, f.err
	}
	spec, ok := f.selected[request.Intent+request.Message]
	if !ok {
		spec = dispatch.Spec{
			Message:  request.Message,
			Guidance: "# Specialized guidance\nInspect the assigned task carefully.",
			Model:    laneModel().ModelID,
			Effort:   "low",
		}
	}
	response := dispatch.Response{
		Selector: "yah",
		Spec:     spec,
	}
	f.responses[request.Metadata.DispatchID] = response
	return &response, nil
}

func newLaneYFSWorkspace(t *testing.T) (string, string, yfs.ProjectLocation) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := filepath.Join(home, "a", "project")
	repo := filepath.Join(home, ".yah", "vcs", strings.ReplaceAll(project, "/", "-"), ".jj", "repo")
	directory := filepath.Join(home, ".yah", "jj", testSessionID, "workspaces", "work")
	stateDir := filepath.Join(home, ".yfs")
	for _, dir := range []string{project, repo, filepath.Join(directory, ".jj"), stateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create project fixture: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, ".jj", "repo"), []byte(repo+"\n"), 0o600); err != nil {
		t.Fatalf("write workspace backing repo pointer: %v", err)
	}
	const enrollment = `{"policy":{"projects":{"a/project":"gerrit-project"}}}`
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), []byte(enrollment), 0o600); err != nil {
		t.Fatalf("write YFS enrollment: %v", err)
	}
	return home, directory, yfs.ProjectLocation{
		Enrolled:      true,
		Directory:     project,
		GerritProject: "gerrit-project",
		Workspace:     true,
	}
}

func newLaneSubagentFixture(t *testing.T, provider http.Handler, sink func(Event)) *laneSubagentFixture {
	t.Helper()
	return newConfiguredLaneSubagentFixture(t, provider, nil, sink, nil)
}

func runLaneSubagent(t *testing.T, fixture *laneSubagentFixture, fields map[string]any) tools.Result {
	t.Helper()
	input, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal subagent input: %v", err)
	}
	request := &invocationRequest{response: make(chan turnInput, 1)}
	if err := fixture.running.agent.Ask(t.Context(), request); err != nil {
		t.Fatalf("invocation: %v", err)
	}
	ctx := withInvocation(withToolOwner(t.Context(), fixture.running.agent), <-request.response)
	return fixture.tool.Run(ctx, input)
}

func laneSubagentID(output string) string {
	const prefix = "(agent "
	start := strings.Index(output, prefix)
	if start < 0 {
		return ""
	}
	start += len(prefix)
	end := strings.IndexByte(output[start:], ')')
	if end < 0 {
		return ""
	}
	return output[start : start+end]
}

func replayLaneChild(t *testing.T, fixture *laneSubagentFixture, slug string) (*store.Journal, *store.DispatchReplay) {
	t.Helper()
	return replayLaneNestedChild(t, fixture, fixture.journal, slug)
}

func replayLaneNestedChild(t *testing.T, fixture *laneSubagentFixture, parent *store.Journal, slug string) (*store.Journal, *store.DispatchReplay) {
	t.Helper()
	journal, replay, lease := leaseLaneNestedChild(t, fixture, parent, slug)
	t.Cleanup(func() {
		if err := lease.Close(); err != nil {
			t.Errorf("close child lease: %v", err)
		}
	})
	return journal, replay
}

func dispatchTerminalCount(replay *store.DispatchReplay) int {
	return len(slices.Collect(func(yield func(store.Record) bool) {
		for _, record := range replay.Records {
			if record.Type == store.RecordDispatchTerminal && !yield(record) {
				return
			}
		}
	}))
}

type finalizationDeadlineProvider struct {
	firstStarted  chan struct{}
	releaseFirst  chan struct{}
	queuedStarted chan struct{}
	releaseQueued chan struct{}
	calls         int
}

func (p *finalizationDeadlineProvider) respond(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
	p.calls++
	if p.calls == 1 {
		close(p.firstStarted)
		select {
		case <-p.releaseFirst:
			return laneTextResponse("accepted final"), nil
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	close(p.queuedStarted)
	select {
	case <-p.releaseQueued:
		return laneTextResponse("queued final"), nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func TestInferringDescendantWakesYieldedChild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		parent := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
		child := admitMessageChild(t, parent, "child-id", "child")
		defer child.close(t)
		descendant := admitMessageChild(t, child.agent, "descendant-id", "descendant")
		if _, err := sendChildStatus(t.Context(), child.agent, childStatusEvent{state: SubagentWaiting}); err != nil {
			t.Fatalf("mark child waiting: %v", err)
		}
		if _, err := sendChildStatus(t.Context(), descendant.agent, childStatusEvent{state: SubagentInference}); err != nil {
			t.Fatalf("mark descendant inference: %v", err)
		}

		if !child.agent.canProgressAutonomously(t.Context()) {
			deposit := &depositRequest{
				message:  BusMessage{Role: llm.RoleSystem, Content: "waiting for steering"},
				response: make(chan error, 1),
			}
			if err := parent.Ask(t.Context(), deposit); err != nil {
				t.Fatalf("deposit waiting notification: %v", err)
			}
			if err := <-deposit.response; err != nil {
				t.Fatalf("waiting notification: %v", err)
			}
		}
		if got, want := busPendingForTest(t, parent), 0; got != want {
			t.Errorf("parent pending messages = %d, want %d", got, want)
		}

		if parent.descendantsParked(t.Context()) {
			t.Error("descendants parked while grandchild is inferring")
		}
		if _, err := sendChildStatus(t.Context(), descendant.agent, childStatusEvent{state: SubagentWaiting}); err != nil {
			t.Fatalf("mark descendant waiting: %v", err)
		}
		if !parent.descendantsParked(t.Context()) {
			t.Error("descendants not parked while entire subtree is waiting")
		}

		descendant.close(t)
		select {
		case <-child.agent.Ready():
		case <-t.Context().Done():
			t.Fatalf("wait for descendant completion wake: %v", context.Cause(t.Context()))
		}
		if got, want := busPendingForTest(t, child.agent), 1; got != want {
			t.Errorf("child pending completion messages = %d, want %d", got, want)
		}
	})
}

type parkedDescendantProvider struct {
	coordinationStarted chan struct{}
	releaseCoordination chan struct{}
	coordinationOnce    sync.Once
}

func (p *parkedDescendantProvider) respond(ctx context.Context, request *llm.Request) (*llm.Response, error) {
	if len(request.Tools) == 1 && request.Tools[0].Name == tools.TaskName {
		p.coordinationOnce.Do(func() { close(p.coordinationStarted) })
		select {
		case <-p.releaseCoordination:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
		call := llm.ToolCall{
			ID:    "wake",
			Name:  tools.TaskName,
			Input: jsontext.Value(`{"op":"message","target":"grandchild","body":"wake grandchild"}`),
		}
		return nestedToolResponse(call), nil
	}
	if nestedRequestHasTool(request, "tool_subagent") {
		switch {
		case nestedRequestHasCall(request, tools.TaskName):
			return laneTextResponse("child final"), nil
		case nestedRequestHasCall(request, "tool_subagent"):
			return laneTextResponse("child apparent final"), nil
		default:
			call := llm.ToolCall{
				ID:    "grandchild",
				Name:  "tool_subagent",
				Input: jsontext.Value(`{"directory":"nested","slug":"grandchild","intent":"reviewer","message":"grandchild prompt"}`),
			}
			return nestedToolResponse(call), nil
		}
	}
	if nestedRequestHasCall(request, yieldName) {
		return laneTextResponse("grandchild final"), nil
	}
	if !nestedRequestHasCall(request, tools.WriteName) {
		return nestedToolResponse(llm.ToolCall{
			ID:    "write-marker",
			Name:  tools.WriteName,
			Input: jsontext.Value(`{"path":"grandchild.txt","content":"nested tool ran"}`),
		}), nil
	}
	call := llm.ToolCall{
		ID:    "park",
		Name:  yieldName,
		Input: jsontext.Value(`{}`),
	}
	return nestedToolResponse(call), nil
}

func nestedToolResponse(call llm.ToolCall) *llm.Response {
	return &llm.Response{
		ToolCalls:  []llm.ToolCall{call},
		Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{In: 1, Out: 1},
	}
}

func nestedRequestHasTool(request *llm.Request, name string) bool {
	return slices.ContainsFunc(request.Tools, func(tool llm.ToolDef) bool { return tool.Name == name })
}

func nestedRequestHasCall(request *llm.Request, name string) bool {
	return slices.ContainsFunc(request.Messages, func(message llm.Message) bool {
		return slices.ContainsFunc(message.ToolCalls, func(call llm.ToolCall) bool { return call.Name == name })
	})
}

func waitLaneSubagentEventFor(t *testing.T, events <-chan Event, phase SubagentPhase, slug string, state SubagentState) Event {
	t.Helper()
	for {
		select {
		case event := <-events:
			if event.Kind == EventSubagent && event.Subagent.Phase == phase && (slug == "" || event.Subagent.Slug == slug) && (state == "" || event.Subagent.Stats.State == state) {
				return event
			}
		case <-t.Context().Done():
			t.Fatalf("wait for %s subagent event: %v", slug, context.Cause(t.Context()))
		}
	}
}

func newConfiguredLaneSubagentFixture(t *testing.T, provider, curatorProvider http.Handler, sink func(Event), fixture *laneSubagentFixture) *laneSubagentFixture {
	t.Helper()
	if fixture == nil {
		fixture = &laneSubagentFixture{}
	}
	var curator *store.InferenceSettings
	inference := laneInference("parent system")
	models := laneModels(t)
	if curatorProvider != nil {
		curator = laneInference("curator")
		curator.Model.ContextWindow = llm.ORDeepSeekV41Flash.ContextWindow
	}
	if fixture.standingPolicy != "" {
		parts, err := MainPromptParts(inference.Model.Personality, nil, fixture.standingPolicy, false, cortex.SystemProfileDefault)
		if err != nil {
			t.Fatalf("MainPromptParts: %v", err)
		}
		inference.SystemPrompt = parts.String()
	}
	root := t.TempDir()
	if fixture.root == "" {
		fixture.root = root
	}
	dispatchStore, err := store.NewStore(filepath.Join(root, "store"))
	if err != nil {
		t.Fatalf("store.NewStore: %v", err)
	}
	journal, err := dispatchStore.CreateMain(testSessionID, store.Runtime{Inference: *inference})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	selector := newLaneSelectionFixture(t)
	selector.gate = fixture.selectionGate
	params := &Params{
		RecursiveSpeedMode: fixture.recursiveSpeedMode,
		StandingPolicy:     fixture.standingPolicy,
		SessionID:          testSessionID,
		Settings:           &store.Runtime{Inference: *inference},
		Curator:            curator,
		Models:             models,
		Persister:          journal,
		Sink:               sink,
		Root:               fixture.root,
		HTTPClient:         testClient(t, &fixtureRouter{primary: provider, curator: curatorProvider}),
		Dispatch:           selector,
	}
	params.Tools = append(params.Tools, fixture.mainTools...)
	if fixture.dispatchTools {
		params.Tools = append(params.Tools, SubagentTool(&SubagentConfig{
			HostPolicy: fixture.hostPolicy,
			Store:      dispatchStore,
			ChildTools: fixture.childTools,
		}))
	}
	main := mustNewConfigured(t, params, nil, nil)
	running := &laneRunningAgent{agent: main}
	tool := SubagentTool(&SubagentConfig{
		Store:      dispatchStore,
		HostPolicy: fixture.hostPolicy,
		ChildTools: fixture.childTools,
		runClaude:  fixture.runClaude,
		Curator:    curator,
	})
	fixture.running, fixture.tool, fixture.store, fixture.journal, fixture.selector = running, tool, dispatchStore, journal, selector
	return fixture
}

func leaseLaneNestedChild(t *testing.T, fixture *laneSubagentFixture, parent *store.Journal, slug string) (*store.Journal, *store.DispatchReplay, *store.Lease) {
	t.Helper()
	journal, lease, err := fixture.store.LeaseChild(parent, slug)
	if err != nil {
		t.Fatalf("LeaseChild(%q): %v", slug, err)
	}
	replay, err := journal.ReplayDispatch()
	if err != nil {
		if closeErr := lease.Close(); closeErr != nil {
			t.Errorf("close child lease: %v", closeErr)
		}
		t.Fatalf("ReplayDispatch(%q): %v", slug, err)
	}
	return journal, replay, lease
}

func TestChildResult(t *testing.T) {
	t.Parallel()
	const (
		text        = "Verified finding with a reproducer"
		nativeModel = "claude-mythos-5-2[1m]"
	)
	cases := []struct {
		name     string
		model    string
		outcome  Outcome
		noText   bool
		wantText bool
		wantErr  error
	}{
		{
			name:     "ClaudeSuccess",
			model:    nativeModel,
			outcome:  OutcomeOK,
			wantText: true,
		},
		{
			name:     "ClaudeFailure",
			model:    nativeModel,
			outcome:  OutcomeError,
			wantText: true,
			wantErr:  claude.ErrResult,
		},
		{
			name:    "ClaudeFailureWithoutText",
			model:   nativeModel,
			outcome: OutcomeError,
			noText:  true,
			wantErr: claude.ErrResult,
		},
		{
			name:     "ClaudeTimeout",
			model:    nativeModel,
			outcome:  OutcomeTimeout,
			wantText: true,
		},
		{
			name:     "ClaudeCancellation",
			model:    nativeModel,
			outcome:  OutcomeCancelled,
			wantText: true,
		},
		{
			name:    "YahFailure",
			model:   "yah",
			outcome: OutcomeError,
			wantErr: claude.ErrResult,
		},
		{
			name:     "YahSuccess",
			model:    "yah",
			outcome:  OutcomeOK,
			wantText: true,
		},
		{
			name:    "YahTimeout",
			model:   "yah",
			outcome: OutcomeTimeout,
		},
		{
			name:    "YahCancellation",
			model:   "yah",
			outcome: OutcomeCancelled,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			spec := childSpec{
				slug:         "review",
				modelName:    tt.model,
				nativeClaude: tt.model == nativeModel,
			}
			terminal := Terminal{Outcome: tt.outcome}
			var native *claude.ResultError
			if tt.outcome != OutcomeOK {
				native = &claude.ResultError{Subtype: "error_during_execution", Errors: []string{"Native failure"}}
				terminal.Err = native
			}
			nativeText := text
			if tt.noText {
				nativeText = ""
			}
			result := childResult(spec, "child", nativeText, terminal, nil)
			if !errors.Is(result.Error, tt.wantErr) {
				t.Errorf("result error = %v, want %v", result.Error, tt.wantErr)
			}
			if tt.wantErr != nil {
				var got *claude.ResultError
				if !errors.As(result.Error, &got) || got != native {
					t.Errorf("native error = %v, want %v", got, native)
				}
			}
			if tt.wantText {
				body := text
				if tt.outcome != OutcomeOK {
					body = "Native result text:\n" + body
				}
				if want := llm.YahExternal("agent:child", body); !strings.Contains(result.Output, want) {
					t.Errorf("result output = %q, want envelope %q", result.Output, want)
				}
			}
			if got, want := strings.Contains(result.Output, text), tt.wantText; got != want {
				t.Errorf("native text retained = %t, want %t", got, want)
			}
			if got, want := strings.Contains(result.Output, "Native result text:"), tt.wantText && tt.outcome != OutcomeOK; got != want {
				t.Errorf("native text section = %t, want %t", got, want)
			}
			if got := strings.Contains(result.Output, llm.YahHarness("Native Claude model: "+tt.model+".")); got != spec.nativeClaude {
				t.Errorf("native model provenance = %t, want %t", got, spec.nativeClaude)
			}
			if spec.nativeClaude && tt.outcome != OutcomeOK {
				for _, diagnostic := range []string{"error_during_execution", "Native failure"} {
					if got, want := strings.Contains(result.Output, diagnostic), true; got != want {
						t.Errorf("diagnostic %q retained = %t, want %t", diagnostic, got, want)
					}
				}
			}
			normalized := strings.Join(strings.Fields(result.Output), " ")
			for _, guidance := range []string{
				`<yah type="harness">This is an interruption, not a final handoff.`,
				"Inspect the agent’s retained journal and available tool directory to determine what completed and whether continuation is needed.",
				"Recover useful results, explicitly resume necessary unfinished work, and leave obsolete work stopped.",
				"Do not treat the absence of a final response as evidence that no useful work was completed.",
			} {
				if got, want := strings.Contains(normalized, guidance), tt.outcome == OutcomeTimeout; got != want {
					t.Errorf("guidance %q present = %t, want %t", guidance, got, want)
				}
			}
			switch tt.outcome {
			case OutcomeTimeout:
				if got, want := strings.Contains(result.Output, `Subagent "review" did not finish within its timeout and was stopped (agent child).`), true; got != want {
					t.Errorf("timeout identity retained = %t, want %t", got, want)
				}
			case OutcomeCancelled:
				if got, want := strings.Contains(result.Output, `Subagent "review" was cancelled before it finished (agent child).`), true; got != want {
					t.Errorf("cancellation identity retained = %t, want %t", got, want)
				}
			}
		})
	}
}

func TestSubagentLaunchGuidanceAndResume(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan *llm.Request, 8)
		events := make(chan Event, 64)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(_ context.Context, request *llm.Request) (*llm.Response, error) {
			requests <- request
			return laneTextResponse("done"), nil
		}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{hostPolicy: "Original host marker"})
		fixture.selector.selected["Analyze cancellation ownershipconcrete task"] = dispatch.Spec{
			Message:   "concrete task",
			Guidance:  "# Specialized guidance\nInspect the assigned task carefully.",
			Model:     laneModel().ModelID,
			Effort:    "low",
			Recursive: true,
		}
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "slug": "worker", "message": "concrete task", "intent": "Analyze cancellation ownership"})
		if result.Error != nil {
			t.Fatalf("launch: %v", result.Error)
		}
		if got := result.SubagentRecursive; got != nil {
			t.Errorf("new acceptance recursion = %v, want nil", *got)
		}
		first := <-requests
		if got, want := slices.ContainsFunc(first.Messages, func(message llm.Message) bool { return strings.Contains(message.Text, "Resume reconciliation:") }), false; got != want {
			t.Errorf("fresh launch reminder = %t, want %t", got, want)
		}
		selectionRequest := <-fixture.selector.requests
		if got, want := selectionRequest.Intent, "Analyze cancellation ownership"; got != want {
			t.Errorf("selector intent = %q, want %q", got, want)
		}
		if got, want := selectionRequest.Message, "concrete task"; got != want {
			t.Errorf("selector assignment = %q, want %q", got, want)
		}
		if got, want := selectionRequest.Metadata.RequesterID, fixture.running.agent.id; got != want {
			t.Errorf("requester ID = %q, want %q", got, want)
		}

		records, err := fixture.journal.Records()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(records, func(r store.Record) bool {
			if r.Name != "dispatch_selection" {
				return false
			}
			var evidence struct {
				Request  dispatch.Request  `json:"selection_request"`
				Response dispatch.Response `json:"selection_response"`
			}
			return json.Unmarshal(r.Data, &evidence) == nil && evidence.Request.Metadata.DispatchID == selectionRequest.Metadata.DispatchID && evidence.Response.Selector == "yah" && evidence.Response.Spec.Message == "concrete task"
		}) {
			t.Error("parent journal missing selector and selection for child")
		}

		if got, want := strings.Contains(first.SystemPrompt, "# Specialized guidance\nInspect the assigned task carefully."), true; got != want {
			t.Errorf("selected agent guidance = %t, want %t", got, want)
		}
		if got, want := strings.Contains(first.SystemPrompt, selectionRequest.Intent), false; got != want {
			t.Errorf("intent delivered as instructions = %t, want %t", got, want)
		}
		if got, want := first.Messages[len(first.Messages)-1].Text, "concrete task"; got != want {
			t.Errorf("task = %q, want %q", got, want)
		}
		if got, want := nestedRequestHasTool(first, subagentName), true; got != want {
			t.Errorf("recursive tool = %t, want %t", got, want)
		}
		started := waitLaneSubagentEventFor(t, events, SubagentStarted, "worker", "")
		if got, want := started.Subagent.Recursive, false; got != want {
			t.Errorf("recursive event = %t, want %t", got, want)
		}
		waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
		waitLaneSubagentHandoff(t, fixture)
		journal, original, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "worker")
		if err := lease.Close(); err != nil {
			t.Fatalf("close child before resume: %v", err)
		}
		if got, want := original.EffectiveBaseline.Intent, "Analyze cancellation ownership"; got != want {
			t.Errorf("persisted intent = %q, want %q", got, want)
		}
		if got, want := selectionRequest.Metadata.DispatchID, journal.Dispatch(); got != want {
			t.Errorf("selection dispatch ID = %q, want %q", got, want)
		}
		if got, want := original.EffectiveBaseline.SelectionResponse, new(fixture.selector.responses[journal.Dispatch()]); !reflect.DeepEqual(got, want) {
			t.Errorf("persisted selection = %+v, want %+v", got, want)
		}
		if got, want := strings.Count(first.SystemPrompt, "Original host marker"), 1; got != want {
			t.Errorf("fresh host occurrences = %d, want %d", got, want)
		}
		fixture.tool = SubagentTool(&SubagentConfig{
			Store:      fixture.store,
			HostPolicy: "Changed host marker",
			ChildTools: []tools.Tool{&testTool{Name: tools.ReadName}},
		})
		for _, intent := range []string{"Different intent must not resolve again", ""} {
			fields := map[string]any{"slug": "worker", "message": "new goal", "resume": true}
			if intent != "" {
				fields["intent"] = intent
			}
			result = runLaneSubagent(t, fixture, fields)
			if result.Error != nil {
				t.Fatalf("resume: %v", result.Error)
			}
			resumed := <-requests
			if got, want := slices.ContainsFunc(resumed.Messages, func(message llm.Message) bool { return strings.Contains(message.Text, "Resume reconciliation:") }), false; got != want {
				t.Errorf("no-child resume reminder = %t, want %t", got, want)
			}
			if got, want := resumed.SystemPrompt, first.SystemPrompt; got != want {
				t.Errorf("resumed prompt = %q, want %q", got, want)
			}
			if got, want := nestedRequestHasTool(resumed, tools.ReadName), false; got != want {
				t.Errorf("new candidate added on resume = %t, want %t", got, want)
			}
			if got, want := nestedRequestHasTool(resumed, subagentName), true; got != want {
				t.Errorf("resumed recursive tool = %t, want %t", got, want)
			}
			if got, want := result.SubagentRecursive != nil && *result.SubagentRecursive, true; got != want {
				t.Errorf("effective recursion metadata = %t, want %t", got, want)
			}
			if got, want := resumed.Messages[len(resumed.Messages)-1].Text, "new goal"; got != want {
				t.Errorf("continuation = %q, want %q", got, want)
			}
			waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
			waitLaneSubagentHandoff(t, fixture)
			_, replay, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "worker")
			if err := lease.Close(); err != nil {
				t.Fatalf("close resumed child lease: %v", err)
			}
			for _, check := range []struct {
				name      string
				got, want any
			}{
				{"tools", replay.EffectiveBaseline.Tools, original.EffectiveBaseline.Tools},
				{"intent", replay.EffectiveBaseline.Intent, original.EffectiveBaseline.Intent},
				{"selection", replay.EffectiveBaseline.SelectionRequest, original.EffectiveBaseline.SelectionRequest},
				{"definitions", replay.EffectiveBaseline.SelectionResponse, original.EffectiveBaseline.SelectionResponse},
			} {
				if !reflect.DeepEqual(check.got, check.want) {
					t.Errorf("resumed %s = %+v, want %+v", check.name, check.got, check.want)
				}
			}
			select {
			case request := <-fixture.selector.requests:
				t.Errorf("resume selected again for %q, want no selection", request.Metadata.DispatchID)
			default:
			}
		}

	})
}

func TestSubagentResumeDescendantReconciliation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan *llm.Request, 8)
		events := make(chan Event, 64)
		responses := make(chan struct{})
		t.Cleanup(func() { close(responses) })
		fixture := newLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
			requests <- request
			select {
			case <-responses:
				return laneTextResponse("owner answer"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}}, func(event Event) { events <- event })
		fixture.selector.selected["Complete the assignmentinitial task"] = dispatch.Spec{
			Message:   "initial task",
			Model:     laneModel().ModelID,
			Effort:    "low",
			Recursive: true,
		}
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "owner", "message": "initial task"})
		if result.Error != nil {
			t.Fatalf("launch owner: %v", result.Error)
		}
		<-requests
		responses <- struct{}{}
		waitLaneSubagentEventFor(t, events, SubagentFinished, "owner", "")
		waitLaneSubagentHandoff(t, fixture)
		owner, original, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "owner")
		if err := lease.Close(); err != nil {
			t.Fatalf("close owner lease: %v", err)
		}

		var children []*store.Journal
		for i, slug := range []string{"unfinished", "interrupted", "completed", "damaged", "claudeReview"} {
			baseline := *original.EffectiveBaseline
			baseline.ParentDispatch = owner.Dispatch()
			baseline.Depth++
			baseline.Slug = slug
			if slug == "claudeReview" {
				baseline.Claude = &store.ClaudeDispatch{SystemPrompt: "Review"}
				baseline.Inference = store.InferenceSettings{}
				baseline.Curator = nil
			}
			child, childLease, err := fixture.store.CreateDispatch(testSessionID, fmt.Sprintf("Child%02d", i), baseline, "prior assignment")
			if err != nil {
				t.Fatalf("create prior child: %v", err)
			}
			t.Cleanup(func() {
				if err := childLease.Close(); err != nil {
					t.Errorf("close prior child lease: %v", err)
				}
			})
			children = append(children, child)
		}
		if err := children[1].AppendDispatchTerminal(store.DispatchTerminal{Outcome: store.DispatchInterrupted}); err != nil {
			t.Fatalf("append interrupted terminal: %v", err)
		}
		if _, err := children[2].CommitMessage(store.MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"recoverable result"}`)}); err != nil {
			t.Fatalf("append completed result: %v", err)
		}
		if err := children[2].AppendDispatchTerminal(store.DispatchTerminal{
			Outcome: store.DispatchOK,
		}); err != nil {
			t.Fatalf("append successful terminal: %v", err)
		}
		damaged, err := os.ReadFile(children[3].Path())
		if err != nil {
			t.Fatalf("read child before truncation: %v", err)
		}
		if err := os.WriteFile(children[3].Path(), append(damaged, []byte(`{"seq":`)...), 0o600); err != nil {
			t.Fatalf("truncate child tail: %v", err)
		}
		if err := children[4].AppendDispatchTerminal(store.DispatchTerminal{Outcome: store.DispatchInterrupted}); err != nil {
			t.Fatalf("append interrupted Claude terminal: %v", err)
		}

		for epoch := range 2 {
			before := make([][]byte, len(children))
			for i, child := range children {
				var err error
				before[i], err = os.ReadFile(child.Path())
				if err != nil {
					t.Fatalf("read prior child: %v", err)
				}
			}
			continuation := fmt.Sprintf("continue epoch %d", epoch)
			result := runLaneSubagent(t, fixture, map[string]any{"slug": "owner", "message": continuation, "resume": true})
			if result.Error != nil {
				t.Fatalf("resume owner: %v", result.Error)
			}
			request := <-requests
			if len(request.Messages) < 2 {
				t.Fatalf("resumed messages = %d, want at least two", len(request.Messages))
			}
			prompt, reminder := request.Messages[len(request.Messages)-2], request.Messages[len(request.Messages)-1]
			if got, want := prompt, llm.UserMessage(continuation); !reflect.DeepEqual(got, want) {
				t.Errorf("caller continuation = %+v, want %+v", got, want)
			}
			if got, want := reminder.Role, llm.RoleUser; got != want {
				t.Errorf("reminder role = %q, want %q", got, want)
			}
			raw, err := os.ReadFile(owner.Path())
			if err != nil {
				t.Fatalf("read owner during resumed inference: %v", err)
			}
			persistedReminder := llm.Message{Role: llm.RoleSystem, Text: reminder.Text}
			encoded, err := json.Marshal(persistedReminder)
			if err != nil {
				t.Fatalf("encode reminder: %v", err)
			}
			if got, want := bytes.Contains(raw, encoded), true; got != want {
				t.Errorf("reminder persisted before model response = %t, want %t", got, want)
			}
			responses <- struct{}{}
			terminal := "<nil>"
			if epoch == 1 {
				terminal = "&{Outcome:cancelled Error: NotStarted:false}"
			}
			text := strings.Join(strings.Fields(html.UnescapeString(reminder.Text)), " ")
			for i, fields := range []struct {
				slug       string
				claude     bool
				unreadable bool
				terminal   string
			}{
				{"unfinished", false, false, terminal},
				{"interrupted", false, false, "&{Outcome:interrupted Error: NotStarted:false}"},
				{"completed", false, false, "&{Outcome:ok Error: NotStarted:false}"},
				{"damaged", false, true, "<nil>"},
				{"claudeReview", true, false, "&{Outcome:interrupted Error: NotStarted:false}"},
			} {
				child := children[i]
				prefix := fmt.Sprintf("- Slug: %q ID: %s JournalPath: %q Claude: %t ReadError: ", fields.slug, child.Dispatch(), child.Path(), fields.claude)
				_, record, found := strings.Cut(text, prefix)
				if !found {
					t.Errorf("reminder contains child fields %q = %t, want true", prefix, found)
					continue
				}
				record, _, _ = strings.Cut(record, "- Slug:")
				if got, want := !strings.HasPrefix(record, "<nil>"), fields.unreadable; got != want {
					t.Errorf("child %s read error present = %t, want %t", fields.slug, got, want)
				}
				state := "Terminal: " + fields.terminal
				if got, want := strings.Contains(record, state), true; got != want {
					t.Errorf("child %s contains state %q = %t, want %t", fields.slug, state, got, want)
				}
			}
			for _, guidance := range []string{
				`<yah type="harness">Resume reconciliation:`,
				"same slug and resume=true under its direct owner", "Leave obsolete branches stopped",
				"Recover completed work you have not collected", "Never infer liveness from transcript",
				"not live execution or pending delivery", "gpt-luna", "You retain the decisions",
				"Explicitly resume necessary interrupted work",
				"Claude=true means a native Claude worker",
				"Terminal=<nil> means no terminal record",
				"A non-nil ReadError means unresolved journal state, not a known outcome",
				"All fields describe recorded state, not liveness",
			} {
				if got, want := strings.Contains(text, guidance), true; got != want {
					t.Errorf("reminder contains %q = %t, want %t", guidance, got, want)
				}
			}
			waitLaneSubagentEventFor(t, events, SubagentFinished, "owner", "")
			waitLaneSubagentHandoff(t, fixture)
			_, replay, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "owner")
			if err := lease.Close(); err != nil {
				t.Fatalf("close resumed owner lease: %v", err)
			}
			if len(replay.Messages) < 3 {
				t.Fatalf("persisted messages = %d, want at least three", len(replay.Messages))
			}
			if got, want := replay.Messages[len(replay.Messages)-2].Message, persistedReminder; !reflect.DeepEqual(got, want) {
				t.Errorf("persisted reminder = %+v, want %+v", got, want)
			}
			for i, child := range children {
				after, err := os.ReadFile(child.Path())
				if err != nil {
					t.Fatalf("read child after owner resume: %v", err)
				}
				if got, want := bytes.Equal(after, before[i]), true; got != want {
					t.Errorf("child %s journal unchanged = %t, want %t", child.Dispatch(), got, want)
				}
			}
			select {
			case extra := <-requests:
				t.Errorf("automatic descendant inference = %+v, want none", extra)
			default:
			}
			if epoch == 0 {
				if err := children[0].AppendDispatchTerminal(store.DispatchTerminal{Outcome: store.DispatchCancelled}); err != nil {
					t.Fatalf("update child outcome: %v", err)
				}
			}
		}
	})
}

func TestSubagentUnsupportedEffort(t *testing.T) {
	t.Parallel()
	for _, effort := range []string{"medium", "inherit"} {
		t.Run(effort, func(t *testing.T) {
			fixture := newLaneSubagentFixture(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
			fixture.running.agent.catalog = llm.NewFrozenCatalog(map[string]llm.Caps{
				laneModel().ModelID: {Supported: []llm.Effort{llm.EffortLow, llm.EffortHigh, llm.EffortMax}},
			})
			fixture.tool = SubagentTool(&SubagentConfig{
				Store:               fixture.store,
				treeSessionEffort:   llm.EffortMedium,
				treeSessionCaptured: true,
			})
			fixture.selector.selected["Complete the assignmenttask"] = dispatch.Spec{
				Message: "task",
				Model:   laneModel().ModelID,
				Effort:  dispatch.EffortSelector(effort),
			}
			result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "slug": "worker", "intent": "Complete the assignment", "message": "task"})
			if result.Error != nil {
				t.Fatalf("accept child: %v", result.Error)
			}
			message := waitLaneSubagentHandoff(t, fixture)
			want := fmt.Sprintf(`model %q does not support effort "medium"; supported efforts: ["low" "high" "max"]`, laneModel().ModelID)
			if !strings.Contains(message.Content, want) {
				t.Errorf("preparation diagnostic = %q, want containing %q", message.Content, want)
			}
		})
	}
}

func TestSubagentNewIntent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		intent *string
	}{
		{name: "Missing"},
		{name: "Empty", intent: new("")},
		{name: "Whitespace", intent: new(" \t\n")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tool := SubagentTool(&SubagentConfig{})
			args := struct {
				Slug      string  `json:"slug"`
				Intent    *string `json:"intent,omitzero"`
				Message   string  `json:"message"`
				Directory string  `json:"directory"`
			}{
				Slug:      "worker",
				Intent:    tt.intent,
				Message:   "task",
				Directory: ".",
			}
			input, err := json.Marshal(args)
			if err != nil {
				t.Fatalf("marshal input: %v", err)
			}
			if got := tool.Run(t.Context(), input); !errors.Is(got.Error, errSubagentIntent) {
				t.Errorf("launch error = %v, want %v", got.Error, errSubagentIntent)
			}
		})
	}
}

func TestSubagentDirectoryArgument(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		input jsontext.Value
	}{
		{"Missing", jsontext.Value(`{"slug":"worker","intent":"work","message":"task"}`)},
		{"ResumeWithDirectory", jsontext.Value(`{"slug":"worker","message":"task","resume":true,"directory":"."}`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tool := SubagentTool(&SubagentConfig{})
			if got := tool.Run(t.Context(), tt.input); !errors.Is(got.Error, errSubagentDirectory) {
				t.Errorf("directory argument error = %v, want %v", got.Error, errSubagentDirectory)
			}
		})
	}
}

func nestedSubagentFixture(t *testing.T, fixture *laneSubagentFixture, slug string) *laneSubagentFixture {
	t.Helper()
	request := &childrenRequest{slug: slug, response: make(chan []*Agent, 1)}
	if err := fixture.running.agent.Ask(t.Context(), request); err != nil {
		t.Fatalf("children: %v", err)
	}
	children := <-request.response
	if len(children) != 1 {
		t.Fatalf("children = %d, want 1", len(children))
	}
	child := children[0]
	for _, tool := range child.tools {
		if tool.tool.Definition().Name == subagentName {
			return &laneSubagentFixture{
				running:  &laneRunningAgent{agent: child},
				tool:     tool.tool,
				store:    fixture.store,
				selector: fixture.selector,
				journal:  child.persister.(*store.Journal),
			}
		}
	}
	t.Fatalf("recursive child has no subagent tool")
	return nil
}

func TestSubagentRecursiveDescendants(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			hostPolicy = "## Host rules\nHost marker {{literal}}"
			policy     = hostPolicy + "\n\n# Project policy\nProject marker\n\n# CLI guidance\nCLI marker"
		)
		requests := make(chan *llm.Request, 8)
		release := make(chan struct{})
		events := make(chan Event, 128)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
			requests <- request
			select {
			case <-release:
				return laneTextResponse("done"), nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{
			recursiveSpeedMode: llm.UltraFast,
			standingPolicy:     policy,
			hostPolicy:         hostPolicy,
		})
		status := &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
		if err := fixture.running.agent.Ask(t.Context(), status); err != nil {
			t.Fatalf("main status: %v", err)
		}
		main := <-status.Response
		for _, marker := range []string{"Host marker {{literal}}", "Project marker", "CLI marker"} {
			if got, want := strings.Count(main.SystemPrompt, marker), 1; got != want {
				t.Errorf("main prompt occurrences of %q = %d, want %d", marker, got, want)
			}
		}
		current := fixture
		for depth := 1; depth <= 4; depth++ {
			slug := fmt.Sprintf("child%d", depth)
			fields := map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": slug, "message": "task"}
			current.selector.mu.Lock()
			current.selector.selected["Complete the assignmenttask"] = dispatch.Spec{
				Message:   "task",
				Model:     laneModel().ModelID,
				Effort:    "low",
				Recursive: depth < 4,
			}
			current.selector.mu.Unlock()
			result := runLaneSubagent(t, current, fields)
			if result.Error != nil {
				t.Fatalf("depth %d launch: %v", depth, result.Error)
			}
			request := <-requests
			if got, want := strings.Count(request.SystemPrompt, "\n\n"+hostPolicy), 1; got != want {
				t.Errorf("depth %d host policy occurrences = %d, want %d", depth, got, want)
			}
			if got, want := strings.Count(request.SystemPrompt, "Host marker {{literal}}"), 1; got != want {
				t.Errorf("depth %d host marker occurrences = %d, want %d", depth, got, want)
			}
			for _, marker := range []string{"## Host policy", "Project marker", "CLI marker"} {
				if got, want := strings.Contains(request.SystemPrompt, marker), false; got != want {
					t.Errorf("depth %d system prompt contains %q = %t, want %t", depth, marker, got, want)
				}
			}
			if got, want := request.Messages[len(request.Messages)-1].Text, "task"; got != want {
				t.Errorf("depth %d assignment = %q, want %q", depth, got, want)
			}
			if got, want := nestedRequestHasTool(request, subagentName), depth < 4; got != want {
				t.Errorf("depth %d delegation = %t, want %t", depth, got, want)
			}
			if depth < 4 {
				current = nestedSubagentFixture(t, current, slug)
				invocation := &invocationRequest{response: make(chan turnInput, 1)}
				if err := current.running.agent.Ask(t.Context(), invocation); err != nil {
					t.Fatalf("snapshot: %v", err)
				}
				input := <-invocation.response
				if got, want := input.recursiveSpeedMode, llm.UltraFast; got != want {
					t.Errorf("depth %d preference got %v, want %v", depth, got, want)
				}
				if got, want := request.SpeedMode, llm.Standard; got != want {
					t.Errorf("non-Codex request mode got %v, want %v", got, want)
				}
			}
		}
		close(release)
		for range 4 {
			waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		}
		waitLaneSubagentHandoff(t, fixture)
		parent := fixture.journal
		for depth := 1; depth <= 4; depth++ {
			journal, replay := replayLaneNestedChild(t, fixture, parent, fmt.Sprintf("child%d", depth))
			if got, want := replay.EffectiveBaseline.Depth, depth; got != want {
				t.Errorf("depth = %d, want %d", got, want)
			}
			parent = journal
		}
	})
}

func TestSubagentConsumesResultArrivingDuringFinalInference(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const finding = "nested finding"
		requests := make(chan *llm.Request, 4)
		nestedStarted := make(chan struct{})
		parentRelease := make(chan struct{})
		nestedRelease := make(chan struct{})
		fixture := newLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, req *llm.Request) (*llm.Response, error) {
			if req.Messages[len(req.Messages)-1].Text == "coordinate" {
				return nestedToolResponse(llm.ToolCall{
					ID:    "nested",
					Name:  subagentName,
					Input: jsontext.Value(`{"directory":".","slug":"nested","intent":"Find","message":"investigate"}`),
				}), nil
			}
			release, reply := parentRelease, "worker final"
			if req.Messages[len(req.Messages)-1].Text == "investigate" {
				close(nestedStarted)
				release, reply = nestedRelease, finding
			} else {
				select {
				case requests <- req:
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				}
			}
			select {
			case <-release:
				return laneTextResponse(reply), nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}}, nil)
		fixture.selector.selected["Delegatecoordinate"] = dispatch.Spec{
			Message:   "coordinate",
			Model:     laneModel().ModelID,
			Effort:    "low",
			Recursive: true,
		}
		if result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "slug": "worker", "intent": "Delegate", "message": "coordinate"}); result.Error != nil {
			t.Fatalf("launch worker: %v", result.Error)
		}
		first := <-requests
		<-nestedStarted
		worker := nestedSubagentFixture(t, fixture, "worker").running.agent
		close(nestedRelease)
		synctest.Wait()
		workResponse := make(chan work, 1)
		if err := worker.Ask(t.Context(), &workRequest{response: workResponse}); err != nil {
			t.Fatalf("worker obligations: %v", err)
		}
		current := <-workResponse
		if got, want := current.pendingInput, 1; got != want {
			t.Fatalf("queued terminal results before releasing inference = %d, want %d", got, want)
		}
		if got, want := len(current.children)+len(current.background), 0; got != want {
			t.Fatalf("tracked descendants before releasing inference = %d, want %d", got, want)
		}
		containsFinding := func(req *llm.Request) bool {
			return slices.ContainsFunc(req.Messages, func(msg llm.Message) bool {
				return strings.Contains(msg.Text, finding)
			})
		}
		if got, want := containsFinding(first), false; got != want {
			t.Errorf("original inference contains finding = %t, want %t", got, want)
		}
		close(parentRelease)
		message := waitLaneSubagentHandoff(t, fixture)
		if got, want := strings.Contains(message.Content, "worker final"), true; got != want {
			t.Errorf("worker completed successfully = %t, want %t (result: %s)", got, want, message.Content)
		}
		if got, want := len(requests), 1; got != want {
			t.Errorf("inferences after queued result = %d, want %d", got, want)
		}
		select {
		case next := <-requests:
			if got, want := containsFinding(next), true; got != want {
				t.Errorf("next inference contains finding = %t, want %t", got, want)
			}
		default:
			t.Error("worker finalized without another inference consuming the queued result")
		}
	})
}

func TestSubagentRecursiveSpeedResume(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan *llm.Request, 2)
		release := make(chan struct{})
		events := make(chan Event, 64)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
			requests <- request
			select {
			case <-release:
				return laneTextResponse("done"), nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{recursiveSpeedMode: llm.Fast})
		fixture.selector.selected["Write codetask"] = dispatch.Spec{
			Message:   "task",
			Model:     laneModel().ModelID,
			Effort:    "low",
			Recursive: true,
		}
		for _, resume := range []bool{false, true} {
			fields := map[string]any{"slug": "worker", "intent": "Write code", "message": "task", "resume": resume}
			if !resume {
				fields["directory"] = "."
			}
			result := runLaneSubagent(t, fixture, fields)
			if result.Error != nil {
				t.Fatalf("launch: %v", result.Error)
			}
			request := <-requests
			child := nestedSubagentFixture(t, fixture, "worker").running.agent
			invocation := &invocationRequest{response: make(chan turnInput, 1)}
			if err := child.Ask(t.Context(), invocation); err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			if got, want := (<-invocation.response).recursiveSpeedMode, llm.Fast; got != want {
				t.Errorf("resumed %t preference got %v, want %v", resume, got, want)
			}
			if got, want := request.SpeedMode, llm.Standard; got != want {
				t.Errorf("non-Codex request mode got %v, want %v", got, want)
			}
			release <- struct{}{}
			waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
			waitLaneSubagentHandoff(t, fixture)
		}
	})
}

func TestSubagentSharedCapacity(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		events := make(chan Event, 1024)
		launched := make(chan claude.Input, 2)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			select {
			case <-release:
				return laneTextResponse("done"), nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{
			runClaude: func(_ context.Context, in claude.Input) (*claude.Output, error) {
				launched <- in
				return nil, claude.ErrResult
			},
		})
		fixture.selector.selected["Complete the assignmentcoordinate"] = dispatch.Spec{
			Message:   "coordinate",
			Model:     laneModel().ModelID,
			Effort:    "low",
			Recursive: true,
		}
		const nativeModel = "claude-mythos-5-2[1m]"
		fixture.selector.selected["reviewerreview"] = dispatch.Spec{
			Message: "review",
			Model:   nativeModel,
			Effort:  "high",
		}
		branches := []*laneSubagentFixture{fixture}
		for _, slug := range []string{"left", "right"} {
			result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": slug, "message": "coordinate"})
			if result.Error != nil {
				t.Fatalf("branch: %v", result.Error)
			}
			waitLaneSubagentEventFor(t, events, SubagentUpdated, slug, SubagentQueued)
			branches = append(branches, nestedSubagentFixture(t, fixture, slug))
		}
		results := make(chan tools.Result, 40)
		for i := range 40 {
			branch := branches[i%len(branches)]
			request := &invocationRequest{response: make(chan turnInput, 1)}
			if err := branch.running.agent.Ask(t.Context(), request); err != nil {
				t.Fatalf("invocation: %v", err)
			}
			ctx := withInvocation(withToolOwner(t.Context(), branch.running.agent), <-request.response)
			input, err := json.Marshal(map[string]any{"directory": ".", "slug": fmt.Sprintf("worker%d", i), "message": "work", "intent": "Complete the assignment"})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			go func() { results <- branch.tool.Run(ctx, input) }()
		}
		accepted, refused := 0, 0
		var cancellable string
		for range 40 {
			result := <-results
			switch {
			case result.Error == nil:
				accepted++
				cancellable = laneSubagentID(result.Output)
			case errors.Is(result.Error, errSubagentCapacity):
				refused++
			default:
				t.Errorf("launch error = %v, want nil or %v", result.Error, errSubagentCapacity)
			}
		}
		if got, want := accepted, 30; got != want {
			t.Errorf("accepted = %d, want %d", got, want)
		}
		if got, want := refused, 10; got != want {
			t.Errorf("refused = %d, want %d", got, want)
		}
		full := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "slug": "native", "intent": "reviewer", "message": "review"})
		if !errors.Is(full.Error, errSubagentCapacity) {
			t.Errorf("native at capacity = %v, want %v", full.Error, errSubagentCapacity)
		}
		if !cancelWorkID(t.Context(), fixture.running.agent, cancellable) {
			t.Fatalf("cancel child %s failed", cancellable)
		}
		waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		synctest.Wait()
		for range 2 {
			failed := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "slug": "native", "intent": "reviewer", "message": "review"})
			if failed.Error != nil {
				t.Fatalf("accept native child: %v", failed.Error)
			}
			finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "native", "")
			if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalError; got != want {
				t.Errorf("native terminal reason = %q, want %q", got, want)
			}
			select {
			case in := <-launched:
				if got := in.Model; got != nativeModel {
					t.Errorf("native invocation = %q, want %q", got, nativeModel)
				}
			default:
				t.Error("native runner was not invoked")
			}
			synctest.Wait()
		}
		readmitted := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "replacement", "message": "replacement work"})
		if readmitted.Error != nil {
			t.Fatalf("replacement: %v", readmitted.Error)
		}
		close(release)
		for range 32 {
			waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		}
	})
}

func TestSubagentGuidanceAssembly(t *testing.T) {
	t.Parallel()
	selected := "# Specialized guidance\nReview carefully.\n```sh\n# Literal shell comment\n```"
	got, err := subagentSystemPromptFor("", "# Personality", selected, []string{"tool_read"})
	if err != nil {
		t.Fatalf("assemble prompt: %v", err)
	}
	for _, text := range []string{
		"### Personality",
		"### Specialized guidance",
		"```sh\n# Literal shell comment\n```",
	} {
		if !strings.Contains(got, text) {
			t.Errorf("prompt contains %q = false, want true", text)
		}
	}
	if got, want := strings.Index(got, "## Model guidance") < strings.Index(got, "## Agent guidance"), true; got != want {
		t.Errorf("model guidance precedes selected guidance = %t, want %t", got, want)
	}
}

func TestSubagentToolCandidates(t *testing.T) {
	t.Parallel()
	read := &testTool{Name: "tool_read"}
	think := &testTool{Name: tools.ThinkName}
	write := &testTool{Name: "tool_write"}
	candidates := []tools.Tool{read, think, write}
	s := &subagentTool{childTools: candidates}
	for _, recursive := range []bool{false, true} {
		t.Run(fmt.Sprintf("Recursive%t", recursive), func(t *testing.T) {
			got := s.childToolSet(recursive, llm.EffortMedium)
			names, err := RegisteredToolNames(got)
			if err != nil {
				t.Fatalf("admit tools: %v", err)
			}
			for _, name := range []string{"tool_read", tools.ThinkName, "tool_write", tools.TaskName} {
				if got, want := slices.Contains(names, name), true; got != want {
					t.Errorf("tool %q present = %t, want %t", name, got, want)
				}
			}
			if got, want := slices.Contains(names, subagentName), recursive; got != want {
				t.Errorf("delegation tool present = %t, want %t", got, want)
			}
			got[0] = write
			if got, want := candidates[0], tools.Tool(read); got != want {
				t.Errorf("first candidate = %v, want %v", got, want)
			}
		})
	}
}

func TestSubagentSelectionFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		events := make(chan Event, 32)
		requests := make(chan *llm.Request, 1)
		fixture := newLaneSubagentFixture(t, scriptHandler{complete: func(_ context.Context, request *llm.Request) (*llm.Response, error) {
			requests <- request
			return laneTextResponse("unexpected execution"), nil
		}}, func(event Event) { events <- event })
		fixture.selector.err = errors.New("selection failed")
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "slug": "worker", "intent": "Complete the assignment", "message": "task"})
		if result.Error != nil {
			t.Fatalf("accept selection: %v", result.Error)
		}
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalError; got != want {
			t.Errorf("terminal reason = %q, want %q", got, want)
		}
		notice := waitLaneSubagentHandoff(t, fixture)
		if got, want := strings.Contains(notice.Content, laneSubagentID(result.Output)), true; got != want {
			t.Errorf("handoff identifies accepted child = %t, want %t", got, want)
		}
		if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 0; got != want {
			t.Errorf("live obligations = %d, want %d", got, want)
		}
		select {
		case <-requests:
			t.Errorf("execution requests = 1, want 0")
		default:
		}
	})
}

func TestSubagentBlockedSelection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		events := make(chan Event, 32)
		requests := make(chan *llm.Request, 1)
		fixture := newLaneSubagentFixture(t, scriptHandler{complete: func(_ context.Context, request *llm.Request) (*llm.Response, error) {
			requests <- request
			return laneTextResponse("unexpected execution"), nil
		}}, func(event Event) { events <- event })
		blocked := dispatch.BlockedError{
			Requirement: "Hosted claude-fable-5-1 via Ant",
			Reason:      "The required model and provider are not advertised by the launcher.",
		}
		fixture.selector.blocked = &blocked
		result := runLaneSubagent(t, fixture, map[string]any{
			"directory": ".",
			"slug":      "worker",
			"intent":    "Require " + blocked.Requirement,
			"message":   "review the assignment",
		})
		if result.Error != nil {
			t.Fatalf("accept selection: %v", result.Error)
		}
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
		if got, want := finished.Subagent.Stats.State, SubagentPreparing; got != want {
			t.Errorf("terminal state = %q, want %q", got, want)
		}
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalError; got != want {
			t.Errorf("terminal reason = %q, want %q", got, want)
		}
		notice := waitLaneSubagentHandoff(t, fixture)
		detail := "Unmet requirement: " + blocked.Requirement + "\nReason: " + blocked.Reason
		if want := llm.YahExternal("dispatch-selector", detail); !strings.Contains(notice.Content, want) {
			t.Errorf("handoff = %q, want selector detail %q", notice.Content, want)
		}
		resume := runLaneSubagent(t, fixture, map[string]any{"slug": "worker", "resume": true, "message": "continue"})
		if !errors.Is(resume.Error, store.ErrNotFound) {
			t.Errorf("resume error = %v, want %v (no execution journal)", resume.Error, store.ErrNotFound)
		}
		select {
		case <-requests:
			t.Error("worker inference was called for blocked selection")
		default:
		}
	})
}

func TestSubagentJournalCreationFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		events := make(chan Event, 32)
		fixture := newLaneSubagentFixture(t, scriptHandler{complete: (&fakeProvider{}).respond}, func(event Event) { events <- event })
		if err := os.WriteFile(filepath.Join(fixture.store.Root(), testSessionID, "agents"), []byte("obstructed"), 0o600); err != nil {
			t.Fatalf("obstruct child journal directory: %v", err)
		}
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "work"})
		if result.Error != nil {
			t.Fatalf("accept: %v", result.Error)
		}
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalError; got != want {
			t.Errorf("terminal reason = %q, want %q", got, want)
		}
		message := waitLaneSubagentHandoff(t, fixture)
		if got, want := strings.Contains(message.Content, laneSubagentID(result.Output)), true; got != want {
			t.Errorf("failure identifies accepted child = %t, want %t", got, want)
		}
		select {
		case <-fixture.selector.requests:
		default:
			t.Fatalf("selector calls = 0, want 1")
		}
	})
}

func TestSubagentPreparationThroughSerialTools(t *testing.T) {
	t.Parallel()
	for _, cancelBeforeSelection := range []bool{false, true} {
		name := "BlockedForeground"
		if cancelBeforeSelection {
			name = "CancelledTurn"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate, holding := make(chan struct{}), make(chan struct{})
				hold := newLaneTool("hold", func(ctx context.Context, _ jsontext.Value) tools.Result {
					close(holding)
					<-ctx.Done()
					return tools.Result{Error: context.Cause(ctx)}
				})
				events := make(chan Event, 256)
				calls := []llm.ToolCall{
					{
						ID:    "one",
						Name:  subagentName,
						Input: jsontext.Value(`{"directory":".","slug":"one","intent":"Inspect one","message":"one"}`),
					},
					{
						ID:    "two",
						Name:  subagentName,
						Input: jsontext.Value(`{"directory":".","slug":"two","intent":"Inspect two","message":"two"}`),
					},
					{
						ID:    "hold",
						Name:  "hold",
						Input: jsontext.Value(`{}`),
					},
				}
				fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(_ context.Context, request *llm.Request) (*llm.Response, error) {
					if request.SystemPrompt == "parent system" {
						return &llm.Response{
							ToolCalls:  calls,
							Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: calls},
							StopReason: llm.StopToolUse,
						}, nil
					}
					return laneTextResponse("child final"), nil
				}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{
					selectionGate: gate,
					dispatchTools: true,
					mainTools:     []tools.Tool{hold},
				})
				parent := fixture.running.agent
				done := make(chan error, 1)
				go func() {
					_, err := parent.Chat(t.Context(), "dispatch both")
					done <- err
				}()
				<-holding
				for range 2 {
					<-fixture.selector.requests
				}
				if got, want := NewWorkTree(parent).LiveWork(t.Context()).Subagents, 2; got != want {
					t.Errorf("preparing children = %d, want %d", got, want)
				}
				if cancelBeforeSelection {
					if !cancelTurnForTest(t, parent) {
						t.Fatalf("cancel turn = false, want true")
					}
					if err := <-done; !errors.Is(err, context.Canceled) {
						t.Errorf("Chat error = %v, want %v", err, context.Canceled)
					}
					if got, want := NewWorkTree(parent).LiveWork(t.Context()).Subagents, 2; got != want {
						t.Errorf("children after turn cancellation = %d, want %d", got, want)
					}
				}
				close(gate)
				synctest.Wait()
				if got, want := NewWorkTree(parent).LiveWork(t.Context()).Subagents, 0; got != want {
					t.Errorf("children before foreground release = %d, want %d", got, want)
				}
				if got, want := busPendingForTest(t, parent), 2; got != want {
					t.Errorf("terminal notices before consumption = %d, want %d", got, want)
				}
				if !cancelBeforeSelection {
					if !cancelTurnForTest(t, parent) {
						t.Fatalf("cancel turn = false, want true")
					}
					if err := <-done; !errors.Is(err, context.Canceled) {
						t.Errorf("Chat error = %v, want %v", err, context.Canceled)
					}
				}
				doneCalls, startedCalls := make(map[string]int), make(map[string]bool)
				started, finished := make(map[string]string), make(map[string]string)
				for len(events) > 0 {
					event := <-events
					if event.Kind == EventTool {
						if event.Tool.Phase == ToolStart {
							startedCalls[event.Tool.CallID] = true
						}
						if event.Tool.Phase == ToolDone {
							doneCalls[event.Tool.CallID]++
						}
					}
					if event.Kind != EventSubagent {
						continue
					}
					switch event.Subagent.Phase {
					case SubagentStarted:
						started[event.Subagent.Slug] = event.Subagent.ID
						if got, want := event.Subagent.Stats.State, SubagentPreparing; got != want {
							t.Errorf("accepted state = %q, want %q", got, want)
						}
					case SubagentFinished:
						finished[event.Subagent.Slug] = event.Subagent.ID
						if got, want := event.Subagent.Stats.TerminalReason, SubagentTerminalNormalCompletion; got != want {
							t.Errorf("child terminal = %q, want %q", got, want)
						}
					}
				}
				if got, want := len(startedCalls), 3; got != want {
					t.Errorf("started tool calls = %d, want %d", got, want)
				}
				for id := range startedCalls {
					if got, want := doneCalls[id], 1; got != want {
						t.Errorf("%s ToolDone count = %d, want %d", id, got, want)
					}
				}
				if got, want := len(started), 2; got != want {
					t.Errorf("accepted rows = %d, want %d", got, want)
				}
				if !reflect.DeepEqual(finished, started) {
					t.Errorf("finished identities = %v, want %v", finished, started)
				}
			})
		})
	}
}

func TestParallelSubagentSteeringAndHandoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		releaseWorker, releaseOther := make(chan struct{}), make(chan struct{})
		requests := make(chan *llm.Request, 2)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
			release, final := releaseWorker, "worker final"
			if slices.ContainsFunc(request.Messages, func(message llm.Message) bool { return message.Text == "other assignment" }) {
				release, final = releaseOther, "other final"
			}
			select {
			case requests <- request:
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
			select {
			case <-release:
				return laneTextResponse(final), nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}}, nil, nil, &laneSubagentFixture{selectionGate: gate})
		parent := fixture.running.agent
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "work"})
		if result.Error != nil {
			t.Fatalf("accept: %v", result.Error)
		}
		<-fixture.selector.requests
		for _, body := range []string{"first", "second"} {
			if got, err := parent.askMessage(t.Context(), "worker", body); err != nil || got != 1 {
				t.Fatalf("preparing delivery = (%d, %v), want (1, nil)", got, err)
			}
		}
		close(gate)
		request := <-requests
		want := steeringBlock("main", "Steering message from parent (main agent):", "first") + "\n\n" + steeringBlock("main", "Steering message from parent (main agent):", "second")
		if got := slices.ContainsFunc(request.Messages, func(message llm.Message) bool {
			return message.Role == llm.RoleUser && message.Text == want
		}); !got {
			t.Errorf("first inference contains FIFO steering = %t, want true", got)
		}
		other := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete a second assignment", "slug": "other", "message": "other assignment"})
		if other.Error != nil {
			t.Fatalf("accept other: %v", other.Error)
		}
		<-requests
		if got, want := NewWorkTree(parent).LiveWork(t.Context()).Subagents, 2; got != want {
			t.Errorf("parallel children = %d, want %d", got, want)
		}
		if result, err := parent.handleMessage(t.Context(), tools.MessageRequest{Target: "worker", Body: "running"}); err != nil || result.Delivered != 1 {
			t.Fatalf("running delivery = (%d, %v), want (1, nil)", result.Delivered, err)
		}
		children := &childrenRequest{slug: "worker", response: make(chan []*Agent, 1)}
		if err := parent.Ask(t.Context(), children); err != nil {
			t.Fatalf("children: %v", err)
		}
		active := <-children.response
		if len(active) != 1 {
			t.Fatalf("active children = %d, want 1", len(active))
		}
		if got, want := receiveTestMessage(t, active[0]), (BusMessage{Role: llm.RoleSystem, Content: steeringBlock("main", "Steering message from parent (main agent):", "running")}); got != want {
			t.Errorf("running message = %#v, want %#v", got, want)
		}
		close(releaseOther)
		if got := waitLaneSubagentHandoff(t, fixture); got.SenderSlug != "other" || !strings.Contains(got.Content, "other final") {
			t.Errorf("first terminal = %+v, want other final from other", got)
		}
		close(releaseWorker)
		if got := waitLaneSubagentHandoff(t, fixture); got.SenderSlug != "worker" || !strings.Contains(got.Content, "worker final") {
			t.Errorf("second terminal = %+v, want worker final from worker", got)
		}
	})
}

func TestSubagentPreparingBurstCapacity(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		events := make(chan Event, 2048)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: (&laneProvider{}).respond}, nil, func(event Event) { events <- event }, &laneSubagentFixture{selectionGate: gate})
		parent := fixture.running.agent
		ids := make(map[string]string)
		for i := range maxActiveSubagents {
			slug := fmt.Sprintf("worker%d", i)
			result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": slug, "message": "work"})
			if result.Error != nil {
				t.Fatalf("accept %s: %v", slug, result.Error)
			}
			ids[slug] = laneSubagentID(result.Output)
		}
		selected := make(map[string]bool)
		for range maxActiveSubagents {
			selected[(<-fixture.selector.requests).Metadata.DispatchID] = true
		}
		if got, want := NewWorkTree(parent).LiveWork(t.Context()).Subagents, maxActiveSubagents; got != want {
			t.Errorf("accepted obligations = %d, want %d", got, want)
		}
		full := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "full", "message": "work"})
		if !errors.Is(full.Error, errSubagentCapacity) {
			t.Errorf("full tree error = %v, want %v", full.Error, errSubagentCapacity)
		}
		var queued string
		for slug, id := range ids {
			if selected[id] {
				queued = slug
				break
			}
		}
		if queued == "" {
			t.Fatalf("queued child = empty, want a pending selection")
		}
		inspection := parent.taskHandler(t.Context(), tools.TaskRequest{Op: "inspect", Target: queued})
		if inspection.Error != nil {
			t.Fatalf("inspect preparing child: %v", inspection.Error)
		}
		var snapshot struct {
			Children []tools.TaskInspection `json:"children"`
		}
		if err := json.Unmarshal([]byte(inspection.Output), &snapshot); err != nil {
			t.Fatalf("decode inspection: %v", err)
		}
		if len(snapshot.Children) != 1 {
			t.Fatalf("inspected children = %d, want 1", len(snapshot.Children))
		}
		if got, want := snapshot.Children[0].State, string(SubagentPreparing); got != want {
			t.Errorf("inspected state = %q, want %q", got, want)
		}
		if got := runLaneSubagent(t, fixture, map[string]any{"slug": queued, "message": "resume", "resume": true}); !errors.Is(got.Error, errSubagentNotResumable) {
			t.Errorf("resume preparing child error = %v, want %v", got.Error, errSubagentNotResumable)
		}
		if got, err := parent.askMessage(t.Context(), queued, "steer"); err != nil || got != 1 {
			t.Errorf("message preparing child = (%d, %v), want (1, nil)", got, err)
		}
		if response := parent.taskHandler(t.Context(), tools.TaskRequest{Op: "cancel", Target: queued}); response.Error != nil {
			t.Fatalf("cancel queued child: %v", response.Error)
		}
		cancelled := waitLaneSubagentEventFor(t, events, SubagentFinished, queued, "")
		if got, want := cancelled.Subagent.Stats.TerminalReason, SubagentTerminalCancellation; got != want {
			t.Errorf("queued terminal = %q, want %q", got, want)
		}
		synctest.Wait()
		if got, want := NewWorkTree(parent).LiveWork(t.Context()).Subagents, maxActiveSubagents-1; got != want {
			t.Errorf("obligations after queued cancellation = %d, want %d", got, want)
		}
		replacement := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "replacement", "message": "work"})
		if replacement.Error != nil {
			t.Fatalf("reuse preparing capacity: %v", replacement.Error)
		}
		close(gate)
		synctest.Wait()
		if got, want := NewWorkTree(parent).LiveWork(t.Context()).Subagents, 0; got != want {
			t.Errorf("obligations before terminal consumption = %d, want %d", got, want)
		}
		if got, want := len(laneTakeBus(t, parent)), maxActiveSubagents+3; got != want {
			t.Errorf("terminal notices and capacity advisories = %d, want %d", got, want)
		}
	})
}

func TestSubagentPreparingCancellationHandoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate, executing := make(chan struct{}), make(chan struct{})
		events := make(chan Event, 64)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(executing)
			<-ctx.Done()
			return nil, context.Cause(ctx)
		}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{selectionGate: gate})
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "work"})
		if result.Error != nil {
			t.Fatalf("accept: %v", result.Error)
		}
		<-fixture.selector.requests
		pending, err := fixture.running.agent.askBackgroundChildren(t.Context(), "worker")
		if err != nil || len(pending) != 1 {
			t.Fatalf("preparation snapshot = %v, error %v, want one child, nil", pending, err)
		}
		close(gate)
		<-executing
		pending[0].cancel(errSubagentCancelled)
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalCancellation; got != want {
			t.Errorf("promoted cancellation = %q, want %q", got, want)
		}
		synctest.Wait()
		if got, want := len(laneTakeBus(t, fixture.running.agent)), 1; got != want {
			t.Errorf("terminal notices = %d, want %d", got, want)
		}
		if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 0; got != want {
			t.Errorf("promoted obligations = %d, want %d", got, want)
		}
	})
}

func TestSubagentExecutionTimeoutExcludesPreparation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		executing := make(chan struct{}, 1)
		events := make(chan Event, 64)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			executing <- struct{}{}
			<-ctx.Done()
			return nil, context.Cause(ctx)
		}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{selectionGate: gate})
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "work", "timeout_seconds": 10})
		if result.Error != nil {
			t.Fatalf("accept child: %v", result.Error)
		}
		<-fixture.selector.requests
		time.Sleep(time.Minute)
		if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 1; got != want {
			t.Errorf("preparing obligations past execution timeout = %d, want %d", got, want)
		}
		close(gate)
		<-executing
		time.Sleep(9 * time.Second)
		if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 1; got != want {
			t.Errorf("executing obligations before deadline = %d, want %d", got, want)
		}
		time.Sleep(time.Second)
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalTimeout; got != want {
			t.Errorf("execution terminal = %q, want %q", got, want)
		}
		waitLaneSubagentHandoff(t, fixture)
		_, replay := replayLaneChild(t, fixture, "worker")
		if replay.Terminal == nil {
			t.Fatalf("persisted terminal = nil, want timeout")
		}
		if got, want := replay.Terminal.Outcome, store.DispatchTimeout; got != want {
			t.Errorf("persisted outcome = %q, want %q", got, want)
		}
	})
}

func TestSubagentLakeCleanupFollowsToolExit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	workspace := laneLakeWorkspace(t, home, "worker")
	lake := filepath.Join(workspace, ".lake")
	synctest.Test(t, func(t *testing.T) {
		started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		build := newLaneTool(tools.BashName, func(ctx context.Context, _ jsontext.Value) tools.Result {
			close(started)
			<-ctx.Done()
			close(cancelled)
			<-release
			return tools.Result{Error: context.Cause(ctx)}
		})
		finished := make(chan struct{})
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(context.Context, *llm.Request) (*llm.Response, error) {
			calls := []llm.ToolCall{{
				ID:    "build",
				Name:  tools.BashName,
				Input: jsontext.Value(`{"command":"lake build"}`),
			}}
			return &llm.Response{
				ToolCalls:  calls,
				Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: calls},
				StopReason: llm.StopToolUse,
			}, nil
		}}, nil, func(event Event) {
			if event.Kind == EventSubagent && event.Subagent.Phase == SubagentFinished {
				close(finished)
			}
		}, &laneSubagentFixture{childTools: []tools.Tool{build}})
		result := runLaneSubagent(t, fixture, map[string]any{"directory": workspace, "intent": "Build", "slug": "worker", "message": "Build"})
		if result.Error != nil {
			t.Fatalf("accept worker: %v", result.Error)
		}
		select {
		case <-started:
		case <-finished:
			t.Fatalf("worker finished before calling build: %s", waitLaneSubagentHandoff(t, fixture).Content)
		}
		if !NewWorkTree(fixture.running.agent).CancelID(t.Context(), laneSubagentID(result.Output)) {
			close(release)
			t.Fatalf("cancel worker = false, want true")
		}
		<-cancelled
		synctest.Wait()
		if _, err := os.Stat(lake); err != nil {
			t.Errorf("workspace cache stat before build tool exit = %v, want nil", err)
		}
		close(release)
		<-finished
		if _, err := os.Lstat(lake); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("workspace cache stat after completion = %v, want %v", err, os.ErrNotExist)
		}
	})
}

func laneLakeWorkspace(t *testing.T, home, name string) string {
	t.Helper()
	workspace := filepath.Join(home, ".yah", "jj", testSessionID, "workspaces", name)
	if err := os.MkdirAll(filepath.Join(workspace, ".lake", "build"), 0o700); err != nil {
		t.Fatalf("create workspace Lake cache: %v", err)
	}
	return workspace
}

func TestSubagentPreparingShutdownJoinsTerminalHandoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		events := make(chan Event, 64)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: (&laneProvider{}).respond}, nil, func(event Event) { events <- event }, &laneSubagentFixture{selectionGate: make(chan struct{})})
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "work"})
		if result.Error != nil {
			t.Fatalf("accept child: %v", result.Error)
		}
		<-fixture.selector.requests
		parent := fixture.running.agent
		request := &ShutdownRequest{
			Cancel:   true,
			Cause:    ErrClosed,
			Response: make(chan error, 1),
		}
		if err := parent.Ask(t.Context(), request); err != nil {
			t.Fatalf("canceling shutdown: %v", err)
		}
		if err := <-request.Response; err != nil {
			t.Errorf("shutdown error = %v, want nil", err)
		}
		<-parent.done
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalCancellation; got != want {
			t.Errorf("preparation terminal = %q, want %q", got, want)
		}
		if got, want := parent.activeSubagents, 0; got != want {
			t.Errorf("capacity held after shutdown = %d, want %d", got, want)
		}
		if got, want := len(parent.bus), 1; got != want {
			t.Errorf("terminal notices at shutdown = %d, want %d", got, want)
		}
	})
}

func TestGPTVersionEligibility(t *testing.T) {
	models := laneModels(t)
	catalog := llm.NewFrozenCatalog(map[string]llm.Caps{
		"gpt-6.1-sol": {Supported: []llm.Effort{llm.EffortLow}},
		"gpt-6.2-sol": {Supported: []llm.Effort{llm.EffortHigh}},
	})
	for _, tc := range []struct {
		effort llm.Effort
		want   string
	}{
		{llm.EffortLow, "gpt-6.1-sol"},
		{llm.EffortHigh, "gpt-6.2-sol"},
	} {
		model, err := selectGPTVersion(t.Context(), models, catalog, "gpt-sol", tc.effort)
		if err != nil {
			t.Fatalf("selectGPTVersion(%s): %v", tc.effort, err)
		}
		if got := model.ModelID; got != tc.want {
			t.Errorf("eligible at %s = %s, want %s", tc.effort, got, tc.want)
		}
	}
	if _, err := selectGPTVersion(t.Context(), models, catalog, "gpt-sol", llm.EffortMax); !errors.Is(err, llm.ErrGPTFamily) {
		t.Errorf("ineligible effort error = %v, want %v", err, llm.ErrGPTFamily)
	}
}

func TestGPTSelectorMetadata(t *testing.T) {
	parent := mustNewConfigured(t, &Params{Settings: &store.Runtime{Inference: *laneInference("parent")}, Models: laneModels(t)}, nil, nil)
	tool := &subagentTool{}
	for _, tc := range []struct {
		model  *llm.Model
		family string
	}{
		{llm.CodexGPT61Sol, "gpt-sol"},
		{llm.CodexGPT62Sol, "gpt-sol"},
		{llm.CodexGPT6Astra, "gpt-astra"},
		{llm.CodexGPT56Luna, "gpt-luna"},
	} {
		request, err := tool.selectionRequest(parent, "child", parent.root, subagentInput{Intent: "intent", Message: "task"}, turnInput{model: *tc.model}, llm.EffortHigh)
		if err != nil {
			t.Fatalf("selectionRequest: %v", err)
		}
		if got, want := request.Metadata.Model, tc.family; got != want {
			t.Errorf("caller model = %s, want %s", got, want)
		}
		if !slices.Contains(request.Metadata.Models, tc.family) {
			t.Errorf("selector choices = %v, want family %s", request.Metadata.Models, tc.family)
		}
		if slices.Contains(request.Metadata.Models, tc.model.ModelID) {
			t.Errorf("selector choices expose exact GPT version %s", tc.model.ModelID)
		}
	}
}

func TestGPTDispatchAssignmentAndResume(t *testing.T) {
	const selected = "gpt-sol"
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan codexAgentRequest, 2)
		events := make(chan Event, 64)
		fixture := newLaneSubagentFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			request := readCodexAgentRequest(t, r)
			requests <- request
			writeCodexAgentResponse(t, w, "Task completed")
		}), func(event Event) { events <- event })
		fixture.selector.selected["Delegate within familyOriginal task"] = dispatch.Spec{
			Message: "Selected task",
			Model:   selected,
			Effort:  "inherit",
		}
		var exact string
		for epoch := range 2 {
			fields := map[string]any{"slug": "worker", "intent": "Delegate within family", "message": "Original task", "resume": epoch > 0}
			if epoch == 0 {
				fields["directory"] = "."
			}
			result := runLaneSubagent(t, fixture, fields)
			if result.Error != nil {
				t.Fatalf("epoch %d dispatch: %v", epoch, result.Error)
			}
			request := <-requests
			waitLaneSubagentEventFor(t, events, SubagentStarted, "worker", "")
			finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "worker", "")
			handoff := waitLaneSubagentHandoff(t, fixture)
			_, replay, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "worker")
			if err := lease.Close(); err != nil {
				t.Fatalf("close lease: %v", err)
			}
			baseline := replay.EffectiveBaseline
			if epoch == 0 {
				exact = baseline.Inference.Model.ModelID
				if !slices.Contains([]string{"gpt-6.1-sol", "gpt-6.2-sol"}, exact) {
					t.Fatalf("sampled version = %s, want a supported Sol", exact)
				}
			}
			if got := request.Model; got != exact {
				t.Errorf("epoch %d model = %s, want %s", epoch, got, exact)
			}
			if got, want := request.Reasoning.Effort, llm.EffortLow; got != want {
				t.Errorf("epoch %d effort = %s, want %s", epoch, got, want)
			}
			if got := finished.Subagent.Stats.ModelName; got != exact {
				t.Errorf("epoch %d TUI model = %s, want %s", epoch, got, exact)
			}
			if got, want := strings.Contains(handoff.Content, exact), false; got != want {
				t.Errorf("epoch %d exact version in delivery = %t, want %t", epoch, got, want)
			}
			if got := baseline.Inference.Model.ModelID; got != exact {
				t.Errorf("epoch %d recorded model = %s, want %s", epoch, got, exact)
			}
			if got, want := baseline.RequestedEffort, llm.EffortLow; got != want {
				t.Errorf("epoch %d recorded effort = %s, want %s", epoch, got, want)
			}
			if got := baseline.SelectionResponse.Spec.Model; got != selected {
				t.Errorf("epoch %d selection attribution = %s, want %s", epoch, got, selected)
			}
		}
		if got := len(fixture.selector.requests); got != 1 {
			t.Errorf("selector calls = %d, want 1", got)
		}
	})
}

func TestClaudeSelectorMetadata(t *testing.T) {
	t.Parallel()
	const hosted = "ant/claude-sonnet-5-5"
	parent := mustNewConfigured(t, &Params{
		Settings: &store.Runtime{Inference: *laneInference("parent")},
		Models:   laneModels(t),
	}, nil, nil)
	const directory = "/caller-prepared"
	tool := &subagentTool{}
	request, err := tool.selectionRequest(parent, "child", directory, subagentInput{Intent: "review", Message: "task"}, turnInput{
		model: llm.Model{Backend: llm.Ant, ModelID: "claude-sonnet-5-5"},
	}, llm.EffortHigh)
	if err != nil {
		t.Fatalf("selectionRequest: %v", err)
	}
	if got := request.Metadata.Repository; got != directory {
		t.Errorf("selector directory = %q, want %q", got, directory)
	}
	if got := request.Metadata.Model; got != hosted {
		t.Errorf("caller selector = %q, want %q", got, hosted)
	}
	for _, model := range claude.Models() {
		if got := slices.Contains(request.Metadata.Models, model); got != true {
			t.Errorf("native %q advertised = %t, want %t", model, got, true)
		}
	}
	if got, want := slices.Contains(request.Metadata.Models, hosted), os.Getenv("YAH_ALLOW_CLAUDE_API") == "1"; got != want {
		t.Errorf("hosted %q advertised = %t, want %t", hosted, got, want)
	}
	for _, alias := range []string{"claude-opus", "claude-opus-5-5"} {
		if slices.Contains(request.Metadata.Models, alias) {
			t.Errorf("retired or unqualified selector %q advertised", alias)
		}
	}
}

func TestHostedClaudeAssignmentAndResume(t *testing.T) {
	t.Parallel()
	if os.Getenv("YAH_ALLOW_CLAUDE_API") != "1" {
		t.Skip("hosted Claude is disabled")
	}
	const id = "claude-sonnet-5-5"
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan string, 2)
		events := make(chan Event, 64)
		fixture := newLaneSubagentFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				Model string `json:"model"`
			}
			if err := json.UnmarshalRead(r.Body, &request); err != nil {
				t.Errorf("decode Ant request: %v", err)
				return
			}
			requests <- request.Model
			writeThinkAntResponse(t, w, "Task completed")
		}), func(event Event) { events <- event })
		fixture.selector.selected["Review changesTask"] = dispatch.Spec{
			Message: "Selected task",
			Model:   "ant/" + id,
			Effort:  "high",
		}
		for epoch := range 2 {
			input := map[string]any{"slug": "review", "message": "Continue", "resume": true}
			if epoch == 0 {
				input = map[string]any{"slug": "review", "directory": ".", "intent": "Review changes", "message": "Task"}
			}
			result := runLaneSubagent(t, fixture, input)
			if result.Error != nil {
				t.Fatalf("epoch %d dispatch: %v", epoch, result.Error)
			}
			started := waitLaneSubagentEventFor(t, events, SubagentStarted, "review", "")
			wantPreparing := ""
			if epoch > 0 {
				wantPreparing = "ant/" + id
			}
			if got := started.Subagent.Stats.ModelName; got != wantPreparing {
				t.Errorf("epoch %d preparing model = %q, want %q", epoch, got, wantPreparing)
			}
			for {
				event := <-events
				if event.Kind != EventSubagent || event.Subagent.Slug != "review" {
					continue
				}
				if got, want := event.Subagent.Stats.ModelName, "ant/"+id; got != want {
					t.Errorf("epoch %d phase %v state %s UI model = %q, want %q", epoch, event.Subagent.Phase, event.Subagent.Stats.State, got, want)
				}
				if event.Subagent.Phase == SubagentFinished {
					break
				}
			}
			select {
			case got := <-requests:
				if got != id {
					t.Errorf("epoch %d provider model = %q, want %q", epoch, got, id)
				}
			default:
				t.Errorf("epoch %d: no hosted provider request", epoch)
			}
			notice := waitLaneSubagentHandoff(t, fixture)
			if strings.Contains(notice.Content, "Native Claude model:") {
				t.Errorf("hosted completion has native provenance: %q", notice.Content)
			}
			_, replay, lease := leaseLaneNestedChild(t, fixture, fixture.journal, "review")
			if err := lease.Close(); err != nil {
				t.Fatalf("close lease: %v", err)
			}
			if replay.Terminal == nil || replay.Terminal.Outcome != store.DispatchOK {
				t.Errorf("epoch %d terminal = %+v, want successful completion", epoch, replay.Terminal)
			}
			baseline := replay.EffectiveBaseline
			if baseline.Claude != nil {
				t.Error("hosted baseline has native Claude invocation")
			}
			if got := baseline.Inference.Model.ModelID; got != id {
				t.Errorf("epoch %d journal model = %q, want %q", epoch, got, id)
			}
			if got, want := baseline.Directory, fixture.root; got != want {
				t.Errorf("epoch %d journal directory = %q, want %q", epoch, got, want)
			}
			if baseline.SelectionResponse == nil {
				t.Fatal("missing persisted selection")
			}
			if got, want := baseline.SelectionResponse.Spec.Model, "ant/"+id; got != want {
				t.Errorf("epoch %d selected model = %q, want %q", epoch, got, want)
			}
		}
		if got, want := len(fixture.selector.requests), 1; got != want {
			t.Errorf("selector calls = %d, want %d", got, want)
		}
	})
}
