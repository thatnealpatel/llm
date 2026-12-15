package agent

import (
	"context"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/tools"
)

func (a *Agent) ReportBug(ctx context.Context, description string) (string, error) {
	status, err := a.commandStatus(ctx)
	if err != nil {
		return "", err
	}
	filing := tools.BugReportParams{
		HumanDescription: description,
		File: func(ctx context.Context, title, body string) (int, string, error) {
			return debug.FileBug(ctx, debug.NewReportingHTTPClient(), a.bugReportURL, title, body)
		},
		OriginMetadata: &tools.InvocationMetadata{
			Model:        status.Model.ModelID,
			Effort:       string(status.Effort),
			SystemPrompt: status.SystemPrompt,
			Slug:         a.slug,
			AgentID:      a.id,
		},
	}
	result, err := a.runCommand(ctx, status, "bug_reporter", description, a.bugReportDeposit, tools.BashTool(), tools.BugReportTool(&filing))
	if err != nil {
		return "", err
	}
	if result.Completion != nil {
		return result.Completion.Output, nil
	}
	return result.Text, nil
}
