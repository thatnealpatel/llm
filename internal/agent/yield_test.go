package agent

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"testing"

	"patel.codes/llm/internal/tools"
)

func TestConfiguredAgentToolsValidatesDuplicateWithoutWakeTool(t *testing.T) {
	t.Parallel()
	tool := namedYieldTestTool("ordinary")
	_, err := configuredAgentTools([]tools.Tool{tool, tool})
	if !errors.Is(err, errSubagentDuplicateTool) {
		t.Errorf("configuredAgentTools error = %v, want %v", err, errSubagentDuplicateTool)
	}
}

func namedYieldTestTool(name string) tools.Tool {
	return tools.NewFunction(&tools.Definition{
		Name: name,
		Verb: "test",
	}, func(context.Context, jsontext.Value) tools.Result {
		return tools.Result{}
	})
}
