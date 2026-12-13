// Package codex implements the Codex Responses API client and manages
// its subscription credentials.
package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

const (
	maxRetries = 3

	// ErrorCodeAuthorizationRejectedAfterRefresh is the proxy wire code for a
	// resource 401 following a successful token refresh.
	ErrorCodeAuthorizationRejectedAfterRefresh = "codex_authorization_rejected_after_refresh"
)

// ErrAuthorizationRejectedAfterRefresh fails this request without requiring
// operator reauthentication.
var ErrAuthorizationRejectedAfterRefresh = errors.New("codex: upstream rejected authorization after token refresh")

// Config parameterizes the [Client].
type Config struct {
	// Model is the Responses API model id, e.g. "gpt-6.1-sol".
	Model string

	// BaseURL is the Codex
	// provider base, e.g.
	// https://chatgpt.com/backend-api/codex.
	// The transport appends /responses.
	BaseURL string

	// Effort is the model's default
	// reasoning directive. A per-turn
	// [llm.Request.ReasoningEffort]
	// overrides it; "" defers to the
	// backend.
	Effort llm.Effort

	// Sampling is reported verbatim through
	// [Client.Sampling]. The Responses API
	// exposes no sampling knobs, so these
	// are display-only.
	Sampling llm.Sampling

	// BackoffBase is the exponential-backoff
	// base for retryable failures. <=0 falls
	// back to one second.
	BackoffBase time.Duration

	// Session is the durable session
	// identity and tags requests with
	// X-Session.
	Session string

	// Dispatch is the durable identity
	// within Session used to isolate prompt
	// caches.
	Dispatch string

	// ConversationID scopes the Responses
	// session-id header independently of
	// body cache keys.
	ConversationID string

	// HTTPClient is used for Codex requests.
	HTTPClient *http.Client
}

// Client is the Codex [llm.Provider] and
// [llm.StreamingProvider]. It prefers
// the Responses WebSocket, reusing one
// idle connection, and falls back to
// HTTP/SSE. [Client.Complete] drives
// [Client.StreamComplete] with a nil
// callback.
type Client struct {
	model                string
	endpoint             string
	effort               llm.Effort
	sampling             llm.Sampling
	backoffBase          time.Duration
	hc                   *http.Client
	logger               *slog.Logger
	session              string // X-Session for proxy usage attribution
	promptCacheKey       string
	conversationID       string
	ultraFastUnsupported atomic.Bool

	wsMu          sync.Mutex
	wsIdle        *wsConn
	wsUnsupported bool
	wsResume      time.Time
}

var (
	_ llm.Provider          = (*Client)(nil)
	_ llm.StreamingProvider = (*Client)(nil)
)

// New builds a [Client] from cfg.
func New(cfg *Config) (*Client, error) {
	if cfg.Model == "" {
		return nil, fmt.Errorf("codex: New requires a model id")
	}
	endpoint, err := url.JoinPath(cfg.BaseURL, "responses")
	if err != nil {
		return nil, fmt.Errorf("codex: invalid base URL: %w", err)
	}
	return &Client{
		model:          cfg.Model,
		endpoint:       endpoint,
		effort:         cfg.Effort,
		sampling:       cfg.Sampling,
		backoffBase:    cfg.BackoffBase,
		hc:             cfg.HTTPClient,
		logger:         slog.Default(),
		session:        cfg.Session,
		conversationID: cfg.ConversationID,
		promptCacheKey: promptCacheKey(cfg.Session, cfg.Dispatch),
	}, nil
}

// ConversationID returns a durable Responses identity
// for a main or child conversation.
func ConversationID(session, dispatch string) string {
	if session == "" {
		return ""
	}
	if dispatch == "" {
		return session
	}
	sum := sha256.Sum256([]byte(session + "\x00" + dispatch))
	return hex.EncodeToString(sum[:])
}

const (
	// SessionIDHeader carries the approved
	// Responses conversation identity.
	SessionIDHeader = "session-id"

	// RoutingHintHeader carries the model and
	// requested service tier.
	RoutingHintHeader = "x-codex-routing-hint"
)

// RoutingHint formats routing metadata from
// the request body.
//
// /fast intentionally sends priority in
// both the body and this header, matching
// codex-rs/core/src/client.rs in canonical
// Codex (https://github.com/openai/codex).
// Consult that source before changing this
// routing path.
func RoutingHint(model, tier string) string {
	hint := "model=" + model
	if tier != "" {
		hint += ";tier=" + tier
	}
	return hint
}

func promptCacheKey(session, dispatch string) string {
	if session == "" || dispatch == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(session + dispatch))
	return hex.EncodeToString(sum[:])
}

// Sampling reports the configured display-only sampling knobs.
func (c *Client) Sampling() llm.Sampling { return c.sampling }

// EstimateTokens delegates to the shared model-aware pre-tokenizer, the same
// path every other backend uses.
func (c *Client) EstimateTokens(s string) int { return cortex.EstimateTokens(s) }

// Complete runs one turn without live deltas.
func (c *Client) Complete(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	return c.StreamComplete(ctx, req, nil)
}

// StreamComplete runs one turn, forwarding visible text deltas to cb.
func (c *Client) StreamComplete(ctx context.Context, req *llm.Request, cb llm.StreamCallback) (*llm.Response, error) {
	started := time.Now()
	out, err := c.stream(ctx, req, cb)
	if err != nil {
		return nil, err
	}
	resp, err := buildResponse(out)
	if err != nil {
		return nil, err
	}
	resp.Message = decodeResponseMessage(out, c.model)
	attrs := []slog.Attr{
		slog.Duration("dur", time.Since(started)),
		slog.String("status", logStreamStatus(out.Status)),
		slog.String("stop_reason", string(resp.StopReason)),
		slog.Group("usage",
			slog.Int("input_tokens", resp.Usage.In),
			slog.Int("output_tokens", resp.Usage.Out),
			slog.Int("reasoning_tokens", resp.Usage.ReasoningTokens),
			slog.Int("cached_tokens", resp.Usage.CacheRead),
			slog.Int("cache_write_tokens", resp.Usage.CacheWrite),
		),
		slog.String("role", string(resp.Message.Role)),
	}
	attrs = append(attrs, streamLogAttrs(out)...)
	level := slog.LevelDebug
	if out.Status == "incomplete" {
		level = slog.LevelWarn
		attrs = append(attrs, slog.Bool("retry", false))
	}
	c.logger.LogAttrs(ctx, level, "codex: response", attrs...)
	return resp, nil
}

// attemptResult is one transport attempt.
// status is zero for a transport error
// in err, 200 for a stream whose parse
// error is in err, and otherwise an
// HTTP-equivalent error status with its
// body.
type attemptResult struct {
	transport   string
	status      int
	header      http.Header
	body        []byte
	out         output
	err         error
	fallback    string
	fallbackErr error
}

func (c *Client) stream(ctx context.Context, req *llm.Request, cb llm.StreamCallback) (output, error) {
	wire, err := buildRequest(c.model, c.withEffort(req), c.conversationID)
	if err != nil {
		return output{}, err
	}
	if wire.ServiceTier == "ultrafast" && c.ultraFastUnsupported.Load() {
		wire.ServiceTier = "priority"
	}
	wire.PromptCacheKey = c.promptCacheKey
	body, err := json.Marshal(wire, jsontext.PreserveRawStrings(true))
	if err != nil {
		return output{}, fmt.Errorf("codex: marshal request: %w", err)
	}
	c.logger.Debug("codex: request", "model", wire.Model, "input_items", len(wire.Input), "body_bytes", len(body), "requested_service_tier", wire.ServiceTier)

	var (
		lastErr  error
		fallback string
		t        = turnFrom(ctx)
	)
	for attempt := range maxRetries {
		attemptStarted := time.Now()
		var res attemptResult
		if c.webSocketEnabled() {
			res, err = c.attemptWebSocket(ctx, wire, t, cb, attemptStarted)
			if err != nil {
				return output{}, err
			}
			if res.fallback != "" {
				fallback = res.fallback
				c.logFallback(ctx, attempt, res, time.Since(attemptStarted))
			}
		}
		if res.transport == "" {
			res, err = c.attemptHTTP(ctx, body, RoutingHint(wire.Model, wire.ServiceTier), t, cb, attemptStarted)
			if err != nil {
				return output{}, err
			}
		}
		// Once deltas reached the TUI, every later attempt
		// runs non-streaming so a replayed stream cannot
		// duplicate them. See #798.
		if res.out.Stream.EventCounts.OutputTextDelta > 0 {
			cb = nil
		}

		if res.status == 0 {
			lastErr = res.err
			if ctx.Err() != nil {
				return output{}, ctx.Err()
			}
			delay := llm.BackoffDelay(attempt, c.backoffBase)
			if attempt < maxRetries-1 {
				c.logRetry(ctx, "transport", res.transport, attempt, 0, delay, time.Since(attemptStarted))
			}
			if attempt == maxRetries-1 || !llm.SleepWithContext(ctx, delay) {
				if ctx.Err() != nil {
					return output{}, ctx.Err()
				}
				return output{}, lastErr
			}
			continue
		}

		if res.status == http.StatusOK {
			out, perr := res.out, res.err
			out.RequestedServiceTier = wire.ServiceTier
			out.Transport.Fallback = fallback
			if perr != nil {
				retry := errors.Is(perr, llm.ErrIncompleteStream) && attempt < maxRetries-1 && ctx.Err() == nil
				attrs := []slog.Attr{
					slog.Int("attempt", attempt+1),
					slog.Int("attempts", maxRetries),
					slog.String("outcome", streamOutcome(perr)),
					slog.Bool("retry", retry),
					slog.String("status", logStreamStatus(out.Status)),
				}
				if retry {
					attrs = append(attrs, slog.Duration("backoff", llm.BackoffDelay(attempt, c.backoffBase)))
				}
				attrs = append(attrs, streamLogAttrs(out)...)
				var se *streamError
				if errors.As(perr, &se) && len(se.Fields) > 0 {
					attrs = append(attrs, slog.Any("error_fields", se.Fields))
				}
				c.logger.LogAttrs(ctx, slog.LevelWarn, "codex: stream parse", attrs...)
			}
			if perr != nil && errors.Is(perr, llm.ErrIncompleteStream) {
				lastErr = perr
				if attempt == maxRetries-1 || !llm.SleepWithContext(ctx, llm.BackoffDelay(attempt, c.backoffBase)) {
					if ctx.Err() != nil {
						return output{}, ctx.Err()
					}
					return output{}, lastErr
				}
				continue
			}
			return out, perr
		}

		if res.status == http.StatusUnauthorized {
			return output{}, unauthorizedError(res.body)
		}

		if res.status == http.StatusBadRequest && wire.ServiceTier == "ultrafast" && unsupportedUltraFast(res.body) {
			c.ultraFastUnsupported.Store(true)
			if attempt == maxRetries-1 {
				_, herr := decodeHTTPError(res.status, res.body)
				return output{}, herr
			}
			wire.ServiceTier = "priority"
			body, err = json.Marshal(wire, jsontext.PreserveRawStrings(true))
			if err != nil {
				return output{}, fmt.Errorf("codex: marshal request: %w", err)
			}
			c.logger.DebugContext(ctx, "codex: unsupported ultrafast tier, retrying with priority")
			continue
		}
		code, herr := decodeHTTPError(res.status, res.body)
		lastErr = herr
		if isTerminalCode(code) || !llm.IsRetryable(res.status) || attempt == maxRetries-1 {
			return output{}, lastErr
		}
		delay := llm.RetryDelay(attempt, &http.Response{StatusCode: res.status, Header: res.header}, c.backoffBase)
		c.logRetry(ctx, "http_status", res.transport, attempt, res.status, delay, time.Since(attemptStarted))
		if !llm.SleepWithContext(ctx, delay) {
			return output{}, ctx.Err()
		}
	}
	return output{}, lastErr
}

func unauthorizedError(body []byte) error {
	switch extractErrorCode(body) {
	case ErrorCodeCredentialsMissing:
		return ErrCredentialsMissing
	case ErrorCodeCredentialsRevoked:
		return ErrCredentialsRevoked
	case ErrorCodeAuthorizationRejectedAfterRefresh:
		return ErrAuthorizationRejectedAfterRefresh
	default:
		return fmt.Errorf("%w: unauthorized response", ErrReauthenticationRequired)
	}
}

func (c *Client) attemptHTTP(ctx context.Context, body []byte, hint string, t *turn, cb llm.StreamCallback, started time.Time) (attemptResult, error) {
	httpReq, err := c.newRequest(ctx, body)
	if err != nil {
		return attemptResult{}, err
	}
	httpReq.Header.Set(RoutingHintHeader, hint)
	if state := t.get(); state != "" {
		httpReq.Header.Set(TurnStateHeader, state)
	}
	res := attemptResult{transport: transportSSE}
	resp, err := c.hc.Do(httpReq)
	if err != nil {
		res.err = err
		return res, nil
	}
	defer resp.Body.Close()
	t.set(resp.Header.Get(TurnStateHeader))
	res.status = resp.StatusCode
	res.header = resp.Header
	if resp.StatusCode == http.StatusOK {
		res.out, res.err = parseStreamSince(ctx, resp.Body, cb, started)
		res.out.YahGenerationID = resp.Header.Get(llm.GenerationIDHeader)
		res.out.Transport = transportMetadata{Name: transportSSE, Mode: "full"}
		return res, nil
	}
	res.body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, err
	}
	return res, nil
}

func unsupportedUltraFast(body []byte) bool {
	var rejection struct {
		Detail string `json:"detail"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	const want = "Unsupported service_tier: ultrafast"
	return json.Unmarshal(body, &rejection) == nil && (rejection.Detail == want || rejection.Error.Message == want)
}

func (c *Client) logFallback(ctx context.Context, attempt int, res attemptResult, elapsed time.Duration) {
	c.logger.LogAttrs(ctx, slog.LevelWarn, "codex: transport fallback",
		slog.String("from", transportWebSocket),
		slog.String("to", transportSSE),
		slog.String("reason", res.fallback),
		slog.Int("attempt", attempt+1),
		slog.Duration("elapsed", elapsed),
		slog.Any("err", res.fallbackErr),
	)
}

func streamLogAttrs(out output) []slog.Attr {
	counts := out.Stream.EventCounts
	tools := 0
	for _, item := range out.Items {
		if item.Type == typeFunctionCall {
			tools++
		}
	}
	return []slog.Attr{
		slog.Group("transport",
			slog.String("name", out.Transport.Name),
			slog.Bool("reused", out.Transport.Reused),
			slog.String("mode", out.Transport.Mode),
			slog.Duration("dial", out.Transport.Dial),
			slog.String("fallback", out.Transport.Fallback),
		),
		slog.String("requested_service_tier", out.RequestedServiceTier),
		// This is the backend's response field, not
		// proof of the execution tier: /fast works
		// as intended even when it says default.
		// Canonical Codex does not deserialize
		// this field in ResponseCompleted; consult
		// https://github.com/openai/codex/blob/main/codex-rs/codex-api/src/sse/responses.rs
		// before changing tier interpretation or routing
		// based on this log value.
		slog.String("served_service_tier", out.ServiceTier),
		slog.String("response_id", out.GenerationID),
		slog.Int64("bytes", out.Stream.Bytes),
		slog.Int("event_count", out.Stream.EventCount),
		slog.Duration("elapsed", out.Stream.Elapsed),
		slog.Duration("first_event_elapsed", out.Stream.FirstEventElapsed),
		slog.Duration("first_output_elapsed", out.Stream.FirstOutputElapsed),
		slog.String("terminal_event", out.Stream.TerminalEvent),
		slog.Any("other_events", out.Stream.OtherEvents),
		slog.Int("items", len(out.Items)),
		slog.Int("tools", tools),
		slog.Group("event_counts",
			slog.Int("created", counts.Created),
			slog.Int("in_progress", counts.InProgress),
			slog.Int("completed", counts.Completed),
			slog.Int("incomplete", counts.Incomplete),
			slog.Int("failed", counts.Failed),
			slog.Int("output_item_added", counts.OutputItemAdded),
			slog.Int("output_item_done", counts.OutputItemDone),
			slog.Int("output_text_delta", counts.OutputTextDelta),
			slog.Int("function_call_arguments_delta", counts.FunctionCallArgumentsDelta),
			slog.Int("reasoning_summary_part_added", counts.ReasoningSummaryPartAdded),
			slog.Int("reasoning_summary_text_delta", counts.ReasoningSummaryTextDelta),
			slog.Int("reasoning_text_delta", counts.ReasoningTextDelta),
			slog.Int("other", counts.Other),
		),
	}
}

func (c *Client) logRetry(ctx context.Context, kind, transport string, attempt, status int, delay, elapsed time.Duration) {
	attrs := []slog.Attr{
		slog.String("kind", kind),
		slog.String("transport", transport),
		slog.Int("attempt", attempt+1),
		slog.Int("attempts", maxRetries),
		slog.Duration("backoff", delay),
		slog.Duration("elapsed", elapsed),
	}
	if status != 0 {
		attrs = append(attrs, slog.Int("status", status))
	}
	c.logger.LogAttrs(ctx, slog.LevelWarn, "codex: retry", attrs...)
}

func logStreamStatus(status string) string {
	switch status {
	case "", "completed", "incomplete", "failed":
		return status
	default:
		return "other"
	}
}

func streamOutcome(err error) string {
	switch {
	case errors.Is(err, errDegenerateStream):
		return "degenerate_stream"
	case errors.Is(err, llm.ErrIncompleteStream):
		return "incomplete_stream"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "failed"
	}
}

func (c *Client) withEffort(req *llm.Request) *llm.Request {
	if req.ReasoningEffort != "" {
		return req
	}
	r := *req
	r.ReasoningEffort = c.effort
	return &r
}

func (c *Client) newRequest(ctx context.Context, body []byte) (*http.Request, error) {
	req, err := yetwork.NewRequest(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("codex: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.session != "" {
		req.Header.Set(security.HeaderSession, c.session)
	}
	if c.conversationID != "" {
		req.Header.Set(SessionIDHeader, c.conversationID)
	}
	req.Header.Set(security.HeaderBackend, string(llm.Codex))
	return req, nil
}

// terminalCodes never recover on
// retry: usage-limit and prompt-level
// rejections, not backpressure.
var terminalCodes = map[string]bool{
	"insufficient_quota":      true,
	"usage_not_included":      true,
	"context_length_exceeded": true,
	"invalid_prompt":          true,
	"cyber_policy":            true,
}

func isTerminalCode(code string) bool { return terminalCodes[code] }

func decodeHTTPError(status int, body []byte) (code string, err error) {
	var env struct {
		Error    *errPayload `json:"error"`
		Response struct {
			Error *errPayload `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(body, &env) == nil {
		ep := env.Error
		if ep == nil {
			ep = env.Response.Error
		}
		if ep != nil {
			return ep.Code, &streamError{
				Code:     ep.Code,
				Message:  ep.Message,
				PlanType: ep.PlanType,
				ResetsAt: ep.ResetsAt,
			}
		}
	}
	return "", fmt.Errorf("codex: HTTP %d", status)
}
