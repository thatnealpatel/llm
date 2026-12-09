package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	TaskName = "tool_task"

	taskDescription = `Manage this agent's background tool calls and subagents.`
)

var taskSchema = Parameters{Properties: map[string]Property{
	"op": {
		Type:        "string",
		Enum:        []string{"start", "list", "tail", "cancel", "inspect"},
		Description: "Operation: start launches a tool in the background; list reports this agent's tasks and direct child subagents; tail returns recent output without waiting; cancel requests cancellation of the local task and all direct child subagents with the slug; inspect returns a point-in-time JSON snapshot of all matching direct child subagents and their active foreground calls.",
	},
	"tool":            {Type: "string", Description: "Bare registered tool name, such as tool_bash, without a namespace prefix. Required for start."},
	"input":           {Type: "object", Description: "The input to pass to the tool (required for start)."},
	"slug":            {Type: "string", Description: "A short identifier (required for start, tail, cancel, inspect); cancel affects every local task and direct child subagent match, while inspect returns direct child matches only."},
	"timeout_seconds": {Type: "integer", Description: "Timeout in seconds for start (default 900, 0 means owner-bound)."},
	"lines":           {Type: "integer", Description: "Number of tail lines to return (default 20)."},
}, Required: []string{"op"}}

type TaskRequest struct {
	Op             string
	Tool           string
	Input          jsontext.Value
	Slug           string
	TimeoutSeconds *int
	Lines          *int
}

type TaskResponse struct {
	Output string
	Error  error
}

type TaskListEntry struct {
	Slug    string
	Tool    string
	Started time.Time
}

type TaskChildEntry struct {
	OutOfBand bool
	Slug      string
	ID        string
	State     string
	Started   time.Time
}

type TaskInspection struct {
	ID       string              `json:"id"`
	State    string              `json:"state"`
	ToolCall *TaskToolInspection `json:"tool_call"`
}

type TaskToolInspection struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Input     jsontext.Value `json:"input"`
	StartedAt time.Time      `json:"started_at"`
}

func TaskCancelResponse(slug string, tasks, children int, noWork error) TaskResponse {
	if tasks == 0 && children == 0 {
		return TaskResponse{Error: fmt.Errorf("%w: %s", noWork, slug)}
	}
	return TaskResponse{Output: fmt.Sprintf("Cancellation requested for slug %q (tasks=%d, subagents=%d).", slug, tasks, children)}
}

func TaskListResponse(entries []TaskListEntry, children []TaskChildEntry, now time.Time) TaskResponse {
	slices.SortFunc(entries, func(left, right TaskListEntry) int { return strings.Compare(left.Slug, right.Slug) })
	slices.SortFunc(children, func(left, right TaskChildEntry) int {
		if order := strings.Compare(left.Slug, right.Slug); order != 0 {
			return order
		}
		return strings.Compare(left.ID, right.ID)
	})
	var output strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(&output, "%-20s tool=%-15s state=%-8s elapsed=%s\n", entry.Slug, entry.Tool, "running", now.Sub(entry.Started).Truncate(time.Second))
	}
	for _, child := range children {
		if child.OutOfBand {
			fmt.Fprintf(&output, "%-20s subagent=%-15s out-of-band=claude state=working... elapsed=%s\n", child.Slug, child.ID, now.Sub(child.Started).Truncate(time.Second))
			continue
		}
		fmt.Fprintf(&output, "%-20s subagent=%-15s state=%-8s elapsed=%s\n", child.Slug, child.ID, child.State, now.Sub(child.Started).Truncate(time.Second))
	}
	if output.Len() == 0 {
		output.WriteString("No running tasks or subagents.")
	}
	return TaskResponse{Output: output.String()}
}

func TaskInspectResponse(inspections []TaskInspection) TaskResponse {
	output, err := json.Marshal(struct {
		Children []TaskInspection `json:"children"`
	}{Children: inspections})
	if err != nil {
		return TaskResponse{Error: err}
	}
	return TaskResponse{Output: string(output)}
}

type taskInput struct {
	Op      string         `json:"op"`
	Tool    string         `json:"tool"`
	Input   jsontext.Value `json:"input"`
	Slug    string         `json:"slug"`
	Timeout *int           `json:"timeout_seconds"`
	Lines   *int           `json:"lines"`
}

var taskSlugPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func TaskTool() *Function {
	return NewFunction(&Definition{
		Name: TaskName, Description: taskDescription, Schema: taskSchema,
		SpillThreshold: 0.10, Verb: "&", Formatter: taskFormatter{},
	}, runTask)
}

func runTask(ctx context.Context, raw jsontext.Value) Result {
	in, err := Unmarshal[taskInput](taskSchema, raw)
	if err != nil {
		return Result{Error: fmt.Errorf("invalid input: %w", err)}
	}
	if in.Op != "list" {
		if !taskSlugPattern.MatchString(in.Slug) {
			return Result{Error: fmt.Errorf("invalid task slug: %q", in.Slug)}
		}
	}
	if in.Op == "start" && in.Tool == "" {
		return Result{Error: errors.New("start requires a tool")}
	}
	handler := taskHandler(ctx)
	response := handler(ctx, TaskRequest{
		Op:             in.Op,
		Tool:           in.Tool,
		Input:          in.Input,
		Slug:           in.Slug,
		TimeoutSeconds: in.Timeout,
		Lines:          in.Lines,
	})
	if response.Error == nil {
		switch in.Op {
		case "start":
			response.Output = fmt.Sprintf("Task %q started (tool=%s).", in.Slug, in.Tool)
		case "tail":
			if response.Output == "" {
				response.Output = "(no output yet)"
			}
		}
	}
	return Result{Output: response.Output, Error: response.Error}
}

type taskFormatter struct{}

func (taskFormatter) Summary(input jsontext.Value, output string) string {
	var in taskInput
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	if in.Op == "list" {
		return fmt.Sprintf("list · agents=%d · tools=%d", strings.Count(output, " subagent="), strings.Count(output, " tool="))
	}
	parts := make([]string, 0, 3)
	for _, value := range []string{in.Op, in.Slug, in.Tool} {
		if value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " ")
}
