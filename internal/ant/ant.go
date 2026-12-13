// Package ant implements Anthropic Messages completions through a proxy.
package ant

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

// Thinking is the Messages API thinking
// configuration. Set Display to
// "summarized" to request readable
// reasoning; supported options are
// model-owned.
type Thinking struct {
	Type         string        `json:"type"`
	Display      string        `json:"display,omitempty"`
	BlockBinding *BlockBinding `json:"block_binding,omitempty"`
}

// BlockBinding controls replay of
// thinking when the request prefix
// changes.
type BlockBinding struct {
	PrefixMismatchBehavior string `json:"prefix_mismatch_behavior"`
}

const thinkingBindingBeta = "thinking-binding-controls-2026-08-01"

// Config configures a proxy-backed client
// without upstream credentials.
type Config struct {
	Model  string
	Effort llm.Effort
	// BaseURL is the proxy API base; the
	// client appends /v1/messages.
	BaseURL     string
	Session     string
	HTTPClient  *http.Client
	BackoffBase time.Duration
}

// Client implements streaming Messages
// completions, including tools and
// reasoning.
type Client struct {
	model       string
	effort      llm.Effort
	endpoint    string
	session     string
	hc          *http.Client
	backoffBase time.Duration
}

var (
	_ llm.Provider          = (*Client)(nil)
	_ llm.StreamingProvider = (*Client)(nil)
)

// New constructs a client using a
// caller-supplied proxy base URL.
func New(cfg Config) (*Client, error) {
	endpoint, err := url.JoinPath(cfg.BaseURL, "v1/messages")
	if err != nil {
		return nil, fmt.Errorf("ant: base URL: %w", err)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{
		model:       cfg.Model,
		effort:      cfg.Effort,
		endpoint:    endpoint,
		session:     cfg.Session,
		hc:          hc,
		backoffBase: cfg.BackoffBase,
	}, nil
}

func (c *Client) Sampling() llm.Sampling      { return llm.Sampling{} }
func (c *Client) EstimateTokens(s string) int { return cortex.EstimateTokens(s) }

// Complete collects a streaming completion without a callback.
func (c *Client) Complete(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	return c.StreamComplete(ctx, req, nil)
}

// StreamComplete emits text deltas and returns text, reasoning, usage and
// provenance. Incomplete streams are retried without replaying callback output.
func (c *Client) StreamComplete(ctx context.Context, req *llm.Request, cb llm.StreamCallback) (*llm.Response, error) {
	body, err := c.requestBody(req)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		r, err := yetwork.NewRequest(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "text/event-stream")
		r.Header.Set("anthropic-version", "2023-06-01")
		if thinking := c.requestThinking(req); thinking != nil && thinking.BlockBinding != nil {
			r.Header.Set("anthropic-beta", thinkingBindingBeta)
		}
		r.Header.Set(security.HeaderBackend, "ant")
		if c.session != "" {
			r.Header.Set(security.HeaderSession, c.session)
		}
		res, err := c.hc.Do(r)
		delay := llm.BackoffDelay(attempt, c.backoffBase)
		var out *llm.Response
		retry := true
		if err == nil {
			if res.StatusCode == http.StatusOK {
				out, err = parseStream(ctx, res.Body, c.model, cb)
				out.Provenance.YahGenerationID = res.Header.Get(llm.GenerationIDHeader)
				retry = errors.Is(err, llm.ErrIncompleteStream)
				if retry {
					cb = nil
				}
			} else {
				data, readErr := io.ReadAll(io.LimitReader(res.Body, 1<<16))
				if readErr != nil {
					err = readErr
				} else {
					err = responseError(res.StatusCode, data)
				}
				retry = llm.IsRetryable(res.StatusCode)
				delay = llm.RetryDelay(attempt, res, c.backoffBase)
			}
			res.Body.Close()
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if err == nil || !retry || attempt == 2 {
			return out, err
		}
		if !llm.SleepWithContext(ctx, delay) {
			return out, ctx.Err()
		}
	}
}
