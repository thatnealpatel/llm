package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/yetwork"
)

const maxRetries = 3

type responseHeaderTransport struct {
	base   http.RoundTripper
	header http.Header
}

func (t *responseHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	t.header = nil
	if resp != nil {
		t.header = resp.Header.Clone()
	}
	return resp, err
}

func captureResponseHeaders(client *http.Client) (*http.Client, *responseHeaderTransport) {
	cloned := *client
	base := cloned.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	capture := &responseHeaderTransport{base: base}
	cloned.Transport = capture
	return &cloned, capture
}

func logResponse(logger *slog.Logger, start time.Time, resp *http.Response, err error) {
	latency := time.Since(start)
	if err != nil {
		logger.Info("llm: response", "err", err, "latency", latency)
		return
	}
	if resp.StatusCode/100 == 2 {
		logger.Debug("llm: response", "status", resp.StatusCode, "latency", latency)
		return
	}
	logger.Info("llm: response", "status", resp.StatusCode, "latency", latency)
}

func doHTTP(ctx context.Context, logger *slog.Logger, client *http.Client, url string, body any, headers map[string]string, backoffBase time.Duration) ([]byte, error) {
	jsonBody, err := json.Marshal(body, jsontext.PreserveRawStrings(true))
	if err != nil {
		return nil, err
	}
	logger.Debug("llm: request", "url", url, "request_bytes", len(jsonBody))

	var lastErr error
	for attempt := range maxRetries {
		req, err := yetwork.NewRequest(ctx, "POST", url, bytes.NewReader(jsonBody))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		start := time.Now()
		resp, err := client.Do(req)
		logResponse(logger, start, resp, err)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt < maxRetries-1 {
				logger.Info("llm: retrying request", "attempt", attempt+1, "of", maxRetries-1, "err", err)
				if !SleepWithContext(ctx, BackoffDelay(attempt, backoffBase)) {
					return nil, ctx.Err()
				}
			}
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}

		if resp.StatusCode == http.StatusOK {
			logger.Debug("llm: response body", "response_bytes", len(respBody))
			return respBody, nil
		}

		lastErr = newHTTPError(resp.StatusCode, respBody)
		if !IsRetryable(resp.StatusCode) || attempt == maxRetries-1 {
			return nil, lastErr
		}

		delay := RetryDelay(attempt, resp, backoffBase)
		logger.Info("llm: retrying request", "attempt", attempt+1, "of", maxRetries-1, "status", resp.StatusCode)
		if !SleepWithContext(ctx, delay) {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

type httpError struct {
	StatusCode int
	Message    string
	cause      error
}

func (e *httpError) Unwrap() error { return e.cause }

func (e *httpError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
}

func newHTTPError(statusCode int, body []byte) error {
	ae := apiError(body)
	var cause error
	if ae != nil {
		cause = ae
	}
	he := &httpError{StatusCode: statusCode, cause: cause}
	if ae != nil {
		he.Message = ae.Message
		return he
	}
	he.Message = string(body)
	return he
}

var errNoChoices = errors.New("no choices in response")

type apiBodyError struct {
	Message string
}

func (e *apiBodyError) Error() string { return e.Message }

func (e *apiBodyError) Unwrap() error {
	if e.Message == "context length exceeded" {
		return ErrContextCapacity
	}
	return nil
}

func apiError(body []byte) *apiBodyError {
	var env struct {
		Error jsontext.Value `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil || len(env.Error) == 0 {
		return nil
	}
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(env.Error, &obj); err == nil && obj.Message != "" {
		return &apiBodyError{Message: obj.Message}
	}
	var s string
	if err := json.Unmarshal(env.Error, &s); err == nil && s != "" {
		return &apiBodyError{Message: s}
	}
	return nil
}

// IsRetryable reports whether an HTTP
// status code warrants a retry.
func IsRetryable(code int) bool {
	return code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}

// BackoffDelay returns the exponential backoff for the given
// attempt.
func BackoffDelay(attempt int, base time.Duration) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	return time.Duration(1<<attempt) * base
}

// RetryDelay returns the delay before retrying, honoring Retry-After on 429.
func RetryDelay(attempt int, resp *http.Response, backoffBase time.Duration) time.Duration {
	delay := BackoffDelay(attempt, backoffBase)
	if resp.StatusCode != http.StatusTooManyRequests {
		return delay
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 && secs <= 60 {
			return time.Duration(secs) * time.Second
		}
	}
	return delay
}

// SleepWithContext blocks for d or until ctx is cancelled,
// returning true if the full duration elapsed.
func SleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func doSSE(ctx context.Context, logger *slog.Logger, client *http.Client, url string, body any, headers map[string]string, backoffBase time.Duration, onData func([]byte) error) error {
	jsonBody, err := json.Marshal(body, jsontext.PreserveRawStrings(true))
	if err != nil {
		return err
	}
	logger.Debug("llm: stream request", "url", url, "request_bytes", len(jsonBody))

	var lastErr error
	for attempt := range maxRetries {
		req, err := yetwork.NewRequest(ctx, "POST", url, bytes.NewReader(jsonBody))
		if err != nil {
			return err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Accept", "text/event-stream")

		start := time.Now()
		resp, err := client.Do(req)
		logResponse(logger, start, resp, err)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt < maxRetries-1 {
				logger.Info("llm: retrying stream", "attempt", attempt+1, "of", maxRetries-1, "err", err)
				if !SleepWithContext(ctx, BackoffDelay(attempt, backoffBase)) {
					return ctx.Err()
				}
			}
			continue
		}

		if resp.StatusCode == http.StatusOK {
			_, err := ReadSSE(ctx, resp.Body, 0, func(_ string, data []byte) (bool, error) {
				return false, onData(data)
			})
			resp.Body.Close()
			return err
		}

		respBody, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("HTTP %d: read body: %w", resp.StatusCode, readErr)
		} else {
			lastErr = newHTTPError(resp.StatusCode, respBody)
		}

		if !IsRetryable(resp.StatusCode) || attempt == maxRetries-1 {
			return lastErr
		}

		delay := RetryDelay(attempt, resp, backoffBase)
		logger.Info("llm: retrying stream", "attempt", attempt+1, "of", maxRetries-1, "status", resp.StatusCode)
		if !SleepWithContext(ctx, delay) {
			return ctx.Err()
		}
	}
	return lastErr
}

const maxSSELine = 16 * 1024 * 1024

// ReadSSE frames an event stream and calls onEvent with each event name
// and non-empty joined data payload. Empty payloads are discarded, as are
// oversized payloads when maxDataBytes is positive. It returns true when
// onEvent stops the stream.
func ReadSSE(ctx context.Context, r io.Reader, maxDataBytes int, onEvent func(event string, data []byte) (bool, error)) (bool, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELine)
	var (
		eventType string
		data      strings.Builder
	)
	dataSeen := false
	overflow := false
	flush := func() (bool, error) {
		event := eventType
		payload := strings.TrimSpace(data.String())
		discard := overflow
		eventType = ""
		data.Reset()
		dataSeen = false
		overflow = false
		if discard || payload == "" || event == "" && payload == "[DONE]" {
			return false, nil
		}
		return onEvent(event, []byte(payload))
	}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.TrimSpace(line) == "":
			done, err := flush()
			if done || err != nil {
				return done, err
			}
		case strings.HasPrefix(line, ":"):
			continue
		case strings.HasPrefix(line, "event:"):
			eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			n := data.Len() + len(value)
			if dataSeen {
				n++
			}
			if maxDataBytes > 0 && n > maxDataBytes {
				data.Reset()
				overflow = true
			}
			if !overflow {
				if dataSeen {
					data.WriteByte('\n')
				}
				data.WriteString(value)
			}
			dataSeen = true
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, err
	}
	return flush()
}
