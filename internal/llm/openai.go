package llm

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/tokenizer"
)

const openRouterGenerationIDHeader = "X-Generation-Id"

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// OpenAI is a client for any
// OpenAI-compatible chat-completions
// endpoint. It sends only Content-Type
// and X-Backend; the proxy injects
// credentials.
type OpenAI struct {
	http        *http.Client
	logger      *slog.Logger
	baseURL     string
	model       string
	variant     string
	backend     Backend
	backoffBase time.Duration
	router      router // backend-specific request-side translation
	sampling    Sampling

	session string // X-Session header for proxy-side usage accounting
}

var (
	_ Provider          = (*OpenAI)(nil)
	_ StreamingProvider = (*OpenAI)(nil)
)

// OpenAIParams configures an [OpenAI] client.
type OpenAIParams struct {
	HTTPClient       *http.Client
	Model            *Model
	Sampling         Sampling
	Session          string
	IgnoredProviders []string
}

// NewOpenAI builds a client from a resolved
// [Model], constructing the backend router
// internally. Sampling is fixed for the lifetime
// of the client. Session tags every outbound
// request with X-Session for proxy-side usage
// accounting; an empty value disables accounting.
// IgnoredProviders applies only to OpenRouter
// routing. It returns an error when the model's
// backend is outside the routed set.
func NewOpenAI(p *OpenAIParams) (*OpenAI, error) {
	return newOpenAI(p, slog.Default())
}

func newOpenAI(p *OpenAIParams, logger *slog.Logger) (*OpenAI, error) {
	m := p.Model
	r, err := newRouter(m.Backend, m.ModelID, m.Effort, p.IgnoredProviders)
	if err != nil {
		return nil, err
	}
	baseURL := m.BaseURL()
	client := p.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	variant := ""
	if m.Backend == OpenRouter {
		variant = m.OpenRouterVariant
	}
	return &OpenAI{
		http:        client,
		logger:      logger,
		baseURL:     baseURL,
		model:       m.ModelID,
		variant:     variant,
		backend:     m.Backend,
		backoffBase: m.RetryBackoffDuration(),
		router:      r,
		sampling:    p.Sampling,
		session:     p.Session,
	}, nil
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  jsontext.Value `json:"parameters"`
}

type openAIRequest struct {
	Model string `json:"model"`
	// MaxTokens is the portable output cap. Ollama's `/v1` ignores
	// max_completion_tokens, so the same value is sent under both
	// names except on Paper Instruments, which accepts only one.
	MaxTokens           int            `json:"max_tokens,omitzero"`
	MaxCompletionTokens int            `json:"max_completion_tokens"`
	Messages            []chatMessage  `json:"messages"`
	Tools               []openAITool   `json:"tools,omitempty"`
	Stream              bool           `json:"stream,omitzero"`
	StreamOptions       *streamOptions `json:"stream_options,omitempty"`
	Temperature         *float64       `json:"temperature,omitzero"`
	TopP                *float64       `json:"top_p,omitzero"`
	// TopK and MinP are honored on
	// OpenRouter and Paper Instruments.
	TopK *int     `json:"top_k,omitzero"`
	MinP *float64 `json:"min_p,omitzero"`
	// ReasoningEffort is the OpenCode/Paper Instruments
	// per-turn reasoning level. OpenRouter ignores it and
	// uses Reasoning instead.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// Reasoning is OpenRouter's reasoning directive.
	Reasoning *reasoningConfig `json:"reasoning,omitzero"`
	// Provider is OpenRouter's routing/privacy object.
	Provider *providerConfig `json:"provider,omitzero"`
}

// reasoningConfig uses a pointer for
// Enabled so an unset directive stays off
// the wire: a bare bool's false would
// wrongly disable a thinking-by-default
// model. It exists to carry the active
// enabled:false, which a present effort
// cannot express.
type reasoningConfig struct {
	Effort string `json:"effort,omitempty"`
	// MaxTokens is OpenRouter's reasoning-token
	// cap (1024–128000), coexisting with
	// Effort. Prose-documented, not in the
	// OpenAPI schema, and per-model gated by
	// supports_max_tokens.
	MaxTokens int   `json:"max_tokens,omitzero"`
	Enabled   *bool `json:"enabled,omitzero"`
}

// providerConfig sets data_collection
// "deny" on every request so prompts
// are not retained for training;
// require_parameters keeps providers
// that would silently drop parameters
// out of the route. Ignore excludes
// named providers.
type providerConfig struct {
	DataCollection    string   `json:"data_collection,omitempty"`
	RequireParameters bool     `json:"require_parameters,omitzero"`
	Ignore            []string `json:"ignore,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// headers sends X-Backend so the proxy can
// route; the proxy hard-rejects a missing
// or unknown value and injects backend
// credentials.
func (o *OpenAI) headers() map[string]string {
	h := map[string]string{
		"Content-Type":         "application/json",
		security.HeaderBackend: string(o.backend),
	}
	if o.session != "" {
		h[security.HeaderSession] = o.session
	}
	return h
}

// EstimateTokens approximates the token count of s for the served model.
func (o *OpenAI) EstimateTokens(s string) int { return tokenizer.Count(s) }

// Sampling holds provider sampling knobs.
// Pointer fields preserve the "unset"
// distinction. JSON tags match the wire
// format used by [store.Sampling].
type Sampling struct {
	Temperature *float64 `json:"temperature,omitzero"`
	TopP        *float64 `json:"top_p,omitzero"`
	TopK        *int     `json:"top_k,omitzero"`
	MinP        *float64 `json:"min_p,omitzero"`
}

// Sampling returns the provider's configured sampling
// knobs.
func (o *OpenAI) Sampling() Sampling { return o.sampling }

func (o *OpenAI) buildRequest(req *Request, stream bool) openAIRequest {
	model := o.model
	if o.variant != "" {
		model += ":" + o.variant
	}
	body := openAIRequest{
		Model:               model,
		MaxTokens:           req.MaxTokens,
		MaxCompletionTokens: req.MaxTokens,
		Messages:            o.router.Build(req),
		Temperature:         o.sampling.Temperature,
		TopP:                o.sampling.TopP,
		TopK:                o.sampling.TopK,
		MinP:                o.sampling.MinP,
	}
	if stream {
		body.Stream = true
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	o.router.Apply(&body, req)
	body.Tools = formatTools(req.callableTools())
	return body
}

// Complete issues one completion, retrying once non-streaming when the provider
// failed in-band before emitting anything.
func (o *OpenAI) Complete(ctx context.Context, req *Request) (*Response, error) {
	resp, err := o.completeOnce(ctx, req)
	if !retryableProviderResponse(resp, err) {
		return resp, err
	}
	o.logger.Warn("llm: provider error, retrying non-streaming", "err", err)
	if !SleepWithContext(ctx, BackoffDelay(0, o.backoffBase)) {
		return resp, ctx.Err()
	}
	return o.completeOnce(ctx, req)
}

// retryableProviderResponse reports whether a provider-issued
// in-band error warrants one non-streaming re-issue. It refuses
// when the attempt produced output a re-issue would discard.
// Streamed text is stripped for the response, so a caller that
// streams to a callback must also refuse when the callback
// already saw a delta. See #798.
func retryableProviderResponse(resp *Response, err error) bool {
	if resp == nil || strings.TrimSpace(resp.Text) != "" || len(resp.ToolCalls) > 0 {
		return false
	}
	pe, ok := errors.AsType[*ProviderResponseError](err)
	if !ok {
		return false
	}
	return IsRetryable(pe.Detail.Code)
}

func (o *OpenAI) completeOnce(ctx context.Context, req *Request) (*Response, error) {
	logger := o.logger.With("model", o.model, "backend", string(o.backend))
	body := o.buildRequest(req, false)

	httpClient, responseHeaders := captureResponseHeaders(o.http)
	data, err := doHTTP(ctx, logger, httpClient, o.baseURL+path.Join("/", "v1", "chat", "completions"), body, o.headers(), o.backoffBase)
	if err != nil {
		return completionFailure(logger, responseHeaders.header, nil, err, "transport", 0)
	}

	var raw struct {
		ID       string `json:"id"`
		Provider string `json:"provider"`
		Choices  []struct {
			Message struct {
				Role    string  `json:"role"`
				Content *string `json:"content"`
				// ReasoningContent is GLM 5.2's thinking
				// channel (vLLM --reasoning-parser glm45 routes
				// <think>...</think> here on the happy path).
				// Reasoning is Ollama's name for the same channel.
				// They are mutually exclusive: Ollama sends
				// `reasoning`, vLLM sends `reasoning_content`.
				// We parse both so thinking is captured into
				// resp.Reasoning rather than implicitly ignored,
				// and never reaches resp.Text nor the persisted
				// assistant message.
				ReasoningContent *string `json:"reasoning_content"`
				Reasoning        *string `json:"reasoning"`
				// ReasoningDetails are OpenRouter's typed reasoning blocks,
				// kept raw for byte-preserved replay. See #794.
				ReasoningDetails []jsontext.Value `json:"reasoning_details"`
				Refusal          string           `json:"refusal"`
				ToolCalls        []openAIToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason       string     `json:"finish_reason"`
			NativeFinishReason string     `json:"native_finish_reason"`
			Error              *wireError `json:"error"`
		} `json:"choices"`
		Error *wireError `json:"error"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return completionFailure(logger, responseHeaders.header, nil, fmt.Errorf("parse response: %w", err), "decode", len(data))
	}

	if len(raw.Choices) == 0 {
		resp := &Response{
			Usage:      responseUsage(nil),
			Provenance: provenance(raw.Provider, raw.ID, "", "", raw.Error),
		}
		setYahGenerationID(resp, responseHeaders.header.Get(GenerationIDHeader))
		if id := responseHeaders.header.Get(openRouterGenerationIDHeader); id != "" {
			if resp.Provenance == nil {
				resp.Provenance = new(Provenance)
			}
			if resp.Provenance.GenerationID == "" {
				resp.Provenance.GenerationID = id
			}
		}
		if ae := apiError(data); ae != nil {
			var detail *ProviderError
			if resp.Provenance != nil {
				detail = resp.Provenance.Error
			}
			logProviderError(logger, "complete_finalize", raw.Provider, detail, "bytes", len(data))
			return resp, ae
		}
		if resp.Provenance != nil && resp.Provenance.Error != nil {
			logProviderError(logger, "complete_finalize", raw.Provider, resp.Provenance.Error, "bytes", len(data))
		} else {
			logger.Error("llm: response finalization failed",
				"phase", "complete_finalize",
				"bytes", len(data),
				"err", errNoChoices)
		}
		return resp, errNoChoices
	}
	choice := raw.Choices[0]
	provErr := raw.Error
	if provErr == nil {
		provErr = choice.Error
	}
	provErr = normalizeProviderError(provErr, choice.FinishReason)
	o.logger.Debug("llm: complete finish_reason", "reason", choice.FinishReason)
	resp := &Response{
		Usage:      responseUsage(nil),
		StopReason: openAIStopReason(choice.FinishReason),
		Provenance: provenance(raw.Provider, raw.ID, choice.NativeFinishReason, choice.Message.Refusal, provErr),
	}
	setYahGenerationID(resp, responseHeaders.header.Get(GenerationIDHeader))

	// reasoning_content (vLLM) and reasoning
	// (Ollama) are mutually exclusive names
	// for the same thinking channel; prefer
	// whichever is non-nil.
	if choice.Message.ReasoningContent != nil {
		resp.Reasoning = *choice.Message.ReasoningContent
	} else if choice.Message.Reasoning != nil {
		resp.Reasoning = *choice.Message.Reasoning
	}
	content := choice.Message.Content
	if content != nil {
		think, rest := stripLeadingThink(*content)
		resp.Text = o.stripModelCJK(rest)
		if think != "" && resp.Reasoning == "" {
			resp.Reasoning = think
		}
	}

	for i := range choice.Message.ToolCalls {
		choice.Message.ToolCalls[i].Function.Name = cleanToolName(choice.Message.ToolCalls[i].Function.Name)
	}

	resp.Message = Message{
		Role: RoleAssistant,
		Text: resp.Text,
	}
	resp.Message.Reasoning = reasoningBlocks(o.model, choice.Message.ReasoningDetails, resp.Reasoning)
	for _, tc := range choice.Message.ToolCalls {
		call := ToolCall{
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: ToolCallInput(tc.Function.Arguments),
		}
		resp.ToolCalls = append(resp.ToolCalls, call)
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, call)
	}

	metadata, err := DecodeOpenAIUsage(data)
	if err != nil {
		return completionFailure(logger, responseHeaders.header, resp, fmt.Errorf("parse response usage: %w", err), "decode", len(data))
	}
	resp.Usage = responseUsage(metadata.Usage)
	if err := responseError(resp); err != nil {
		logProviderError(logger, "complete_finalize", raw.Provider, resp.Provenance.Error)
		return resp, err
	}
	return resp, nil
}

func responseUsage(raw *GenerationUsage) Usage {
	var u Usage
	if raw == nil {
		return u
	}
	u.In = intValue(raw.InputTokens)
	u.Out = intValue(raw.OutputTokens)
	u.CacheRead = intValue(raw.CacheReadTokens)
	u.CacheWrite = intValue(raw.CacheWriteTokens)
	u.ReasoningTokens = intValue(raw.ReasoningTokens)
	u.Cost = raw.Cost
	u.CostDetails.UpstreamInferenceCost = raw.UpstreamCost
	return u
}

func intValue(v *int64) int {
	if v == nil {
		return 0
	}
	return int(*v)
}

func nonzero(v *int64) bool {
	return v != nil && *v != 0
}

// reasoningBlocks mints continuity blocks for the assistant message: one raw
// block per reasoning_details entry, else a single plaintext block. Details
// win because OpenRouter replays them exclusively and the plaintext channel
// duplicates their text. See #794.
func reasoningBlocks(model string, details []jsontext.Value, text string) []ReasoningBlock {
	if len(details) > 0 {
		blocks := make([]ReasoningBlock, len(details))
		for i, d := range details {
			blocks[i] = ReasoningBlock{Model: model, Detail: d}
		}
		return blocks
	}
	if text != "" {
		return []ReasoningBlock{{Model: model, Text: text}}
	}
	return nil
}

// wireError is OpenRouter's in-band
// error shape, surfaced at the choice
// level or as a mid-stream event on an
// otherwise-200 reply. ProviderCode
// is raw because upstreams emit both
// strings and numbers, which need not
// fit in a float64.
type wireError struct {
	Code     int    `json:"code"`
	Message  string `json:"message"`
	Metadata struct {
		ErrorType    string         `json:"error_type"`
		ProviderCode jsontext.Value `json:"provider_code"`
	} `json:"metadata"`
}

// normalizeProviderError returns the in-band error that arrived, or a
// synthesized one for an "error" finish reason that carried none. The
// synthesized detail is only a Message, because [provenance] drops a
// zero-valued wire field and because upstream issued no code or type.
func normalizeProviderError(we *wireError, finishReason string) *wireError {
	if we != nil || finishReason != "error" {
		return we
	}
	return &wireError{Message: "finish_reason=error"}
}

// provenance folds completion identity fields into a [Provenance], or nil when
// the backend reported none (vLLM, Ollama).
func provenance(provider, id, nativeFinish, refusal string, we *wireError) *Provenance {
	p := Provenance{
		Provider:           provider,
		GenerationID:       id,
		NativeFinishReason: nativeFinish,
		Refusal:            refusal,
	}
	if we != nil && (we.Code != 0 || we.Message != "" || we.Metadata.ErrorType != "" ||
		len(we.Metadata.ProviderCode) > 0 && we.Metadata.ProviderCode.Kind() != 'n') {
		p.Error = &ProviderError{
			Code:    we.Code,
			Message: we.Message,
			Type:    we.Metadata.ErrorType,
		}
		switch raw := we.Metadata.ProviderCode; raw.Kind() {
		case '"':
			json.Unmarshal(raw, &p.Error.Upstream)
		case '0':
			p.Error.Upstream = string(raw)
		}
	}
	if p == (Provenance{}) {
		return nil
	}
	return &p
}

func completionFailure(logger *slog.Logger, header http.Header, resp *Response, err error, failure string, bytes int) (*Response, error) {
	if errors.Is(err, context.DeadlineExceeded) {
		failure = "timeout"
	} else if errors.Is(err, context.Canceled) {
		failure = "parent_cancellation"
	}
	generationID := header.Get(openRouterGenerationIDHeader)
	yahID := header.Get(GenerationIDHeader)
	if resp == nil && (generationID != "" || yahID != "") {
		resp = &Response{}
	}
	if resp != nil {
		if resp.Provenance == nil && (generationID != "" || yahID != "") {
			resp.Provenance = new(Provenance)
		}
		if resp.Provenance != nil {
			if resp.Provenance.GenerationID == "" {
				resp.Provenance.GenerationID = generationID
			}
			setYahGenerationID(resp, yahID)
		}
	}
	logger.Info("llm: completion failed", "phase", "complete_"+failure, "failure", failure,
		"generation_id", generationID, "yah_generation_id", yahID,
		"upstream_request_id", header.Get("X-Request-ID"), "bytes", bytes, "err", err)
	return resp, err
}

func setYahGenerationID(resp *Response, id string) {
	if id == "" {
		return
	}
	if resp.Provenance == nil {
		resp.Provenance = new(Provenance)
	}
	resp.Provenance.YahGenerationID = id
}

func logProviderError(logger *slog.Logger, phase, provider string, providerErr *ProviderError, attrs ...any) {
	args := []any{"phase", phase}
	if provider != "" {
		args = append(args, "provider", provider)
	}
	if providerErr != nil {
		args = append(args,
			"code", providerErr.Code,
			"type", providerErr.Type)
	}
	args = append(args, attrs...)
	logger.Warn("llm: provider reported completion error", args...)
}

// stripModelCJK strips only model output, never tool I/O.
func (o *OpenAI) stripModelCJK(s string) string {
	stripped := StripCJK(s)
	if stripped != s {
		o.logger.Warn("llm: stripped CJK from model output", "before", len(s), "after", len(stripped))
	}
	return stripped
}

// ToolCallInput returns args as [jsontext.Value],
// defaulting to "{}".
func ToolCallInput(args string) jsontext.Value {
	if strings.TrimSpace(args) == "" {
		return jsontext.Value("{}")
	}
	return jsontext.Value(args)
}

// cleanToolName truncates at the first
// non-identifier byte because backends
// sometimes leak control sequences into
// the name (yah#102).
func cleanToolName(name string) string {
	for i := range len(name) {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '_' {
			continue
		}
		if i == 0 {
			return name
		}
		return name[:i]
	}
	return name
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

func stripLeadingThink(s string) (reasoning, rest string) {
	if !strings.HasPrefix(s, thinkOpen) {
		return "", s
	}
	end := strings.Index(s, thinkClose)
	if end < 0 {
		return "", s
	}
	reasoning = strings.TrimSpace(s[len(thinkOpen):end])
	rest = strings.TrimLeft(s[end+len(thinkClose):], " \t\r\n")
	return reasoning, rest
}

func (o *OpenAI) StreamComplete(ctx context.Context, req *Request, cb StreamCallback) (*Response, error) {
	emitted := false
	streamed := cb
	if cb != nil {
		streamed = func(delta string) {
			if delta != "" {
				emitted = true
			}
			cb(delta)
		}
	}
	resp, err := o.streamOnce(ctx, req, streamed)
	if err != nil && (errors.Is(err, ErrIncompleteStream) || (!emitted && retryableProviderResponse(resp, err))) {
		o.logger.Warn("llm: stream aborted, retrying non-streaming", "err", err)
		if !SleepWithContext(ctx, BackoffDelay(0, o.backoffBase)) {
			return resp, ctx.Err()
		}
		// Retry non-streaming: the TUI must not
		// see duplicated deltas from a replayed
		// stream. See #798.
		return o.completeOnce(ctx, req)
	}
	return resp, err
}

func (o *OpenAI) streamOnce(ctx context.Context, req *Request, cb StreamCallback) (*Response, error) {
	logger := o.logger.With("model", o.model, "backend", string(o.backend))
	body := o.buildRequest(req, true)

	resp := &Response{}
	var (
		text                          strings.Builder
		reasoning                     strings.Builder
		refusal                       strings.Builder
		finish                        string
		provider, genID, nativeFinish string
		provErr                       *wireError
	)
	// toolParts accumulates streamed tool calls in
	// ARRIVAL order. We deliberately do NOT key on
	// delta.tool_calls[].index: Ollama's OpenAI-compat
	// /v1 endpoint omits index (decodes to 0) or reports
	// index:0 for EVERY chunk of multiple parallel tool
	// calls (Ollama #7881, #15457), which collides
	// parallel calls into one corrupt concatenation. acc
	// tracks the index->slot mapping so a well-behaved
	// backend (vLLM) that DOES populate distinct
	// indices still routes fragments correctly. See
	// toolCallAccumulator.feed for the open/append rule.
	acc := &toolCallAccumulator{byIndex: map[int]int{}}
	details := &reasoningDetailAccumulator{merged: map[int]map[string]jsontext.Value{}}
	stripper := &thinkStripper{}
	contentGuard := &loopGuard{channel: "content"}
	reasoningGuard := &loopGuard{channel: "reasoning"}
	var ceilingBytes int
	ceilingLimit := 8 * req.MaxTokens
	var (
		chunkCount, detailCount int
		diagnostic              struct {
			phase string
			bytes int
			count int
			err   error
		}
	)
	httpClient, responseHeaders := captureResponseHeaders(o.http)
	sseErr := doSSE(ctx, logger, httpClient, o.baseURL+path.Join("/", "v1", "chat", "completions"), body, o.headers(), o.backoffBase, func(data []byte) error {
		chunkCount++
		var chunk struct {
			ID       string     `json:"id"`
			Provider string     `json:"provider"`
			Error    *wireError `json:"error"`
			Choices  []struct {
				Delta struct {
					Role string `json:"role"`
					// ReasoningContent is GLM 5.2's streamed
					// thinking channel (delta.reasoning_content);
					// Reasoning is Ollama's name for the same channel
					// (delta.reasoning). Both are accumulated into
					// resp.Reasoning but never appended to text,
					// pushed to cb, or persisted.
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					// ReasoningDetails fragments are merged per block index; a
					// delta is not a complete block. See #794.
					ReasoningDetails []jsontext.Value `json:"reasoning_details"`
					Content          string           `json:"content"`
					Refusal          string           `json:"refusal"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason       string     `json:"finish_reason"`
				NativeFinishReason string     `json:"native_finish_reason"`
				Error              *wireError `json:"error"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(data, &chunk); err != nil {
			diagnostic.phase = "stream_decode"
			diagnostic.bytes = len(data)
			diagnostic.count = chunkCount
			diagnostic.err = err
			return fmt.Errorf("parse stream chunk: %w", err)
		}
		if chunk.ID != "" {
			genID = chunk.ID
		}
		if chunk.Provider != "" {
			provider = chunk.Provider
		}
		if provErr == nil {
			provErr = chunk.Error
		}
		metadata, err := DecodeOpenAIUsage(data)
		if err != nil {
			return fmt.Errorf("parse stream usage: %w", err)
		}
		// OpenRouter always sends tokens alongside cost, so the token guard also
		// admits the cost fields. We intentionally do NOT widen it to fire on a
		// cost-only chunk: a stray cost-only frame would overwrite the real usage
		// with a zero-token record and risk double-counting.
		if metadata.Usage != nil && (nonzero(metadata.Usage.InputTokens) || nonzero(metadata.Usage.OutputTokens)) {
			resp.Usage = responseUsage(metadata.Usage)
		}
		for _, ch := range chunk.Choices {
			// reasoning_content
			// (ch.Delta.ReasoningContent, vLLM)
			// and reasoning (ch.Delta.Reasoning,
			// Ollama) are kept out of the
			// visible reply, the persisted
			// message, and cb — but accumulated
			// into resp.Reasoning for the main
			// journal.
			if ch.Delta.ReasoningContent != "" {
				reasoning.WriteString(ch.Delta.ReasoningContent)
				ceilingBytes += len(ch.Delta.ReasoningContent)
				if loopErr := reasoningGuard.push(ch.Delta.ReasoningContent); loopErr != nil {
					return loopErr
				}
			}
			if ch.Delta.Reasoning != "" {
				reasoning.WriteString(ch.Delta.Reasoning)
				ceilingBytes += len(ch.Delta.Reasoning)
				if loopErr := reasoningGuard.push(ch.Delta.Reasoning); loopErr != nil {
					return loopErr
				}
			}
			for _, d := range ch.Delta.ReasoningDetails {
				detailCount++
				if err := details.feed(d); err != nil {
					diagnostic.phase = "stream_reasoning_decode"
					diagnostic.bytes = len(d)
					diagnostic.count = detailCount
					diagnostic.err = err
					return fmt.Errorf("parse reasoning_details delta: %w", err)
				}
			}
			if ch.Delta.Content != "" {
				o.logger.Debug("llm: stream content delta", "len", len(ch.Delta.Content))
				ceilingBytes += len(ch.Delta.Content)
				if visible := stripper.push(ch.Delta.Content); visible != "" {
					text.WriteString(visible)
					if cb != nil {
						cb(visible)
					}
					if loopErr := contentGuard.push(visible); loopErr != nil {
						return loopErr
					}
				}
			}
			if len(ch.Delta.ToolCalls) > 0 {
				o.logger.Debug("llm: stream tool_calls delta", "n", len(ch.Delta.ToolCalls))
			}
			for _, tc := range ch.Delta.ToolCalls {
				part := acc.feed(tc.Index, tc.ID)
				// Capture id/type/name only from
				// non-empty deltas. vLLM sends
				// these on the first delta of a
				// call and a known finish-chunk
				// bug (#31437) drops them later;
				// never let an empty field clobber
				// a previously captured value.
				// Names and arguments concatenate
				// to support both fragmented and
				// single-delta payloads.
				if tc.ID != "" {
					part.ID = tc.ID
				}
				if tc.Type != "" {
					part.Type = tc.Type
				}
				if tc.Function.Name != "" {
					part.Function.Name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					part.Function.Arguments += tc.Function.Arguments
					ceilingBytes += len(tc.Function.Arguments)
				}
			}
			if ch.Delta.Refusal != "" {
				refusal.WriteString(ch.Delta.Refusal)
			}
			if ch.NativeFinishReason != "" {
				nativeFinish = ch.NativeFinishReason
			}
			if provErr == nil {
				provErr = ch.Error
			}
			if ch.FinishReason != "" {
				finish = ch.FinishReason
				o.logger.Debug("llm: stream finish_reason", "reason", finish, "text_len", text.Len())
			}
		}
		if ceilingLimit > 0 && ceilingBytes > ceilingLimit {
			return &GeneratedLoopError{
				Channel: "stream",
				Ceiling: true,
				Span:    ceilingBytes,
			}
		}
		return nil
	})
	if diagnostic.err != nil {
		logger.Error("llm: response decode failed",
			"phase", diagnostic.phase,
			"bytes", diagnostic.bytes,
			"count", diagnostic.count,
			"err", diagnostic.err)
	}
	if loopErr, ok := errors.AsType[*GeneratedLoopError](sseErr); ok {
		logger.Warn("llm: generated output aborted",
			"channel", loopErr.Channel,
			"period", loopErr.Period,
			"span", loopErr.Span,
			"bytes", ceilingBytes,
			"limit", ceilingLimit)
	}
	if visible := stripper.flush(); visible != "" {
		text.WriteString(visible)
		if cb != nil {
			cb(visible)
		}
	}
	resp.Text = o.stripModelCJK(text.String())
	if think := stripper.reasoning.String(); think != "" && reasoning.Len() == 0 {
		reasoning.WriteString(think)
	}
	resp.Reasoning = reasoning.String()
	provErr = normalizeProviderError(provErr, finish)
	resp.StopReason = openAIStopReason(finish)
	resp.Provenance = provenance(provider, genID, nativeFinish, refusal.String(), provErr)
	setYahGenerationID(resp, responseHeaders.header.Get(GenerationIDHeader))

	resp.Message = Message{Role: RoleAssistant, Text: resp.Text}
	frozen, err := details.freeze()
	if err != nil {
		logger.Error("llm: reasoning details merge failed",
			"phase", "stream_reasoning_merge",
			"count", len(details.merged),
			"err", err)
		return resp, fmt.Errorf("merge reasoning_details: %w", err)
	}
	resp.Message.Reasoning = reasoningBlocks(o.model, frozen, resp.Reasoning)
	for _, tc := range acc.parts {
		tc.Function.Name = cleanToolName(tc.Function.Name)
		call := ToolCall{
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: ToolCallInput(tc.Function.Arguments),
		}
		resp.ToolCalls = append(resp.ToolCalls, call)
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, call)
	}

	providerErr := responseError(resp)
	if providerErr != nil {
		logProviderError(logger, "stream_finalize", provider, resp.Provenance.Error)
	}
	if sseErr != nil || providerErr != nil {
		return resp, errors.Join(sseErr, providerErr)
	}
	if finish == "" && (text.Len() > 0 || len(acc.parts) > 0) {
		return resp, ErrIncompleteStream
	}
	return resp, nil
}

// reasoningDetailAccumulator merges
// streamed reasoning_details fragments
// into whole blocks, keyed by the wire
// `index`. Observed traffic fragments one
// block across hundreds of token-sized
// deltas (#794); the frozen output
// must match the block a non-streaming
// response would carry.
type reasoningDetailAccumulator struct {
	merged map[int]map[string]jsontext.Value
}

func (a *reasoningDetailAccumulator) feed(raw jsontext.Value) error {
	var fragment map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fragment); err != nil {
		return err
	}
	index := 0
	if v := fragment["index"]; v.Kind() == '0' {
		if err := json.Unmarshal(v, &index); err != nil {
			return err
		}
	}
	dst, ok := a.merged[index]
	if !ok {
		dst = map[string]jsontext.Value{}
		a.merged[index] = dst
	}
	for k, v := range fragment {
		switch k {
		case "text", "data", "summary":
			if prev := dst[k]; prev.Kind() == '"' && v.Kind() == '"' {
				var prefix, suffix string
				json.Unmarshal(prev, &prefix)
				json.Unmarshal(v, &suffix)
				joined, err := json.Marshal(prefix + suffix)
				if err != nil {
					return err
				}
				dst[k] = joined
				continue
			}
		}
		if v.Kind() != 'n' || dst[k] == nil {
			dst[k] = v
		}
	}
	return nil
}

// freeze marshals one merged block per index in ascending order.
func (a *reasoningDetailAccumulator) freeze() ([]jsontext.Value, error) {
	if len(a.merged) == 0 {
		return nil, nil
	}
	indexes := slices.Sorted(maps.Keys(a.merged))
	out := make([]jsontext.Value, 0, len(indexes))
	for _, i := range indexes {
		b, err := json.Marshal(a.merged[i], jsontext.PreserveRawStrings(true))
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

type toolCallAccumulator struct {
	parts   []*openAIToolCall // arrival order
	byIndex map[int]int       // wire index -> slot in parts
	curID   string            // most recently opened call's id
}

func (a *toolCallAccumulator) feed(index int, id string) *openAIToolCall {
	if id != "" && id != a.curID {
		return a.open(index, id)
	}
	if pos, ok := a.byIndex[index]; ok {
		return a.parts[pos]
	}
	if len(a.parts) == 0 {
		return a.open(index, id)
	}
	return a.parts[len(a.parts)-1]
}

func (a *toolCallAccumulator) open(index int, id string) *openAIToolCall {
	part := &openAIToolCall{}
	a.parts = append(a.parts, part)
	a.byIndex[index] = len(a.parts) - 1
	a.curID = id
	return part
}

type thinkStripper struct {
	state     stripState
	buf       strings.Builder // bytes withheld pending a tag decision
	reasoning strings.Builder
}

type stripState int

const (
	stripScanning    stripState = iota // deciding whether content opens with <think>
	stripInThink                       // inside the span, hunting for </think>
	stripPassthrough                   // span resolved; forward everything
)

func (s *thinkStripper) push(chunk string) string {
	switch s.state {
	case stripScanning:
		s.buf.WriteString(chunk)
		b := s.buf.String()
		if strings.HasPrefix(b, thinkOpen) {
			s.state = stripInThink
			s.buf.Reset()
			return s.push(b[len(thinkOpen):])
		}
		if strings.HasPrefix(thinkOpen, b) {
			return ""
		}
		s.state = stripPassthrough
		s.buf.Reset()
		return b
	case stripInThink:
		s.buf.WriteString(chunk)
		b := s.buf.String()
		if before, after, ok := strings.Cut(b, thinkClose); ok {
			s.reasoning.WriteString(before)
			s.state = stripPassthrough
			s.buf.Reset()
			return strings.TrimLeft(after, " \t\r\n")
		}
		// Drain all but a trailing window that could
		// still open a </think>.
		if keep := len(thinkClose) - 1; len(b) > keep {
			s.reasoning.WriteString(b[:len(b)-keep])
			tail := b[len(b)-keep:]
			s.buf.Reset()
			s.buf.WriteString(tail)
		}
		return ""
	default:
		return chunk
	}
}

func (s *thinkStripper) flush() string {
	switch s.state {
	case stripScanning:
		b := s.buf.String()
		s.buf.Reset()
		s.state = stripPassthrough
		return b
	case stripInThink:
		s.reasoning.WriteString(s.buf.String())
		s.buf.Reset()
		s.state = stripPassthrough
		return ""
	default:
		return ""
	}
}

func openAIStopReason(s string) StopReason {
	switch s {
	case "tool_calls", "function_call":
		return StopToolUse
	case "length":
		return StopMaxTokens
	case "stop":
		return StopEndTurn
	default:
		return StopOther
	}
}

func formatTools(defs []ToolDef) []openAITool {
	tools := make([]openAITool, len(defs))
	for i, d := range defs {
		tools[i] = openAITool{
			Type: "function",
			Function: openAIFunction{
				Name:        d.Name,
				Description: d.Description,
				Parameters:  d.Schema,
			},
		}
	}
	return tools
}
