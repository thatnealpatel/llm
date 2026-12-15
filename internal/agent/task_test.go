package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

type laneProvider struct {
	mu        sync.Mutex
	responses []*llm.Response
	requests  []*llm.Request
}

func (p *laneProvider) respond(_ context.Context, request *llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, request)
	if len(p.responses) == 0 {
		return laneTextResponse("done"), nil
	}
	response := p.responses[0]
	p.responses = p.responses[1:]
	return response, nil
}

func (p *laneProvider) Requests() []*llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*llm.Request(nil), p.requests...)
}

type spillMetadataProvider struct {
	mu       sync.Mutex
	requests []*llm.Request
	response *llm.Response
	err      error
}

func (p *spillMetadataProvider) respond(_ context.Context, request *llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	p.requests = append(p.requests, request)
	p.mu.Unlock()
	return p.response, p.err
}

func (p *spillMetadataProvider) Requests() []*llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*llm.Request(nil), p.requests...)
}

func spillMetadataResponse(text string) *llm.Response {
	return &llm.Response{
		Text:       text,
		Message:    llm.Message{Role: llm.RoleAssistant, Text: text},
		StopReason: llm.StopEndTurn,
	}
}

func laneTextResponse(text string) *llm.Response {
	return &llm.Response{
		Text:       text,
		Message:    llm.Message{Role: llm.RoleAssistant, Text: text},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{In: 1, Out: 1},
	}
}

func laneModel() *llm.Model {
	return &llm.Model{
		ModelID:         llm.ORDeepSeekV41Flash.ModelID,
		Backend:         llm.OpenCode,
		URI:             "http://example.test",
		MaxOutputTokens: 4096,
		ContextWindow:   128000,
		Compaction:      32_000,
		Temperature:     0.5,
		ChatTimeout:     llm.Duration(5 * time.Minute),
	}
}

func laneInference(prompt string) *store.InferenceSettings {
	if prompt == "" {
		prompt = "system"
	}
	return &store.InferenceSettings{
		Model:        *laneModel(),
		Effort:       llm.EffortLow,
		SystemPrompt: prompt,
	}
}

func laneModels(t *testing.T) *llm.Registry {
	t.Helper()
	models, err := llm.NewRegistry(laneModel().URI)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return models
}

func newLaneTool(name string, run func(context.Context, jsontext.Value) tools.Result) *testTool {
	return &testTool{
		Name:    name,
		Schema:  tools.Parameters{},
		RunFunc: run,
	}
}

type laneRunningAgent struct {
	agent            *Agent
	done             chan error
	once             sync.Once
	drainErr, runErr error
}

func startLaneAgent(t *testing.T, params Params) *laneRunningAgent {
	t.Helper()
	if params.Settings == nil {
		params.Settings = &store.Runtime{Inference: *laneInference("system")}
	}
	if params.HTTPClient == nil {
		params.HTTPClient = testClient(t, scriptHandler{complete: (&laneProvider{}).respond})
	}
	if params.Models == nil {
		params.Models = laneModels(t)
	}
	if params.Catalog == nil {
		params.Catalog = stubCatalog()
	}
	agent, err := New(t.Context(), &params)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	running := &laneRunningAgent{agent: agent, done: make(chan error, 1)}
	go func() { running.done <- agent.Run(context.WithoutCancel(t.Context())) }()
	t.Cleanup(func() { running.stop(t, true) })
	return running
}

func (r *laneRunningAgent) stop(t *testing.T, cancel bool) {
	t.Helper()
	r.once.Do(func() {
		if cancel {
			requestCanceling(context.WithoutCancel(t.Context()), r.agent, ErrClosed)
		}
		r.drainErr = r.agent.drain(context.WithoutCancel(t.Context()))
		r.runErr = <-r.done
	})
	if r.drainErr != nil {
		t.Errorf("drain error = %v, want nil", r.drainErr)
	}
	if r.runErr != nil {
		t.Errorf("Run error = %v, want nil", r.runErr)
	}
}

func laneTakeBus(t *testing.T, agent *Agent) []BusMessage {
	t.Helper()
	request := &busTakeRequest{response: make(chan busBatch, 1)}
	if err := agent.Ask(t.Context(), request); err != nil {
		t.Fatalf("take bus: %v", err)
	}
	messages := (<-request.response).messages
	ack := &busAckRequest{count: len(messages), response: make(chan struct{})}
	if err := agent.Ask(t.Context(), ack); err != nil {
		t.Fatalf("ack bus: %v", err)
	}
	<-ack.response
	return messages
}

func laneBash(t *testing.T, a *Agent, slug, command string, seconds *int) tools.Result {
	t.Helper()
	args := map[string]any{"command": command}
	if slug != "" {
		args["background"] = slug
	}
	if seconds != nil {
		args["timeout_seconds"] = *seconds
	}
	input, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	executor := newToolExecutor(a, turnInput{model: *laneModel(), provider: a.provider})
	_, result, _ := executor.runTool(t.Context(), toolRequest{
		AgentID: a.id,
		Tool:    tools.BashName,
		Input:   input,
	})
	return result
}

func laneTask(t *testing.T, agent *Agent, request tools.TaskRequest) tools.TaskResponse {
	t.Helper()
	return agent.taskHandler(t.Context(), request)
}

func assertSpillMetadata(t *testing.T, output, format, summary string) {
	t.Helper()
	_, encoded, found := strings.Cut(output, "; metadata: ")
	if !found {
		t.Fatalf("metadata present = %t, want true", found)
	}
	var metadata spillMetadata
	if err := json.Unmarshal([]byte(strings.TrimSuffix(encoded, "</yah>")), &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if got, want := metadata.Format, format; got != want {
		t.Errorf("format = %q, want %q", got, want)
	}
	if got, want := metadata.Summary, summary; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

func TestToolEventsDistinguishUnregisteredCalls(t *testing.T) {
	executor := toolExecutor{tools: []registeredTool{registerTool(yieldTool())}}
	for _, name := range []string{yieldName, "toolash"} {
		call := newToolCall(toolRequest{Tool: name})
		event := executor.toolEvent(call, ToolStart, "", completedToolCall{})
		if got, want := event.Unregistered, name == "toolash"; got != want {
			t.Errorf("%s unregistered = %t, want %t", name, got, want)
		}
	}
}

func TestToolOutputWithoutSpillSkipsMetadata(t *testing.T) {
	t.Parallel()
	classifier := &spillMetadataProvider{response: spillMetadataResponse(`{"format":"prose","summary":"short output"}`)}
	worker := &testTool{
		Name: "short", Schema: tools.Parameters{}, SpillThreshold: 0.5,
		RunFunc: func(context.Context, jsontext.Value) tools.Result { return tools.Result{Output: "short"} },
	}
	running := startLaneAgent(t, Params{
		SessionID: testSessionID, Tools: []tools.Tool{worker},
		Models: testModels(t), Catalog: stubCatalog(),
		HTTPClient: testClient(t, &fixtureRouter{spill: scriptHandler{complete: classifier.respond}}),
	})
	executor := newToolExecutor(running.agent, turnInput{
		model:    *laneModel(),
		provider: running.agent.provider,
	})
	_, result, _ := executor.runTool(t.Context(), toolRequest{
		AgentID: running.agent.id,
		Tool:    "short",
		Input:   jsontext.Value(`{}`),
	})
	if got, want := result.Output, "short"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	if got, want := len(classifier.Requests()), 0; got != want {
		t.Errorf("classifier requests = %d, want %d", got, want)
	}
}

func TestAnalyzeSpillJSON(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, content, format string }{
		{"Object", `{"items":[{"nested":{"key":1}}]}`, "json"},
		{"Array", `[{"a":1},[2],true]`, "json"},
		{"NDJSON", "{\"a\":1}\n{\"b\":2}\n", "ndjson"},
		{"Stream", "{\n\"a\":1\n}\n[true]", "json-stream"},
		{"AdjacentValues", `{"a":1}{"b":2}`, "json-stream"},
		{"SameLineValues", `{"a":1} {"b":2}`, "json-stream"},
		{"Empty", " \n\t", ""},
		{"TrailingGarbage", "{\"a\":1}\ninvalid", ""},
		{"Text", "plain text", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got, want := analyzeSpillJSON([]byte(test.content)), test.format; got != want {
				t.Errorf("format = %q, want %q", got, want)
			}
		})
	}
}

func TestTaskAdmissionCancellationAndCleanup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, 2)
		cancelled := make(chan error, 2)
		release := make(chan struct{})
		worker := newLaneTool(tools.BashName, func(ctx context.Context, _ jsontext.Value) tools.Result {
			started <- struct{}{}
			<-ctx.Done()
			cancelled <- context.Cause(ctx)
			<-release
			return tools.Result{Error: context.Cause(ctx)}
		})
		running := startLaneAgent(t, Params{
			Tools: []tools.Tool{worker, tools.TaskTool()},
			ID:    "task-owner",
		})
		if response := laneBash(t, running.agent, "same", "hold", nil); response.Error != nil {
			t.Fatalf("start task: %v", response.Error)
		} else if got, want := response.Output, `Task "same" started.`; got != want {
			t.Errorf("start output = %q, want %q", got, want)
		}
		<-started
		if response := laneTask(t, running.agent, tools.TaskRequest{Op: "tail", Target: "same"}); response.Error != nil {
			t.Fatalf("tail empty task: %v", response.Error)
		} else if got, want := response.Output, ""; got != want {
			t.Errorf("raw empty tail output = %q, want %q", got, want)
		}
		if got := laneBash(t, running.agent, "same", "hold", nil).Error; !errors.Is(got, errDuplicateTaskSlug) {
			t.Errorf("duplicate error = %v, want %v", got, errDuplicateTaskSlug)
		}
		if response := laneTask(t, running.agent, tools.TaskRequest{Op: "cancel", Target: "same"}); response.Error != nil {
			t.Fatalf("cancel task: %v", response.Error)
		}
		if got := <-cancelled; !errors.Is(got, errTaskCancelled) {
			t.Errorf("cancellation cause = %v, want %v", got, errTaskCancelled)
		}
		if got, want := NewWorkTree(running.agent).LiveWork(t.Context()).Tasks, 1; got != want {
			t.Errorf("tasks before worker completion = %d, want %d", got, want)
		}
		if got := laneBash(t, running.agent, "same", "hold", nil).Error; !errors.Is(got, errDuplicateTaskSlug) {
			t.Errorf("reuse before cleanup error = %v, want %v", got, errDuplicateTaskSlug)
		}
		close(release)
		synctest.Wait()
		if got, want := NewWorkTree(running.agent).LiveWork(t.Context()).Tasks, 0; got != want {
			t.Errorf("tasks after worker completion = %d, want %d", got, want)
		}
		if response := laneBash(t, running.agent, "same", "hold", nil); response.Error != nil {
			t.Fatalf("reuse task slug: %v", response.Error)
		}
		<-started
		if response := laneTask(t, running.agent, tools.TaskRequest{Op: "cancel", Target: "same"}); response.Error != nil {
			t.Fatalf("cancel reused task: %v", response.Error)
		}
		synctest.Wait()
	})
}

func TestTaskBashCleanupReport(t *testing.T) {
	const output = "stdout says all workers stopped"
	for _, test := range []struct {
		name      string
		outcome   Outcome
		execution *tools.BashExecution
		status    string
	}{
		{
			name:      "Cancelled",
			outcome:   OutcomeCancelled,
			execution: &tools.BashExecution{ProcessExited: true, ScopeStoppedOrAbsent: true},
			status:    "was cancelled. The tracked process exited. Its systemd scope was stopped or absent. Workers in independent scopes were not checked.",
		},
		{
			name:      "FailedStop",
			outcome:   OutcomeTimeout,
			execution: &tools.BashExecution{ProcessExited: true},
			status:    "timed out. The tracked process exited. Its systemd scope could not be confirmed stopped. Workers in independent scopes were not checked.",
		},
		{
			name:    "NotStarted",
			outcome: OutcomeCancelled,
			status:  "was cancelled.",
		},
		{
			name:      "Success",
			outcome:   OutcomeOK,
			execution: &tools.BashExecution{ProcessExited: true, ScopeStoppedOrAbsent: true},
			status:    "finished.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := tools.Result{Output: output, BashExecution: test.execution}
			got := taskResultContent("job", tools.BashName, Terminal{Outcome: test.outcome}, result)
			want := llm.YahHarness(`Task "job" (tool_bash) `+test.status) + "\n\n" + llm.YahExternal(tools.BashName, "Last output:\n"+output)
			if got != want {
				t.Errorf("completion = %q, want %q", got, want)
			}
		})
	}
}

func TestTaskTimeoutPolicies(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		seconds     *int
		wantTimeout time.Duration
		wantCause   error
		cancel      bool
	}{
		{
			name:        "Default",
			wantTimeout: 15 * time.Minute,
			wantCause:   errTaskTimeout,
		},
		{
			name:        "Positive",
			seconds:     new(2),
			wantTimeout: 2 * time.Second,
			wantCause:   errTaskTimeout,
		},
		{
			name:      "OwnerBound",
			seconds:   new(0),
			wantCause: errTaskCancelled,
			cancel:    true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				events := make(chan Event, 4)
				started := make(chan struct{})
				cause := make(chan error, 1)
				worker := newLaneTool(tools.BashName, func(ctx context.Context, _ jsontext.Value) tools.Result {
					close(started)
					<-ctx.Done()
					cause <- context.Cause(ctx)
					return tools.Result{Error: context.Cause(ctx)}
				})
				running := startLaneAgent(t, Params{
					Tools: []tools.Tool{worker, tools.TaskTool()},
					ID:    "timeout-owner",
					Sink:  func(event Event) { events <- event },
				})
				if response := laneBash(t, running.agent, "timed", "wait", test.seconds); response.Error != nil {
					t.Fatalf("start task: %v", response.Error)
				}
				<-started
				start := <-events
				if got, want := start.Tool.Timeout, test.wantTimeout; got != want {
					t.Errorf("timeout = %s, want %s", got, want)
				}
				if test.cancel {
					if response := laneTask(t, running.agent, tools.TaskRequest{Op: "cancel", Target: "timed"}); response.Error != nil {
						t.Fatalf("cancel task: %v", response.Error)
					}
				}
				if got := <-cause; !errors.Is(got, test.wantCause) {
					t.Errorf("cause = %v, want %v", got, test.wantCause)
				}
				synctest.Wait()
			})
		})
	}
}

func TestTaskProgressTailBounds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reported := make(chan struct{})
		release := make(chan struct{})
		newest := fmt.Sprintf("line-%04d", taskRingCap+31)
		oversized := strings.Repeat("é", taskProgressEntryByteCap) + string([]byte{0xff}) + "\n"
		worker := newLaneTool(tools.BashName, func(ctx context.Context, _ jsontext.Value) tools.Result {
			progress := tools.ProgressWriter(ctx, io.Discard)
			for i := range taskRingCap + 32 {
				if _, err := fmt.Fprintf(progress, "line-%04d\n", i); err != nil {
					return tools.Result{Error: err}
				}
			}
			if _, err := io.WriteString(progress, oversized); err != nil {
				return tools.Result{Error: err}
			}
			close(reported)
			select {
			case <-release:
				return tools.Result{Output: "done"}
			case <-ctx.Done():
				return tools.Result{Error: context.Cause(ctx)}
			}
		})
		running := startLaneAgent(t, Params{
			Tools: []tools.Tool{worker, tools.TaskTool()},
			ID:    "progress-owner",
		})
		if response := laneBash(t, running.agent, "stream", "report", nil); response.Error != nil {
			t.Fatalf("start task: %v", response.Error)
		}
		<-reported
		synctest.Wait()
		latest := laneTask(t, running.agent, tools.TaskRequest{
			Op:     "tail",
			Target: "stream",
			Lines:  1,
		})
		if latest.Error != nil {
			t.Fatalf("tail latest progress: %v", latest.Error)
		}
		if len(latest.Output) > taskProgressEntryByteCap || !utf8.ValidString(latest.Output) {
			t.Errorf("latest progress bytes = %d, valid = %t, want <= %d and valid", len(latest.Output), utf8.ValidString(latest.Output), taskProgressEntryByteCap)
		}
		marker := fmt.Sprintf("...(progress truncated from %d bytes; showing tail)\n", len(oversized))
		if got, want := strings.HasPrefix(latest.Output, marker), true; got != want {
			t.Errorf("latest progress has truncation marker = %t, want %t", got, want)
		}
		if got, want := strings.HasSuffix(latest.Output, "�\n"), true; got != want {
			t.Errorf("latest progress has replacement suffix = %t, want %t", got, want)
		}
		tail := laneTask(t, running.agent, tools.TaskRequest{
			Op:     "tail",
			Target: "stream",
			Lines:  taskRingCap * 2,
		})
		if tail.Error != nil {
			t.Fatalf("tail progress: %v", tail.Error)
		}
		if got := strings.Count(tail.Output, "line-"); got > taskRingCap {
			t.Errorf("retained progress lines = %d, want <= %d", got, taskRingCap)
		}
		if got, want := strings.Contains(tail.Output, newest), true; got != want {
			t.Errorf("tail contains newest progress = %t, want %t", got, want)
		}
		if len(tail.Output) > taskRingByteCap+taskRingCap-1 || strings.Contains(tail.Output, "line-0000") {
			t.Errorf("tail bytes = %d, oldest retained = %t, want bounded retained suffix", len(tail.Output), strings.Contains(tail.Output, "line-0000"))
		}
		close(release)
		synctest.Wait()
	})
}

func TestTaskOwnerIsolationAndExactlyOnceCompletion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started := make(chan string, 2)
		release := make(chan struct{})
		worker := newLaneTool(tools.BashName, func(ctx context.Context, input jsontext.Value) tools.Result {
			cmd, _ := tools.ParseBash(input)
			name := cmd.Command
			started <- name
			if name == "complete" {
				return tools.Result{Output: strings.Repeat("x", taskCompletionByteCap*2) + string([]byte{0xff})}
			}
			<-ctx.Done()
			<-release
			return tools.Result{Error: context.Cause(ctx)}
		})
		firstEvents, secondEvents := make(chan Event, 4), make(chan Event, 4)
		first := startLaneAgent(t, Params{
			Tools: []tools.Tool{worker, tools.TaskTool()},
			ID:    "first-owner",
			Sink:  func(event Event) { firstEvents <- event },
		})
		second := startLaneAgent(t, Params{
			Tools: []tools.Tool{worker, tools.TaskTool()},
			ID:    "second-owner",
			Sink:  func(event Event) { secondEvents <- event },
		})
		if response := laneBash(t, first.agent, "same", "complete", nil); response.Error != nil {
			t.Fatalf("start first task: %v", response.Error)
		}
		if response := laneBash(t, second.agent, "same", "blocked", nil); response.Error != nil {
			t.Fatalf("start second task: %v", response.Error)
		}
		for range 2 {
			<-started
		}
		synctest.Wait()
		if got := pendingInputForTest(t, first.agent); got.Count != 1 || !slices.Equal(got.SenderSlugs, []string{"same"}) {
			t.Errorf("first owner pending input = %+v, want one completion from same", got)
		}
		if got, want := busPendingForTest(t, second.agent), 0; got != want {
			t.Errorf("second owner bus = %d, want %d", got, want)
		}
		if response := laneTask(t, first.agent, tools.TaskRequest{Op: "cancel", Target: "same"}); !errors.Is(response.Error, errNoCancellableWork) {
			t.Errorf("completed task cancellation error = %v, want %v", response.Error, errNoCancellableWork)
		}
		if response := laneTask(t, second.agent, tools.TaskRequest{Op: "cancel", Target: "same"}); response.Error != nil {
			t.Fatalf("cancel second task: %v", response.Error)
		}
		close(release)
		synctest.Wait()
		messages := laneTakeBus(t, first.agent)
		if got, want := len(messages), 1; got != want {
			t.Fatalf("first owner completions = %d, want %d", got, want)
		}
		if want := `<yah type="external" source="tool_bash">Last output:`; !strings.Contains(messages[0].Content, want) {
			t.Errorf("completion = %q, want source envelope %q", messages[0].Content, want)
		}
		if len(messages[0].Content) > taskCompletionByteCap || !utf8.ValidString(messages[0].Content) || !strings.Contains(messages[0].Content, "finished") {
			t.Errorf("completion bytes = %d, valid = %t, want bounded valid completion", len(messages[0].Content), utf8.ValidString(messages[0].Content))
		}
		messages = laneTakeBus(t, second.agent)
		if got, want := len(messages), 1; got != want {
			t.Fatalf("second owner completions = %d, want %d", got, want)
		}
		if !strings.Contains(messages[0].Content, "cancelled") {
			t.Errorf("cancelled completion = %q, want cancellation", messages[0].Content)
		}
		for name, events := range map[string]<-chan Event{"first": firstEvents, "second": secondEvents} {
			done := 0
			for len(events) > 0 {
				if event := <-events; event.Kind == EventTool && event.Tool.Phase == ToolDone {
					done++
				}
			}
			if got, want := done, 1; got != want {
				t.Errorf("%s owner terminal events = %d, want %d", name, got, want)
			}
		}
	})
}

func TestTaskCancelFinishRaceHasOneTerminal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		cancelFirst bool
		want        Outcome
	}{
		{name: "FinishWins", want: OutcomeOK}, {
			name:        "CancelWins",
			cancelFirst: true,
			want:        OutcomeCancelled,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
				worker := newLaneTool(tools.BashName, func(ctx context.Context, _ jsontext.Value) tools.Result {
					close(started)
					select {
					case <-release:
						return tools.Result{Output: "complete"}
					case <-ctx.Done():
						close(cancelled)
						<-release
						return tools.Result{Error: context.Cause(ctx)}
					}
				})
				events := make(chan Event, 8)
				running := startLaneAgent(t, Params{
					Tools: []tools.Tool{worker, tools.TaskTool()},
					ID:    "race-owner",
					Sink:  func(event Event) { events <- event },
				})
				if response := laneBash(t, running.agent, "race", "race", nil); response.Error != nil {
					t.Fatalf("start task: %v", response.Error)
				}
				<-started
				if test.cancelFirst {
					if response := laneTask(t, running.agent, tools.TaskRequest{Op: "cancel", Target: "race"}); response.Error != nil {
						t.Fatalf("cancel task: %v", response.Error)
					}
					<-cancelled
					close(release)
				} else {
					close(release)
				}
				synctest.Wait()
				if response := laneTask(t, running.agent, tools.TaskRequest{Op: "cancel", Target: "race"}); !errors.Is(response.Error, errNoCancellableWork) {
					t.Errorf("late cancellation error = %v, want %v", response.Error, errNoCancellableWork)
				}
				done := 0
				var terminal Terminal
				for len(events) > 0 {
					event := <-events
					if event.Kind == EventTool && event.Tool.Phase == ToolDone {
						done++
						terminal = event.Tool.Terminal
					}
				}
				if got, want := done, 1; got != want {
					t.Errorf("terminal events = %d, want %d", got, want)
				}
				if got := terminal.Outcome; got != test.want {
					t.Errorf("terminal outcome = %v, want %v", got, test.want)
				}
				if got, want := busPendingForTest(t, running.agent), 1; got != want {
					t.Errorf("completion messages = %d, want %d", got, want)
				}
			})
		})
	}
}

func TestDecodeOpenAlexMetadata(t *testing.T) {
	t.Parallel()
	input := map[string]any{"results": []any{map[string]any{"id": "W1", "abstract": nil}}, "a/b~c": map[string]any{"": true}}
	for _, test := range []struct {
		name, text string
		valid      bool
	}{
		{"Identity", `{"summary":"One work","fields":[{"path":"/results/0/id","description":"Work identity"}]}`, true},
		{"EscapedPointer", `{"summary":"Provider fields","fields":[{"path":"/a~1b~0c/","description":"Empty key"}]}`, true},
		{"NullTarget", `{"summary":"Missing abstract","fields":[{"path":"/results/0/abstract","description":"Unavailable abstract"}]}`, true},
		{"EmptyFields", `{"summary":"No annotations","fields":[]}`, true},
		{"WrongCase", `{"Summary":"Works","fields":[]}`, false},
		{"MissingFields", `{"summary":"Works"}`, false},
		{"NullFields", `{"summary":"Works","fields":null}`, false},
		{"NullSummary", `{"summary":null,"fields":[]}`, false},
		{"UnknownField", `{"summary":"Works","fields":[{"path":"/results","description":"Works","extra":true}]}`, false},
		{"MissingDescription", `{"summary":"Works","fields":[{"path":"/results"}]}`, false},
		{"UnknownTarget", `{"summary":"Works","fields":[{"path":"/results/0/url","description":"URL"}]}`, false},
		{"LeadingZero", `{"summary":"Works","fields":[{"path":"/results/00/id","description":"Identity"}]}`, false},
		{"AppendIndex", `{"summary":"Works","fields":[{"path":"/results/-","description":"Work"}]}`, false},
		{"InvalidEscape", `{"summary":"Works","fields":[{"path":"/a~2b","description":"Field"}]}`, false},
		{"ScalarChild", `{"summary":"Works","fields":[{"path":"/results/0/id/child","description":"Field"}]}`, false},
		{"TrailingJSON", `{"summary":"Works","fields":[]} {}`, false},
		{"DuplicateName", `{"summary":"First","summary":"Second","fields":[]}`, false},
		{"SummaryByteLimit", `{"summary":"` + strings.Repeat("x", 321) + `","fields":[]}`, false},
		{"SummaryWordLimit", `{"summary":"` + strings.Repeat("a ", 61) + `","fields":[]}`, false},
		{"PathLimit", `{"summary":"Works","fields":[{"path":"/` + strings.Repeat("x", 200) + `","description":"Field"}]}`, false},
		{"DescriptionLimit", `{"summary":"Works","fields":[{"path":"/results","description":"` + strings.Repeat("x", 161) + `"}]}`, false},
		{"FieldLimit", `{"summary":"Works","fields":[` + strings.Repeat(`{"path":"/results","description":"Works"},`, 8) + `{"path":"/results","description":"Works"}]}`, false},
		{"ResponseLimit", `{"summary":"Works","fields":[]}` + strings.Repeat(" ", 4<<10), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			metadata, err := decodeOpenAlexMetadata(spillMetadataResponse(test.text), input)
			if test.valid {
				if err != nil {
					t.Fatalf("decode metadata: %v", err)
				}
				if metadata == nil {
					t.Errorf("metadata present = %v, want true", false)
				}
			} else if !errors.Is(err, errInvalidOpenAlexMetadata) {
				t.Errorf("decode error = %v, want %v", err, errInvalidOpenAlexMetadata)
			}
		})
	}
}

func TestOpenAlexMetadataRejectsIncompleteResponse(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*llm.Response)
	}{
		{"ToolCalls", func(r *llm.Response) { r.ToolCalls = []llm.ToolCall{{Name: tools.OpenAlexName}} }},
		{"MessageToolCalls", func(r *llm.Response) { r.Message.ToolCalls = []llm.ToolCall{{Name: tools.OpenAlexName}} }},
		{"ToolID", func(r *llm.Response) { r.Message.ToolID = "call" }},
		{"NonEndStop", func(r *llm.Response) { r.StopReason = llm.StopMaxTokens }},
		{"ProviderError", func(r *llm.Response) { r.Provenance = &llm.Provenance{Error: &llm.ProviderError{Message: "rejection"}} }},
		{"WrongRole", func(r *llm.Response) { r.Message.Role = llm.RoleUser }},
		{"TextMismatch", func(r *llm.Response) { r.Message.Text = "different" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := spillMetadataResponse(`{"summary":"Works","fields":[]}`)
			test.mutate(response)
			if _, err := decodeOpenAlexMetadata(response, map[string]any{}); !errors.Is(err, errInvalidOpenAlexMetadata) {
				t.Errorf("decode error = %v, want %v", err, errInvalidOpenAlexMetadata)
			}
		})
	}
}

func TestBashPromotion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Both commands cross the threshold.
		// Only the last can release the turn.
		calls := []llm.ToolCall{
			{
				ID:    "build",
				Name:  tools.BashName,
				Input: jsontext.Value(`{"command":"build"}`),
			},
			{
				ID:    "check",
				Name:  tools.BashName,
				Input: jsontext.Value(`{"command":"check","timeout_seconds":90}`),
			},
		}
		provider := &laneProvider{responses: []*llm.Response{{
			Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: calls},
			ToolCalls:  calls,
			StopReason: llm.StopToolUse,
		}}}
		worker := newLaneTool(tools.BashName, func(ctx context.Context, input jsontext.Value) tools.Result {
			if strings.Contains(string(input), "build") {
				<-time.After(61 * time.Second)
				return tools.Result{Output: "built"}
			}
			fmt.Fprintln(tools.ProgressWriter(ctx, io.Discard), "checking")
			<-ctx.Done()
			return tools.Result{Error: context.Cause(ctx)}
		})
		var slug string
		a := startLaneAgent(t, Params{
			Tools:      []tools.Tool{worker, tools.TaskTool()},
			HTTPClient: testClient(t, scriptHandler{complete: provider.respond}),
			Sink: func(e Event) {
				if e.Kind == EventTool && e.Tool.Phase == ToolPromoted {
					slug = e.Tool.TaskSlug
				}
			},
		}).agent
		start := time.Now()
		if _, err := a.Chat(t.Context(), "build and check"); err != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got != 121*time.Second {
			t.Fatalf("wait = %v, want 61s for build then 60s for check", got)
		}
		messages := provider.Requests()[1].Messages
		i := slices.IndexFunc(messages, func(m llm.Message) bool { return m.ToolID == "check" })
		if i < 1 || i+1 >= len(messages) || !strings.Contains(messages[i-1].Text, "built") || slug == "" || !strings.Contains(messages[i].Text, slug) {
			t.Fatalf("want inline build result then check handle, got %+v", messages)
		}
		if notice := messages[i+1].Text; !strings.Contains(notice, `<yah type="harness">`) || !strings.Contains(notice, slug) {
			t.Fatalf("missing trusted promotion notice for %q: %q", slug, notice)
		}
		if got := laneTask(t, a, tools.TaskRequest{Op: "tail", Target: slug}); got.Output != "checking\n" {
			t.Errorf("tail = %+v, want pre-promotion output", got)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if got := laneTakeBus(t, a); len(got) != 1 || got[0].SenderSlug != slug || !strings.Contains(got[0].Content, "timed out") {
			t.Errorf("completion = %+v, want one timeout at original deadline", got)
		}
	})
}

func TestAttachedBashTurnTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &laneProvider{responses: []*llm.Response{nestedToolResponse(llm.ToolCall{
			ID:    "build",
			Name:  tools.BashName,
			Input: jsontext.Value(`{"command":"build"}`),
		})}}
		cancelled := make(chan error, 1)
		worker := newLaneTool(tools.BashName, func(ctx context.Context, _ jsontext.Value) tools.Result {
			<-ctx.Done()
			cancelled <- context.Cause(ctx)
			return tools.Result{Error: context.Cause(ctx)}
		})
		a := startLaneAgent(t, Params{
			Tools:       []tools.Tool{worker, tools.TaskTool()},
			HTTPClient:  testClient(t, scriptHandler{complete: provider.respond}),
			TurnTimeout: 59 * time.Second,
		}).agent
		if _, err := a.Chat(t.Context(), "build"); !errors.Is(err, errTurnTimeout) {
			t.Errorf("Chat = %v, want turn timeout", err)
		}
		select {
		case cause := <-cancelled:
			if !errors.Is(cause, errTurnTimeout) {
				t.Errorf("worker cancellation = %v, want turn timeout", cause)
			}
		default:
			t.Error("turn returned before worker observed cancellation")
		}
	})
}
