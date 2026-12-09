package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

func validateJournalMessage(msg llm.Message, reasoning string) error {
	values := []string{string(msg.Role), msg.Text, msg.ToolID, reasoning}
	for _, call := range msg.ToolCalls {
		values = append(values, call.ID, call.ItemID, call.Name)
		if !utf8.Valid(call.Input) {
			return fmt.Errorf("%w: tool input", errInvalidJournalMessage)
		}
	}
	for _, block := range msg.Reasoning {
		values = append(values, block.Model, block.ID, block.Encrypted, block.Text)
		values = append(values, block.Summary...)
		if !utf8.Valid(block.Detail) {
			return fmt.Errorf("%w: reasoning detail", errInvalidJournalMessage)
		}
	}
	for _, value := range values {
		if !utf8.ValidString(value) {
			return errInvalidJournalMessage
		}
	}
	return nil
}

// commitJournal hands one journal append to the owner and mirrors the committed
// history and context state back onto the turn.
func commitJournal(ctx context.Context, a *Agent, t *turn, mutation *journalMutation) error {
	mutation.response = make(chan journalCommit, 1)
	if err := a.Ask(ctx, mutation); err != nil {
		return err
	}
	commit := <-mutation.response
	if commit.err == nil {
		t.history = append(t.history, mutation.history...)
		t.view = commit.view
	}
	return commit.err
}

func appendBusText(ctx context.Context, a *Agent, t *turn, role llm.Role, text string) error {
	if role != llm.RoleSystem {
		role = llm.RoleUser
	}
	msg := llm.Message{Role: role, Text: text}
	if err := validateJournalMessage(msg, ""); err != nil {
		return err
	}
	raw, err := json.Marshal(msg, jsontext.PreserveRawStrings(true))
	if err != nil {
		return err
	}
	return commitJournal(ctx, a, t, &journalMutation{
		turn:     t.request,
		messages: []store.MessageInput{{Role: msg.Role, Msg: raw}},
		history:  []llm.Message{msg},
		cause:    context.Cause(ctx),
	})
}

// Provider replay and signed tool layouts depend on raw JSON string escapes.
func appendTurnAssistant(ctx context.Context, a *Agent, t *turn, msg llm.Message, reasoning string, prov *llm.Provenance, final bool) error {
	if err := validateJournalMessage(msg, reasoning); err != nil {
		return err
	}
	raw, err := json.Marshal(msg, jsontext.PreserveRawStrings(true))
	if err != nil {
		return err
	}
	return commitJournal(ctx, a, t, &journalMutation{
		turn: t.request,
		messages: []store.MessageInput{{
			Role:       msg.Role,
			Msg:        raw,
			Reasoning:  reasoning,
			Provenance: prov,
		}},
		history: []llm.Message{msg},
		final:   final,
		cause:   context.Cause(ctx),
	})
}

const completionAnomalyDiagnostic = "completion_anomaly"

func latestObservedProvider(records []store.Record) string {
	var latest string
	for _, record := range records {
		switch record.Type {
		case store.RecordMessage:
			if record.Role == llm.RoleAssistant && record.Provenance != nil && record.Provenance.Provider != "" {
				latest = record.Provenance.Provider
			}
		case store.RecordDiagnostic:
			if record.Name != completionAnomalyDiagnostic {
				continue
			}
			var diagnostic struct {
				Provenance *llm.Provenance `json:"provenance"`
			}
			if json.Unmarshal(record.Data, &diagnostic) == nil && diagnostic.Provenance != nil && diagnostic.Provenance.Provider != "" {
				latest = diagnostic.Provenance.Provider
			}
		}
	}
	return latest
}

// completionAnomaly is diagnostic-only:
// it never creates an assistant journal
// row and is excluded from every
// operational history projection. Raw
// artifacts are retained only for
// interrupted partial completions.
type completionAnomaly struct {
	Model               string                       `json:"model"`
	Backend             string                       `json:"backend"`
	Effort              string                       `json:"effort,omitempty"`
	PreviousProvider    string                       `json:"previous_provider,omitempty"`
	Provenance          *llm.Provenance              `json:"provenance,omitzero"`
	StopReason          llm.StopReason               `json:"stop_reason,omitempty"`
	Reason              UnusableReason               `json:"reason"`
	Recovery            bool                         `json:"recovery"`
	ExcludedFromHistory bool                         `json:"excluded_from_history"`
	Partial             bool                         `json:"partial"`
	Loop                *llm.GeneratedLoopError      `json:"loop,omitzero"`
	Error               *completionDiagnosticError   `json:"error,omitzero"`
	StreamText          string                       `json:"stream_text,omitempty"`
	Text                string                       `json:"text,omitempty"`
	Reasoning           string                       `json:"reasoning,omitempty"`
	Message             *completionDiagnosticMessage `json:"message,omitzero"`
	TextBytes           int                          `json:"text_bytes"`
	ReasoningBytes      int                          `json:"reasoning_bytes"`
	ToolCalls           int                          `json:"tool_calls"`
	ToolResults         []llm.ToolResult             `json:"tool_results,omitempty"`
	Usage               llm.Usage                    `json:"usage"`
}

type completionErrorIdentity string

const (
	completionErrorProviderResponse completionErrorIdentity = "provider_response"
	completionErrorGeneratedLoop    completionErrorIdentity = "generated_loop"
	completionErrorCancelled        completionErrorIdentity = "context_canceled"
	completionErrorDeadline         completionErrorIdentity = "deadline_exceeded"
	completionErrorIncomplete       completionErrorIdentity = "incomplete_stream"
	completionErrorContextCapacity  completionErrorIdentity = "context_capacity"
	completionErrorOther            completionErrorIdentity = completionErrorIdentity(llm.StopOther)
)

type completionDiagnosticError struct {
	Identity completionErrorIdentity `json:"identity"`
}

func diagnosticError(resp *llm.Response, err error) *completionDiagnosticError {
	identity := completionErrorOther
	switch {
	case errors.Is(err, llm.ErrProviderResponse) || resp != nil && resp.Provenance != nil && resp.Provenance.Error != nil:
		identity = completionErrorProviderResponse
	case errors.Is(err, llm.ErrGeneratedLoop):
		identity = completionErrorGeneratedLoop
	case errors.Is(err, context.Canceled):
		identity = completionErrorCancelled
	case errors.Is(err, context.DeadlineExceeded):
		identity = completionErrorDeadline
	case errors.Is(err, llm.ErrIncompleteStream):
		identity = completionErrorIncomplete
	case llm.IsContextCapacity(err):
		identity = completionErrorContextCapacity
	}
	return &completionDiagnosticError{Identity: identity}
}

type completionDiagnosticMessage struct {
	Role      llm.Role                             `json:"role"`
	Text      string                               `json:"text,omitempty"`
	ToolCalls []completionDiagnosticToolCall       `json:"tool_calls,omitempty"`
	ToolID    string                               `json:"tool_id,omitempty"`
	Reasoning []completionDiagnosticReasoningBlock `json:"reasoning,omitempty"`
}

type completionDiagnosticToolCall struct {
	ID     string `json:"id"`
	ItemID string `json:"item_id,omitempty"`
	Name   string `json:"name"`
	Input  string `json:"input"`
}

type completionDiagnosticReasoningBlock struct {
	Model     string   `json:"model,omitempty"`
	ID        string   `json:"id,omitempty"`
	Summary   []string `json:"summary,omitempty"`
	Encrypted string   `json:"encrypted,omitempty"`
	Text      string   `json:"text,omitempty"`
	Detail    string   `json:"detail,omitempty"`
}

func diagnosticMessage(msg llm.Message) *completionDiagnosticMessage {
	calls := make([]completionDiagnosticToolCall, 0, len(msg.ToolCalls))
	for _, call := range msg.ToolCalls {
		calls = append(calls, completionDiagnosticToolCall{
			ID:     call.ID,
			ItemID: call.ItemID,
			Name:   call.Name,
			Input:  string(call.Input),
		})
	}
	reasoning := make([]completionDiagnosticReasoningBlock, 0, len(msg.Reasoning))
	for _, block := range msg.Reasoning {
		reasoning = append(reasoning, completionDiagnosticReasoningBlock{
			Model:     block.Model,
			ID:        block.ID,
			Summary:   block.Summary,
			Encrypted: block.Encrypted,
			Text:      block.Text,
			Detail:    string(block.Detail),
		})
	}
	return &completionDiagnosticMessage{
		Role:      msg.Role,
		Text:      msg.Text,
		ToolCalls: calls,
		ToolID:    msg.ToolID,
		Reasoning: reasoning,
	}
}

func journalCompletionAnomaly(ctx context.Context, a *Agent, t *turn, resp *llm.Response, reason UnusableReason, recovery bool) error {
	partial := reason == unusableProviderError || reason == unusableInvalidPayload
	return journalCompletionDiagnostic(ctx, a, t, resp, reason, recovery, partial, "", "", nil)
}

func journalCompletionFailure(ctx context.Context, a *Agent, t *turn, resp *llm.Response, reason UnusableReason, recovery bool, streamText string, completionErr error) error {
	return journalCompletionDiagnostic(ctx, a, t, resp, reason, recovery, true, streamText, "", completionErr)
}

// journalProviderTransition records a change of serving provider and advances
// the turn's observed provider only once the record commits.
func journalProviderTransition(ctx context.Context, a *Agent, t *turn, resp *llm.Response) error {
	if resp == nil || resp.Provenance == nil || resp.Provenance.Provider == "" {
		return nil
	}
	current := resp.Provenance.Provider
	previous := t.lastProvider
	if previous == "" || previous == current {
		t.lastProvider = current
		return nil
	}
	if err := journalCompletionDiagnostic(ctx, a, t, resp, completionProviderChange, false, false, "", previous, nil); err != nil {
		return err
	}
	t.lastProvider = current
	return nil
}

func journalCompletionDiagnostic(ctx context.Context, a *Agent, t *turn, resp *llm.Response, reason UnusableReason, recovery, partial bool, streamText, previousProvider string, completionErr error) error {
	record := completionDiagnostic(t.input, resp, reason, recovery, partial, streamText, previousProvider, nil, completionErr)
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return commitJournal(ctx, a, t, &journalMutation{
		turn:       t.request,
		diagnostic: completionAnomalyDiagnostic,
		data:       data,
		cause:      context.Cause(ctx),
	})
}

func completionDiagnostic(input turnInput, resp *llm.Response, reason UnusableReason, recovery, partial bool, streamText, previousProvider string, results []llm.ToolResult, completionErr error) *completionAnomaly {
	record := &completionAnomaly{
		Model:               input.model.ModelID,
		Backend:             string(input.model.Backend),
		Effort:              string(input.effort),
		Reason:              reason,
		Recovery:            recovery,
		ExcludedFromHistory: true,
		Partial:             partial,
		StreamText:          streamText,
		PreviousProvider:    previousProvider,
		ToolResults:         slices.Clone(results),
	}
	if completionErr != nil || partial && resp != nil && resp.Provenance != nil && resp.Provenance.Error != nil {
		record.Error = diagnosticError(resp, completionErr)
	}
	var loopEvidence *llm.GeneratedLoopError
	if completionErr != nil {
		errors.As(completionErr, &loopEvidence)
	}
	record.Loop = loopEvidence
	if resp != nil {
		record.Provenance = resp.Provenance
		record.StopReason = resp.StopReason
		record.TextBytes = len(resp.Text)
		record.ReasoningBytes = len(resp.Reasoning)
		record.ToolCalls = len(resp.ToolCalls)
		record.Usage = resp.Usage
		if partial {
			record.Text = resp.Text
			record.Reasoning = resp.Reasoning
			record.Message = diagnosticMessage(resp.Message)
			if loopEvidence != nil {
				const loopTruncCap = 2048
				if len(record.Text) > loopTruncCap {
					record.Text = record.Text[len(record.Text)-loopTruncCap:]
				}
				if len(record.Reasoning) > loopTruncCap {
					record.Reasoning = record.Reasoning[len(record.Reasoning)-loopTruncCap:]
				}
				if len(record.StreamText) > loopTruncCap {
					record.StreamText = record.StreamText[len(record.StreamText)-loopTruncCap:]
				}
			}
		}
	}
	return record
}

func toolResultMessage(result llm.ToolResult) llm.Message {
	message := llm.ToolMessage(result.ID, result.Output)
	message.IsError = result.IsError
	return message
}

func appendAssistantToolUnit(ctx context.Context, a *Agent, t *turn, assistant llm.Message, reasoning string, prov *llm.Provenance, results []llm.ToolResult) error {
	messages := make([]store.MessageInput, 0, len(results)+1)
	committed := make([]llm.Message, 0, len(results)+1)
	if err := validateJournalMessage(assistant, reasoning); err != nil {
		return err
	}
	raw, err := json.Marshal(assistant, jsontext.PreserveRawStrings(true))
	if err != nil {
		return err
	}
	messages = append(messages, store.MessageInput{
		Role:       assistant.Role,
		Msg:        raw,
		Reasoning:  reasoning,
		Provenance: prov,
	})
	committed = append(committed, assistant)
	for _, result := range results {
		message := toolResultMessage(result)
		if err := validateJournalMessage(message, ""); err != nil {
			return err
		}
		raw, err := json.Marshal(message, jsontext.PreserveRawStrings(true))
		if err != nil {
			return err
		}
		messages = append(messages, store.MessageInput{
			Role:  message.Role,
			Msg:   raw,
			Nanos: result.Nanos,
		})
		committed = append(committed, message)
	}
	return commitJournal(ctx, a, t, &journalMutation{
		turn:     t.request,
		messages: messages,
		history:  committed,
		cause:    context.Cause(ctx),
	})
}

func commitTurn(ctx context.Context, a *Agent, t *turn) bool {
	commit := &commitTurnRequest{
		turn:     t.request,
		cause:    context.Cause(ctx),
		response: make(chan bool, 1),
	}
	if err := a.Ask(ctx, commit); err != nil {
		return false
	}
	return <-commit.response
}

// applyJournalMutation performs one journal append inline and
// replies once on the mutation's own channel.
func (a *Agent) applyJournalMutation(request *journalMutation) {
	if request.turn != nil && (request.turn.state != turnRunning || request.turn.cancelRequested || request.cause != nil) {
		err := request.cause
		if err == nil {
			err = request.turn.cancelCause
		}
		request.response <- journalCommit{err: err, view: a.view}
		return
	}
	if request.turn != nil {
		request.turn.state = turnCommitting
	}
	snapshot, err := a.appendRecord(request)
	if err != nil {
		if request.turn != nil {
			request.turn.state = turnRunning
		}
		request.response <- journalCommit{err: err, view: a.view}
		return
	}
	if snapshot != nil {
		a.view = viewFromSnapshot(snapshot)
	}
	a.history = append(a.history, request.history...)
	switch {
	case request.effort != nil:
		a.sessEffort = *request.effort
	case request.thinkingBudget != nil:
		a.sessThinkingBudget = *request.thinkingBudget
	// A model swap carries the prompt
	// guidance it rebuilt, so its arm
	// precedes the prompt-only arm.
	case request.model != nil:
		a.model = request.model
		a.compactionOverride = nil
		if a.id != "" {
			a.childCompactionDefault = request.model.CompactionThreshold()
		}
		a.provider = request.provider
		a.systemPrompt = *request.systemPrompt
		a.sessEffort = ""
		a.sessThinkingBudget = 0
		a.sessSpeedMode = llm.Standard
		a.sessSpeedRecursive = false
		a.caps = cloneCaps(request.caps)
		a.contextConfig++
		a.contextFill = 0
		a.contextMetrics = false
		a.preflightRequired = true
		a.status.modelName = request.model.ModelID
	case request.systemPrompt != nil:
		if a.systemPrompt != *request.systemPrompt {
			a.contextConfig++
		}
		a.systemPrompt = *request.systemPrompt
		if request.systemProfile != nil {
			a.systemProfile = *request.systemProfile
		}
	case request.compactionSetting != nil:
		a.compactionOverride = request.compactionSetting
	}
	if request.turn != nil {
		if request.final {
			request.turn.state = turnCommitted
		} else {
			request.turn.state = turnRunning
		}
	}
	request.response <- journalCommit{view: a.view}
}

// appendRecord performs one serialized persistence operation. Transcript
// commits return the projection produced by the committed candidate.
func (a *Agent) appendRecord(request *journalMutation) (*store.ContextSnapshot, error) {
	if a.persister == nil {
		return nil, nil
	}
	var err error
	switch {
	case request.effort != nil:
		err = a.persister.AppendEffort(*request.effort)
	case request.thinkingBudget != nil:
		err = a.persister.AppendThinkingBudget(*request.thinkingBudget)
	// A model swap carries the prompt
	// guidance it rebuilt, so its arm
	// precedes the prompt-only arm.
	case request.model != nil:
		err = a.persister.AppendModelResolved(*request.model, *request.systemPrompt)
	case request.systemPrompt != nil:
		profile := a.systemProfile
		if request.systemProfile != nil {
			profile = *request.systemProfile
		}
		return a.persister.CommitSystemPrompt(*request.systemPrompt, profile, request.announcement)
	case request.compactionSetting != nil:
		if persister, ok := a.persister.(ContextPersister); ok {
			err = persister.AppendCompactionSetting(*request.compactionSetting)
		}
	case request.diagnostic != "":
		err = a.persister.AppendDiagnostic(request.diagnostic, request.data)
	case len(request.messages) > 1:
		return a.persister.CommitAssistantToolUnit(request.messages[0], request.messages[1:]...)
	case len(request.messages) == 1:
		return a.persister.CommitMessage(request.messages[0])
	}
	return nil, err
}

func (a *Agent) applyConfigurationMutation(mutation *journalMutation) error {
	mutation.response = make(chan journalCommit, 1)
	a.applyJournalMutation(mutation)
	return (<-mutation.response).err
}
