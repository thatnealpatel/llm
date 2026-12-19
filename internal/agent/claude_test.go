package agent

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

func TestClaudeAdmission(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		effort    dispatch.EffortSelector
		recursive *bool
		wantErr   error
	}{
		{
			name:      "Recursive",
			effort:    "high",
			recursive: new(true),
			wantErr:   errClaudeRecursive,
		},
		{
			name:   "Review",
			effort: "high",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			input := subagentInput{
				Slug:      "review",
				Effort:    tt.effort,
				Recursive: tt.recursive,
			}
			err := validateClaude(input, llm.Effort(input.Effort))
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("admission error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestClaudeCompletionReleasesTreeCapacity(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "native-project")
	home := t.TempDir()
	t.Setenv("HOME", home)
	directory := laneLakeWorkspace(t, home, "review")
	project := filepath.Join(config, "projects", "native-project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatalf("create native project: %v", err)
	}
	const (
		model      = "claude-mythos-5-2[1m]"
		hostPolicy = "## Host rules\nHost marker {{literal}}"
	)
	text := "claude-mythos-5-2[1m] is unavailable"
	runErr := &claude.ResultError{
		Subtype:        "error_during_execution",
		TerminalReason: "model_unavailable",
		Errors:         []string{"claude-mythos-5-2[1m] is unavailable"},
	}
	envelope := jsontext.Value(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"claude-mythos-5-2[1m] is unavailable","terminal_reason":"model_unavailable","errors":["claude-mythos-5-2[1m] is unavailable"]}`)
	synctest.Test(t, func(t *testing.T) {
		releaseWorkers := make(chan struct{})
		events := make(chan Event, 1024)
		root := filepath.Dir(directory)
		launched := make(chan claude.Input, 1)
		complete := make(chan struct{})
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			select {
			case <-releaseWorkers:
				return laneTextResponse("done"), nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}}, nil, func(event Event) { events <- event }, &laneSubagentFixture{
			root:           root,
			hostPolicy:     hostPolicy,
			standingPolicy: hostPolicy + "\n\nProject marker\n\nCLI marker",
			runClaude: func(ctx context.Context, in claude.Input) (*claude.Output, error) {
				launched <- in
				if strings.HasSuffix(in.Message, "\n\nReview until stopped") {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				select {
				case <-complete:
					return &claude.Output{Envelope: envelope, Text: text}, runErr
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				}
			},
		})
		fixture.selector.selected["Review changesReview task"] = dispatch.Spec{
			Message: "Review task", Model: model, Effort: "high",
		}
		fixture.selector.selected["Review changesReview until stopped"] = dispatch.Spec{
			Message: "Review until stopped", Model: model, Effort: "high",
		}
		worker := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "worker", "message": "work"})
		if worker.Error != nil {
			t.Fatalf("worker launch: %v", worker.Error)
		}
		parent := fixture.running.agent
		for range maxActiveSubagents - 2 {
			release, err := parent.reserveSubagent(t.Context())
			if err != nil {
				t.Fatalf("filler reservation: %v", err)
			}
			t.Cleanup(release)
		}
		native := runLaneSubagent(t, fixture, map[string]any{"directory": "review", "intent": "Review changes", "slug": "native", "message": "Review task"})
		if native.Error != nil {
			t.Fatalf("native admission: %v", native.Error)
		}
		id := laneSubagentID(native.Output)
		in := <-launched
		if got, want := strings.Count(in.AppendSystemPrompt, "\n\n"+hostPolicy), 1; got != want {
			t.Errorf("native host policy occurrences = %d, want %d", got, want)
		}
		if got, want := strings.Count(in.AppendSystemPrompt, "Host marker {{literal}}"), 1; got != want {
			t.Errorf("native host marker occurrences = %d, want %d", got, want)
		}
		for _, marker := range []string{"## Host policy", "Project marker", "CLI marker"} {
			if got, want := strings.Contains(in.AppendSystemPrompt, marker), false; got != want {
				t.Errorf("native system prompt contains %q = %t, want %t", marker, got, want)
			}
		}
		if got := in.Model; got != model {
			t.Errorf("Claude invocation model = %q, want %q", got, model)
		}
		if got, want := in.Workspace, directory; got != want {
			t.Errorf("native working directory = %q, want %q", got, want)
		}
		harness, err := cortex.HarnessContext(parent.runtime, directory, toolProject(directory), false)
		if err != nil {
			t.Fatalf("render child harness context: %v", err)
		}
		if got, want := in.Message, harness+"\n\nReview task"; got != want {
			t.Errorf("unenrolled native message = %q, want %q", got, want)
		}
		started := waitLaneSubagentEventFor(t, events, SubagentUpdated, "native", "")
		if got, want := started.Subagent.Stats.ModelName, model; got != want {
			t.Errorf("native event model = %q, want %q", got, want)
		}
		if got, err := parent.askMessage(t.Context(), "native", "steer"); err != nil || got != 1 {
			t.Errorf("native delivery = (%d, %v), want (1, nil)", got, err)
		}
		if data, err := os.ReadFile(in.Inbox); err != nil || !strings.Contains(string(data), "steer") {
			t.Errorf("native inbox = (%q, %v), want steering message", data, err)
		}
		if _, err := parent.reserveSubagent(t.Context()); !errors.Is(err, errSubagentCapacity) {
			t.Errorf("full tree error = %v, want %v", err, errSubagentCapacity)
		}
		if got := len(laneTakeBus(t, parent)); got != 1 {
			t.Errorf("capacity advisories = %d, want 1", got)
		}
		close(complete)
		finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "native", "")
		if _, err := os.Lstat(filepath.Join(directory, ".lake")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("native workspace cache stat after completion = %v, want %v", err, os.ErrNotExist)
		}
		if got, want := finished.Subagent.Stats.ModelName, model; got != want {
			t.Errorf("native finished model = %q, want %q", got, want)
		}
		if got, want := finished.Subagent.Slug, "native"; got != want {
			t.Errorf("finished slug = %q, want %q", got, want)
		}
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalReason("error"); got != want {
			t.Errorf("finished terminal reason = %q, want %q", got, want)
		}
		synctest.Wait()
		message := waitLaneSubagentHandoff(t, fixture)
		if got, want := message.SenderSlug, "native"; got != want {
			t.Errorf("native sender slug = %q, want %q", got, want)
		}
		if _, err := os.Lstat(in.Inbox); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("native inbox stat after completion = %v, want %v", err, os.ErrNotExist)
		}
		undelivered := llm.YahHarness("1 steering message(s) arrived after this Claude worker stopped reading them and were not delivered.")
		wantContent := llm.YahExternal("agent:"+id, "Native result text:\n"+text) + "\n\n" + undelivered + "\n\n" + llm.YahHarness("Native Claude model: "+model+".")
		if !strings.HasSuffix(message.Content, "\n\n"+wantContent) {
			t.Errorf("native handoff = %q, want suffix %q", message.Content, wantContent)
		}
		if !strings.Contains(message.Content, runErr.TerminalReason) {
			t.Errorf("native handoff = %q, want terminal reason %q", message.Content, runErr.TerminalReason)
		}
		if resumed := runLaneSubagent(t, fixture, map[string]any{"slug": "native", "resume": true, "message": "Continue"}); resumed.Error != nil {
			t.Fatalf("accept unarchived native resume: %v", resumed.Error)
		}
		waitLaneSubagentHandoff(t, fixture)
		synctest.Wait()
		_, replay := replayLaneChild(t, fixture, "native")
		if replay.EffectiveBaseline.Claude == nil || replay.EffectiveBaseline.SelectionResponse == nil {
			t.Fatal("missing native invocation or selection evidence")
		}
		if got, want := replay.EffectiveBaseline.Claude.SystemPrompt, in.AppendSystemPrompt; got != want {
			t.Errorf("persisted native prompt = %q, want %q", got, want)
		}
		if got := replay.EffectiveBaseline.SelectionResponse.Spec.Model; got != model {
			t.Errorf("selected native model = %q, want %q", got, model)
		}
		if got, want := replay.EffectiveBaseline.Claude.Model, model; got != want {
			t.Errorf("persisted native model = %q, want %q", got, want)
		}
		if got, want := replay.EffectiveBaseline.Directory, directory; got != want {
			t.Errorf("persisted native directory = %q, want %q", got, want)
		}
		if replay.Terminal == nil {
			t.Fatalf("native terminal = nil, want error terminal")
		}
		if !strings.Contains(replay.Terminal.Error, runErr.TerminalReason) {
			t.Errorf("persisted diagnostic = %q, want terminal reason %q", replay.Terminal.Error, runErr.TerminalReason)
		}
		var envelopes []jsontext.Value
		for _, record := range replay.Records {
			if record.ClaudeRun != nil {
				envelopes = append(envelopes, record.ClaudeRun.Envelope)
			}
		}
		if got, want := envelopes, []jsontext.Value{envelope}; !reflect.DeepEqual(got, want) {
			t.Errorf("native envelopes = %s, want %s", got, want)
		}
		if got, want := replay.Terminal.Outcome, store.DispatchError; got != want {
			t.Errorf("native outcome = %q, want %q", got, want)
		}
		if got, want := dispatchTerminalCount(replay), 1; got != want {
			t.Errorf("native terminal count = %d, want %d", got, want)
		}
		cancelled := runLaneSubagent(t, fixture, map[string]any{"directory": "review", "intent": "Review changes", "slug": "cancelled", "message": "Review until stopped"})
		if cancelled.Error != nil {
			t.Fatalf("accept native review to cancel: %v", cancelled.Error)
		}
		cancelInput := <-launched
		transcript := cancelInput.SessionID + ".jsonl"
		if err := os.WriteFile(filepath.Join(project, transcript), nil, 0o600); err != nil {
			t.Fatalf("create cancelled native transcript: %v", err)
		}
		if !cancelWorkID(t.Context(), parent, laneSubagentID(cancelled.Output)) {
			t.Fatal("native cancellation was not delivered")
		}
		finished = waitLaneSubagentEventFor(t, events, SubagentFinished, "cancelled", "")
		if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalCancellation; got != want {
			t.Errorf("cancelled terminal reason = %q, want %q", got, want)
		}
		if _, err := os.Stat(filepath.Join(cancelInput.ArchiveDirectory, transcript)); err != nil {
			t.Errorf("archived transcript after cancellation: %v", err)
		}
		synctest.Wait()
		result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Complete the assignment", "slug": "replacement", "message": "work"})
		if result.Error != nil {
			t.Fatalf("replacement after native completion: %v", result.Error)
		}
		close(releaseWorkers)
		for range 2 {
			waitLaneSubagentEventFor(t, events, SubagentFinished, "", "")
		}
	})
}

func TestClaudeResumeForksArchivedSession(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "native-project")
	home := t.TempDir()
	t.Setenv("HOME", home)
	directory := laneLakeWorkspace(t, home, "review")
	project := filepath.Join(config, "projects", "native-project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatalf("create native project: %v", err)
	}
	const model = "claude-opus-5-5[1m]"
	synctest.Test(t, func(t *testing.T) {
		launched := make(chan claude.Input, 1)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: (&laneProvider{}).respond}, nil, nil, &laneSubagentFixture{
			root: filepath.Dir(directory),
			runClaude: func(ctx context.Context, in claude.Input) (*claude.Output, error) {
				launched <- in
				if in.Message == "Fail" {
					return nil, claude.ErrNotStarted
				}
				result := filepath.Join(project, in.SessionID, "tool-results", "result.txt")
				if err := os.MkdirAll(filepath.Dir(result), 0o700); err != nil {
					return nil, err
				}
				if err := os.WriteFile(result, []byte(in.SessionID), 0o600); err != nil {
					return nil, err
				}
				if err := os.WriteFile(filepath.Join(project, in.SessionID+".jsonl"), []byte(in.SessionID), 0o600); err != nil {
					return nil, err
				}
				if in.Message == "Slow" {
					<-ctx.Done()
					return nil, context.Cause(ctx)
				}
				return &claude.Output{
					Text:     "Reviewed " + in.SessionID,
					Envelope: jsontext.Value(`{"type":"result","subtype":"success","result":"Reviewed."}`),
				}, nil
			},
		})
		fixture.selector.selected["Review changesReview task"] = dispatch.Spec{
			Message: "Review task", Model: model, Effort: "high",
		}
		run := func(input map[string]any) claude.Input {
			t.Helper()
			if result := runLaneSubagent(t, fixture, input); result.Error != nil {
				t.Fatalf("accept native run %v: %v", input, result.Error)
			}
			waitLaneSubagentHandoff(t, fixture)
			synctest.Wait()
			select {
			case in := <-launched:
				if !strings.Contains(in.AppendSystemPrompt, "`~/.yah/sessions/**/*` are read-only") {
					t.Errorf("native run %v lacks the session read-only rule", input)
				}
				return in
			default:
				t.Fatalf("native run %v did not launch", input)
				return claude.Input{}
			}
		}
		resume := func(message string) claude.Input {
			t.Helper()
			return run(map[string]any{"slug": "native", "resume": true, "message": message})
		}
		first := run(map[string]any{"directory": "review", "intent": "Review changes", "slug": "native", "message": "Review task"})
		for _, cached := range []string{first.SessionID + ".jsonl", first.SessionID} {
			if err := os.RemoveAll(filepath.Join(project, cached)); err != nil {
				t.Fatalf("drop CLI cache: %v", err)
			}
		}

		second := resume("Follow up")
		if got, want := second.Resume, filepath.Join(first.ArchiveDirectory, first.SessionID+".jsonl"); got != want {
			t.Errorf("resume source = %q, want %q", got, want)
		}
		if second.SessionID == first.SessionID || second.ArchiveDirectory == first.ArchiveDirectory {
			t.Errorf("resumed session %q reuses %q", second.SessionID, first.SessionID)
		}
		for _, field := range []struct{ name, got, want string }{
			{"model", second.Model, first.Model},
			{"system prompt", second.AppendSystemPrompt, first.AppendSystemPrompt},
			{"workspace", second.Workspace, first.Workspace},
			{"effort", second.Effort, first.Effort},
			{"message", second.Message, "Follow up"},
		} {
			if field.got != field.want {
				t.Errorf("resumed %s = %q, want %q", field.name, field.got, field.want)
			}
		}
		if data, err := os.ReadFile(filepath.Join(project, first.SessionID, "tool-results", "result.txt")); err != nil || string(data) != first.SessionID {
			t.Errorf("restored sidecar = (%q, %v), want archived sidecar", data, err)
		}
		if _, err := os.Lstat(filepath.Join(project, first.SessionID+".jsonl")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("cached transcript stat = %v, want %v", err, os.ErrNotExist)
		}

		failed := resume("Fail")
		retried := resume("Again")
		for name, in := range map[string]claude.Input{"failed": failed, "retried": retried} {
			if got, want := in.Resume, filepath.Join(second.ArchiveDirectory, second.SessionID+".jsonl"); got != want {
				t.Errorf("%s resume source = %q, want %q", name, got, want)
			}
		}

		slow := run(map[string]any{"slug": "native", "resume": true, "message": "Slow", "timeout_seconds": 60})
		for _, transcript := range []string{filepath.Join(slow.ArchiveDirectory, slow.SessionID+".jsonl"), filepath.Join(project, slow.SessionID+".jsonl")} {
			if err := os.Remove(transcript); err != nil {
				t.Fatalf("drop timed-out transcript: %v", err)
			}
		}
		if result := runLaneSubagent(t, fixture, map[string]any{"slug": "native", "resume": true, "message": "Lost"}); result.Error != nil {
			t.Fatalf("accept resume after lost transcript: %v", result.Error)
		}
		waitLaneSubagentHandoff(t, fixture)
		synctest.Wait()
		select {
		case in := <-launched:
			t.Errorf("resume after lost timed-out transcript launched from %q", in.Resume)
		default:
		}

		_, replay := replayLaneChild(t, fixture, "native")
		if got, want := replay.EffectiveBaseline.Claude.SessionID, slow.SessionID; got != want {
			t.Errorf("effective session = %q, want %q", got, want)
		}
		var notStarted []bool
		for _, record := range replay.Records {
			if record.Terminal != nil {
				notStarted = append(notStarted, record.Terminal.NotStarted)
			}
		}
		if got, want := notStarted, []bool{false, false, true, false, false}; !slices.Equal(got, want) {
			t.Errorf("terminal not_started = %v, want %v", got, want)
		}
		if got, want := dispatchTerminalCount(replay), 5; got != want {
			t.Errorf("terminal count = %d, want %d", got, want)
		}
		var messages []string
		for _, record := range replay.Messages {
			messages = append(messages, record.Message.Text)
		}
		want := []string{"Review task", "Reviewed " + first.SessionID, "Follow up", "Reviewed " + second.SessionID, "Fail", "Again", "Reviewed " + retried.SessionID, "Slow"}
		if !slices.Equal(messages, want) {
			t.Errorf("messages = %q, want %q", messages, want)
		}
	})
}

func TestClaudeHarnessContextPrecedesAssignmentAndSteering(t *testing.T) {
	home, directory, location := newLaneYFSWorkspace(t)
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		launched := make(chan claude.Input, 1)
		fixture := newConfiguredLaneSubagentFixture(t, scriptHandler{complete: (&laneProvider{}).respond}, nil, nil, &laneSubagentFixture{
			root:          home,
			selectionGate: gate,
			runClaude: func(_ context.Context, in claude.Input) (*claude.Output, error) {
				launched <- in
				return &claude.Output{
					Text:     "Reviewed.",
					Envelope: jsontext.Value(`{"type":"result","subtype":"success","result":"Reviewed."}`),
				}, nil
			},
		})
		fixture.selector.selected["Review changesReview task"] = dispatch.Spec{
			Message: "Selected assignment", Model: "claude-opus-5-5[1m]", Effort: "high",
		}
		result := runLaneSubagent(t, fixture, map[string]any{"directory": directory, "intent": "Review changes", "slug": "review", "message": "Review task"})
		if result.Error != nil {
			t.Fatalf("accept native review: %v", result.Error)
		}
		<-fixture.selector.requests
		parent := fixture.running.agent
		if got, err := parent.askMessage(t.Context(), "review", "queued detail"); err != nil || got != 1 {
			t.Fatalf("preparing delivery = (%d, %v), want (1, nil)", got, err)
		}
		close(gate)
		in := <-launched
		harness, err := cortex.HarnessContext(parent.runtime, directory, location, false)
		if err != nil {
			t.Fatalf("render child harness context: %v", err)
		}
		steering := steeringBlock("main", "Steering message from parent (main agent):", "queued detail")
		if got, want := in.Message, harness+"\n\nSelected assignment\n\n"+steering; got != want {
			t.Errorf("native message = %q, want %q", got, want)
		}
		if strings.Contains(in.AppendSystemPrompt, harness) {
			t.Errorf("harness context in appended system prompt = true, want false")
		}
		waitLaneSubagentHandoff(t, fixture)
		_, replay := replayLaneChild(t, fixture, "review")
		if replay.EffectiveBaseline.Claude == nil {
			t.Fatalf("missing native invocation evidence")
		}
		if got, want := replay.EffectiveBaseline.Claude.Message, in.Message; got != want {
			t.Errorf("persisted native message = %q, want %q", got, want)
		}
	})
}

func TestClaudeToolEvents(t *testing.T) {
	var got []ToolEvent
	emit := claudeToolEvents("native", agentStatus{modelName: "claude-mythos-5-2[1m]"}, func(event Event) {
		event.Tool.StartedAt = time.Time{}
		event.Tool.Stats = SubagentStats{ModelName: event.Tool.Stats.ModelName}
		got = append(got, event.Tool)
	})
	bash := jsontext.Value(`{"command":"jj log","description":"Show log"}`)
	grep := jsontext.Value(`{"pattern":"OnTool","path":"internal"}`)
	emit(claude.Tool{
		ID:    "toolu_1",
		Name:  "Bash",
		Input: bash,
	})
	emit(claude.Tool{
		ID:    "toolu_2",
		Name:  "Grep",
		Input: grep,
	})
	emit(claude.Tool{
		ID:     "toolu_2",
		Done:   true,
		Failed: true,
	})
	emit(claude.Tool{
		ID:     "toolu_1",
		Output: "log",
		Done:   true,
	})
	stats := SubagentStats{ModelName: "claude-mythos-5-2[1m]"}
	want := []ToolEvent{
		{
			Phase:   ToolStart,
			CallID:  "toolu_1",
			AgentID: "native",
			Name:    "Bash",
			Detail:  "jj log",
			Input:   bash,
			Stats:   stats,
		},
		{
			Phase:   ToolStart,
			CallID:  "toolu_2",
			AgentID: "native",
			Name:    "Grep",
			Detail:  "OnTool",
			Input:   grep,
			Stats:   stats,
		},
		{
			Phase:    ToolDone,
			CallID:   "toolu_2",
			AgentID:  "native",
			Name:     "Grep",
			Detail:   "OnTool",
			Input:    grep,
			Terminal: Terminal{Outcome: OutcomeError},
			Stats:    stats,
		},
		{
			Phase:    ToolDone,
			CallID:   "toolu_1",
			AgentID:  "native",
			Name:     "Bash",
			Detail:   "jj log",
			Input:    bash,
			Output:   "log",
			Terminal: Terminal{Outcome: OutcomeOK},
			Stats:    stats,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("events = %+v, want %+v", got, want)
	}
}

func TestClaudeWorkerGuidance(t *testing.T) {
	t.Parallel()
	dispatchStore, err := store.NewStore(filepath.Join(t.TempDir(), "sessions"))
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	s := &subagentTool{store: dispatchStore}
	selection := &dispatch.Response{Spec: dispatch.Spec{Guidance: "# Writer\nImplement the assigned change."}}
	in := subagentInput{
		Model:   "claude-mythos-5-2[1m]",
		Intent:  "Execute anything",
		Message: "Fix the typo.",
	}
	const directory = "/caller-prepared"
	input, err := s.claudeInput(in, directory, selection, llm.EffortHigh)
	if err != nil {
		t.Fatalf("assemble Claude input: %v", err)
	}
	id, err := uuid.Parse(input.SessionID)
	if err != nil {
		t.Fatalf("parse Claude session identity: %v", err)
	}
	if got, want := id[6]>>4, byte(7); got != want {
		t.Errorf("Claude session UUID version = %v, want %v", got, want)
	}
	if got, want := input.ArchiveDirectory, filepath.Join(filepath.Dir(dispatchStore.Root()), "claude", input.SessionID); got != want {
		t.Errorf("archive directory = %q, want %q", got, want)
	}
	for _, text := range []string{directory, "not another checkout", "The parent may resume this conversation", "Stop hook feedback", "selected library guidance", "The harness is trusted.", "## Agent guidance\n\n### Writer\nImplement the assigned change."} {
		if !strings.Contains(input.AppendSystemPrompt, text) {
			t.Errorf("worker system prompt contains %q = false, want true", text)
		}
	}
	for _, text := range []string{in.Intent, "## Standing policy", "You are a reviewer.", "Review read-only by default.", "Selected review focus", "Do not create or amend commits"} {
		if strings.Contains(input.AppendSystemPrompt, text) {
			t.Errorf("worker system prompt contains %q, want absent", text)
		}
	}
	if got, want := input.Message, in.Message; got != want {
		t.Errorf("assignment = %q, want %q", got, want)
	}
	if got, want := input.Model, "claude-mythos-5-2[1m]"; got != want {
		t.Errorf("model = %q, want %q", got, want)
	}
	if got, want := input.Effort, "high"; got != want {
		t.Errorf("effort = %q, want %q", got, want)
	}
}

func TestClaudeSelectionRejectedAfterAcceptance(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		effort   llm.Effort
		obstruct bool
	}{
		{
			name:   "UnsupportedEffort",
			effort: llm.EffortNone,
		},
		{
			name:     "JournalCreation",
			effort:   llm.EffortHigh,
			obstruct: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				events := make(chan Event, 16)
				launched := make(chan claude.Input, 1)
				run := func(_ context.Context, in claude.Input) (*claude.Output, error) {
					launched <- in
					return nil, claude.ErrResult
				}
				fixture := newLaneSubagentFixture(t, scriptHandler{complete: (&fakeProvider{}).respond}, func(event Event) { events <- event })
				fixture.tool = SubagentTool(&SubagentConfig{
					Store:               fixture.store,
					treeSessionEffort:   tt.effort,
					treeSessionCaptured: true,
					runClaude:           run,
				})
				if tt.obstruct {
					if err := os.WriteFile(filepath.Join(fixture.store.Root(), testSessionID, "agents"), []byte("obstructed"), 0o600); err != nil {
						t.Fatalf("obstruct child journal directory: %v", err)
					}
				}
				fixture.selector.selected["Review changesReview task"] = dispatch.Spec{
					Message: "Review task", Model: "claude-opus-5-5[1m]", Effort: dispatch.EffortInherit,
				}
				result := runLaneSubagent(t, fixture, map[string]any{"directory": ".", "intent": "Review changes", "slug": "review", "message": "Review task"})
				if result.Error != nil {
					t.Fatalf("accept native selection: %v", result.Error)
				}
				finished := waitLaneSubagentEventFor(t, events, SubagentFinished, "review", "")
				if got, want := finished.Subagent.Stats.State, SubagentPreparing; got != want {
					t.Errorf("state at rejection = %q, want %q", got, want)
				}
				if got, want := finished.Subagent.Stats.TerminalReason, SubagentTerminalError; got != want {
					t.Errorf("terminal reason = %q, want %q", got, want)
				}
				notice := waitLaneSubagentHandoff(t, fixture)
				if got, want := notice.SenderSlug, "review"; got != want {
					t.Errorf("rejection sender = %q, want %q", got, want)
				}
				if got, want := NewWorkTree(fixture.running.agent).LiveWork(t.Context()).Subagents, 0; got != want {
					t.Errorf("live native obligations = %d, want %d", got, want)
				}
				if got := len(launched); got != 0 {
					t.Errorf("native invocations = %d, want 0", got)
				}
			})
		})
	}
}

func TestClaudeSelectionTakesPreparingMessages(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name := "Live"
		if cancelled {
			name = "Cancelled"
		}
		t.Run(name, func(t *testing.T) {
			pending := &backgroundChild{
				id:        "review",
				slug:      "review",
				preparing: true,
			}
			parent := &Agent{backgroundChildren: map[string]*backgroundChild{"review": pending}}
			messages := []BusMessage{
				{Role: llm.RoleSystem, Content: steeringBlock("main", "Parent steering:", "first")},
				{Role: llm.RoleSystem, Content: steeringBlock("main", "Parent steering:", "second")},
			}
			for _, message := range messages {
				route := parent.routeMessage(&messageRequest{slug: "review", message: message})
				if route.err != nil || route.queued != 1 {
					t.Fatalf("queue steering = (%d, %v), want (1, nil)", route.queued, route.err)
				}
			}
			done := make(chan struct{})
			if cancelled {
				close(done)
			}
			result := parent.selectNative(&selectedNativeRequest{id: "review", cancelled: done})
			if cancelled {
				if !errors.Is(result.err, errSubagentCancelled) {
					t.Errorf("transition error = %v, want %v", result.err, errSubagentCancelled)
				}
				if pending.native || !reflect.DeepEqual(pending.messages, messages) {
					t.Errorf("cancelled transition = (%t, %+v), want (false, %+v)", pending.native, pending.messages, messages)
				}
				return
			}
			if result.err != nil {
				t.Fatalf("transition: %v", result.err)
			}
			if !reflect.DeepEqual(result.messages, messages) {
				t.Errorf("accepted messages = %+v, want %+v", result.messages, messages)
			}
			if !pending.native || len(pending.messages) != 0 {
				t.Errorf("native transition = (%t, %+v), want (true, empty)", pending.native, pending.messages)
			}
			if got := parent.routeMessage(&messageRequest{slug: "review", message: messages[0]}).err; !errors.Is(got, errClaudeMessage) {
				t.Errorf("later steering error = %v, want %v", got, errClaudeMessage)
			}
		})
	}
}

func TestClaudeResultDiagnostics(t *testing.T) {
	t.Parallel()
	native := &claude.ResultError{
		Subtype: "error_during_execution", TerminalReason: "model_unavailable",
		Errors: []string{"claude-mythos-5-2[1m] is unavailable"},
	}
	for _, tt := range []struct {
		name     string
		terminal Terminal
		text     string
		want     string
	}{
		{
			name: "Success", terminal: Terminal{Outcome: OutcomeOK},
			text: "Review evidence names claude-mythos-5-2[1m] and claude-mythos-5-2.",
			want: llm.YahExternal("agent:review", "Review evidence names claude-mythos-5-2[1m] and claude-mythos-5-2.") + "\n\n" +
				llm.YahHarness("Native Claude model: claude-mythos-5-2[1m]."),
		},
		{
			name: "Failure", terminal: classifyTerminal(nil, native),
			text: "claude-mythos-5-2[1m] is unavailable; claude-mythos-5-2 cannot run.",
			want: llm.YahExternal("agent:review", "Native result text:\nclaude-mythos-5-2[1m] is unavailable; claude-mythos-5-2 cannot run.") + "\n\n" +
				llm.YahHarness("Native Claude model: claude-mythos-5-2[1m]."),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := childResult(childSpec{
				slug:         "claude-mythos-5-2",
				modelName:    "claude-mythos-5-2[1m]",
				nativeClaude: true,
			}, "review", tt.text, tt.terminal, nil)
			if !strings.HasSuffix(result.Output, "\n\n"+tt.want) {
				t.Errorf("result output = %q, want suffix %q", result.Output, tt.want)
			}
			if tt.terminal.Outcome == OutcomeError {
				if !errors.Is(result.Error, claude.ErrResult) {
					t.Errorf("result error = %v, want %v", result.Error, claude.ErrResult)
				}
				var got *claude.ResultError
				if !errors.As(result.Error, &got) || got != native {
					t.Errorf("native error = %v, want original %v", got, native)
				}
			} else if result.Error != nil {
				t.Errorf("result error = %v, want nil", result.Error)
			}
		})
	}
}
