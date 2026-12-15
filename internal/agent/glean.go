package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

// Glean investigates a question without changing the foreground conversation.
// Only an explicit terminal finding requests feedback filing by the caller.
func (a *Agent) Glean(ctx context.Context, question string) (finding string, file bool, err error) {
	status, err := a.commandStatus(ctx)
	if err != nil {
		return "", false, err
	}
	journal, ok := a.persister.(*store.Journal)
	if !ok {
		return "", false, errors.New("subagent journals unavailable")
	}
	children, err := journal.RecordedChildren()
	if err != nil {
		// A concurrent dispatch may not have written its baseline yet.
		question += "\n\n" + llm.YahHarness("Subagent index unavailable. Do not infer that there were no subagents.")
	}
	var index strings.Builder
	for _, child := range children {
		fmt.Fprintf(&index, "%s (%s): %s\n", child.Slug, child.ID, child.JournalPath)
	}
	if index.Len() > 0 {
		question += "\n\n" + llm.YahExternal("recorded direct subagent journals", index.String())
	}
	result, err := a.runCommand(ctx, status, "glean", question, nil, tools.ReadTool(), gleanFindingTool())
	if err != nil {
		return "", false, err
	}
	if result.Completion == nil {
		return result.Text, false, nil
	}
	var in gleanFinding
	if err := json.Unmarshal(result.Completion.Call.Input, &in); err != nil {
		return "", false, err
	}
	return in.Finding, true, nil
}

type gleanFinding struct {
	Finding string `json:"finding"`
}

func gleanFindingTool() tools.Tool {
	def := &tools.Definition{
		Name:        "tool_glean",
		Verb:        "glean",
		Terminal:    true,
		Description: "Finish with an evidence-backed lesson worth filing as agent feedback. Call alone. Otherwise answer in text without filing.",
		Schema: tools.Parameters{
			Properties: map[string]tools.Property{"finding": {Type: "string", Description: "Concise lesson with supporting evidence and uncertainty"}},
			Required:   []string{"finding"},
		},
	}
	return tools.NewFunction(def, func(_ context.Context, input jsontext.Value) tools.Result {
		in, err := tools.Unmarshal[gleanFinding](def.Schema, input)
		if err != nil {
			return tools.Result{Error: err}
		}
		if strings.TrimSpace(in.Finding) == "" {
			return tools.Result{Error: errors.New("empty finding")}
		}
		return tools.Result{Output: "finding accepted"}
	})
}
