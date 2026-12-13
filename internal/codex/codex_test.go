package codex

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
)

func writeSSE(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, f := range frames {
		io.WriteString(w, f)
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func newClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	p, err := New(&Config{
		Model:      "gpt-5.5",
		BaseURL:    srv.URL,
		Effort:     llm.EffortXHigh,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.disableWebSocket()
	return p
}

func TestStreamCompleteHappyPath(t *testing.T) {
	var gotAuth, gotAccount, gotAccept, gotModel string
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccount = r.Header.Get("ChatGPT-Account-ID")
		gotAccept = r.Header.Get("Accept")
		var body wireRequest
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotModel = body.Model
		writeSSE(w,
			frame(eventCreated, `{"response":{"id":"r1"}}`),
			frame(eventOutputTextDelta, `{"delta":"Hel"}`),
			frame(eventOutputTextDelta, `{"delta":"lo"}`),
			frame(eventOutputItemDone, `{"item":{"type":"message","content":[{"type":"output_text","text":"Hello"}]}}`),
			frame(eventCompleted, `{"response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":4}}}`),
		)
	}))

	c := newClient(t, srv)
	var streamed strings.Builder
	resp, err := c.StreamComplete(t.Context(), &llm.Request{}, func(d string) { streamed.WriteString(d) })
	if err != nil {
		t.Fatalf("StreamComplete: got %v, want nil", err)
	}
	if got, want := gotAuth, ""; got != want {
		t.Errorf("authorization header: got %q, want %q", got, want)
	}
	if got, want := gotAccount, ""; got != want {
		t.Errorf("account header: got %q, want %q", got, want)
	}
	if got, want := gotAccept, "text/event-stream"; got != want {
		t.Errorf("accept header: got %q, want %q", got, want)
	}
	if got, want := gotModel, "gpt-5.5"; got != want {
		t.Errorf("wire model: got %q, want %q", got, want)
	}
	if got, want := streamed.String(), "Hello"; got != want {
		t.Errorf("streamed deltas: got %q, want %q", got, want)
	}
	if got, want := resp.Text, "Hello"; got != want {
		t.Errorf("resp text: got %q, want %q", got, want)
	}
	if gotIn, gotOut := resp.Usage.In, resp.Usage.Out; gotIn != 12 || gotOut != 4 {
		t.Errorf("usage tokens: got in=%d out=%d, want in=12 out=4", gotIn, gotOut)
	}
	if got := resp.Usage.Cost; got != 0 {
		t.Errorf("usage cost: got %v, want 0 (subscription turns never bill dollars)", got)
	}
}

func TestCompleteRejectsInvalidUTF8Input(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeSSE(w, frame(eventCompleted, `{"response":{"status":"completed"}}`))
	}))
	client := newClient(t, srv)
	for _, test := range []struct {
		name string
		msg  llm.Message
	}{
		{
			name: "ToolOutput",
			msg:  llm.ToolMessage("call_1", "text\xff"),
		},
		{
			name: "GeneratedFunctionCallID",
			msg: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{
					ID:    "call_1",
					Name:  "read",
					Input: jsontext.Value("{\"path\":\"\xff\"}"),
				}},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := client.Complete(t.Context(), &llm.Request{Messages: []llm.Message{test.msg}})
			if _, ok := errors.AsType[*jsontext.SyntacticError](err); !ok {
				t.Errorf("Complete error = %v, want JSON syntax error", err)
			}
		})
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("HTTP requests = %d, want 0", got)
	}
}

func TestPromptCacheKey(t *testing.T) {
	bodies := make(chan []byte, 4)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		bodies <- body
		writeSSE(w, frame(eventCompleted, `{"response":{"status":"completed"}}`))
	}))
	request := func(session, dispatch string) string {
		client, err := New(&Config{
			Model:      "gpt-5.5",
			BaseURL:    srv.URL,
			Session:    session,
			Dispatch:   dispatch,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		client.disableWebSocket()
		if _, err := client.Complete(t.Context(), &llm.Request{}); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		body := <-bodies
		var wire wireRequest
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if strings.Contains(string(body), session) || strings.Contains(string(body), dispatch) {
			t.Errorf("wire body contains raw identity = %q, want hashed identity only", body)
		}
		return wire.PromptCacheKey
	}

	first := request("session-a", "agent:dispatch-a")
	restarted := request("session-a", "agent:dispatch-a")
	otherDispatch := request("session-a", "agent:dispatch-b")
	otherSession := request("session-b", "agent:dispatch-a")
	if got, want := first != "", true; got != want {
		t.Errorf("prompt cache key nonempty = %t, want %t", got, want)
	}
	if got, want := restarted, first; got != want {
		t.Errorf("restart prompt cache key = %q, want %q", got, want)
	}
	if got, want := otherDispatch != first, true; got != want {
		t.Errorf("different dispatch key differs = %t, want %t", got, want)
	}
	if got, want := otherSession != first, true; got != want {
		t.Errorf("different session key differs = %t, want %t", got, want)
	}
}

func TestPromptCacheKeyOmittedWithoutCompleteIdentity(t *testing.T) {
	present := make(chan bool, 2)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, ok := body["prompt_cache_key"]
		present <- ok
		writeSSE(w, frame(eventCompleted, `{"response":{"status":"completed"}}`))
	}))
	for _, identity := range []Config{
		{Session: "session"},
		{Dispatch: "dispatch"},
	} {
		client, err := New(&Config{
			Model:      "gpt-5.5",
			BaseURL:    srv.URL,
			Session:    identity.Session,
			Dispatch:   identity.Dispatch,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("New(%q, %q): %v", identity.Session, identity.Dispatch, err)
		}
		client.disableWebSocket()
		if _, err := client.Complete(t.Context(), &llm.Request{}); err != nil {
			t.Fatalf("Complete(%q, %q): %v", identity.Session, identity.Dispatch, err)
		}
		if got, want := <-present, false; got != want {
			t.Errorf("prompt cache key present for (%q, %q) = %t, want %t", identity.Session, identity.Dispatch, got, want)
		}
	}
}

type fastRequestRecorder struct {
	mu          sync.Mutex
	tiers       []string
	bodies      []string
	decodeErr   error
	retryStatus int
	retryBody   string
	onRetry     func()
}

func (r *fastRequestRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, "read request", http.StatusBadRequest)
		return
	}
	var body wireRequest
	if err := json.Unmarshal(raw, &body); err != nil {
		r.mu.Lock()
		if r.decodeErr == nil {
			r.decodeErr = err
		}
		r.mu.Unlock()
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.tiers = append(r.tiers, body.ServiceTier)
	r.bodies = append(r.bodies, string(raw))
	if got, want := req.Header.Get(RoutingHintHeader), RoutingHint(body.Model, body.ServiceTier); got != want {
		r.decodeErr = fmt.Errorf("routing hint got %q, want %q", got, want)
	}
	retryStatus := r.retryStatus
	onRetry := r.onRetry
	r.retryStatus = 0
	r.mu.Unlock()
	if retryStatus != 0 {
		if onRetry != nil {
			onRetry()
		}
		w.WriteHeader(retryStatus)
		io.WriteString(w, r.retryBody)
		return
	}
	writeSSE(w, frame(eventCompleted, `{"response":{"status":"completed"}}`))
}

func (r *fastRequestRecorder) snapshot() ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.tiers), r.decodeErr
}

func TestFastRequestIsolation(t *testing.T) {
	recorder := &fastRequestRecorder{}
	srv := httptest.NewTestServer(t, recorder)
	c := newClient(t, srv)
	for _, fast := range []llm.SpeedMode{llm.Fast, llm.Standard, llm.UltraFast, llm.Standard} {
		if _, err := c.Complete(t.Context(), &llm.Request{SpeedMode: fast}); err != nil {
			t.Fatalf("Complete(SpeedMode=%v): %v", fast, err)
		}
	}
	got, err := recorder.snapshot()
	if err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if want := []string{"priority", "", "ultrafast", ""}; !slices.Equal(got, want) {
		t.Errorf("service tiers = %v, want %v", got, want)
	}
}

func TestFastRequestRetryUsesMarshaledTier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		request := llm.Request{SpeedMode: llm.Fast}
		recorder := &fastRequestRecorder{
			retryStatus: http.StatusInternalServerError,
			onRetry:     func() { request.SpeedMode = llm.UltraFast; request.SystemPrompt = "changed" },
		}
		srv := httptest.NewTestServer(t, recorder)
		c := newClient(t, srv)
		if _, err := c.Complete(t.Context(), &request); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		got, err := recorder.snapshot()
		if err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if want := []string{"priority", "priority"}; !slices.Equal(got, want) {
			t.Errorf("retry service tiers = %v, want %v", got, want)
		}
		recorder.mu.Lock()
		bodies := slices.Clone(recorder.bodies)
		recorder.mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("body count got %d, want 2", len(bodies))
		}
		if got, want := bodies[1], bodies[0]; got != want {
			t.Errorf("retry body got %q, want %q", got, want)
		}
	})
}

func TestUltraFastUnsupportedTierFallback(t *testing.T) {
	for _, tt := range []struct {
		name   string
		detail string
		tiers  []string
	}{
		{"UnsupportedTier", "Unsupported service_tier: ultrafast", []string{"ultrafast", "priority"}},
		{"UnrelatedBadRequest", "Invalid input", []string{"ultrafast"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := &fastRequestRecorder{
				retryStatus: http.StatusBadRequest,
				retryBody:   fmt.Sprintf(`{"detail":%q}`, tt.detail),
			}
			srv := httptest.NewTestServer(t, recorder)
			c := newClient(t, srv)
			request := llm.Request{SpeedMode: llm.UltraFast, SystemPrompt: "Keep this prompt"}
			original := request
			_, err := c.Complete(t.Context(), &request)
			if got, want := err != nil, len(tt.tiers) == 1; got != want {
				t.Errorf("Complete failed = %t, want %t (error: %v)", got, want, err)
			}
			got, err := recorder.snapshot()
			if err != nil {
				t.Fatalf("decode request: %v", err)
			}
			if !slices.Equal(got, tt.tiers) {
				t.Errorf("service tiers = %v, want %v", got, tt.tiers)
			}
			recorder.mu.Lock()
			bodies := slices.Clone(recorder.bodies)
			recorder.mu.Unlock()
			if len(bodies) == 2 {
				var first, second wireRequest
				if err := json.Unmarshal([]byte(bodies[0]), &first); err != nil {
					t.Fatalf("decode first request: %v", err)
				}
				if err := json.Unmarshal([]byte(bodies[1]), &second); err != nil {
					t.Fatalf("decode second request: %v", err)
				}
				first.ServiceTier = "priority"
				if !reflect.DeepEqual(second, first) {
					t.Errorf("fallback request = %+v, want %+v", second, first)
				}
			}
			secondTier := "ultrafast"
			if len(tt.tiers) == 2 {
				secondTier = "priority"
			}
			if _, err := c.Complete(t.Context(), &request); err != nil {
				t.Fatalf("second Complete: %v", err)
			}
			fresh := newClient(t, srv)
			if _, err := fresh.Complete(t.Context(), &request); err != nil {
				t.Fatalf("fresh client Complete: %v", err)
			}
			got, err = recorder.snapshot()
			if err != nil {
				t.Fatalf("decode subsequent requests: %v", err)
			}
			if want := append(slices.Clone(tt.tiers), secondTier, "ultrafast"); !slices.Equal(got, want) {
				t.Errorf("subsequent service tiers = %v, want %v", got, want)
			}
			if !reflect.DeepEqual(request, original) {
				t.Errorf("request = %+v, want %+v", request, original)
			}
		})
	}
}

func TestStreamProxyUnauthorizedErrorIsTerminal(t *testing.T) {
	tests := []struct {
		name string
		code string
		want error
	}{
		{"Missing", ErrorCodeCredentialsMissing, ErrCredentialsMissing},
		{"Revoked", ErrorCodeCredentialsRevoked, ErrCredentialsRevoked},
		{"RejectedAfterRefresh", ErrorCodeAuthorizationRejectedAfterRefresh, ErrAuthorizationRejectedAfterRefresh},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				json.MarshalWrite(w, map[string]any{"error": map[string]string{"code": tt.code}})
			}))
			c := newClient(t, srv)

			_, err := c.StreamComplete(t.Context(), &llm.Request{}, nil)
			if !errors.Is(err, tt.want) {
				t.Errorf("StreamComplete error = %v, want %v", err, tt.want)
			}
			if got, want := errors.Is(err, ErrReauthenticationRequired), tt.code != ErrorCodeAuthorizationRejectedAfterRefresh; got != want {
				t.Errorf("operator reauthentication = %t, want %t", got, want)
			}
			if got, want := calls.Load(), int32(1); got != want {
				t.Errorf("request attempts = %d, want %d", got, want)
			}
		})
	}
}

func TestTerminalUsageLimitStopsRetrying(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		json.MarshalWrite(w, map[string]any{
			"error": map[string]any{"code": "insufficient_quota", "message": "no credits", "plan_type": "plus", "resets_at": 1712345678},
		})
	}))

	c := newClient(t, srv)
	_, err := c.StreamComplete(t.Context(), &llm.Request{}, nil)
	if err == nil {
		t.Fatalf("StreamComplete: got nil error, want terminal failure")
	}
	if got, want := calls.Load(), int32(1); got != want {
		t.Errorf("request attempts: got %d, want %d (terminal code must not retry)", got, want)
	}
	var se *streamError
	if !errors.As(err, &se) {
		t.Fatalf("error type = %T, want *streamError", err)
	}
	if got, want := se.Code, "insufficient_quota"; got != want {
		t.Errorf("error code = %q, want %q", got, want)
	}
	if got, want := se.ResetsAt, int64(1712345678); got != want {
		t.Errorf("reset timestamp = %d, want %d", got, want)
	}
}

func Test401NeverRefreshes(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))

	c := newClient(t, srv)
	_, err := c.StreamComplete(t.Context(), &llm.Request{}, nil)
	if !errors.Is(err, ErrReauthenticationRequired) {
		t.Errorf("StreamComplete error = %v, want %v", err, ErrReauthenticationRequired)
	}
	if got, want := calls.Load(), int32(1); got != want {
		t.Errorf("request attempts = %d, want %d", got, want)
	}
}

func TestStreamContextCancelMidStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w, frame(eventOutputTextDelta, `{"delta":"partial"}`))
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))

		defer close(release)

		c := newClient(t, srv)
		ctx, cancel := context.WithCancel(t.Context())
		gotDelta := make(chan struct{}, 1)
		errc := make(chan error, 1)
		go func() {
			_, err := c.StreamComplete(ctx, &llm.Request{}, func(string) {
				select {
				case gotDelta <- struct{}{}:
				default:
				}
			})
			errc <- err
		}()

		<-gotDelta
		cancel()
		synctest.Wait()
		if err := <-errc; !errors.Is(err, context.Canceled) {
			t.Errorf("StreamComplete error = %v, want %v", err, context.Canceled)
		}
	})
}

func TestNewValidates(t *testing.T) {
	if _, err := New(&Config{}); err == nil {
		t.Errorf("missing model: got nil error, want failure")
	}
}

func TestNonterminal429Retries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			if _, err := io.WriteString(w, `{"error":{"code":"provider_busy","message":"try later"}}`); err != nil {
				t.Errorf("write response: %v", err)
			}
		}))
		client, err := New(&Config{
			Model:       "gpt-5.5",
			BaseURL:     "http://codex.test",
			BackoffBase: time.Hour,
			HTTPClient:  server.Client(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		client.disableWebSocket()
		start := time.Now()
		_, err = client.StreamComplete(t.Context(), &llm.Request{}, nil)
		if err == nil {
			t.Fatalf("StreamComplete: got nil, want error")
		}
		if got, want := calls.Load(), int32(3); got != want {
			t.Errorf("calls = %d, want %d", got, want)
		}
		if got, want := time.Since(start), 4*time.Second; got != want {
			t.Errorf("elapsed = %v, want %v", got, want)
		}
	})
}

func TestDecodeHTTPErrorContextCapacityCode(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "ExactCode",
			body: `{"error":{"code":"context_length_exceeded"}}`,
			want: true,
		},
		{
			name: "MessageOnly",
			body: `{"error":{"message":"context length exceeded"}}`,
			want: false,
		},
		{
			name: "OtherCode",
			body: `{"error":{"code":"invalid_prompt","message":"context length exceeded"}}`,
			want: false,
		},
		{
			name: "Malformed",
			body: `{"error":{"code":"context_length_exceeded"}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeHTTPError(http.StatusBadRequest, []byte(tc.body))
			if got, want := err != nil, true; got != want {
				t.Fatalf("decodeHTTPError failed = %t, want %t", got, want)
			}
			if got := llm.IsContextCapacity(err); got != tc.want {
				t.Errorf("IsContextCapacity = %t, want %t", got, tc.want)
			}
		})
	}
}

// inputProbe reads the fields of
// any Responses API input item, so
// a flattened turn-2 request can be
// scanned for the specific items history
// must carry.
type inputProbe struct {
	Type             string `json:"type"`
	Role             string `json:"role"`
	ID               string `json:"id"`
	CallID           string `json:"call_id"`
	Output           string `json:"output"`
	EncryptedContent string `json:"encrypted_content"`
	Content          []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// findInput returns the first input item satisfying match, decoded.
func findInput(t *testing.T, input []jsontext.Value, match func(inputProbe) bool) (inputProbe, bool) {
	t.Helper()
	for _, raw := range input {
		var p inputProbe
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("decode input item %s: %v", raw, err)
		}
		if match(p) {
			return p, true
		}
	}
	return inputProbe{}, false
}

func TestConversationContinuityRoundTrip(t *testing.T) {
	var (
		turn  atomic.Int32
		turn2 wireRequest
	)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch turn.Add(1) {
		case 1:
			writeSSE(w,
				frame(eventCreated, `{"response":{"id":"r1"}}`),
				frame(eventReasoningSummaryTextDelta, `{"delta":"weighing options"}`),
				frame(eventOutputTextDelta, `{"delta":"Hel"}`),
				frame(eventOutputTextDelta, `{"delta":"lo"}`),
				frame(eventOutputItemDone, `{"item":{"type":"message","content":[{"type":"output_text","text":"Hello"}]}}`),
				frame(eventOutputItemDone, `{"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"search","arguments":"{\"q\":\"cats\"}"}}`),
				frame(eventOutputItemDone, `{"item":{"type":"reasoning","id":"rs_1","encrypted_content":"ENC-BLOB"}}`),
				frame(eventCompleted, `{"response":{"status":"completed","usage":{"input_tokens":10,"output_tokens":6,"output_tokens_details":{"reasoning_tokens":3}}}}`),
			)
		default:
			if err := json.UnmarshalRead(r.Body, &turn2); err != nil {
				t.Errorf("decode turn 2 request: %v", err)
			}
			writeSSE(w,
				frame(eventOutputItemDone, `{"item":{"type":"message","content":[{"type":"output_text","text":"done"}]}}`),
				frame(eventCompleted, `{"response":{"status":"completed"}}`),
			)
		}
	}))

	c := newClient(t, srv)

	var deltas []string
	resp1, err := c.StreamComplete(t.Context(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("find cats")},
	}, func(d string) { deltas = append(deltas, d) })
	if err != nil {
		t.Fatalf("turn 1 StreamComplete: got %v, want nil", err)
	}
	if got, want := strings.Join(deltas, "|"), "Hel|lo"; got != want {
		t.Errorf("streamed deltas: got %q, want %q", got, want)
	}
	if got, want := len(resp1.ToolCalls), 1; got != want {
		t.Fatalf("turn 1 tool calls: got %d, want %d", got, want)
	}
	if got, want := resp1.ToolCalls[0].ID, "call_1"; got != want {
		t.Errorf("tool call id: got %q, want %q", got, want)
	}

	// Replay history the way the agent loop
	// does: typed Messages.
	history := []llm.Message{
		llm.UserMessage("find cats"),
		resp1.Message,
		llm.ToolMessage("call_1", "CAT-RESULT"),
	}

	if _, err := c.StreamComplete(t.Context(), &llm.Request{Messages: history}, nil); err != nil {
		t.Fatalf("turn 2 StreamComplete: got %v, want nil", err)
	}

	reason, ok := findInput(t, turn2.Input, func(p inputProbe) bool { return p.Type == typeReasoning })
	if !ok {
		t.Fatalf("turn 2 input carries no reasoning item; got %d items", len(turn2.Input))
	}
	if got, want := reason.ID, "rs_1"; got != want {
		t.Errorf("reasoning item id: got %q, want %q", got, want)
	}
	if got, want := reason.EncryptedContent, "ENC-BLOB"; got != want {
		t.Errorf("reasoning encrypted content: got %q, want %q", got, want)
	}

	out, ok := findInput(t, turn2.Input, func(p inputProbe) bool { return p.Type == typeFunctionCallOutput })
	if !ok {
		t.Fatalf("turn 2 input carries no function_call_output item")
	}
	if gotID, gotOut := out.CallID, out.Output; gotID != "call_1" || gotOut != "CAT-RESULT" {
		t.Errorf("function_call_output: got call_id=%q output=%q, want call_id=%q output=%q", gotID, gotOut, "call_1", "CAT-RESULT")
	}

	// The correlation id rides the function_call item's `call_id` key and the
	// output item's `call_id`, so the replayed call is keyed by call_1, pairing
	// it with its function_call_output.
	if _, ok := findInput(t, turn2.Input, func(p inputProbe) bool { return p.Type == typeFunctionCall && p.CallID == "call_1" }); !ok {
		t.Errorf("turn 2 input dropped the function_call item keyed call_1")
	}
}

func TestIncompleteStreamRetriesThenSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				writeSSE(w, frame(eventOutputTextDelta, `{"delta":"partial"}`))
				return
			}
			writeSSE(w,
				frame(eventOutputItemDone, `{"item":{"type":"message","content":[{"type":"output_text","text":"ok"}]}}`),
				frame(eventCompleted, `{"response":{"status":"completed"}}`),
			)
		}))

		c := newClient(t, srv)
		var deltas []string
		resp, err := c.StreamComplete(t.Context(), &llm.Request{}, func(d string) {
			deltas = append(deltas, d)
		})
		if err != nil {
			t.Fatalf("StreamComplete: got %v, want nil", err)
		}
		if got, want := calls.Load(), int32(2); got != want {
			t.Errorf("request attempts: got %d, want %d", got, want)
		}
		if got, want := resp.Text, "ok"; got != want {
			t.Errorf("resp text: got %q, want %q", got, want)
		}
		// The retry runs non-streaming (cb = nil), so
		// the first attempt's "partial" delta should
		// be the ONLY callback invocation.
		if got, want := len(deltas), 1; got != want {
			t.Errorf("callback invocations: got %d, want %d", got, want)
		}
	})
}

func TestDegenerateStreamDoesNotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		body := strings.Repeat(frame(eventFunctionCallArgumentsDelta, `{"output_index":0,"delta":"x"}`), maxFunctionCallArgumentDeltas+1)
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			writeSSE(w, body)
		}))

		c := newClient(t, srv)
		_, err := c.StreamComplete(t.Context(), &llm.Request{}, nil)
		if !errors.Is(err, errDegenerateStream) {
			t.Errorf("StreamComplete: got %v, want %v", err, errDegenerateStream)
		}
		if got, want := streamOutcome(err), "degenerate_stream"; got != want {
			t.Errorf("stream outcome: got %q, want %q", got, want)
		}
		if got, want := calls.Load(), int32(1); got != want {
			t.Errorf("request attempts: got %d, want %d", got, want)
		}
	})
}

func TestIncompleteStreamExhaustsAttemptBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			writeSSE(w, frame(eventOutputTextDelta, `{"delta":"partial"}`))
		}))

		c := newClient(t, srv)
		_, err := c.StreamComplete(t.Context(), &llm.Request{}, nil)
		if !errors.Is(err, llm.ErrIncompleteStream) {
			t.Errorf("error: got %v, want ErrIncompleteStream", err)
		}
		if got, want := calls.Load(), int32(maxRetries); got != want {
			t.Errorf("request attempts: got %d, want %d (budget exhausted)", got, want)
		}
	})
}

func TestOrderedOutputReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		originals := []jsontext.Value{
			jsontext.Value(`{"type":"message","id":"msg1","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"checking","annotations":[]},{"type":"output_text","text":" now","annotations":[]}],"opaque":{"key":17}}`),
			jsontext.Value(`{"type":"reasoning","id":"rs1","encrypted_content":"OPAQUE+/=","summary":[{"type":"summary_text","text":"thought"}]}`),
			jsontext.Value(`{"type":"function_call","id":"fc1","call_id":"call1","name":"tool_read","arguments":"{ \"path\": \"a\" }","status":"completed"}`),
			jsontext.Value(`{"type":"message","id":"msg2","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done","annotations":[]}]}`),
		}
		const conversation = "11111111-1111-4111-8111-111111111111"
		firstUser := llm.UserMessage("go")
		toolResult := llm.ToolMessage("call1", "result")
		repeated := []llm.Message{llm.UserMessage("same"), llm.UserMessage("same")}
		requests := make(chan wireRequest, 1)
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got, want := r.Header.Get(SessionIDHeader), conversation; got != want {
				t.Errorf("session-id = %q, want %q", got, want)
			}
			var req wireRequest
			if err := json.UnmarshalRead(r.Body, &req); err != nil {
				t.Errorf("decode request: %v", err)
				return
			}
			requests <- req
			for _, index := range []int{3, 1, 0, 2} {
				writeSSE(w, frame(eventOutputItemDone, fmt.Sprintf(`{"output_index":%d,"item":%s}`, index, originals[index])))
			}
			writeSSE(w, frame(eventCompleted, `{"response":{"status":"completed","usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":9,"cache_write_tokens":7},"output_tokens":4}}}`))
		}))
		c, err := New(&Config{
			Model:          "gpt-5.5",
			BaseURL:        srv.URL,
			HTTPClient:     srv.Client(),
			ConversationID: conversation,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		c.disableWebSocket()
		resp, err := c.Complete(t.Context(), &llm.Request{SystemPrompt: "system", Messages: []llm.Message{firstUser}})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		initial := <-requests
		if got, want := resp.Usage.CacheWrite, 7; got != want {
			t.Errorf("cache write = %d, want %d", got, want)
		}
		if got, want := resp.Usage.CacheRead, 9; got != want {
			t.Errorf("cache read = %d, want %d", got, want)
		}
		if got, want := probeEncoded(t, initial.Input[0]).Text, "system"; got != want {
			t.Errorf("instructions = %q, want %q", got, want)
		}
		if got, want := resp.Message.Text, "checking nowdone"; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
		if got, want := len(resp.Message.ToolCalls), 1; got != want {
			t.Fatalf("tool calls = %d, want %d", got, want)
		}
		if got, want := resp.Message.ToolCalls[0].Input, llm.ToolCallInput(`{ "path": "a" }`); string(got) != string(want) {
			t.Errorf("arguments = %q, want %q", got, want)
		}
		display := resp.Message
		display.Text = "presentation-only cutoff notice"
		wire, err := buildRequest("gpt-5.5", &llm.Request{Messages: []llm.Message{display}}, conversation)
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		if got, want := wire.Input, originals; !reflect.DeepEqual(got, want) {
			t.Errorf("presentation replay = %s, want %s", got, want)
		}
		history := append([]llm.Message{resp.Message, toolResult}, repeated...)
		if _, err := c.Complete(t.Context(), &llm.Request{SystemPrompt: "system", Messages: history}); err != nil {
			t.Fatalf("replay Complete: %v", err)
		}
		replay := <-requests
		if got, want := string(replay.Input[0]), string(initial.Input[0]); got != want {
			t.Errorf("instructions = %q, want %q", got, want)
		}

		if got, want := len(replay.Input), len(originals)+4; got != want {
			t.Fatalf("input items = %d, want %d", got, want)
		}
		assertNoInputID(t, replay.Input[len(originals)+1])
		for i, original := range originals {
			var got, want any
			if err := json.Unmarshal(replay.Input[i+1], &got); err != nil {
				t.Fatalf("decode replay: %v", err)
			}
			if err := json.Unmarshal(original, &want); err != nil {
				t.Fatalf("decode original: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("item %d = %v, want %v", i, got, want)
			}
		}
		if _, err := c.Complete(t.Context(), &llm.Request{SystemPrompt: "system", Messages: history}); err != nil {
			t.Fatalf("repeat Complete: %v", err)
		}
		again := <-requests
		if !reflect.DeepEqual(again.Input, replay.Input) {
			t.Errorf("repeat input = %s, want %s", again.Input, replay.Input)
		}
		foreign, err := New(&Config{
			Model:          "other-model",
			BaseURL:        srv.URL,
			HTTPClient:     srv.Client(),
			ConversationID: conversation,
		})
		if err != nil {
			t.Fatalf("New foreign client: %v", err)
		}
		foreign.disableWebSocket()
		if _, err := foreign.Complete(t.Context(), &llm.Request{SystemPrompt: "system", Messages: history}); err != nil {
			t.Fatalf("foreign Complete: %v", err)
		}
		foreignRequest := <-requests
		if got, want := len(foreignRequest.Input), 6; got != want {
			t.Fatalf("foreign items = %d, want %d", got, want)
		}
		if got, want := probeEncoded(t, foreignRequest.Input[1]).Text, "<yah type=\"reasoning\" model=\"gpt-5.5\">thought</yah>\n\nchecking nowdone"; got != want {
			t.Errorf("foreign text = %q, want %q", got, want)
		}
		for i := range 3 {
			if got, want := probeEncoded(t, foreignRequest.Input[i+3]).ID, probeEncoded(t, replay.Input[i+len(originals)+1]).ID; got != want {
				t.Errorf("foreign authored ID = %q, want %q", got, want)
			}
		}
		assertNoInputID(t, replay.Input[len(originals)+2])
		assertNoInputID(t, replay.Input[len(originals)+3])
		for _, raw := range foreignRequest.Input {
			if bytes.Contains(raw, []byte("OPAQUE")) || bytes.Contains(raw, []byte("phase")) || bytes.Contains(raw, []byte("msg1")) || bytes.Contains(raw, []byte("opaque")) {
				t.Errorf("foreign replay = %s, want typed fallback without raw metadata", raw)
			}
		}
		if got, want := probeEncoded(t, foreignRequest.Input[2]).CallID, "call1"; got != want {
			t.Errorf("foreign call ID = %q, want %q", got, want)
		}
	})
}
