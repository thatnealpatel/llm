package agent

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"
)

func capacityDelta(t *testing.T, a *Agent, delta int) {
	t.Helper()
	request := &taskDeltaRequest{delta: delta, response: make(chan struct{}, 1)}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("task delta: %v", err)
	}
	<-request.response
}

func capacitySlots(t *testing.T, a *Agent, count int) {
	t.Helper()
	for range count {
		if _, err := a.reserveSubagent(t.Context()); err != nil {
			t.Fatalf("reserve slot: %v", err)
		}
	}
}

func TestCapacityAdvisoryEpisodes(t *testing.T) {
	t.Parallel()
	for _, tasksFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("TasksFirst%t", tasksFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := startLaneAgent(t, Params{}).agent
				capacitySlots(t, a, 31)
				if tasksFirst {
					capacityDelta(t, a, 16)
				}
				if got := len(laneTakeBus(t, a)); got != 0 {
					t.Errorf("below threshold messages = %d, want 0", got)
				}
				if tasksFirst {
					capacityDelta(t, a, 1)
				} else {
					capacitySlots(t, a, 1)
				}
				if got := len(laneTakeBus(t, a)); got != 1 {
					t.Errorf("threshold messages = %d, want 1", got)
				}
				if tasksFirst {
					capacitySlots(t, a, 1)
				} else {
					capacityDelta(t, a, 17)
				}
				capacityDelta(t, a, -1)
				capacityDelta(t, a, 1)
				a.releaseSubagent()
				capacitySlots(t, a, 1)
				if got := len(laneTakeBus(t, a)); got != 0 {
					t.Errorf("same OR episode messages = %d, want 0", got)
				}
				if tasksFirst {
					a.releaseSubagent()
					capacityDelta(t, a, -1)
					capacityDelta(t, a, 1)
				} else {
					capacityDelta(t, a, -1)
					a.releaseSubagent()
					capacitySlots(t, a, 1)
				}
				if got := len(laneTakeBus(t, a)); got != 1 {
					t.Errorf("rearmed messages = %d, want 1", got)
				}
			})
		})
	}
}

func TestCapacityDescendantTaskLifecycle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan struct{}, 17)
		release := make(chan struct{})
		rootRelease := make(chan struct{})
		releaseRoot := sync.OnceFunc(func() { close(rootRelease) })
		releaseDescendants := sync.OnceFunc(func() { close(release) })
		defer releaseRoot()
		defer releaseDescendants()
		worker := newLaneTool("hold", true, func(ctx context.Context, _ jsontext.Value) tools.Result {
			<-ctx.Done()
			cancelled <- struct{}{}
			if toolOwner(ctx).parent == nil {
				<-rootRelease
			} else {
				<-release
			}
			return tools.Result{Error: context.Cause(ctx)}
		})
		foregroundStarted := make(chan struct{})
		foreground := newLaneTool("foreground", false, func(ctx context.Context, _ jsontext.Value) tools.Result {
			close(foregroundStarted)
			<-ctx.Done()
			return tools.Result{Error: context.Cause(ctx)}
		})
		call := llm.ToolCall{
			ID:    "foreground",
			Name:  "foreground",
			Input: jsontext.Value(`{}`),
		}
		provider := &laneProvider{responses: []*llm.Response{{ToolCalls: []llm.ToolCall{call}, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}}}}
		root := startLaneAgent(t, Params{Tools: []tools.Tool{worker, foreground},
			HTTPClient: testClient(t, scriptHandler{complete: provider.respond})})
		child := startLaneAgent(t, Params{
			Parent: root.agent,
			Tools:  []tools.Tool{worker},
			ID:     "child",
		})
		grandchild := startLaneAgent(t, Params{
			Parent: child.agent,
			Tools:  []tools.Tool{worker},
			ID:     "grandchild",
		})
		owners := []*Agent{root.agent, child.agent, grandchild.agent}
		for i := range 17 {
			if response := laneTask(t, owners[i%3], tools.TaskRequest{
				Op:             "start",
				Tool:           "hold",
				Slug:           fmt.Sprint(i),
				TimeoutSeconds: new(0),
			}); response.Error != nil {
				t.Fatalf("start task %d: %v", i, response.Error)
			}
		}
		if got := len(laneTakeBus(t, root.agent)); got != 1 {
			t.Errorf("aggregate advisory messages = %d, want 1", got)
		}
		chatDone := make(chan error, 1)
		go func() {
			_, err := root.agent.Chat(t.Context(), "run foreground")
			chatDone <- err
		}()
		<-foregroundStarted
		synctest.Wait()
		for i := range 17 {
			if response := laneTask(t, owners[i%3], tools.TaskRequest{Op: "cancel", Slug: fmt.Sprint(i)}); response.Error != nil {
				t.Fatalf("cancel task %d: %v", i, response.Error)
			}
		}
		for range 17 {
			<-cancelled
		}
		synctest.Wait()
		if got := root.agent.liveTreeTasks; got != 17 {
			t.Errorf("tasks awaiting terminal handoff = %d, want 17", got)
		}
		releaseDescendants()
		grandchild.stop(t, true)
		child.stop(t, true)
		synctest.Wait()
		if got := root.agent.liveTreeTasks; got != 6 {
			t.Errorf("tasks after descendant completion with main blocked = %d, want 6", got)
		}
		shutdown := &ShutdownRequest{
			Cancel:   true,
			Cause:    context.Canceled,
			Response: make(chan error, 1),
		}
		if err := root.agent.Ask(t.Context(), shutdown); err != nil {
			t.Fatalf("shutdown root: %v", err)
		}
		releaseRoot()
		if err := <-chatDone; !errors.Is(err, context.Canceled) {
			t.Errorf("shutdown foreground error = %v, want %v", err, context.Canceled)
		}
		<-shutdown.Response
		root.stop(t, true)
		if got := root.agent.liveTreeTasks; got != 0 {
			t.Errorf("tasks after shutdown = %d, want 0", got)
		}
	})
}

func TestCapacityAdvisoryYieldedMainDelivery(t *testing.T) {
	t.Parallel()
	call := llm.ToolCall{
		ID:    "yield",
		Name:  yieldName,
		Input: jsontext.Value(`{}`),
	}
	provider := &laneProvider{responses: []*llm.Response{{
		ToolCalls: []llm.ToolCall{call}, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
	}}}
	running := startLaneAgent(t, Params{
		Tools:      []tools.Tool{namedYieldTestTool(tools.TaskName)},
		HTTPClient: testClient(t, scriptHandler{complete: provider.respond}),
	})
	a := running.agent
	result, err := a.Chat(t.Context(), "wait")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got, want := result.Outcome, TurnYielded; got != want {
		t.Fatalf("outcome = %v, want %v", got, want)
	}
	select {
	case <-a.Ready():
	default:
	}
	capacitySlots(t, a, 32)
	<-a.Ready()
	if _, err := a.submitAndWait(t.Context(), nil); err != nil {
		t.Fatalf("continue main: %v", err)
	}
	requests := provider.Requests()
	if got := len(requests); got != 2 {
		t.Fatalf("completion requests = %d, want 2", got)
	}
	found := 0
	for _, message := range requests[1].Messages {
		if strings.Contains(message.Text, "Capacity advisory: 32 subagent slots occupied and 0 live background tool_task entries") {
			found++
		}
	}
	if got, want := found, 1; got != want {
		t.Errorf("delivered advisories = %d, want %d", got, want)
	}
}

func TestCapacityAdvisoryShutdown(t *testing.T) {
	t.Parallel()
	for _, phase := range []ownerPhase{ownerDraining, ownerCanceling} {
		t.Run(fmt.Sprintf("Phase%d", phase), func(t *testing.T) {
			a := &Agent{
				phase:           phase,
				activeSubagents: 32,
				liveTreeTasks:   15,
			}
			a.applyTaskDelta(1)
			if got := len(a.bus); got != 0 {
				t.Errorf("shutdown advisories = %d, want 0", got)
			}
			if a.capacityAdvised {
				t.Errorf("shutdown episode latch = true, want false")
			}
		})
	}
}
