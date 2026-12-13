package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestTaskToolShape(t *testing.T) {
	def := TaskTool().Definition()
	if got, want := def.Name, TaskName; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	if got, want := taskSchema.Properties["op"].Enum, []string{"list", "tail", "cancel", "inspect", "message"}; !slices.Equal(got, want) {
		t.Errorf("operations = %v, want %v", got, want)
	}
	if got, want := len(taskSchema.Properties), 4; got != want {
		t.Errorf("properties = %d, want %d", got, want)
	}
	for _, name := range []string{"op", "target", "lines", "body"} {
		if _, ok := taskSchema.Properties[name]; !ok {
			t.Errorf("property %q missing", name)
		}
	}
}

func TestTaskToolTail(t *testing.T) {
	for _, test := range []struct {
		input  string
		lines  int
		output string
	}{
		{`{"op":"tail","target":"worker"}`, 0, "(no output yet)"},
		{`{"op":"tail","target":"worker","lines":9007199254740993}`, 9007199254740993, "progress"},
	} {
		ctx := WithTaskHandler(t.Context(), func(_ context.Context, request TaskRequest) TaskResponse {
			if request.Op != "tail" || request.Target != "worker" || request.Lines != test.lines {
				t.Errorf("tail request = %+v, want worker with %d lines", request, test.lines)
			}
			if request.Lines == 0 {
				return TaskResponse{}
			}
			return TaskResponse{Output: "progress"}
		})
		result := TaskTool().Run(ctx, jsontext.Value(test.input))
		if result.Error != nil || result.Output != test.output {
			t.Errorf("tail = %+v, want %q", result, test.output)
		}
	}
}

func TestTaskToolRejectsInvalidRequests(t *testing.T) {
	for _, input := range []string{
		`{"op":`,
		`{"target":"worker"}`,
		`{"op":"unknown"}`,
		`{"op":"start","target":"worker"}`,
		`{"op":"tail","target":"bad!"}`,
		`{"op":"tail","slug":"worker"}`,
		`{"op":"list","tool":"tool_bash"}`,
		`{"op":"list","input":{}}`,
		`{"op":"list","timeout_seconds":1}`,
		`{"op":"tail"}`,
		`{"op":"cancel"}`,
		`{"op":"inspect"}`,
		`{"op":"tail","target":"worker","lines":null}`,
	} {
		t.Run(input, func(t *testing.T) {
			called := false
			ctx := WithTaskHandler(t.Context(), func(context.Context, TaskRequest) TaskResponse {
				called = true
				return TaskResponse{}
			})
			result := TaskTool().Run(ctx, jsontext.Value(input))
			if result.Error == nil {
				t.Error("error = nil, want rejection")
			}
			if called {
				t.Error("handler called = true, want false")
			}
		})
	}
}

func TestTaskToolListWithoutTarget(t *testing.T) {
	ctx := WithTaskHandler(t.Context(), func(_ context.Context, request TaskRequest) TaskResponse {
		if got, want := request.Target, ""; got != want {
			t.Errorf("target = %q, want %q", got, want)
		}
		return TaskResponse{Output: "No running tasks or subagents."}
	})
	result := TaskTool().Run(ctx, jsontext.Value(`{"op":"list"}`))
	if result.Error != nil {
		t.Fatalf("run task: %v", result.Error)
	}
	if got, want := result.Output, "No running tasks or subagents."; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestTaskFormatter(t *testing.T) {
	for _, test := range []struct {
		input  string
		output string
		want   string
	}{
		{`{`, "", ""},
		{`{"op":"tail","target":"worker"}`, "", "tail worker"},
		{`{"op":"message","target":"yah:feedback","body":"private"}`, "", "message yah:feedback"},
		{`{"op":"list"}`, "worker tool=tool_bash state=running\nchild subagent=abc state=working", "list · agents=1 · tools=1"},
	} {
		if got := (taskFormatter{}).Summary(jsontext.Value(test.input), test.output); got != test.want {
			t.Errorf("summary(%s) = %q, want %q", test.input, got, test.want)
		}
	}
}

func TestTaskCancelResponse(t *testing.T) {
	errNoWork := errors.New("no work")
	if got := TaskCancelResponse("worker", 0, 0, errNoWork); !errors.Is(got.Error, errNoWork) {
		t.Errorf("error = %v, want %v", got.Error, errNoWork)
	}
	got := TaskCancelResponse("worker", 1, 2, errNoWork)
	if got.Error != nil {
		t.Fatalf("cancel response: %v", got.Error)
	}
	if got, want := got.Output, `Cancellation requested for target "worker" (tasks=1, subagents=2).`; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestTaskListResponse(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	result := TaskListResponse([]TaskListEntry{{
		Slug:    "worker",
		Tool:    "tool_bash",
		Started: now.Add(-time.Second),
	}}, nil, now)
	if result.Error != nil {
		t.Fatalf("list response: %v", result.Error)
	}
	if got, want := (taskFormatter{}).Summary(jsontext.Value(`{"op":"list"}`), result.Output), "list · agents=0 · tools=1"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

func TestTaskInspectResponseEmptyCollections(t *testing.T) {
	for _, test := range []struct {
		name        string
		inspections []TaskInspection
	}{
		{name: "Nil"},
		{name: "Empty", inspections: []TaskInspection{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := TaskInspectResponse(test.inspections)
			if result.Error != nil {
				t.Fatalf("inspect response: %v", result.Error)
			}
			var got map[string]jsontext.Value
			if err := json.Unmarshal([]byte(result.Output), &got); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if children := string(got["children"]); children != "[]" {
				t.Errorf("got children %s, want []", children)
			}
			if len(got) != 1 {
				t.Errorf("got %d members, want 1", len(got))
			}
		})
	}
	result := TaskInspectResponse([]TaskInspection{{ID: "idle", State: "waiting"}})
	if result.Error != nil {
		t.Fatalf("inspect response: %v", result.Error)
	}
	var got struct {
		Children []map[string]jsontext.Value `json:"children"`
	}
	if err := json.Unmarshal([]byte(result.Output), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(got.Children) != 1 {
		t.Fatalf("got %d children, want 1", len(got.Children))
	}
	if call := string(got.Children[0]["tool_call"]); call != "null" {
		t.Errorf("got tool_call %s, want null", call)
	}
}
