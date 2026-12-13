package agent

import (
	"context"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

var (
	errBugReportEvidence    = errors.New("originating session evidence is unavailable")
	errBugReportUnsubmitted = errors.New("reporter exited without submitting an issue")

	//go:embed templates/bug_reporter.md
	bugReporterPrompt string
)

func (a *Agent) ReportBug(ctx context.Context, description string) (_ string, err error) {
	journal, ok := a.persister.(ContextPersister)
	if !ok {
		return "", errBugReportEvidence
	}
	response := make(chan RuntimeStatus, 1)
	if err := a.Ask(ctx, &RuntimeStatusRequest{Response: response}); err != nil {
		return "", err
	}
	status := <-response
	snapshot, err := journal.SnapshotContext()
	if err != nil {
		return "", fmt.Errorf("load originating evidence: %w", err)
	}
	evidence, err := renderMainSnapshot(a.session, snapshot.Projection)
	if err != nil {
		return "", fmt.Errorf("render originating evidence: %w", err)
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
	id := uuid.NewV7().String()
	reporter, err := a.newHelper(ctx, Params{
		ID:               id,
		SessionID:        a.session,
		CacheDispatch:    id,
		HTTPClient:       a.httpClient,
		IgnoredProviders: a.ignoredProviders,
		Models:           a.models,
		Catalog:          a.catalog,
		Inference: &store.InferenceSettings{
			Model:          status.Model,
			Sampling:       store.Sampling(status.Sampling),
			Effort:         status.Effort,
			ThinkingBudget: status.ThinkingBudget,
			SystemPrompt:   bugReporterPrompt,
		},
		PromptPolicy:       store.PromptLiteral,
		RecursiveSpeedMode: status.SpeedMode,
		TurnTimeout:        a.turnTimeout,
		BugReportDeposit:   a.bugReportDeposit,
		Tools:              []tools.Tool{tools.BashTool(), tools.BugReportTool(&filing)},
	})
	if err != nil {
		return "", err
	}
	done := make(chan error, 1)
	runCtx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		err = errors.Join(err, <-done)
	}()
	go func() { done <- reporter.Run(runCtx) }()
	input := description + "\n\n" + evidence
	result, err := reporter.Chat(runCtx, input)
	if err != nil {
		return "", err
	}
	if result == nil {
		return "", errBugReportUnsubmitted
	}
	if result.Completion != nil {
		return result.Completion.Output, nil
	}
	return result.Text, nil
}

func renderMainSnapshot(session string, projection store.ContextProjection) (string, error) {
	evidence := struct {
		Identity string
		Messages []llm.Message
	}{Identity: "session:" + session}
	for _, record := range projection.Suffix {
		message := record.Message
		text := message.Text
		for _, block := range message.Reasoning {
			if block.Text != "" {
				text += "\n\n[reasoning]\n" + block.Text
			}
			if len(block.Summary) != 0 {
				text += "\n\n[reasoning summary]\n" + strings.Join(block.Summary, "\n")
			}
		}
		calls := make([]llm.ToolCall, 0, len(message.ToolCalls))
		for _, call := range message.ToolCalls {
			calls = append(calls, llm.ToolCall{
				ID:    call.ID,
				Name:  call.Name,
				Input: call.Input,
			})
		}
		evidence.Messages = append(evidence.Messages, llm.Message{
			Role:      message.Role,
			Text:      text,
			ToolCalls: calls,
			ToolID:    message.ToolID,
			IsError:   message.IsError,
		})
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return "", err
	}
	return llm.YahHarness("Committed main snapshot (read-only evidence):") + "\n" + llm.YahExternal("session:"+session, string(data)), nil
}
