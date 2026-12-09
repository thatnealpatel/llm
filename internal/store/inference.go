package store

import (
	"strings"
	"unicode/utf8"

	"patel.codes/llm/internal/llm"
)

type PromptPolicy string

const PromptLiteral PromptPolicy = "literal"

func (p PromptPolicy) validate() error {
	if p != "" && p != PromptLiteral {
		return invalidf("prompt policy is invalid")
	}
	return nil
}

func (p *PromptPolicy) UnmarshalJSON(data []byte) error {
	var value *string
	if err := strictDecode(data, &value); err != nil {
		return invalidf("prompt policy: %v", err)
	}
	if value == nil {
		return invalidf("prompt policy is null")
	}
	policy := PromptPolicy(*value)
	if err := policy.validate(); err != nil {
		return err
	}
	*p = policy
	return nil
}

type InferenceSettings struct {
	Model          llm.Model  `json:"model"`
	Sampling       Sampling   `json:"sampling"`
	Effort         llm.Effort `json:"effort"`
	ThinkingBudget int        `json:"thinking_budget"`
	SystemPrompt   string     `json:"system_prompt"`
}

func (s *InferenceSettings) UnmarshalJSON(data []byte) error {
	fields, err := objectFields(data)
	if err != nil {
		return invalidf("inference settings: %v", err)
	}
	if err := requireFields(fields, "model", "sampling", "effort", "thinking_budget", "system_prompt"); err != nil {
		return err
	}
	type plain InferenceSettings
	var value plain
	if err := strictDecode(data, &value); err != nil {
		return err
	}
	*s = InferenceSettings(value)
	return s.Validate()
}

func (s InferenceSettings) Validate() error {
	if err := s.Model.Validate(); err != nil {
		return invalidf("inference model: %v", err)
	}
	if err := validateSampling(s.Sampling); err != nil {
		return err
	}
	if !s.Effort.Valid() {
		return invalidf("inference effort is invalid")
	}
	if !llm.ValidThinkingBudget(s.ThinkingBudget) {
		return invalidf("inference thinking budget is invalid")
	}
	if !utf8.ValidString(s.SystemPrompt) || strings.IndexByte(s.SystemPrompt, 0) >= 0 {
		return invalidf("inference system prompt is invalid")
	}
	return nil
}
