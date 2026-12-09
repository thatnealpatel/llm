package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"testing"
)

func TestTaskToolRendersStartAndTailOutputs(t *testing.T) {
	for _, test := range []struct {
		name   string
		input  string
		raw    string
		output string
	}{
		{
			name:   "Start",
			input:  `{"op":"start","tool":"search","slug":"worker"}`,
			output: `Task "worker" started (tool=search).`,
		},
		{
			name:   "Tail",
			input:  `{"op":"tail","slug":"worker"}`,
			raw:    "latest progress",
			output: "latest progress",
		},
		{
			name:   "EmptyTail",
			input:  `{"op":"tail","slug":"worker"}`,
			output: "(no output yet)",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := WithTaskHandler(t.Context(), func(context.Context, TaskRequest) TaskResponse {
				return TaskResponse{Output: test.raw}
			})
			got := TaskTool().Run(ctx, jsontext.Value(test.input))
			if got.Error != nil {
				t.Fatalf("run task tool: %v", got.Error)
			}
			if got, want := got.Output, test.output; got != want {
				t.Errorf("tool output = %q, want %q", got, want)
			}
		})
	}
}

func TestTaskToolForwardsStartRequest(t *testing.T) {
	wantError := errors.New("handler failure")
	rawInput := jsontext.Value(`{"nested": [1, true], "text": "payload"}`)
	var got TaskRequest
	calls := 0
	ctx := WithTaskHandler(t.Context(), func(_ context.Context, request TaskRequest) TaskResponse {
		calls++
		got = request
		return TaskResponse{Output: "handler output", Error: wantError}
	})
	tool := TaskTool()
	input := jsontext.Value(`{"op":"start","tool":"worker","input":{"nested": [1, true], "text": "payload"},"slug":"background","timeout_seconds":37,"lines":9}`)

	result := tool.Run(ctx, input)
	if got, want := calls, 1; got != want {
		t.Errorf("handler calls = %d, want %d", got, want)
	}
	if got, want := got.Op, "start"; got != want {
		t.Errorf("handler op = %q, want %q", got, want)
	}
	if got, want := got.Tool, "worker"; got != want {
		t.Errorf("handler tool = %q, want %q", got, want)
	}
	if got, want := got.Slug, "background"; got != want {
		t.Errorf("handler slug = %q, want %q", got, want)
	}
	if got, want := string(got.Input), string(rawInput); got != want {
		t.Errorf("handler input = %q, want %q", got, want)
	}
	if got.TimeoutSeconds == nil {
		t.Fatalf("handler timeout = nil, want 37")
	}
	if got, want := *got.TimeoutSeconds, 37; got != want {
		t.Errorf("handler timeout = %d, want %d", got, want)
	}
	if got.Lines == nil {
		t.Fatalf("handler lines = nil, want 9")
	}
	if got, want := *got.Lines, 9; got != want {
		t.Errorf("handler lines = %d, want %d", got, want)
	}
	if result.Output != "handler output" {
		t.Errorf("tool output = %q, want %q", result.Output, "handler output")
	}
	if result.Error != wantError {
		t.Errorf("tool error = %v, want handler error", result.Error)
	}
}

func TestTaskToolRejectsInvalidRequests(t *testing.T) {
	tests := []struct {
		name  string
		input jsontext.Value
	}{
		{name: "MalformedJSON", input: jsontext.Value(`{"op":`)},
		{name: "MissingOperation", input: jsontext.Value(`{"slug":"worker"}`)},
		{name: "InvalidSlug", input: jsontext.Value(`{"op":"tail","slug":"bad!"}`)},
		{name: "StartMissingTool", input: jsontext.Value(`{"op":"start","slug":"worker","input":{}}`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			called := false
			ctx := WithTaskHandler(t.Context(), func(context.Context, TaskRequest) TaskResponse {
				called = true
				return TaskResponse{Output: "unexpected"}
			})
			result := TaskTool().Run(ctx, test.input)
			if result.Error == nil {
				t.Errorf("rejected request error = nil, want non-nil")
			}
			if called {
				t.Errorf("handler called = true, want false")
			}
		})
	}
}

func TestTaskToolExactNumericArguments(t *testing.T) {
	const exact = 9007199254740993
	var got TaskRequest
	called := false
	ctx := WithTaskHandler(t.Context(), func(_ context.Context, request TaskRequest) TaskResponse {
		called = true
		got = request
		return TaskResponse{}
	})
	result := TaskTool().Run(ctx, jsontext.Value(`{"op":"start","tool":"worker","slug":"exact","input":{"number":9007199254740993},"timeout_seconds":0,"lines":9007199254740993}`))
	if result.Error != nil {
		t.Fatalf("run task: %v", result.Error)
	}
	if !called {
		t.Fatal("handler not called")
	}
	if got.Lines == nil {
		t.Fatal("lines = nil, want exact integer")
	}
	if *got.Lines != exact {
		t.Errorf("got lines %d, want %d", *got.Lines, exact)
	}
	if got.TimeoutSeconds == nil {
		t.Fatal("timeout = nil, want explicit zero")
	}
	if *got.TimeoutSeconds != 0 {
		t.Errorf("got timeout %d, want 0", *got.TimeoutSeconds)
	}
	var nested struct {
		Number int64 `json:"number"`
	}
	if err := json.Unmarshal(got.Input, &nested); err != nil {
		t.Fatalf("decode forwarded input: %v", err)
	}
	if nested.Number != exact {
		t.Errorf("got nested number %d, want %d", nested.Number, exact)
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
