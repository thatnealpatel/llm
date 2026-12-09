package codex

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

const (
	typeInputText          = "input_text"
	typeOutputText         = "output_text"
	typeMessage            = string(store.RecordMessage)
	typeFunctionCall       = "function_call"
	typeFunctionCallOutput = "function_call_output"
	typeReasoning          = "reasoning"

	summaryAuto = "auto"
	toolChoice  = "auto"
)

type wireRequest struct {
	Type               string            `json:"type,omitempty"`
	Model              string            `json:"model"`
	PreviousResponseID string            `json:"previous_response_id,omitempty"`
	ClientMetadata     map[string]string `json:"client_metadata,omitempty"`
	Input              []jsontext.Value  `json:"input"`
	Tools              []wireTool        `json:"tools,omitempty"`
	Stream             bool              `json:"stream"`
	Store              bool              `json:"store"`
	ToolChoice         any               `json:"tool_choice"`
	Reasoning          reasoning         `json:"reasoning"`
	ServiceTier        string            `json:"service_tier,omitempty"`
	PromptCacheKey     string            `json:"prompt_cache_key,omitempty"`
	// Include opts the encrypted reasoning
	// trace into output items so multi-turn
	// reasoning continuity survives
	// store:false.
	Include []string `json:"include"`
}

type reasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary"`
}

type wireTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  jsontext.Value `json:"parameters"`
	Strict      bool           `json:"strict"`
}

func buildRequest(model string, req *llm.Request, conversation string) (wireRequest, error) {
	input, err := encodeInput(req, model, conversation)
	if err != nil {
		return wireRequest{}, err
	}
	// /fast works as intended by requesting priority
	// on the ChatGPT Codex backend, even when
	// the response reports service_tier=default.
	// Consult canonical Codex source
	// (https://github.com/openai/codex) before
	// changing this path.
	serviceTier, err := req.SpeedMode.ServiceTier()
	if err != nil {
		return wireRequest{}, err
	}
	return wireRequest{
		Model:       model,
		Input:       input,
		Tools:       buildTools(req.Tools),
		Stream:      true,
		Store:       false,
		ToolChoice:  buildToolChoice(req.AllowedTools),
		Reasoning:   reasoning{Effort: string(req.ReasoningEffort), Summary: summaryAuto},
		ServiceTier: serviceTier,
		Include:     []string{"reasoning.encrypted_content"},
	}, nil
}

type allowedTool struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type allowedToolChoice struct {
	Type  string        `json:"type"`
	Mode  string        `json:"mode"`
	Tools []allowedTool `json:"tools"`
}

func buildToolChoice(names []string) any {
	if names == nil {
		return toolChoice
	}
	if len(names) == 0 {
		return "none"
	}
	choice := allowedToolChoice{Type: "allowed_tools", Mode: "auto"}
	for _, name := range names {
		choice.Tools = append(choice.Tools, allowedTool{Type: "function", Name: name})
	}
	return choice
}

func buildTools(defs []llm.ToolDef) []wireTool {
	if len(defs) == 0 {
		return nil
	}
	tools := make([]wireTool, len(defs))
	for i, d := range defs {
		tools[i] = wireTool{
			Type:        "function",
			Name:        d.Name,
			Description: d.Description,
			Parameters:  d.Schema,
			Strict:      strictTool(d.Name),
		}
	}
	return tools
}

func strictTool(name string) bool {
	switch name {
	case tools.EditName, tools.WriteName, tools.BashName,
		tools.FetchName, tools.ArxivName, tools.BugReportName,
		tools.MessageName, tools.NudgeName:
		return true
	default:
		return false
	}
}

type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type roleItem struct {
	Type    string        `json:"type"`
	ID      string        `json:"id,omitempty"`
	Role    llm.Role      `json:"role"`
	Content []contentPart `json:"content"`
}

type functionCallItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type functionCallOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

// reasoningItem carries encrypted
// reasoning that re-enters input so
// multi-turn continuity survives
// store:false.
type reasoningItem struct {
	Type             string        `json:"type"`
	ID               string        `json:"id"`
	Summary          []contentPart `json:"summary"`
	EncryptedContent string        `json:"encrypted_content"`
}

func inputTextItem(text string) roleItem {
	return roleItem{
		Type:    typeMessage,
		Role:    llm.RoleUser,
		Content: []contentPart{{Type: typeInputText, Text: text}},
	}
}

func outputTextItem(text string) contentPart {
	return contentPart{Type: typeOutputText, Text: text}
}

type usage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// DecodeUsage decodes generation metadata and usage from a Codex
// response object or stream event.
func DecodeUsage(data []byte) (*llm.GenerationMetadata, error) {
	type wireUsage struct {
		InputTokens        *int64 `json:"input_tokens"`
		OutputTokens       *int64 `json:"output_tokens"`
		TotalTokens        *int64 `json:"total_tokens"`
		InputTokensDetails struct {
			CachedTokens     *int64 `json:"cached_tokens"`
			CacheWriteTokens *int64 `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputTokensDetails struct {
			ReasoningTokens *int64 `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	}
	type wireMetadata struct {
		ID                string `json:"id"`
		Model             string `json:"model"`
		Status            string `json:"status"`
		ServiceTier       string `json:"service_tier"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage *wireUsage `json:"usage"`
	}
	var envelope struct {
		wireMetadata
		Response *wireMetadata `json:"response"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	wire := &envelope.wireMetadata
	if envelope.Response != nil {
		wire = envelope.Response
	}
	metadata := &llm.GenerationMetadata{
		ProviderGenerationID: wire.ID,
		ReturnedModel:        wire.Model,
		ServiceTier:          wire.ServiceTier,
		FinishReason:         wire.Status,
	}
	if wire.IncompleteDetails != nil {
		metadata.NativeFinishReason = wire.IncompleteDetails.Reason
	}
	if wire.Usage == nil {
		return metadata, nil
	}
	u := wire.Usage
	metadata.Usage = &llm.GenerationUsage{
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		TotalTokens:      u.TotalTokens,
		CacheReadTokens:  u.InputTokensDetails.CachedTokens,
		CacheWriteTokens: u.InputTokensDetails.CacheWriteTokens,
		ReasoningTokens:  u.OutputTokensDetails.ReasoningTokens,
	}
	return metadata, nil
}

func usageFromMetadata(raw *llm.GenerationUsage) usage {
	var out usage
	if raw == nil {
		return out
	}
	out.InputTokens = intValue(raw.InputTokens)
	out.OutputTokens = intValue(raw.OutputTokens)
	out.TotalTokens = intValue(raw.TotalTokens)
	out.InputTokensDetails.CachedTokens = intValue(raw.CacheReadTokens)
	out.InputTokensDetails.CacheWriteTokens = intValue(raw.CacheWriteTokens)
	out.OutputTokensDetails.ReasoningTokens = intValue(raw.ReasoningTokens)
	return out
}

func intValue(v *int64) int {
	if v == nil {
		return 0
	}
	return int(*v)
}

type outputItem struct {
	Raw   jsontext.Value
	Index int
	Type  string // typeMessage | typeFunctionCall | typeReasoning

	Text string // output_text, for a message item

	CallID    string // function_call correlation id
	Name      string // function_call name
	Arguments string // function_call arguments, a JSON string

	ID        string        // function_call or reasoning item id
	Encrypted string        // reasoning encrypted_content
	Summary   []contentPart // reasoning summary parts, required back in input by the API
}

type output struct {
	RequestedServiceTier string
	Items                []outputItem
	Usage                usage
	Status               string // completed | incomplete | failed
	ServiceTier          string
	GenerationID         string
	YahGenerationID      string
	Stream               streamMetadata
	Transport            transportMetadata

	// Reasoning is the human-readable
	// thinking trace assembled from the
	// reasoning summary/text deltas.
	// Distinct from the encrypted reasoning
	// output items, which round-trip inside
	// Message.
	Reasoning string
}

func buildResponse(out output) (*llm.Response, error) {
	resp := &llm.Response{
		ServiceTier: out.ServiceTier,
		Provenance: &llm.Provenance{
			Provider:        "codex",
			GenerationID:    out.GenerationID,
			YahGenerationID: out.YahGenerationID,
		},
		Usage: llm.Usage{
			In:              out.Usage.InputTokens,
			Out:             out.Usage.OutputTokens,
			CacheRead:       out.Usage.InputTokensDetails.CachedTokens,
			CacheWrite:      out.Usage.InputTokensDetails.CacheWriteTokens,
			ReasoningTokens: out.Usage.OutputTokensDetails.ReasoningTokens,
		},
	}
	var text strings.Builder
	hasToolCall := false
	for _, it := range out.Items {
		switch it.Type {
		case typeMessage:
			text.WriteString(it.Text)
		case typeFunctionCall:
			hasToolCall = true
			resp.ToolCalls = append(resp.ToolCalls, llm.ToolCall{
				ID: it.CallID, ItemID: it.ID, Name: it.Name, Input: llm.ToolCallInput(it.Arguments),
			})
		}
	}
	resp.Text = text.String()
	resp.Reasoning = out.Reasoning
	resp.StopReason = stopReason(out.Status, hasToolCall)
	return resp, nil
}

func stopReason(status string, hasToolCall bool) llm.StopReason {
	if hasToolCall {
		return llm.StopToolUse
	}
	switch status {
	case "completed":
		return llm.StopEndTurn
	case "incomplete":
		return llm.StopMaxTokens
	default:
		return llm.StopOther
	}
}
