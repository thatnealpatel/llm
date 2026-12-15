package agent

import (
	"context"
	"embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"patel.codes/llm/internal/library"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

var (
	ErrCommandPrompt = errors.New("command prompt unavailable")

	//go:embed templates/bug_reporter.md templates/doctor_user_prompt.md templates/glean.md
	commandTemplates embed.FS
	commandCatalog   = library.New("internal/agent", "templates", commandTemplates, nil)
)

func LoadCommandPrompts(home string) error { return commandCatalog.Load(home) }

func commandPrompt(name string) (string, error) {
	prompt, ok := commandCatalog.Lookup(name)
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrCommandPrompt, name)
	}
	return prompt, nil
}

func (a *Agent) commandStatus(ctx context.Context) (RuntimeStatus, error) {
	response := make(chan RuntimeStatus, 1)
	if err := a.Ask(ctx, &RuntimeStatusRequest{Response: response}); err != nil {
		return RuntimeStatus{}, err
	}
	return <-response, nil
}

func (a *Agent) runCommand(ctx context.Context, status RuntimeStatus, name, input string, deposit tools.DepositFunc, capabilities ...tools.Tool) (_ *TurnResult, err error) {
	prompt, err := commandPrompt(name)
	if err != nil {
		return nil, err
	}
	journal, ok := a.persister.(ContextPersister)
	if !ok {
		return nil, errors.New("originating session evidence is unavailable")
	}
	snapshot, err := journal.SnapshotContext()
	if err != nil {
		return nil, fmt.Errorf("load originating evidence: %w", err)
	}
	evidence, err := renderMainSnapshot(a.session, snapshot.Projection)
	if err != nil {
		return nil, fmt.Errorf("render originating evidence: %w", err)
	}
	id := uuid.NewV7().String()
	helper, err := a.newHelper(ctx, Params{
		ID:               id,
		SessionID:        a.session,
		CacheDispatch:    id,
		HTTPClient:       a.httpClient,
		IgnoredProviders: a.ignoredProviders,
		Models:           a.models,
		Catalog:          a.catalog,
		Settings: &store.Runtime{
			Inference: store.InferenceSettings{
				Model:          status.Model,
				Sampling:       store.Sampling(status.Sampling),
				Effort:         status.Effort,
				ThinkingBudget: status.ThinkingBudget,
				SystemPrompt:   prompt,
			},
			PromptPolicy: store.PromptLiteral,
		},
		RecursiveSpeedMode: status.SpeedMode,
		TurnTimeout:        a.turnTimeout,
		BugReportDeposit:   deposit,
		Tools:              capabilities,
	})
	if err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	runCtx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		err = errors.Join(err, <-done)
	}()
	go func() { done <- helper.Run(runCtx) }()
	input += "\n\n" + evidence
	result, err := helper.Chat(runCtx, input)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("/%s exited without a result", name)
	}
	return result, nil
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
