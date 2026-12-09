package agent

import (
	"encoding/json/v2"
	"errors"
	"path/filepath"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

var (
	errBTWUnavailable = errors.New("agent: btw requires a durable main projection")
	errBTWResponse    = errors.New("agent: malformed btw response")
)

func btwRequest(input turnInput, question string) (*llm.Request, btwBaseline, error) {
	if !input.view.available || filepath.Base(input.view.projection.JournalPath) != "main.jsonl" {
		return nil, btwBaseline{}, errBTWUnavailable
	}
	// Tool units enter the immutable projection only after
	// all their results commit together. In-flight calls
	// are not part of this captured view.
	messages := projectionMessages(input.view.projection)
	messages = append(messages, llm.UserMessage(question))
	// Retain definitions for replaying
	// historical tool calls, but make none
	// callable by this inference.
	request := &llm.Request{
		SystemPrompt:    input.systemPrompt,
		Messages:        withHarnessContext(input.harnessContext, messages),
		Tools:           input.tools,
		AllowedTools:    []string{},
		MaxTokens:       input.model.MaxOutputTokens,
		ReasoningEffort: input.effort,
		ThinkingBudget:  input.thinkingBudget,
		SpeedMode:       input.speedMode,
	}
	baseline := btwBaseline{
		Inference: store.InferenceSettings{
			Model:          input.model,
			Sampling:       store.Sampling(input.provider.Sampling()),
			Effort:         input.effort,
			ThinkingBudget: input.thinkingBudget,
			SystemPrompt:   input.systemPrompt,
		},
		RuntimeContext: request.Messages[0],
		SpeedMode:      input.speedMode,
	}
	return request, baseline, nil
}

type btwBaseline struct {
	Inference      store.InferenceSettings `json:"inference"`
	RuntimeContext llm.Message             `json:"runtime_context"`
	SpeedMode      llm.SpeedMode           `json:"speed_mode"`
}

func beginBTW(projection store.ContextProjection, baseline btwBaseline, question llm.Message) (string, error) {
	seqs := make([]uint64, len(projection.Suffix))
	for i, record := range projection.Suffix {
		seqs[i] = record.Seq
	}
	var data []byte
	for _, record := range []btwRecord{
		{Type: "baseline", Baseline: &baseline},
		{Type: "projection", Seqs: seqs},
		{Type: "message", Message: &question},
	} {
		encoded, err := encodeBTWRecord(record)
		if err != nil {
			return "", err
		}
		data = append(data, encoded...)
	}
	path := filepath.Join(filepath.Dir(projection.JournalPath), "btw", security.NewLowEntropyID()+".jsonl")
	if err := store.CreateFile(path, data); err != nil {
		return "", err
	}
	return path, nil
}

type btwRecord struct {
	Type     string       `json:"type"`
	Baseline *btwBaseline `json:"baseline,omitempty"`
	Seqs     []uint64     `json:"seqs,omitzero"`
	Message  *llm.Message `json:"message,omitempty"`
}

func encodeBTWRecord(record btwRecord) ([]byte, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func validateBTWResponse(response *llm.Response) error {
	if !validPlainResponse(response) {
		return errBTWResponse
	}
	return nil
}
