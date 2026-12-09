package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"

	"patel.codes/llm/internal/llm"
)

var functionCallIDPattern = regexp.MustCompile(`^fc[a-zA-Z0-9_-]*$`)

// encodeInput serializes the prompt and typed messages to codex Responses API
// input items. Retained same-model output preserves its original order; typed
// cross-provider/model messages use canonical order.
func encodeInput(req *llm.Request, model, conversation string) ([]jsontext.Value, error) {
	enc := inputEncoder{
		model:        model,
		conversation: conversation,
		occurrences:  make(map[[32]byte]int),
	}
	if req.SystemPrompt != "" {
		item := inputTextItem(req.SystemPrompt)
		item.Role = "developer"
		enc.appendItem(item)
	}
	for _, m := range req.Messages {
		if enc.err != nil {
			break
		}
		enc.message(m)
	}
	if enc.err != nil {
		return nil, fmt.Errorf("codex: marshal input item: %w", enc.err)
	}
	return enc.items, nil
}

type inputEncoder struct {
	model        string
	conversation string
	occurrences  map[[32]byte]int
	items        []jsontext.Value
	err          error
}

func (enc *inputEncoder) appendItem(item any) {
	if enc.err != nil {
		return
	}
	var raw jsontext.Value
	raw, enc.err = json.Marshal(item)
	if enc.err == nil {
		enc.items = append(enc.items, raw)
	}
}

func (enc *inputEncoder) message(m llm.Message) {
	switch m.Role {
	case llm.RoleUser:
		if m.Text != "" {
			enc.appendItem(inputTextItem(m.Text))
		}
	case llm.RoleTool:
		enc.appendItem(functionCallOutputItem{
			Type:   typeFunctionCallOutput,
			CallID: m.ToolID,
			Output: m.Text,
		})
	case llm.RoleAssistant:
		enc.assistant(m)
	}
}

func (enc *inputEncoder) assistant(m llm.Message) {
	if m.CodexOutput != nil && m.CodexOutput.Model == enc.model {
		enc.items = append(enc.items, m.CodexOutput.Items...)
		return
	}
	for _, rb := range m.Reasoning {
		if rb.Model != "" && rb.Model != enc.model {
			continue
		}
		summary := make([]contentPart, 0, len(rb.Summary))
		for _, s := range rb.Summary {
			summary = append(summary, contentPart{Type: "summary_text", Text: s})
		}
		enc.appendItem(reasoningItem{
			Type:             typeReasoning,
			ID:               rb.ID,
			Summary:          summary,
			EncryptedContent: rb.Encrypted,
		})
	}
	if text := m.ReplayText(enc.model); text != "" {
		enc.appendItem(roleItem{
			Type:    typeMessage,
			Role:    llm.RoleAssistant,
			Content: []contentPart{outputTextItem(text)},
		})
	}
	for _, tc := range m.ToolCalls {
		if enc.err != nil {
			return
		}
		item := functionCallItem{
			Type:      typeFunctionCall,
			CallID:    tc.ID,
			Name:      tc.Name,
			Arguments: string(tc.Input),
		}
		if functionCallIDPattern.MatchString(tc.ItemID) {
			item.ID = tc.ItemID
		} else {
			item.ID, enc.err = enc.functionCallID(item)
		}
		enc.appendItem(item)
	}
}

func (enc *inputEncoder) functionCallID(item functionCallItem) (string, error) {
	data, err := json.Marshal(item)
	if err != nil {
		return "", err
	}
	key := sha256.Sum256(data)
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%x\x00%d", enc.conversation, key, enc.occurrences[key]))
	enc.occurrences[key]++
	return "fc_" + hex.EncodeToString(sum[:16]), nil
}

// decodeResponseMessage builds an llm.Message from collected output
// items, tagging reasoning blocks with model for cross-model
// filtering on replay.
func decodeResponseMessage(out output, model string) llm.Message {
	m := llm.Message{Role: llm.RoleAssistant}
	for _, it := range out.Items {
		if m.CodexOutput == nil {
			m.CodexOutput = &llm.CodexOutput{Model: model}
		}
		m.CodexOutput.Items = append(m.CodexOutput.Items, it.Raw)
		switch it.Type {
		case typeMessage:
			m.Text += it.Text
		case typeFunctionCall:
			m.ToolCalls = append(m.ToolCalls, llm.ToolCall{
				ID:     it.CallID,
				ItemID: it.ID,
				Name:   it.Name,
				Input:  llm.ToolCallInput(it.Arguments),
			})
		case typeReasoning:
			summary := make([]string, len(it.Summary))
			for i, s := range it.Summary {
				summary[i] = s.Text
			}
			m.Reasoning = append(m.Reasoning, llm.ReasoningBlock{
				Model:     model,
				ID:        it.ID,
				Summary:   summary,
				Encrypted: it.Encrypted,
			})
		}
	}
	return m
}
