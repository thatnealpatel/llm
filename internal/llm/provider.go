package llm

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
)

// ErrContextCapacity indicates that a provider rejected a request
// because its context capacity was exceeded.
var ErrContextCapacity = errors.New("llm: context capacity exceeded")

// IsContextCapacity reports whether `err` carries exact provider evidence of a
// context-capacity rejection.
func IsContextCapacity(err error) bool { return errors.Is(err, ErrContextCapacity) }

var (
	// ErrIncompleteStream indicates the SSE stream ended without a
	// finish_reason, typically from a network drop or server abort. The
	// accompanying [Response] carries whatever content arrived before the break.
	ErrIncompleteStream = errors.New("llm: stream ended without finish_reason")

	// ErrProviderResponse indicates that a successful transport response carried
	// an explicit provider-issued completion error. The accompanying [Response]
	// retains partial output and provenance.
	ErrProviderResponse = errors.New("llm: provider reported a completion error")

	// ErrGeneratedLoop indicates that the model entered degenerate
	// repetition and the stream was aborted. See #877.
	ErrGeneratedLoop = errors.New("llm: generated loop detected")
)

type GeneratedLoopError struct {
	Channel string `json:"channel"`
	Period  int    `json:"period"`
	Span    int    `json:"span"`
	Cycle   string `json:"cycle"`
	Ceiling bool   `json:"ceiling,omitzero"`
}

func (e *GeneratedLoopError) Error() string {
	if e.Ceiling {
		return fmt.Sprintf("%v: output ceiling exceeded (%d bytes periodic)", ErrGeneratedLoop, e.Span)
	}
	return fmt.Sprintf("%v: %s period=%d span=%d", ErrGeneratedLoop, e.Channel, e.Period, e.Span)
}

func (e *GeneratedLoopError) Unwrap() error { return ErrGeneratedLoop }

// ProviderResponseError retains the
// provider's structured in-band error.
type ProviderResponseError struct {
	Detail ProviderError
}

func (e *ProviderResponseError) Error() string {
	if e.Detail.Message != "" {
		return fmt.Sprintf("%v: %s", ErrProviderResponse, e.Detail.Message)
	}
	return ErrProviderResponse.Error()
}

func (e *ProviderResponseError) Unwrap() error { return ErrProviderResponse }

func responseError(resp *Response) error {
	if resp.Provenance == nil || resp.Provenance.Error == nil {
		return nil
	}
	return &ProviderResponseError{Detail: *resp.Provenance.Error}
}

type Provider interface {
	Complete(ctx context.Context, req *Request) (*Response, error)
	// Sampling reports the provider's
	// configured sampling knobs. Callers
	// must not mutate values referenced by
	// the returned pointers.
	Sampling() Sampling
	// EstimateTokens returns an approximate
	// token count for s under the served
	// model's tokenization rule, for local
	// budgeting before the server reports
	// authoritative prompt_tokens. Biased
	// toward over-count for Latin/code text;
	// CJK is a known bounded under-count
	// corrected by prompt_tokens.
	EstimateTokens(s string) int
}

// StreamCallback receives incremental
// text deltas during streaming
// completion.
type StreamCallback func(delta string)

// StreamingProvider extends Provider with
// streaming support. Implementations push
// text deltas through the callback as
// they arrive from the wire.
type StreamingProvider interface {
	StreamComplete(ctx context.Context, req *Request, cb StreamCallback) (*Response, error)
}

// Request is a provider-agnostic completion request.
type Request struct {
	SystemPrompt string
	Messages     []Message
	Tools        []ToolDef
	MaxTokens    int

	// AllowedTools restricts callable tools:
	// nil allows all definitions, a nonnil
	// empty slice disables tools, and names
	// allow only that subset.
	AllowedTools []string

	// ReasoningEffort is the per-turn
	// reasoning directive (e.g. [EffortLow],
	// [EffortHigh], or [EffortNone] to
	// suppress thinking). Empty selects
	// the provider's configured per-model
	// default.
	ReasoningEffort Effort

	// ThinkingBudget caps the reasoning
	// tokens for this turn. 0 omits the cap
	// and defers to the model default. The
	// caller is responsible for gating it on
	// the backend's [Caps.SupportsBudget] so
	// the wire never carries a cap a backend
	// would silently ignore.
	ThinkingBudget int

	SpeedMode SpeedMode
}

// SpeedMode selects the requested
// provider-specific service speed.
type SpeedMode uint8

const (
	Standard SpeedMode = iota
	Fast
	UltraFast
)

var ErrInvalidSpeedMode = errors.New("invalid speed mode")

// SupportsSpeedMode reports whether the model can
// serve mode.
func (m Model) SupportsSpeedMode(mode SpeedMode) bool {
	switch m.Backend {
	case Codex:
		return mode == Standard || mode == Fast || mode == UltraFast
	case Ant:
		return m.ModelID == "claude-opus-5-5" && (mode == Standard || mode == Fast)
	default:
		return false
	}
}

// ServiceTier returns the wire tier, omitting Standard.
func (m SpeedMode) ServiceTier() (string, error) {
	switch m {
	case Standard:
		return "", nil
	case Fast:
		return "priority", nil
	case UltraFast:
		return "ultrafast", nil
	default:
		return "", ErrInvalidSpeedMode
	}
}

// String reports the requested mode label.
func (m SpeedMode) String() string {
	switch m {
	case Standard:
		return "Standard"
	case Fast:
		return "Fast"
	case UltraFast:
		return "Ultra Fast"
	default:
		return "Unknown"
	}
}

func (r *Request) callableTools() []ToolDef {
	if r.AllowedTools == nil {
		return r.Tools
	}
	var defs []ToolDef
	for _, def := range r.Tools {
		if slices.Contains(r.AllowedTools, def.Name) {
			defs = append(defs, def)
		}
	}
	return defs
}

const GenerationIDHeader = "X-Yah-Generation-ID"

// Response is a provider-agnostic completion response.
type Response struct {
	Text        string
	ToolCalls   []ToolCall
	Usage       Usage
	Reasoning   string // thinking trace; kept out of Text and Message
	Message     Message
	StopReason  StopReason
	ServiceTier string
	Provenance  *Provenance // nil when the backend reports none
}

// Provenance identifies the upstream
// completion that produced a response:
// the routed provider, its generation
// id, and the raw finish reason behind
// the normalized [StopReason]. Journaled
// per completion so provider behavior
// stays correlatable per #792.
type Provenance struct {
	Provider           string         `json:"provider,omitempty"`
	GenerationID       string         `json:"generation_id,omitempty"`
	YahGenerationID    string         `json:"yah_generation_id,omitempty"`
	NativeFinishReason string         `json:"native_finish_reason,omitempty"`
	Refusal            string         `json:"refusal,omitempty"`
	Error              *ProviderError `json:"error,omitzero"`
}

// ProviderError is a provider-issued
// in-band completion error: one
// that arrived on a 200 response,
// choice-level or mid-stream, and would
// otherwise surface only as an empty or
// truncated turn.
type ProviderError struct {
	Code     int    `json:"code,omitzero"`
	Message  string `json:"message,omitempty"`
	Type     string `json:"type,omitempty"`
	Upstream string `json:"upstream,omitempty"`
}

// StopReason is the normalized reason a
// provider stopped generating.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"   // finished a complete reply
	StopToolUse   StopReason = "tool_use"   // wants tool results before continuing
	StopMaxTokens StopReason = "max_tokens" // hit the output token cap, truncated
	StopOther     StopReason = "other"      // safety filter, unknown, or unset
)

// ToolCall is a model-requested tool invocation.
type ToolCall struct {
	ID     string // correlation id (chat id / codex call_id)
	ItemID string // Responses item id (fc_*); empty on chat
	Name   string
	Input  jsontext.Value // late-bound tool input; stays raw
}

// ToolResult is the output of a completed
// tool invocation, fed back to the model.
type ToolResult struct {
	ID      string `json:"id"`
	Output  string `json:"output"`
	IsError bool   `json:"is_error"`
	Nanos   int64  `json:"-"`
}

// Usage reports token consumption for a single completion.
type Usage struct {
	In         int `json:"in"`
	Out        int `json:"out"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`

	ReasoningTokens int `json:"reasoning_tokens"` // reasoning tokens billed as output; 0 if unreported

	// Cost is the total dollar cost of the
	// completion. Only OpenRouter (and a
	// future wrapped vLLM) report it; Ollama
	// and unwrapped responses leave it 0.
	Cost        float64     `json:"cost"`
	CostDetails CostDetails `json:"cost_details"`
}

// CostDetails is the dollar-cost
// breakdown OpenRouter returns alongside
// the total Cost. Modeled as its own
// struct so further breakdown keys can
// be added without widening [Usage].
type CostDetails struct {
	UpstreamInferenceCost float64 `json:"upstream_inference_cost"` // BYOK upstream inference cost; 0 otherwise
}

// GenerationUsage preserves the nullable
// token fields returned by provider wire
// formats. A nil field was not reported
// by the provider.
type GenerationUsage struct {
	InputTokens       *int64
	OutputTokens      *int64
	TotalTokens       *int64
	CacheReadTokens   *int64
	CacheWriteTokens  *int64
	ReasoningTokens   *int64
	InputAudioTokens  *int64
	InputVideoTokens  *int64
	OutputAudioTokens *int64
	OutputImageTokens *int64
	Cost              float64
	UpstreamCost      float64
}

// GenerationMetadata is the
// provider-owned identity, finish
// metadata, and optional usage decoded
// from one response object or SSE event.
type GenerationMetadata struct {
	ProviderGenerationID string
	ServingProvider      string
	ReturnedModel        string
	ServiceTier          string
	FinishReason         string
	NativeFinishReason   string
	Usage                *GenerationUsage
}

// DecodeOpenAIUsage decodes generation metadata and usage from an
// OpenAI-compatible response object or stream chunk.
func DecodeOpenAIUsage(data []byte) (*GenerationMetadata, error) {
	var envelope struct {
		ID          string `json:"id"`
		Model       string `json:"model"`
		Provider    string `json:"provider"`
		ServiceTier string `json:"service_tier"`
		Choices     []struct {
			FinishReason       string `json:"finish_reason"`
			NativeFinishReason string `json:"native_finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     *int64 `json:"prompt_tokens"`
			CompletionTokens *int64 `json:"completion_tokens"`
			InputTokens      *int64 `json:"input_tokens"`
			OutputTokens     *int64 `json:"output_tokens"`
			TotalTokens      *int64 `json:"total_tokens"`
			PromptDetails    struct {
				CachedTokens     *int64 `json:"cached_tokens"`
				CacheWriteTokens *int64 `json:"cache_write_tokens"`
				AudioTokens      *int64 `json:"audio_tokens"`
				VideoTokens      *int64 `json:"video_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionDetails struct {
				ReasoningTokens *int64 `json:"reasoning_tokens"`
				AudioTokens     *int64 `json:"audio_tokens"`
				ImageTokens     *int64 `json:"image_tokens"`
			} `json:"completion_tokens_details"`
			OpenCode struct {
				Tokens struct {
					CacheRead *int64 `json:"cache_read"`
				} `json:"tokens"`
			} `json:"opencode"`
			Cost        float64 `json:"cost"`
			CostDetails struct {
				UpstreamInferenceCost float64 `json:"upstream_inference_cost"`
			} `json:"cost_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	metadata := &GenerationMetadata{
		ProviderGenerationID: envelope.ID,
		ServingProvider:      envelope.Provider,
		ReturnedModel:        envelope.Model,
		ServiceTier:          envelope.ServiceTier,
	}
	if len(envelope.Choices) > 0 {
		metadata.FinishReason = envelope.Choices[0].FinishReason
		metadata.NativeFinishReason = envelope.Choices[0].NativeFinishReason
	}
	if envelope.Usage == nil {
		return metadata, nil
	}
	u := envelope.Usage
	inputTokens := u.PromptTokens
	if inputTokens == nil {
		inputTokens = u.InputTokens
	}
	outputTokens := u.CompletionTokens
	if outputTokens == nil {
		outputTokens = u.OutputTokens
	}
	cacheReadTokens := u.PromptDetails.CachedTokens
	if cacheReadTokens == nil {
		cacheReadTokens = u.OpenCode.Tokens.CacheRead
	}
	metadata.Usage = &GenerationUsage{
		InputTokens:       inputTokens,
		OutputTokens:      outputTokens,
		TotalTokens:       u.TotalTokens,
		CacheReadTokens:   cacheReadTokens,
		CacheWriteTokens:  u.PromptDetails.CacheWriteTokens,
		ReasoningTokens:   u.CompletionDetails.ReasoningTokens,
		InputAudioTokens:  u.PromptDetails.AudioTokens,
		InputVideoTokens:  u.PromptDetails.VideoTokens,
		OutputAudioTokens: u.CompletionDetails.AudioTokens,
		OutputImageTokens: u.CompletionDetails.ImageTokens,
		Cost:              u.Cost,
		UpstreamCost:      u.CostDetails.UpstreamInferenceCost,
	}
	return metadata, nil
}

// ToolDef describes a tool the model may invoke.
type ToolDef struct {
	Name        string
	Description string
	Schema      jsontext.Value
}
