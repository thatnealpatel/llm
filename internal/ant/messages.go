package ant

import (
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"patel.codes/llm/internal/llm"
)

type wireMessage struct {
	Role    llm.Role `json:"role"`
	Content any      `json:"content"`
}

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema jsontext.Value `json:"input_schema"`
}

func (c *Client) requestBody(req *llm.Request) ([]byte, error) {
	wire := struct {
		Model        string        `json:"model"`
		MaxTokens    int           `json:"max_tokens"`
		Stream       bool          `json:"stream"`
		Speed        string        `json:"speed,omitempty"`
		System       string        `json:"system,omitempty"`
		Messages     []wireMessage `json:"messages"`
		Thinking     *Thinking     `json:"thinking,omitempty"`
		OutputConfig *struct {
			Effort llm.Effort `json:"effort"`
		} `json:"output_config,omitempty"`
		Tools        []toolDefinition `json:"tools,omitempty"`
		ToolChoice   any              `json:"tool_choice,omitempty"`
		CacheControl any              `json:"cache_control"`
	}{Model: c.model, MaxTokens: req.MaxTokens, Stream: true, System: req.SystemPrompt, Thinking: c.requestThinking(req), CacheControl: struct {
		Type string `json:"type"`
	}{"ephemeral"}}
	if req.SpeedMode == llm.Fast {
		wire.Speed = "fast"
	}
	effort := c.requestEffort(req)
	if effort != "" && effort != llm.EffortNone {
		wire.OutputConfig = &struct {
			Effort llm.Effort `json:"effort"`
		}{effort}
	}
	for _, def := range req.Tools {
		if req.AllowedTools != nil && len(req.AllowedTools) > 0 && !slices.Contains(req.AllowedTools, def.Name) {
			continue
		}
		wire.Tools = append(wire.Tools, toolDefinition{def.Name, def.Description, def.Schema})
	}
	if req.AllowedTools != nil && len(req.AllowedTools) == 0 {
		wire.ToolChoice = struct {
			Type string `json:"type"`
		}{"none"}
	}
	for _, m := range req.Messages {
		role := m.Role
		if role == llm.RoleTool {
			role = llm.RoleUser
		}
		blocks := c.messageBlocks(m)
		if wire.Thinking != nil && wire.Thinking.Type == "disabled" {
			blocks = slices.DeleteFunc(blocks, func(value any) bool {
				b, ok := value.(block)
				return ok && (b.Type == "thinking" || b.Type == "redacted_thinking")
			})
		}
		if len(blocks) == 0 {
			continue
		}
		if n := len(wire.Messages); n > 0 && wire.Messages[n-1].Role == role {
			previous := wire.Messages[n-1].Content.([]any)
			previous = append(previous, blocks...)
			wire.Messages[n-1].Content = previous
		} else {
			wire.Messages = append(wire.Messages, wireMessage{Role: role, Content: blocks})
		}
	}
	for i := range wire.Messages {
		blocks := wire.Messages[i].Content.([]any)
		slices.SortStableFunc(blocks, func(a, b any) int {
			_, ar := a.(toolResult)
			_, br := b.(toolResult)
			if ar == br {
				return 0
			}
			if ar {
				return -1
			}
			return 1
		})
		if len(blocks) == 1 {
			if b, ok := blocks[0].(block); ok && b.Type == "text" {
				wire.Messages[i].Content = b.Text
			}
		}
	}
	return json.Marshal(wire, jsontext.PreserveRawStrings(true))
}

func (c *Client) requestEffort(req *llm.Request) llm.Effort {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return c.effort
}

func (c *Client) requestThinking(req *llm.Request) *Thinking {
	switch c.requestEffort(req) {
	case llm.EffortNone:
		return &Thinking{Type: "disabled"}
	case "":
		return nil
	}
	return &Thinking{
		Type:         "adaptive",
		Display:      "summarized",
		BlockBinding: &BlockBinding{PrefixMismatchBehavior: "drop_block"},
	}
}

var validToolID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func toolID(id string) string {
	if validToolID.MatchString(id) {
		return id
	}
	return fmt.Sprintf("toolu_%x", sha256.Sum256([]byte(id)))
}

func responseError(status int, data []byte) error {
	var env struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if status == 400 && json.Unmarshal(data, &env) == nil && env.Error.Type == "invalid_request_error" && strings.HasPrefix(env.Error.Message, "prompt is too long: ") {
		return fmt.Errorf("ant: HTTP %d: %s: %w", status, env.Error.Message, llm.ErrContextCapacity)
	}
	return fmt.Errorf("ant: HTTP %d: %s", status, data)
}

type toolResult struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   string `json:"content"`
	IsError   bool   `json:"is_error"`
}

func messageDigest(m llm.Message) string {
	data, err := json.Marshal(struct {
		Text      string
		ToolCalls []llm.ToolCall
	}{
		Text:      m.Text,
		ToolCalls: m.ToolCalls,
	})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func reasoningBlock(rb llm.ReasoningBlock, model string) (block, bool) {
	var b block
	if rb.Model != model || json.Unmarshal(rb.Detail, &b) != nil {
		return b, false
	}
	return b, b.Type == "thinking" || b.Type == "redacted_thinking"
}

func toolBlock(tc llm.ToolCall) block {
	input := tc.Input
	if len(input) == 0 {
		input = jsontext.Value(`{}`)
	}
	return block{
		Type:  "tool_use",
		ID:    toolID(tc.ID),
		Name:  tc.Name,
		Input: input,
	}
}

func (c *Client) orderedBlocks(m llm.Message) ([]any, bool) {
	layout := m.AntOutput
	if layout == nil || layout.Model != c.model || layout.Digest != messageDigest(m) {
		return nil, false
	}
	var blocks []any
	for _, ref := range layout.Blocks {
		switch ref.Type {
		case "text":
			if ref.Start < 0 || ref.End < ref.Start || ref.End > len(m.Text) {
				return nil, false
			}
			if ref.End > ref.Start {
				blocks = append(blocks, block{Type: "text", Text: m.Text[ref.Start:ref.End]})
			}
		case "tool_use":
			if ref.Index < 0 || ref.Index >= len(m.ToolCalls) {
				return nil, false
			}
			blocks = append(blocks, toolBlock(m.ToolCalls[ref.Index]))
		case "thinking", "redacted_thinking":
			if ref.Index < 0 || ref.Index >= len(m.Reasoning) {
				return nil, false
			}
			b, ok := reasoningBlock(m.Reasoning[ref.Index], c.model)
			if !ok {
				return nil, false
			}
			blocks = append(blocks, b)
		default:
			return nil, false
		}
	}
	return blocks, true
}

func (c *Client) messageBlocks(m llm.Message) []any {
	if m.Role == llm.RoleTool {
		return []any{toolResult{"tool_result", toolID(m.ToolID), m.Text, m.IsError}}
	}
	var blocks []any
	if m.Role == llm.RoleAssistant {
		if ordered, ok := c.orderedBlocks(m); ok {
			return ordered
		}
	}
	if text := m.ReplayText(c.model); text != "" {
		blocks = append(blocks, block{Type: "text", Text: text})
	}
	for _, tc := range m.ToolCalls {
		blocks = append(blocks, toolBlock(tc))
	}
	return blocks
}
