package llm

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
)

// Role is a conversation participant.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleSystem    Role = "system" // Harness provenance in the journal, not request history.
	RoleTool      Role = "tool"
)

// Message is the provider-agnostic
// conversation element. Providers
// serialize it to their wire dialect per
// request; nothing outside a provider
// touches wire bytes.
type Message struct {
	Role Role   `json:"role"`
	Text string `json:"text,omitempty"`

	// ToolCalls are the assistant's requested invocations.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`

	// ToolID correlates a tool-role message
	// to the call it answers.
	ToolID string `json:"tool_id,omitempty"`

	// IsError records tool failure status
	// for journal replay and provider tool
	// results.
	IsError bool `json:"is_error,omitzero"`

	// Reasoning carries provider-issued reasoning-continuity
	// blocks. Codex mints Encrypted items; chat-completions
	// mints Text and/or Detail. Each serialization path
	// replays blocks minted by the live model and preserves
	// foreign readable reasoning in the assistant text. See
	// #794 and #1308.
	Reasoning []ReasoningBlock `json:"reasoning,omitempty"`

	AntOutput   *AntOutput   `json:"ant_output,omitzero"`
	CodexOutput *CodexOutput `json:"codex_output,omitzero"`
}

// AntOutput records only the layout of an
// Anthropic assistant response. Digest
// binds it to typed text and tool calls;
// edits invalidate signed replay.
type AntOutput struct {
	Model  string     `json:"model"`
	Digest string     `json:"digest"`
	Blocks []AntBlock `json:"blocks"`
}

// AntBlock references typed content
// rather than retaining a wire-message
// copy.
type AntBlock struct {
	Type  string `json:"type"`
	Index int    `json:"index,omitzero"`
	Start int    `json:"start,omitzero"`
	End   int    `json:"end,omitzero"`
}

// CodexOutput retains ordered Responses
// output items for lossless same-model
// replay. Raw items take precedence over
// typed fields for same-model replay.
// Typed fields may carry presentation
// rewrites and cutoff notices absent from
// raw items. Destructive content discards
// must clear CodexOutput; typed reasoning
// remains available after clearing.
type CodexOutput struct {
	Model string           `json:"model"`
	Items []jsontext.Value `json:"items"`
}

// ReasoningBlock is a
// reasoning-continuity item. Model
// records the minting model id:
// reasoning is model-specific upstream,
// so structured replay drops blocks
// whose Model differs from the live
// model. Their readable text remains
// available through ReplayText.
type ReasoningBlock struct {
	Model     string   `json:"model,omitempty"`
	ID        string   `json:"id,omitempty"`
	Summary   []string `json:"summary,omitempty"`
	Encrypted string   `json:"encrypted,omitempty"`

	// Text is chat-path plaintext thinking
	// (`reasoning_content`, `reasoning`, or
	// `<think>` extraction).
	Text string `json:"text,omitempty"`

	// Detail is one raw `reasoning_details`
	// block, replayed byte-preserved in
	// original sequence order per OpenRouter's
	// unmodified-sequence rule.
	Detail jsontext.Value `json:"detail,omitzero"`
}

// ReplayText preserves readable foreign-model
// reasoning in the assistant text without
// replaying its model-specific signatures or
// encrypted payloads.
func (m Message) ReplayText(model string) string {
	if m.Role != RoleAssistant {
		return m.Text
	}
	var (
		models []string
		texts  []string
	)
	for _, rb := range m.Reasoning {
		if rb.Model == "" || rb.Model == model {
			continue
		}
		text := rb.readableText()
		if text == "" {
			continue
		}
		index := slices.Index(models, rb.Model)
		if index < 0 {
			models = append(models, rb.Model)
			texts = append(texts, text)
			continue
		}
		texts[index] += "\n" + text
	}
	if len(models) == 0 {
		return m.Text
	}
	blocks := make([]string, len(models))
	for index, name := range models {
		if family := GPTFamily(name); family != "" {
			name = family
		}
		blocks[index] = YahReasoning(name, texts[index])
	}
	text := strings.Join(blocks, "\n\n")
	if m.Text != "" {
		text += "\n\n" + m.Text
	}
	return text
}

func (rb ReasoningBlock) readableText() string {
	if len(rb.Detail) > 0 {
		var detail struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Summary  string `json:"summary"`
			Thinking string `json:"thinking"`
		}
		if err := json.Unmarshal(rb.Detail, &detail); err != nil {
			return ""
		}
		switch detail.Type {
		case "thinking":
			return detail.Thinking
		case "reasoning.text":
			return detail.Text
		case "reasoning.summary":
			return detail.Summary
		default:
			return ""
		}
	}
	if rb.Text != "" {
		return rb.Text
	}
	return strings.Join(rb.Summary, "\n")
}

func UserMessage(text string) Message {
	return Message{Role: RoleUser, Text: text}
}

func ToolMessage(id, output string) Message {
	return Message{
		Role:   RoleTool,
		ToolID: id,
		Text:   output,
	}
}

// chatMessage is the chat-completions
// wire message, narrowed to the
// fields yah authors. Reasoning,
// ReasoningContent, and ReasoningDetails
// are the per-backend reasoning
// replay slots (OpenRouter,
// vLLM/DeepSeek/OpenCode, and OpenRouter
// typed blocks).
type chatMessage struct {
	Role             string           `json:"role"`
	Content          string           `json:"content"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
	Reasoning        string           `json:"reasoning,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ReasoningDetails []jsontext.Value `json:"reasoning_details,omitempty"`
}

// toChatMessages converts Messages to the chat-completions wire format.
// Assistant reasoning minted by the live model replays on the backend's wire
// slot; foreign-model readable reasoning becomes assistant text. See #1308.
func toChatMessages(msgs []Message, model string, backend Backend) []chatMessage {
	out := make([]chatMessage, len(msgs))
	for i, m := range msgs {
		cm := chatMessage{
			Role:       string(m.Role),
			Content:    m.ReplayText(model),
			ToolCallID: m.ToolID,
		}
		for _, tc := range m.ToolCalls {
			cm.ToolCalls = append(cm.ToolCalls, openAIToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}{
					Name:      tc.Name,
					Arguments: string(tc.Input),
				},
			})
		}
		attachReasoning(&cm, m, model, backend)
		out[i] = cm
	}
	return out
}

// attachReasoning fills the backend's reasoning replay slot from blocks
// minted by the live model (untagged blocks belong to it, matching the codex
// gate). Any Detail block selects the reasoning_details channel exclusively:
// OpenRouter requires the original block sequence replayed unmodified. See
// #794.
func attachReasoning(cm *chatMessage, m Message, model string, backend Backend) {
	if m.Role != RoleAssistant {
		return
	}
	var (
		text    strings.Builder
		details []jsontext.Value
	)
	for _, rb := range m.Reasoning {
		if rb.Model != "" && rb.Model != model {
			continue
		}
		if len(rb.Detail) > 0 {
			details = append(details, rb.Detail)
		}
		text.WriteString(rb.Text)
	}
	switch backend {
	case OpenRouter:
		if len(details) > 0 {
			cm.ReasoningDetails = details
			return
		}
		cm.Reasoning = text.String()
	case OpenCode, PaperInstruments:
		cm.ReasoningContent = text.String()
	}
}

// buildChatMessages assembles the wire message list from typed Messages. The
// system prompt leads as a system-role message.
func buildChatMessages(prompt string, msgs []Message, model string, backend Backend) []chatMessage {
	chat := toChatMessages(msgs, model, backend)
	if prompt == "" {
		return chat
	}
	sys := chatMessage{Role: "system", Content: prompt}
	return append([]chatMessage{sys}, chat...)
}
