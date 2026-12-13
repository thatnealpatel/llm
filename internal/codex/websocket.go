package codex

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

const (
	// TurnStateHeader carries the Responses
	// sticky-routing token for one turn.
	TurnStateHeader = "x-codex-turn-state"

	// GenerationEvent is the proxy's
	// WebSocket message carrying the
	// X-Yah-Generation-ID of the response
	// that follows it.
	GenerationEvent = "yah.generation"

	// MaxWebSocketMessage bounds one
	// Responses WebSocket message in either
	// direction.
	MaxWebSocketMessage = 64 << 20

	transportWebSocket = "websocket"
	transportSSE       = "sse"

	eventResponseCreate = "response.create"
	eventMetadata       = "response.metadata"
	eventError          = "error"

	codeConnectionLimit      = "websocket_connection_limit_reached"
	codePreviousNotFound     = "previous_response_not_found"
	codeServerOverloaded     = "server_is_overloaded"
	wsDialTimeout            = 30 * time.Second
	wsIdleTimeout            = 5 * time.Minute
	wsEstablishmentSuspended = time.Minute
)

var errWebSocketClosed = fmt.Errorf("codex: websocket closed before a terminal event: %w", llm.ErrIncompleteStream)

type transportMetadata struct {
	Name     string
	Reused   bool
	Mode     string
	Dial     time.Duration
	Fallback string
}

type wsConn struct {
	conn *websocket.Conn
	hint string
	last *wsBaseline
	idle *time.Timer
}

type turnKey struct{}

type turn struct {
	mu    sync.Mutex
	state string
}

// WithTurn returns a context whose requests share one
// sticky-routing turn. The first x-codex-turn-state
// the server returns is replayed on every later
// request in the turn and never into another turn.
func WithTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, turnKey{}, &turn{})
}

func turnFrom(ctx context.Context) *turn {
	if t, ok := ctx.Value(turnKey{}).(*turn); ok {
		return t
	}
	return &turn{}
}

func (t *turn) get() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

func (t *turn) set(state string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == "" {
		t.state = state
	}
}

type wsBaseline struct {
	props      []byte
	items      []jsontext.Value
	responseID string
}

type wsStatusError struct {
	status int
	header http.Header
	body   []byte
}

func (e *wsStatusError) Error() string {
	return fmt.Sprintf("codex: websocket error status %d", e.status)
}

func (c *Client) webSocketEnabled() bool {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()
	return !c.wsUnsupported && !time.Now().Before(c.wsResume)
}

func (c *Client) disableWebSocket() {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()
	c.wsUnsupported = true
}

func (c *Client) suspendWebSocket() {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()
	c.wsResume = time.Now().Add(wsEstablishmentSuspended)
}

func (c *Client) takeConn(hint string) *wsConn {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()
	w := c.wsIdle
	c.wsIdle = nil
	if w == nil {
		return nil
	}
	w.idle.Stop()
	if w.hint != hint {
		w.conn.CloseNow()
		return nil
	}
	return w
}

func (c *Client) putConn(w *wsConn) {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()
	if old := c.wsIdle; old != nil {
		old.idle.Stop()
		old.conn.CloseNow()
	}
	c.wsIdle = w
	w.idle = time.AfterFunc(wsIdleTimeout, func() {
		c.wsMu.Lock()
		idle := c.wsIdle == w
		if idle {
			c.wsIdle = nil
		}
		c.wsMu.Unlock()
		if idle {
			w.conn.Close(websocket.StatusNormalClosure, "idle")
		}
	})
}

func (c *Client) dialWebSocket(ctx context.Context, hint string) (*wsConn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, wsDialTimeout)
	defer cancel()
	header := http.Header{}
	header.Set("User-Agent", yetwork.UserAgent)
	if c.session != "" {
		header.Set(security.HeaderSession, c.session)
	}
	if c.conversationID != "" {
		header.Set(SessionIDHeader, c.conversationID)
	}
	header.Set(security.HeaderBackend, string(llm.Codex))
	header.Set(RoutingHintHeader, hint)
	conn, resp, err := websocket.Dial(ctx, c.endpoint, &websocket.DialOptions{
		HTTPClient: c.hc,
		HTTPHeader: header,
	})
	if err != nil {
		return nil, resp, err
	}
	conn.SetReadLimit(MaxWebSocketMessage)
	return &wsConn{conn: conn, hint: hint}, resp, nil
}

// attemptWebSocket runs one attempt over the Responses WebSocket. A result with
// a fallback reason delivered nothing and must be rerun over HTTP/SSE.
func (c *Client) attemptWebSocket(ctx context.Context, wire wireRequest, t *turn, cb llm.StreamCallback, started time.Time) (attemptResult, error) {
	hint := RoutingHint(wire.Model, wire.ServiceTier)
	w := c.takeConn(hint)
	reused := w != nil
	reconnected := false
	for {
		var dial time.Duration
		if w == nil {
			dialStarted := time.Now()
			conn, resp, err := c.dialWebSocket(ctx, hint)
			dial = time.Since(dialStarted)
			if err != nil {
				if ctx.Err() != nil {
					return attemptResult{}, ctx.Err()
				}
				if resp == nil {
					c.suspendWebSocket()
					return attemptResult{fallback: "dial", fallbackErr: err}, nil
				}
				body, _ := io.ReadAll(resp.Body)
				switch status := resp.StatusCode; {
				case status == http.StatusUnauthorized,
					status == http.StatusBadRequest && wire.ServiceTier == "ultrafast" && unsupportedUltraFast(body):
					return attemptResult{
						transport: transportWebSocket,
						status:    status,
						header:    resp.Header,
						body:      body,
					}, nil
				case status == http.StatusNotFound, status == http.StatusMethodNotAllowed, status == http.StatusUpgradeRequired:
					c.disableWebSocket()
					return attemptResult{fallback: fmt.Sprintf("upgrade_status_%d", status), fallbackErr: err}, nil
				default:
					c.suspendWebSocket()
					return attemptResult{fallback: fmt.Sprintf("upgrade_status_%d", status), fallbackErr: err}, nil
				}
			}
			t.set(resp.Header.Get(TurnStateHeader))
			w = conn
		}

		msg, props, mode, err := w.request(wire, t.get())
		if err != nil {
			w.conn.CloseNow()
			return attemptResult{}, err
		}
		out, err := w.roundTrip(ctx, msg, t, cb, started)
		out.Transport = transportMetadata{
			Name:   transportWebSocket,
			Reused: reused,
			Mode:   mode,
			Dial:   dial,
		}
		if err == nil {
			w.remember(props, wire.Input, out)
			c.putConn(w)
			return attemptResult{
				transport: transportWebSocket,
				status:    http.StatusOK,
				out:       out,
			}, nil
		}
		w.conn.CloseNow()
		if ctx.Err() != nil {
			return attemptResult{}, ctx.Err()
		}
		undelivered := out.Stream.EventCounts.OutputTextDelta == 0
		code := errorCode(err)
		stale := errors.Is(err, errWebSocketClosed) && out.Stream.EventCount == 0 && reused
		if !reconnected && undelivered && (stale || code == codeConnectionLimit || code == codePreviousNotFound) {
			c.logger.DebugContext(ctx, "codex: websocket reconnect",
				"reason", cmp.Or(code, "closed_before_event"), "reused", reused, "err", err)
			reconnected, reused, w = true, false, nil
			continue
		}
		if errors.Is(err, errWebSocketClosed) && out.Stream.EventCount == out.Stream.EventCounts.Other {
			c.suspendWebSocket()
			return attemptResult{fallback: "closed_before_response", fallbackErr: err}, nil
		}
		if undelivered && code == codeServerOverloaded {
			return attemptResult{fallback: codeServerOverloaded, fallbackErr: err}, nil
		}
		var se *wsStatusError
		if errors.As(err, &se) {
			return attemptResult{
				transport: transportWebSocket,
				status:    se.status,
				header:    se.header,
				body:      se.body,
				out:       out,
			}, nil
		}
		return attemptResult{
			transport: transportWebSocket,
			status:    http.StatusOK,
			out:       out,
			err:       err,
		}, nil
	}
}

// request encodes wire as a response.create message, trimming input to the
// delta after the connection's completed baseline when every other field is
// unchanged. The baseline is consumed either way.
func (w *wsConn) request(wire wireRequest, turnState string) (msg, props []byte, mode string, err error) {
	input := wire.Input
	wire.Input = nil
	props, err = json.Marshal(wire, json.Deterministic(true), jsontext.PreserveRawStrings(true))
	if err != nil {
		return nil, nil, "", fmt.Errorf("codex: marshal request: %w", err)
	}
	last := w.last
	w.last = nil
	wire.Type = eventResponseCreate
	wire.Input = input
	mode = "full"
	switch {
	case last == nil:
	case string(last.props) != string(props):
		mode = "full_request_changed"
	case !hasPrefix(input, last.items):
		mode = "full_input_diverged"
	default:
		mode = "incremental"
		wire.PreviousResponseID = last.responseID
		wire.Input = input[len(last.items):]
	}
	if turnState != "" {
		wire.ClientMetadata = map[string]string{TurnStateHeader: turnState}
	}
	msg, err = json.Marshal(wire, jsontext.PreserveRawStrings(true))
	if err != nil {
		return nil, nil, "", fmt.Errorf("codex: marshal request: %w", err)
	}
	return msg, props, mode, nil
}

func hasPrefix(input, prefix []jsontext.Value) bool {
	return len(input) >= len(prefix) && slices.EqualFunc(input[:len(prefix)], prefix, func(a, b jsontext.Value) bool {
		return string(a) == string(b)
	})
}

func (w *wsConn) remember(props []byte, input []jsontext.Value, out output) {
	if out.Stream.TerminalEvent != eventCompleted || out.GenerationID == "" {
		return
	}
	items := slices.Clone(input)
	for _, it := range out.Items {
		items = append(items, it.Raw)
	}
	w.last = &wsBaseline{
		props:      props,
		items:      items,
		responseID: out.GenerationID,
	}
}

func (w *wsConn) roundTrip(ctx context.Context, msg []byte, t *turn, cb llm.StreamCallback, started time.Time) (output, error) {
	acc := &streamAccumulator{}
	var bytes int64
	if err := w.conn.Write(ctx, websocket.MessageText, msg); err != nil {
		if ctx.Err() != nil {
			return acc.finish(bytes, started), ctx.Err()
		}
		return acc.finish(bytes, started), fmt.Errorf("%w: write: %v", errWebSocketClosed, err)
	}
	for {
		typ, payload, err := w.conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return acc.finish(bytes, started), ctx.Err()
			}
			return acc.finish(bytes, started), fmt.Errorf("%w: %v", errWebSocketClosed, err)
		}
		bytes += int64(len(payload))
		if typ != websocket.MessageText {
			continue
		}
		event, err := payloadType(payload)
		if err != nil {
			return acc.finish(bytes, started), fmt.Errorf("codex: decode websocket event: %w", err)
		}
		switch event {
		case GenerationEvent:
			var gen struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(payload, &gen) == nil {
				acc.out.YahGenerationID = gen.ID
			}
			continue
		case eventMetadata:
			t.set(metadataTurnState(payload))
		case eventError:
			if se := decodeStatusError(payload); se != nil {
				return acc.finish(bytes, started), se
			}
		}
		acc.observe(event, time.Since(started))
		done, err := acc.handle(event, payload, cb)
		if err != nil || done {
			return acc.finish(bytes, started), err
		}
	}
}

func metadataTurnState(payload []byte) string {
	var env struct {
		Headers map[string]jsontext.Value `json:"headers"`
	}
	if json.Unmarshal(payload, &env) != nil {
		return ""
	}
	for name, raw := range env.Headers {
		var value string
		if strings.EqualFold(name, TurnStateHeader) && json.Unmarshal(raw, &value) == nil {
			return value
		}
	}
	return ""
}

func decodeStatusError(payload []byte) *wsStatusError {
	var env struct {
		Status     int                       `json:"status"`
		StatusCode int                       `json:"status_code"`
		Headers    map[string]jsontext.Value `json:"headers"`
		Error      struct {
			Headers map[string]jsontext.Value `json:"headers"`
		} `json:"error"`
	}
	if json.Unmarshal(payload, &env) != nil {
		return nil
	}
	status := env.Status
	if status == 0 {
		status = env.StatusCode
	}
	if status == 0 {
		return nil
	}
	header := http.Header{}
	for _, headers := range []map[string]jsontext.Value{env.Error.Headers, env.Headers} {
		for name, raw := range headers {
			var value string
			if json.Unmarshal(raw, &value) == nil {
				header.Set(name, value)
			}
		}
	}
	return &wsStatusError{
		status: status,
		header: header,
		body:   payload,
	}
}

func errorCode(err error) string {
	var se *wsStatusError
	if errors.As(err, &se) {
		code, _ := decodeHTTPError(se.status, se.body)
		return code
	}
	var stream *streamError
	if errors.As(err, &stream) {
		return stream.Code
	}
	return ""
}
