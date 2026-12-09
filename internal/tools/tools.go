// Package tools defines the tool ABI for
// the yah harness and ships the day-one
// tools. A Tool is a named, JSON-schema'd
// capability the agent loop can invoke;
// Run receives raw JSON input and returns
// a Result.
package tools

import (
	"context"
	"encoding/json/jsontext"
	"strings"
)

// NamePrefix is the common prefix for all tool names.
const NamePrefix = "tool_"

const (
	ThinkName = "tool_think"
	NudgeName = "tool_nudge"
)

// Tool is a capability exposed to the model.
type Tool interface {
	Definition() *Definition
	Run(context.Context, jsontext.Value) Result
}

// Definition is the immutable model and
// display metadata for a [Tool].
type Definition struct {
	Name        string
	Description string
	Schema      Parameters
	// Verb is the short display label for
	// the tool header (e.g. "%", "read",
	// "fetch"). Every registered tool must
	// set a nonempty Verb.
	Verb string

	// Background opts the tool into
	// background tasks, unless Terminal is
	// set.
	Background bool

	// Terminal completes the turn after
	// a successful sole invocation is
	// journaled. Terminal tools cannot run
	// in the background.
	Terminal bool

	// Formatter supplies one-line tool
	// summaries for the UI. With a nil
	// Formatter, the agent derives fallback
	// detail from the input. The UI renders
	// only the summary or fallback detail.
	Formatter Formatter

	// SpillThreshold is the fraction of
	// the model's context window this tool
	// may consume per call. The agent
	// loop multiplies by the window size;
	// internal/tools never learns about
	// context windows. A value <= 0 asks
	// the agent to use its default (2%).
	// Over threshold, output is always
	// spilled to a file.
	SpillThreshold float64
}

// Function adapts a stateless function to [Tool].
type Function struct {
	definition *Definition
	run        func(context.Context, jsontext.Value) Result
}

// NewFunction adapts stateless code.
func NewFunction(definition *Definition, run func(context.Context, jsontext.Value) Result) *Function {
	return &Function{definition: definition, run: run}
}

func (f *Function) Definition() *Definition {
	return f.definition
}

func (f *Function) Run(ctx context.Context, input jsontext.Value) Result {
	return f.run(ctx, input)
}

// Formatter renders a tool call summary
// as one line of plain text so the TUI
// owns all styling. Output is omitted
// while the call is live.
type Formatter interface {
	Summary(input jsontext.Value, output string) string
}

// Display carries the TUI-facing metadata
// extracted from a [Tool].
type Display struct {
	Verb      string
	Formatter Formatter
}

// MutationReport is content-free
// telemetry populated by mutation tools.
// It carries no old, new, command, diff,
// or source text.
type MutationReport struct {
	Format        string // "literal"
	EditCount     int
	SourceBytes   int
	ReplBytes     int
	Success       bool
	FailReason    string // stable code or empty
	CanonicalPath string
}

// Result is the outcome of a single [Tool] invocation.
type Result struct {
	SubagentRecursive *bool
	Output            string
	Error             error
	Mutation          *MutationReport // nil for non-mutation tools
	BashExecution     *BashExecution  // nil for other tools or if the launcher was not started
}

// BashExecution reports on the
// systemd-run process and its named
// scope, not on workers started in
// independent units.
type BashExecution struct {
	ProcessExited        bool
	ScopeStoppedOrAbsent bool // Final stop succeeded or the unit was not loaded.
}

// ParseToolNames splits the raw list on colons
// without normalizing tokens.
func ParseToolNames(raw string) map[string]bool {
	if raw == "" {
		return nil
	}
	allowed := make(map[string]bool)
	for name := range strings.SplitSeq(raw, ":") {
		allowed[name] = true
	}
	return allowed
}

// FilterTools keeps the configured order and matches names without
// NamePrefix. A nil allowed set leaves configured unchanged.
func FilterTools(configured []Tool, allowed map[string]bool) []Tool {
	if allowed == nil {
		return configured
	}
	filtered := make([]Tool, 0, len(configured))
	for _, tool := range configured {
		if allowed[strings.TrimPrefix(tool.Definition().Name, NamePrefix)] {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}
