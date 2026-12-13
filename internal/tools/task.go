package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	TaskName = "tool_task"

	taskDescription = `Manage background commands and subagents.`
)

var taskSchema = Parameters{Properties: map[string]Property{
	"op": {
		Type:        "string",
		Enum:        []string{"list", "tail", "cancel", "inspect", "message"},
		Description: "List live work, tail command output, cancel all matching commands and direct children, inspect matching direct children and their active foreground calls, or send a message.",
	},
	"target": {Type: "string", Description: "Command or direct child slug. For message, use a recipient allowed by your role. Required except for list."},
	"lines":  {Type: "integer", Description: "Number of tail lines to return (default 20)."},
	"body":   {Type: "string", Description: "Message text (required for message)."},
}, Required: []string{"op"}}

type TaskRequest struct {
	Op     string `json:"op"`
	Target string `json:"target"`
	Lines  int    `json:"lines"`
	Body   string `json:"body"`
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

func TaskCancelResponse(target string, tasks, children int, noWork error) TaskResponse {
	if tasks == 0 && children == 0 {
		return TaskResponse{Error: fmt.Errorf("%w: %s", noWork, target)}
	}
	return TaskResponse{Output: fmt.Sprintf("Cancellation requested for target %q (tasks=%d, subagents=%d).", target, tasks, children)}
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

var taskSlugPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func TaskTool() *Function {
	return NewFunction(&Definition{
		Name:           TaskName,
		Description:    taskDescription,
		Schema:         taskSchema,
		SpillThreshold: 0.10,
		Verb:           "&",
		Formatter:      taskFormatter{},
	}, runTask)
}

func runTask(ctx context.Context, raw jsontext.Value) Result {
	in, err := Unmarshal[TaskRequest](taskSchema, raw)
	if err != nil {
		return Result{Error: fmt.Errorf("invalid input: %w", err)}
	}
	switch in.Op {
	case "message":
		return runMessage(ctx, MessageRequest{Target: in.Target, Body: in.Body})
	case "tail", "cancel", "inspect":
		if !taskSlugPattern.MatchString(in.Target) {
			return Result{Error: fmt.Errorf("invalid task target: %q", in.Target)}
		}
	case "list":
	default:
		return Result{Error: fmt.Errorf("invalid task operation: %q", in.Op)}
	}
	response := taskHandler(ctx)(ctx, in)
	if response.Error == nil && in.Op == "tail" && response.Output == "" {
		response.Output = "(no output yet)"
	}
	return Result{Output: response.Output, Error: response.Error}
}

type taskFormatter struct{}

func (taskFormatter) Summary(input jsontext.Value, output string) string {
	var in TaskRequest
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	if in.Op == "list" {
		return fmt.Sprintf("list · agents=%d · tools=%d", strings.Count(output, " subagent="), strings.Count(output, " tool="))
	}
	return strings.TrimSpace(in.Op + " " + in.Target)
}
