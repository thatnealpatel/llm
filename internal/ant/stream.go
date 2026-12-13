package ant

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"

	"patel.codes/llm/internal/llm"
)

type usage struct {
	Input      *int   `json:"input_tokens"`
	Output     *int   `json:"output_tokens"`
	CacheRead  *int   `json:"cache_read_input_tokens"`
	CacheWrite *int   `json:"cache_creation_input_tokens"`
	Speed      string `json:"speed"`
}

func (u *usage) merge(next usage) {
	if next.Input != nil {
		u.Input = next.Input
	}
	if next.Output != nil {
		u.Output = next.Output
	}
	if next.CacheRead != nil {
		u.CacheRead = next.CacheRead
	}
	if next.CacheWrite != nil {
		u.CacheWrite = next.CacheWrite
	}
	if next.Speed != "" {
		u.Speed = next.Speed
	}
}

func (u *usage) tokens() llm.Usage {
	var out llm.Usage
	if u.Input != nil {
		out.In = *u.Input
	}
	if u.Output != nil {
		out.Out = *u.Output
	}
	if u.CacheRead != nil {
		out.CacheRead = *u.CacheRead
		out.In += *u.CacheRead
	}
	if u.CacheWrite != nil {
		out.CacheWrite = *u.CacheWrite
		out.In += *u.CacheWrite
	}
	return out
}

type block struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitempty"`
	Thinking  string         `json:"thinking,omitempty"`
	Signature string         `json:"signature,omitempty"`
	Data      string         `json:"data,omitempty"`
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	Input     jsontext.Value `json:"input,omitzero"`
}

func (b block) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch b.Type {
	case "thinking":
		return json.MarshalEncode(enc, struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
		}{
			Type:      b.Type,
			Thinking:  b.Thinking,
			Signature: b.Signature,
		})
	case "redacted_thinking":
		return json.MarshalEncode(enc, struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}{
			Type: b.Type,
			Data: b.Data,
		})
	default:
		type plain block
		return json.MarshalEncode(enc, plain(b))
	}
}

func parseStream(ctx context.Context, r io.Reader, model string, cb llm.StreamCallback) (*llm.Response, error) {
	out := &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant},
		Provenance: &llm.Provenance{Provider: "anthropic"},
		StopReason: llm.StopOther,
	}
	var (
		current         block
		text, reasoning strings.Builder
		total           usage
		input           strings.Builder
	)
	layout := &llm.AntOutput{Model: model}
	textStart := 0
	writeText := func(s string) {
		if s == "" {
			return
		}
		if text.Len() > 0 && text.Len() == textStart {
			text.WriteString("\n\n")
			textStart = text.Len()
			if cb != nil {
				cb("\n\n")
			}
		}
		text.WriteString(s)
		if cb != nil {
			cb(s)
		}
	}
	done, err := llm.ReadSSE(ctx, r, 0, func(event string, data []byte) (bool, error) {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				ID    string `json:"id"`
				Usage usage  `json:"usage"`
			} `json:"message"`
			ContentBlock block `json:"content_block"`
			Delta        struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				StopReason  string `json:"stop_reason"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
			Usage usage `json:"usage"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &e); err != nil {
			return false, fmt.Errorf("ant: decode %s: %w", event, err)
		}
		if event == "" {
			event = e.Type
		}
		switch event {
		case "message_start":
			out.Provenance.GenerationID = e.Message.ID
			total.merge(e.Message.Usage)
		case "content_block_start":
			current = e.ContentBlock
			input.Reset()
			textStart = text.Len()
			if current.Type == "text" {
				writeText(current.Text)
			}
		case "content_block_delta":
			switch e.Delta.Type {
			case "text_delta":
				writeText(e.Delta.Text)
			case "signature_delta":
				current.Signature += e.Delta.Signature
			case "input_json_delta":
				input.WriteString(e.Delta.PartialJSON)
			case "thinking_delta":
				current.Thinking += e.Delta.Thinking
			}
		case "content_block_stop":
			ref := llm.AntBlock{Type: current.Type}
			switch current.Type {
			case "text":
				ref.Start = textStart
				ref.End = text.Len()
			case "tool_use":
				ref.Index = len(out.ToolCalls)
			case "thinking", "redacted_thinking":
				ref.Index = len(out.Message.Reasoning)
			}
			layout.Blocks = append(layout.Blocks, ref)
			if current.Type == "thinking" || current.Type == "redacted_thinking" {
				detail, err := json.Marshal(current)
				if err != nil {
					return false, err
				}
				out.Message.Reasoning = append(out.Message.Reasoning, llm.ReasoningBlock{
					Model:  model,
					Text:   current.Thinking,
					Detail: detail,
				})
				if current.Thinking != "" {
					if reasoning.Len() > 0 {
						reasoning.WriteString("\n\n")
					}
					reasoning.WriteString(current.Thinking)
				}
			}
			if current.Type == "tool_use" {
				if input.Len() > 0 {
					current.Input = jsontext.Value(input.String())
				}
				if len(current.Input) == 0 {
					current.Input = jsontext.Value(`{}`)
				}
				if !current.Input.IsValid() {
					return false, fmt.Errorf("ant: tool input: %w", llm.ErrIncompleteStream)
				}
				out.ToolCalls = append(out.ToolCalls, llm.ToolCall{
					ID:    current.ID,
					Name:  current.Name,
					Input: current.Input,
				})
			}
			current = block{}
		case "message_delta":
			total.merge(e.Usage)
			out.Provenance.NativeFinishReason = e.Delta.StopReason
			switch e.Delta.StopReason {
			case "end_turn", "stop_sequence":
				out.StopReason = llm.StopEndTurn
			case "tool_use":
				out.StopReason = llm.StopToolUse
			case "refusal":
				out.Provenance.Refusal = "refusal"
			case "max_tokens", "model_context_window_exceeded":
				out.StopReason = llm.StopMaxTokens
			}
		case "message_stop":
			return true, nil
		case "error":
			out.Provenance.Error = &llm.ProviderError{Type: e.Error.Type, Message: e.Error.Message}
			return false, &llm.ProviderResponseError{Detail: *out.Provenance.Error}
		}
		return false, nil
	})
	out.Text = text.String()
	out.Message.Text = out.Text
	out.Message.ToolCalls = out.ToolCalls
	if len(out.Message.Reasoning) > 0 || len(out.ToolCalls) > 0 {
		layout.Digest = messageDigest(out.Message)
		out.Message.AntOutput = layout
	}
	out.Reasoning = reasoning.String()
	out.Usage = total.tokens()
	out.ServiceTier = total.Speed
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil {
		return out, err
	}
	if !done {
		return out, llm.ErrIncompleteStream
	}
	return out, nil
}
