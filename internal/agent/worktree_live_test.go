package agent

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/tools"
)

func TestWorkTreeRecursiveScopes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		scope     CancellationScope
		attempted WorkCounts
		succeeded WorkCounts
	}{
		{
			name:      "Tasks",
			scope:     CancelAllTasks,
			attempted: WorkCounts{Tasks: 3},
			succeeded: WorkCounts{Tasks: 3},
		},
		{
			name:      "Subagents",
			scope:     CancelAllSubagents,
			attempted: WorkCounts{Subagents: 2},
			succeeded: WorkCounts{Subagents: 2},
		},
		{
			name:      "Everything",
			scope:     CancelEverything,
			attempted: WorkCounts{Tasks: 3, Subagents: 2},
			succeeded: WorkCounts{Tasks: 3, Subagents: 2},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cancelled := make(chan string, 3)
				cancelRelease := make(chan struct{})
				completeRelease := make(chan struct{})
				worker := newLaneTool("hold", true, func(ctx context.Context, input jsontext.Value) tools.Result {
					name := strings.Trim(string(input), `"`)
					select {
					case <-ctx.Done():
						cancelled <- name
						<-cancelRelease
						return tools.Result{Error: context.Cause(ctx)}
					case <-completeRelease:
						return tools.Result{Output: name}
					}
				})
				root := startLaneAgent(t, Params{
					Tools: []tools.Tool{worker},
					ID:    "root",
				})
				child := admitLaneChild(t, root.agent, "child", []tools.Tool{worker}, nil)
				grandchild := admitLaneChild(t, child.agent, "grandchild", []tools.Tool{worker}, nil)
				for _, owner := range []*Agent{root.agent, child.agent, grandchild.agent} {
					input := jsontext.Value(fmt.Sprintf("%q", owner.id))
					if response := laneTask(t, owner, tools.TaskRequest{
						Op:    "start",
						Tool:  "hold",
						Slug:  "work",
						Input: input,
					}); response.Error != nil {
						t.Fatalf("start task for %q: %v", owner.id, response.Error)
					}
				}
				synctest.Wait()
				tree := NewWorkTree(root.agent)
				if got, want := tree.LiveWork(t.Context()), (WorkCounts{Tasks: 3, Subagents: 2}); got != want {
					t.Errorf("live work before cancellation = %+v, want %+v", got, want)
				}
				result := tree.CancelWork(t.Context(), test.scope)
				if result.Attempted != test.attempted {
					t.Errorf("attempted = %+v, want %+v", result.Attempted, test.attempted)
				}
				if result.Succeeded != test.succeeded {
					t.Errorf("succeeded = %+v, want %+v", result.Succeeded, test.succeeded)
				}
				synctest.Wait()
				beforeCompletion := tree.LiveWork(t.Context())
				if test.scope != CancelAllTasks && beforeCompletion.Subagents != 2 {
					t.Errorf("subagents before completion = %d, want 2", beforeCompletion.Subagents)
				}
				if test.scope != CancelAllSubagents && beforeCompletion.Tasks != 3 {
					t.Errorf("tasks before completion = %d, want 3", beforeCompletion.Tasks)
				}
				close(cancelRelease)
				synctest.Wait()
				if test.scope == CancelAllTasks {
					if got, want := tree.LiveWork(t.Context()), (WorkCounts{Subagents: 2}); got != want {
						t.Errorf("live work after task completion = %+v, want %+v", got, want)
					}
					result = tree.CancelWork(t.Context(), CancelAllSubagents)
					if got, want := result.Succeeded.Subagents, 2; got != want {
						t.Errorf("cleanup subagents = %d, want %d", got, want)
					}
				}
				synctest.Wait()
				grandchild.finish(t)
				child.finish(t)
				if test.scope == CancelAllSubagents {
					if got, want := tree.LiveWork(t.Context()), (WorkCounts{Tasks: 1}); got != want {
						t.Errorf("live work after child completion = %+v, want %+v", got, want)
					}
					result = tree.CancelWork(t.Context(), CancelAllTasks)
					if got, want := result.Succeeded.Tasks, 1; got != want {
						t.Errorf("cleanup root task = %d, want %d", got, want)
					}
				}
				synctest.Wait()
			})
		})
	}
}

func TestWorkTreeIdentityTargetsExactOwnerAndCall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan string, 2)
		started := make(chan string, 2)
		release := make(chan struct{})
		worker := newLaneTool("target", true, func(ctx context.Context, input jsontext.Value) tools.Result {
			name := strings.Trim(string(input), `"`)
			started <- name
			select {
			case <-ctx.Done():
				cancelled <- name
				<-release
				return tools.Result{Error: context.Cause(ctx)}
			case <-release:
				return tools.Result{Output: name}
			}
		})
		root := startLaneAgent(t, Params{ID: "root"})
		firstEvents, secondEvents := make(chan Event, 4), make(chan Event, 4)
		first := admitLaneChild(t, root.agent, "first", []tools.Tool{worker}, func(event Event) { firstEvents <- event })
		second := admitLaneChild(t, root.agent, "second", []tools.Tool{worker}, func(event Event) { secondEvents <- event })
		noTimeout := 0
		if response := laneTask(t, first.agent, tools.TaskRequest{
			Op:             "start",
			Tool:           "target",
			Slug:           "same",
			Input:          jsontext.Value(`"first"`),
			TimeoutSeconds: &noTimeout,
		}); response.Error != nil {
			t.Fatalf("start first task: %v", response.Error)
		}
		if response := laneTask(t, second.agent, tools.TaskRequest{
			Op:             "start",
			Tool:           "target",
			Slug:           "same",
			Input:          jsontext.Value(`"second"`),
			TimeoutSeconds: &noTimeout,
		}); response.Error != nil {
			t.Fatalf("start second task: %v", response.Error)
		}
		firstStart, secondStart := <-firstEvents, <-secondEvents
		if got := []string{<-started, <-started}; !slices.Contains(got, "first") || !slices.Contains(got, "second") {
			t.Fatalf("started tasks = %q, want first and second", got)
		}
		tree := NewWorkTree(root.agent)
		if tree.CancelTask(t.Context(), "missing-owner", firstStart.Tool.CallID) {
			t.Errorf("wrong-owner cancellation = true, want false")
		}
		if tree.CancelTask(t.Context(), "first", "missing-call") {
			t.Errorf("wrong-call cancellation = true, want false")
		}
		if !tree.CancelTask(t.Context(), "first", firstStart.Tool.CallID) {
			t.Errorf("exact cancellation = false, want true")
		}
		if tree.CancelTask(t.Context(), "first", firstStart.Tool.CallID) {
			t.Errorf("repeat cancellation = true, want false")
		}
		if got, want := <-cancelled, "first"; got != want {
			t.Errorf("cancelled task = %q, want %q", got, want)
		}
		if secondStart.Tool.AgentID != "second" {
			t.Errorf("second event owner = %q, want %q", secondStart.Tool.AgentID, "second")
		}
		close(release)
		synctest.Wait()
		if !tree.CancelID(t.Context(), "second") {
			t.Errorf("cancel child by ID = false, want true")
		}
		if tree.CancelID(t.Context(), "second") {
			t.Errorf("repeat child cancellation = true, want false")
		}
		synctest.Wait()
		second.finish(t)
		if got, want := tree.LiveWork(t.Context()).Subagents, 1; got != want {
			t.Errorf("remaining subagents = %d, want %d", got, want)
		}
		if !tree.CancelID(t.Context(), "first") {
			t.Errorf("cleanup first child = false, want true")
		}
		synctest.Wait()
		first.finish(t)
	})
}
