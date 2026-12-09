package agent

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"

	"patel.codes/llm/internal/tools"
)

const (
	yieldName   = "tool_yield"
	yieldResult = "turn yielded"
)

var errYieldMixed = errors.New("tool_yield must be the only tool call")

func configuredAgentTools(configured []tools.Tool) ([]tools.Tool, error) {
	if len(configured) == 0 {
		return nil, nil
	}
	composed := slices.Clone(configured)
	if hasConfiguredTool(configured, tools.TaskName) || hasConfiguredTool(configured, subagentName) {
		composed = append(composed, yieldTool())
	}
	if err := validateUniqueTools(composed); err != nil {
		return nil, err
	}
	return composed, nil
}

func hasConfiguredTool(configured []tools.Tool, name string) bool {
	return slices.ContainsFunc(configured, func(tool tools.Tool) bool {
		return tool != nil && tool.Definition() != nil && tool.Definition().Name == name
	})
}

func yieldTool() *tools.Function {
	schema := tools.Parameters{}
	return tools.NewFunction(&tools.Definition{
		Name:        yieldName,
		Description: "End the current turn without completing the task.",
		Schema:      schema,
		Verb:        "yield",
	}, func(_ context.Context, input jsontext.Value) tools.Result {
		if _, err := tools.Unmarshal[struct{}](schema, input); err != nil {
			return tools.Result{Error: fmt.Errorf("invalid yield input: %w", err)}
		}
		return tools.Result{Output: yieldResult}
	})
}
