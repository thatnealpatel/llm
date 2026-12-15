package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

const (
	nudgeEvaluatorTimeout = time.Minute
	nudgeEvaluatorOutput  = 1 << 14
	nudgeWindowTokenLimit = 128_000
)

var errNudgeInput = errors.New("invalid nudge input")

type nudgeRecordReader interface {
	Records() ([]store.Record, error)
}

type nudgeToolInput struct {
	Text string `json:"text"`
}

var nudgeToolSchema = tools.Parameters{
	Properties: map[string]tools.Property{
		"text": {Type: "string", Description: "Contextual text of 256 bytes or less derived from that policy."},
	},
	Required: []string{"text"},
}

func (a *Agent) emitNudge(ctx context.Context, t *turn, name, text, origin string, facts store.NudgeFacts, evidence *nudgeEvidence) (llm.Message, error) {
	emission := store.NudgeEmission{
		Name:   name,
		Origin: origin,
		Facts:  facts,
	}
	if evidence != nil {
		emission.From = evidence.from
		emission.Through = evidence.through
		emission.Model = evidence.model
		emission.Provenance = evidence.provenance
	}
	wrapped := llm.YahHarness(text)
	if evidence != nil {
		wrapped = llm.YahExternal("nudge:"+name, text)
	}
	message := llm.Message{Role: llm.RoleSystem, Text: wrapped}
	if strings.TrimSpace(text) == "" || len(text) > 512 || validateJournalMessage(message, "") != nil {
		return llm.Message{}, errNudgeInput
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return llm.Message{}, errNudgeInput
	}
	err = commitJournal(ctx, a, t, &journalMutation{
		turn: t.request,
		messages: []store.MessageInput{{
			Role:          message.Role,
			Msg:           raw,
			NudgeEmission: &emission,
		}},
		history: []llm.Message{message},
		cause:   context.Cause(ctx),
	})
	if err != nil {
		if errors.Is(err, store.ErrInvalid) && !errors.Is(err, store.ErrPoisoned) {
			return llm.Message{}, errNudgeInput
		}
		return llm.Message{}, err
	}
	return message, nil
}

type nudgeEvidence struct {
	from       uint64
	through    uint64
	model      *llm.Model
	provenance *llm.Provenance
}

func (a *Agent) emitDeterministicNudge(ctx context.Context, t *turn, name, text, origin string, occupancy float64, detail string) (llm.Message, error) {
	return a.emitNudge(ctx, t, name, text, origin, a.nudgeFacts(occupancy, detail), nil)
}

func (a *Agent) nudgeFacts(occupancy float64, detail string) store.NudgeFacts {
	return store.NudgeFacts{
		ContextOccupancy: clampContextFill(occupancy), DispatcherAvailable: a.id != "", Detail: detail,
	}
}

type nudgeResult struct {
	name, text string
	facts      store.NudgeFacts
	evidence   nudgeEvidence
}

type nudgeEvaluationFinished struct{}

type wakingNudgeEvaluated struct {
	result *nudgeResult
}

func nudgeWindow(records []store.Record) []jsontext.Value {
	window := make([]jsontext.Value, 0, len(records))
	for _, record := range records {
		window = append(window, bytes.Clone(bytes.TrimSpace(record.Raw)))
	}
	return window
}

func (a *Agent) evaluateNudge(ctx context.Context, name string, facts store.NudgeFacts, observationStart, through uint64, input, systemPrompt string) *nudgeResult {
	evaluatorCtx, evaluatorCancel := context.WithTimeout(ctx, nudgeEvaluatorTimeout)
	defer evaluatorCancel()

	configured, err := a.models.Lookup(llm.CodexGPT56Luna.ModelID)
	if err != nil {
		return nil
	}
	model := *configured
	model.MaxOutputTokens = nudgeEvaluatorOutput
	model.ChatTimeout = llm.Duration(nudgeEvaluatorTimeout)
	model.Effort = llm.EffortMedium
	caps, err := a.catalog.Capabilities(evaluatorCtx, &model)
	if err != nil || !caps.Supports(llm.EffortMedium) {
		return nil
	}

	adapter := tools.NewFunction(&tools.Definition{
		Name: tools.NudgeName, Description: "Emit at most one contextual intervention for this policy.",
		Schema: nudgeToolSchema, Verb: "nudge",
	}, func(context.Context, jsontext.Value) tools.Result {
		return tools.Result{Output: "nudge accepted"}
	})
	inference := store.InferenceSettings{
		Model: model,
		Sampling: store.Sampling{
			Temperature: new(model.Temperature),
			TopP:        model.TopP,
			TopK:        model.TopK,
			MinP:        model.MinP,
		},
		Effort:       llm.EffortMedium,
		SystemPrompt: systemPrompt,
	}
	oneshoot, err := a.newHelper(evaluatorCtx, Params{
		SessionID:        a.session,
		Settings:         &store.Runtime{Inference: inference},
		HTTPClient:       a.httpClient,
		IgnoredProviders: a.ignoredProviders,
		Models:           a.models,
		Catalog:          a.catalog,
		Tools:            []tools.Tool{adapter},
	})
	if err != nil {
		return nil
	}
	runCtx, cancel := context.WithCancel(evaluatorCtx)
	runDone := make(chan error, 1)
	go func() { runDone <- oneshoot.Run(runCtx) }()
	defer func() {
		cancel()
		<-runDone
	}()
	response, err := oneshoot.Complete(evaluatorCtx, []llm.Message{{Role: llm.RoleUser, Text: input}})
	if err != nil || evaluatorCtx.Err() != nil {
		return nil
	}
	_, in, ok := acceptedNudgeCall(response)
	if !ok {
		return nil
	}
	modelSnapshot := model
	evidence := &nudgeEvidence{
		from: observationStart, through: through,
		model: &modelSnapshot, provenance: response.Provenance,
	}
	if strings.TrimSpace(in.Text) == "" || len(in.Text) > 512 || !validText(in.Text) {
		return nil
	}
	return &nudgeResult{
		name:     name,
		text:     in.Text,
		facts:    facts,
		evidence: *evidence,
	}
}

func acceptedNudgeCall(response *llm.Response) (llm.ToolCall, nudgeToolInput, bool) {
	if response == nil || response.Provenance != nil && response.Provenance.Error != nil || len(response.ToolCalls) != 1 {
		return llm.ToolCall{}, nudgeToolInput{}, false
	}
	call := response.ToolCalls[0]
	if call.ID == "" || !validText(call.ID) || !validText(call.ItemID) || call.Name != tools.NudgeName {
		return llm.ToolCall{}, nudgeToolInput{}, false
	}
	in, err := decodeNudgeToolInput(call.Input)
	if err != nil {
		return llm.ToolCall{}, nudgeToolInput{}, false
	}
	return call, in, true
}

func decodeNudgeToolInput(raw jsontext.Value) (nudgeToolInput, error) {
	in, err := tools.Unmarshal[nudgeToolInput](nudgeToolSchema, raw)
	if err != nil {
		return nudgeToolInput{}, errNudgeInput
	}
	return in, nil
}
