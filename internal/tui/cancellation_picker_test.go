package tui

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/store"
)

func newCancellationModel(t *testing.T, counts agent.WorkCounts) model {
	t.Helper()
	a := newCancellationAgent(t)
	startCancellationWork(t, a, counts)
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	return m
}

func startCancellationWork(t *testing.T, a *agent.Agent, counts agent.WorkCounts) {
	t.Helper()
	if _, err := a.Chat(t.Context(), fmt.Sprintf("start %d %d", counts.Tasks, counts.Subagents)); err != nil {
		t.Fatalf("start work: %v", err)
	}
	synctest.Wait()
}

func newCancellationAgent(t *testing.T) *agent.Agent {
	t.Helper()
	session := uuid.NewString()
	disk, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	journal, err := disk.CreateMain(session, store.RuntimeBaseline{
		Inference: *testInference(nil),
	})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	worker := tools.NewFunction(&tools.Definition{
		Name:       "hold",
		Verb:       "hold",
		Background: true,
		Schema:     tools.Parameters{Properties: map[string]tools.Property{}},
	}, func(ctx context.Context, _ jsontext.Value) tools.Result {
		<-ctx.Done()
		return tools.Result{Error: context.Cause(ctx)}
	})
	spawn := agent.SubagentTool(&agent.SubagentConfig{Store: disk})
	model := testInference(nil).Model
	model.ModelID = llm.ORDeepSeekV41Flash.ModelID
	models, err := llm.NewRegistry(model.URI)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	handler := &cancellationHandler{t: t}
	server := httptest.NewTestServer(t, handler)
	a, err := agent.New(t.Context(), &agent.Params{
		HTTPClient: server.Client(),
		Dispatch:   childSelector{},
		Inference:  testInference(&model),
		Models:     models,
		Catalog:    stubCatalog(),
		SessionID:  session,
		Persister:  journal,
		Root:       t.TempDir(),
		Tools:      []tools.Tool{worker, tools.TaskTool(), spawn},
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(t.Context()) }()
	t.Cleanup(func() {
		if err := shutdownTestAgent(context.WithoutCancel(t.Context()), a); err != nil {
			t.Errorf("agent shutdown: %v", err)
		}
		<-done
	})
	return a
}

type cancellationHandler struct {
	next atomic.Int32
	t    *testing.T
}

func (h *cancellationHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    llm.Role `json:"role"`
			Content string   `json:"content"`
		} `json:"messages"`
		Input []struct {
			Type    string   `json:"type"`
			CallID  string   `json:"call_id"`
			Role    llm.Role `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.UnmarshalRead(r.Body, &request); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if len(request.Messages) == 0 {
		http.Error(w, "missing messages", http.StatusBadRequest)
		return
	}
	last := request.Messages[len(request.Messages)-1]
	for i := len(request.Messages) - 1; i >= 0; i-- {
		if request.Messages[i].Role == llm.RoleAssistant {
			break
		}
		message := request.Messages[i]
		if message.Role == llm.RoleUser && (message.Content == "child wait" || strings.HasPrefix(message.Content, "start ")) {
			last = message
			break
		}
	}
	if last.Content == "child wait" {
		<-r.Context().Done()
		return
	}
	var (
		tasks, children int
		calls           []map[string]any
	)
	if last.Role == llm.RoleUser && strings.HasPrefix(last.Content, "start ") {
		if _, err := fmt.Sscanf(last.Content, "start %d %d", &tasks, &children); err != nil {
			h.t.Errorf("decode work request: %v", err)
			http.Error(w, "invalid work", http.StatusBadRequest)
			return
		}
		for i := range tasks + children {
			id := fmt.Sprintf("work%d", h.next.Add(1))
			name := tools.TaskName
			input := map[string]any{"op": "start", "tool": "hold", "slug": id, "input": map[string]any{}, "timeout_seconds": 0}
			if i >= tasks {
				name = "tool_subagent"
				input = map[string]any{"directory": ".", "slug": id, "intent": "Complete the assignment", "message": "child wait"}
			}
			raw, err := json.Marshal(input)
			if err != nil {
				http.Error(w, "invalid input", http.StatusInternalServerError)
				return
			}
			calls = append(calls, map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.MarshalWrite(w, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "done", "tool_calls": calls}, "finish_reason": "stop"}}}); err != nil {
		h.t.Errorf("encode completion: %v", err)
	}
}

type childSelector struct{}

func (childSelector) Select(_ context.Context, request dispatch.Request) (*dispatch.Response, error) {
	spec := dispatch.Spec{
		Message:  request.Message,
		Guidance: "Complete the assignment",
		Model:    llm.ORDeepSeekV41Flash.ModelID,
		Effort:   "none",
	}
	return &dispatch.Response{Spec: spec}, nil
}

func newIdleCancellationModel(t *testing.T) model {
	t.Helper()
	return newOwnedTestModel(t, newTestAgent(t, &agent.Params{}), nil, "", "", Params{})
}

func openCancellationPicker(t *testing.T, m *model) {
	t.Helper()
	cmd := m.enterCancellationPicker()
	if cmd == nil {
		return
	}
	next, _ := updateModel(*m, cmd())
	*m = next
}

func TestCancellationPickerViewAndLiveCounts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newCancellationModel(t, agent.WorkCounts{Tasks: 2, Subagents: 3})
		work := agent.NewWorkTree(m.agent)
		p := newCancellationPicker(work)
		p.refresh(work.LiveWork(t.Context()))

		got := ansi.Strip(p.view())
		want := strings.Join([]string{
			cancellationPickerTitle,
			"> Cancel",
			"  All tasks (2)",
			"  All subagents (3)",
			"  Everything (2 tasks, 3 subagents)",
		}, "\n")
		if got != want {
			t.Errorf("picker view = %q, want %q", got, want)
		}

		work.CancelWork(t.Context(), agent.CancelEverything)
		synctest.Wait()
		startCancellationWork(t, m.agent, agent.WorkCounts{Tasks: 4, Subagents: 1})
		p.refresh(work.LiveWork(t.Context()))
		got = ansi.Strip(p.view())
		if got, want := strings.Contains(got, "All tasks (4)") && strings.Contains(got, "Everything (4 tasks, 1 subagents)"), true; got != want {
			t.Errorf("live picker view has updated counts = %t, want %t", got, want)
		}
	})
}

func TestCancellationPickerDisabledNavigationAndRepair(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newCancellationModel(t, agent.WorkCounts{Subagents: 2})
		work := agent.NewWorkTree(m.agent)
		p := newCancellationPicker(work)
		p.refresh(work.LiveWork(t.Context()))

		p.update(tea.KeyMsg{Type: tea.KeyDown})
		if got, want := p.cursor, 2; got != want {
			t.Errorf("cursor after down = %d, want %d", got, want)
		}
		p.update(tea.KeyMsg{Type: tea.KeyDown})
		if got, want := p.cursor, 3; got != want {
			t.Errorf("cursor after second down = %d, want %d", got, want)
		}
		p.update(tea.KeyMsg{Type: tea.KeyUp})
		if got, want := p.cursor, 2; got != want {
			t.Errorf("cursor after up = %d, want %d", got, want)
		}

		work.CancelWork(t.Context(), agent.CancelEverything)
		synctest.Wait()
		p.refresh(work.LiveWork(t.Context()))
		if got, want := p.cursor, 0; got != want {
			t.Errorf("cursor after selected scope disabled = %d, want %d", got, want)
		}
		p.update(tea.KeyMsg{Type: tea.KeyDown})
		if got, want := p.cursor, 0; got != want {
			t.Errorf("cursor with no live work = %d, want %d", got, want)
		}

		view := ansi.Strip(p.view())
		for _, row := range []string{"All tasks (0)", "All subagents (0)", "Everything (0 tasks, 0 subagents)"} {
			if got, want := strings.Contains(view, row), true; got != want {
				t.Errorf("picker view contains disabled row %q = %t, want %t", row, got, want)
			}
		}
	})
}

func TestCancellationPickerScopes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		cursor int
		scope  agent.CancellationScope
		counts agent.WorkCounts
	}{
		{
			name:   "AllTasks",
			cursor: 1,
			scope:  agent.CancelAllTasks,
			counts: agent.WorkCounts{Tasks: 2},
		},
		{
			name:   "AllSubagents",
			cursor: 2,
			scope:  agent.CancelAllSubagents,
			counts: agent.WorkCounts{Subagents: 1},
		},
		{
			name:   "Everything",
			cursor: 3,
			scope:  agent.CancelEverything,
			counts: agent.WorkCounts{Tasks: 2, Subagents: 1},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newCancellationPicker(agent.NewWorkTree(newCancellationModel(t, agent.WorkCounts{Tasks: 2, Subagents: 1}).agent))
				p.refresh(p.work.LiveWork(t.Context()))
				p.cursor = test.cursor
				scope, counts, selected, keepOpen := p.update(tea.KeyMsg{Type: tea.KeyEnter})
				if gotSelected, gotOpen, wantSelected, wantOpen := selected, keepOpen, true, false; gotSelected != wantSelected || gotOpen != wantOpen {
					t.Errorf("selected = %t, keepOpen = %t, want %t, %t", gotSelected, gotOpen, wantSelected, wantOpen)
				}
				if got, want := scope, test.scope; got != want {
					t.Errorf("scope = %d, want %d", got, want)
				}
				if got, want := counts, test.counts; got != want {
					t.Errorf("counts = %+v, want %+v", got, want)
				}
				msg := cancelWork(p.work, scope, 1)(t.Context())
				result, ok := msg.(cancellationResultMsg)
				if !ok {
					t.Fatalf("cancellation message = %T, want cancellationResultMsg", msg)
				}
				if got, want := result.result.Attempted, test.counts; got != want {
					t.Errorf("attempted = %v, want %v", got, want)
				}
				if got, want := result.result.Succeeded, test.counts; got != want {
					t.Errorf("succeeded = %v, want %v", got, want)
				}
				synctest.Wait()
				wantRemaining := agent.WorkCounts{Tasks: 2 - test.counts.Tasks, Subagents: 1 - test.counts.Subagents}
				if got, want := p.work.LiveWork(t.Context()), wantRemaining; got != want {
					t.Errorf("remaining work = %v, want %v", got, want)
				}

			})
		})
	}
}

func TestCancellationPickerCancelAndEscape(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, key := range []tea.KeyMsg{{Type: tea.KeyEnter}, {Type: tea.KeyEsc}} {
			m := newCancellationModel(t, agent.WorkCounts{Tasks: 1, Subagents: 1})
			work := agent.NewWorkTree(m.agent)
			openCancellationPicker(t, &m)

			m, cmd := updateModel(m, key)
			if got, want := m.overlay == overlayNone && m.cancellationPicker == nil, true; got != want {
				t.Errorf("overlay after %q closed = %t, want %t", key.String(), got, want)
			}
			if got, want := cmd == nil, true; got != want {
				t.Errorf("command after %q nil = %t, want %t", key.String(), got, want)
			}
			if got, want := work.LiveWork(t.Context()), (agent.WorkCounts{Tasks: 1, Subagents: 1}); got != want {
				t.Errorf("work after %q = %v, want %v", key.String(), got, want)
			}
		}
	})
}

func TestCancellationPickerDestructiveEnterIsAsync(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newCancellationModel(t, agent.WorkCounts{Tasks: 2, Subagents: 1})
		openCancellationPicker(t, &m)
		m.cancellationPicker.cursor = 1
		m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
		if cmd == nil {
			t.Fatalf("destructive command = nil, want command")
		}
		if got, want := m.overlay == overlayNone && m.cancellationPicker == nil, true; got != want {
			t.Errorf("picker closed = %t, want %t", got, want)
		}
		if got, want := m.cancellationStatus, "cancelling 2 tasks and 0 subagents..."; got != want {
			t.Errorf("progress = %q, want %q", got, want)
		}
		work := agent.NewWorkTree(m.agent)
		if got, want := work.LiveWork(t.Context()), (agent.WorkCounts{Tasks: 2, Subagents: 1}); got != want {
			t.Errorf("work before command = %v, want %v", got, want)
		}
		result := cmd()
		m, _ = updateModel(m, result)
		if got, want := m.cancellationStatus, "cancellation complete: attempted 2 tasks and 0 subagents; succeeded 2 tasks and 0 subagents"; got != want {
			t.Errorf("completion = %q, want %q", got, want)
		}
		synctest.Wait()
		if got, want := work.LiveWork(t.Context()), (agent.WorkCounts{Subagents: 1}); got != want {
			t.Errorf("remaining work = %v, want %v", got, want)
		}
	})
}

func TestCancellationPickerLatestResultWins(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newCancellationModel(t, agent.WorkCounts{Tasks: 1})
		openCancellationPicker(t, &m)
		m.cancellationPicker.cursor = 1
		m, firstCmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
		if firstCmd == nil {
			t.Fatalf("first command = nil, want command")
		}
		firstResult := firstCmd()
		synctest.Wait()
		startCancellationWork(t, m.agent, agent.WorkCounts{Tasks: 2})
		openCancellationPicker(t, &m)
		m.cancellationPicker.cursor = 1
		m, secondCmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
		if secondCmd == nil {
			t.Fatalf("second command = nil, want command")
		}
		m, _ = updateModel(m, secondCmd())
		want := "cancellation complete: attempted 2 tasks and 0 subagents; succeeded 2 tasks and 0 subagents"
		if got := m.cancellationStatus; got != want {
			t.Errorf("latest completion = %q, want %q", got, want)
		}
		m, _ = updateModel(m, firstResult)
		if got := m.cancellationStatus; got != want {
			t.Errorf("completion after stale result = %q, want %q", got, want)
		}
	})
}

func TestCancellationPickerIgnoresStaleTickAfterReopen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newIdleCancellationModel(t)
		staleTickCmd := m.enterCancellationPicker()
		staleGeneration := m.cancellationPickerGen
		if got, want := staleTickCmd == nil, false; got != want {
			t.Fatalf("stale tick command nil = %t, want %t", got, want)
		}
		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
		openCancellationPicker(t, &m)

		staleTick := make(chan tea.Msg, 1)
		go func() { staleTick <- staleTickCmd() }()
		synctest.Wait()
		m, cmd := updateModel(m, <-staleTick)
		if got, want := cmd == nil, true; got != want {
			t.Errorf("stale tick ignored = %t, want %t", got, want)
		}
		m, cmd = updateModel(m, cancellationPickerTickCmd(staleGeneration)())
		if got, want := cmd == nil, true; got != want {
			t.Errorf("stale timer ignored = %t, want %t", got, want)
		}
	})
}

func TestCancellationPickerCtrlXFocusedRow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newIdleCancellationModel(t)
		m.registry.rows = append(m.registry.rows, &agentRow{key: "sub", kind: kindAgent}, &agentRow{key: "task:one", kind: kindTask})
		m.panelFocus = 2

		m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyCtrlX})
		if got, want := m.overlay == overlayCancellationPicker && m.cancellationPicker != nil, true; got != want {
			t.Errorf("cancellation picker open = %t, want %t", got, want)
		}
		if got, want := cmd == nil, false; got != want {
			t.Errorf("open command nil = %t, want %t", got, want)
		}
	})
}

func TestCancellationPickerExistingOverlaysAreExclusive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		overlays := []overlay{
			overlayRewind,
			overlayPicker,
			overlayUsage,
			overlayCancellationPicker,
		}
		base := newIdleCancellationModel(t)
		for _, active := range overlays {
			m := base
			m.overlay = active
			if active == overlayPicker {
				m.picker = &picker{rows: []string{"one"}}
			}
			if active == overlayCancellationPicker {
				m.cancellationPicker = newCancellationPicker(agent.NewWorkTree(m.agent))
			}

			m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyCtrlX})
			if got, want := active == overlayCancellationPicker || m.cancellationPicker == nil, true; got != want {
				t.Errorf("overlay %d preserved cancellation picker state = %t, want %t", active, got, want)
			}
			if got, want := active == overlayCancellationPicker || m.overlay != overlayCancellationPicker, true; got != want {
				t.Errorf("overlay %d remained exclusive = %t, want %t", active, got, want)
			}
		}
	})
}

func TestCancellationPickerTextareaKeys(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newIdleCancellationModel(t)
		m.input.SetValue("a")

		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'X'}})
		if got, want := m.input.Value(), "aX"; got != want {
			t.Errorf("textarea after shift+X = %q, want %q", got, want)
		}
		if got, want := m.overlay, overlayNone; got != want {
			t.Errorf("shift+X overlay = %d, want %d", got, want)
		}

		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyCtrlX})
		if got, want := m.input.Value(), "aX"; got != want {
			t.Errorf("textarea after ctrl+x = %q, want %q", got, want)
		}
		if got, want := m.overlay, overlayCancellationPicker; got != want {
			t.Errorf("ctrl+x overlay = %d, want %d", got, want)
		}
	})
}

func TestCancellationPickerPreservesEscapeAndLowercaseX(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newIdleCancellationModel(t)
		m.busy = true
		openCancellationPicker(t, &m)
		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
		if got, want := m.busy, true; got != want {
			t.Errorf("busy after Escape = %t, want %t", got, want)
		}
		if got, want := m.overlay, overlayNone; got != want {
			t.Errorf("Escape overlay = %d, want %d", got, want)
		}

		m.registry.rows = append(m.registry.rows, &agentRow{key: "task:one", kind: kindTask})
		m.panelFocus = 1
		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'X'}})
		if got, want := m.overlay, overlayNone; got != want {
			t.Errorf("shift+X on focused row overlay = %d, want %d", got, want)
		}
		m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
		if got, want := cmd == nil, false; got != want {
			t.Errorf("lowercase x task command nil = %t, want %t", got, want)
		}
		if cmd == nil {
			t.Fatalf("task cancellation command = nil, want command")
		}
		msg := cmd()
		m, _ = updateModel(m, msg)
		if got, want := m.overlay, overlayNone; got != want {
			t.Errorf("lowercase x overlay = %d, want %d", got, want)
		}
	})
}

func TestCancellationFeedbackDoesNotRemoveRows(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newTestModel(t)
		dispatchID := string("sub")
		executionID := string("task")
		m.registry.applySubagent(agent.SubagentEvent{
			Phase: agent.SubagentStarted,
			ID:    dispatchID,
			Slug:  "sub",
		}, time.Now())
		m.registry.applyTool(agent.ToolEvent{
			Phase:    agent.ToolStart,
			CallID:   executionID,
			TaskSlug: "task",
		})

		result := agent.CancellationResult{
			Attempted: agent.WorkCounts{Tasks: 1, Subagents: 1},
			Succeeded: agent.WorkCounts{Tasks: 0, Subagents: 1},
		}
		m, _ = updateModel(m, cancellationResultMsg{result: result})
		if got, want := m.registry.byID[string(dispatchID)] != nil && m.registry.byID["task:"+string(executionID)] != nil, true; got != want {
			t.Errorf("live rows retained after cancellation completion = %t, want %t", got, want)
		}
		want := "cancellation complete: attempted 1 tasks and 1 subagents; succeeded 0 tasks and 1 subagents"
		if got := m.cancellationStatus; got != want {
			t.Errorf("false-result completion = %q, want %q", got, want)
		}

		m, _ = updateModel(m, agent.ToolEvent{
			Phase:    agent.ToolDone,
			CallID:   executionID,
			TaskSlug: "task",
		})
		if got, want := m.registry.byID["task:"+string(executionID)] == nil, true; got != want {
			t.Errorf("task row removed after ToolDone = %t, want %t", got, want)
		}
		if got, want := m.registry.byID[string(dispatchID)] != nil, true; got != want {
			t.Errorf("subagent row retained after ToolDone = %t, want %t", got, want)
		}
		m, _ = updateModel(m, agent.SubagentEvent{
			Phase: agent.SubagentFinished,
			ID:    dispatchID,
			Slug:  "sub",
		})
		if got, want := m.registry.byID[string(dispatchID)] == nil, true; got != want {
			t.Errorf("subagent row removed after SubagentFinished = %t, want %t", got, want)
		}
	})
}

func TestCancellationPickerLifecycleStopsCommands(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newCancellationModel(t, agent.WorkCounts{Tasks: 1, Subagents: 1})
		snapshot := m.enterCancellationPicker()
		if snapshot == nil {
			t.Fatalf("snapshot command = nil, want command")
		}
		m.lifecycle.closeAdmission()
		<-m.lifecycle.done
		if got := snapshot(); got != nil {
			t.Errorf("snapshot after finish = %T, want nil", got)
		}
		work := agent.NewWorkTree(m.agent)
		if got, want := work.LiveWork(t.Context()), (agent.WorkCounts{Tasks: 1, Subagents: 1}); got != want {
			t.Errorf("work after rejected command = %v, want %v", got, want)
		}
		if err := shutdownTestAgent(t.Context(), m.agent); err != nil {
			t.Fatalf("shutdown: %v", err)
		}
		synctest.Wait()
		if got, want := work.LiveWork(t.Context()), (agent.WorkCounts{}); got != want {
			t.Errorf("work after shutdown = %v, want %v", got, want)
		}
	})
}
