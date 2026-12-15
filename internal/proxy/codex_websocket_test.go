package proxy

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
)

const testSession = "01a17046-450a-776a-ad20-63a778652fee"

type codexWSUpstream struct {
	t       *testing.T
	upgrade func(w http.ResponseWriter, r *http.Request) bool
	respond func(ctx context.Context, conn *websocket.Conn, call int) bool
	sse     http.HandlerFunc

	mu       sync.Mutex
	upgrades []http.Header
	posts    int
	messages []jsontext.Value
	closed   chan struct{}
}

func (u *codexWSUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		u.mu.Lock()
		u.posts++
		u.mu.Unlock()
		u.sse(w, r)
		return
	}
	u.mu.Lock()
	u.upgrades = append(u.upgrades, r.Header.Clone())
	u.mu.Unlock()
	if u.upgrade != nil && !u.upgrade(w, r) {
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		u.t.Errorf("upstream accept: %v", err)
		return
	}
	defer conn.CloseNow()
	for {
		_, data, err := conn.Read(u.t.Context())
		if err != nil {
			if u.closed != nil {
				close(u.closed)
			}
			return
		}
		u.mu.Lock()
		u.messages = append(u.messages, data)
		call := len(u.messages)
		u.mu.Unlock()
		if !u.respond(u.t.Context(), conn, call) {
			return
		}
	}
}

func (u *codexWSUpstream) snapshot() (upgrades []http.Header, posts int, messages []jsontext.Value) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.upgrades, u.posts, u.messages
}

func sendEvents(ctx context.Context, conn *websocket.Conn, events ...string) bool {
	for _, e := range events {
		if conn.Write(ctx, websocket.MessageText, []byte(e)) != nil {
			return false
		}
	}
	return true
}

func codexWSResponse(id, text string) []string {
	return []string{
		`{"type":"response.created","response":{"id":"` + id + `"}}`,
		`{"type":"response.output_text.delta","delta":"` + text + `"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"m_` + id + `","content":[{"type":"output_text","text":"` + text + `"}]}}`,
		`{"type":"response.completed","response":{"id":"` + id + `","status":"completed","usage":{"input_tokens":10,"output_tokens":2,"input_tokens_details":{"cached_tokens":4}}}}`,
	}
}

func codexSSESuccess(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range codexWSResponse("resp_sse", "sse") {
		fmt.Fprintf(w, "data: %s\n\n", e)
	}
}

type inferenceRecords chan slog.Record

func (h inferenceRecords) Enabled(context.Context, slog.Level) bool { return true }
func (h inferenceRecords) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h inferenceRecords) WithGroup(string) slog.Handler            { return h }
func (h inferenceRecords) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "inference complete" {
		h <- r.Clone()
	}
	return nil
}

func recordAttr(r slog.Record, key string) string {
	var value string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			value = a.Value.String()
			return false
		}
		return true
	})
	return value
}

func observeCodexWS(t *testing.T, p *proxy) (inferenceRecords, <-chan supermarket.Generation) {
	t.Helper()
	generations := make(chan supermarket.Generation, 16)
	sink := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var g supermarket.Generation
		if err := json.UnmarshalRead(r.Body, &g); err != nil {
			t.Errorf("decode generation: %v", err)
		}
		generations <- g
		w.WriteHeader(http.StatusNoContent)
	}))
	records := make(inferenceRecords, 16)
	p.journal = &inferenceJournal{
		traffic: new(inferenceTraffic),
		logger:  slog.New(records),
		publisher: &generationPublisher{
			endpoint: sink.URL + "/generations",
			client:   sink.Client(),
			logger:   discardLogger(),
		},
	}
	return records, generations
}

func codexWSClient(t *testing.T, p *proxy) *codex.Client {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.servePeer(w, r, "sandbox-1.tail.ts.net")
	}))
	client, err := codex.New(&codex.Config{
		Model:          "gpt-5.5",
		BaseURL:        srv.URL + "/v1",
		Session:        testSession,
		ConversationID: "conversation-1",
		HTTPClient:     srv.Client(),
		BackoffBase:    time.Millisecond,
	})
	if err != nil {
		t.Fatalf("codex.New: %v", err)
	}
	return client
}

func userTurn(text string) []llm.Message {
	return []llm.Message{{Role: llm.RoleUser, Text: text}}
}

func TestCodexWebSocketRelay(t *testing.T) {
	up := &codexWSUpstream{t: t,
		upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set(codex.TurnStateHeader, "ts-up")
			return true
		},
		respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
			return sendEvents(ctx, conn, codexWSResponse(fmt.Sprintf("resp_%d", call), "hi")...)
		},
	}
	p := newCodexProxyHandler(t, up)
	records, generations := observeCodexWS(t, p)
	client := codexWSClient(t, p)

	ctx := codex.WithTurn(t.Context())
	first := userTurn("hello")
	resp1, err := client.Complete(ctx, &llm.Request{Messages: first})
	if err != nil {
		t.Fatalf("first Complete: %v", err)
	}
	history := append(first, resp1.Message, llm.Message{Role: llm.RoleUser, Text: "again"})
	resp2, err := client.Complete(ctx, &llm.Request{Messages: history})
	if err != nil {
		t.Fatalf("second Complete: %v", err)
	}

	upgrades, posts, messages := up.snapshot()
	if got, want := len(upgrades), 1; got != want {
		t.Fatalf("upstream upgrades = %d, want %d", got, want)
	}
	if posts != 0 {
		t.Errorf("upstream posts = %d, want 0", posts)
	}
	for name, want := range map[string]string{
		"Authorization":           "Bearer test-codex-token",
		"ChatGPT-Account-ID":      "acct-123",
		"OpenAI-Beta":             codexWebSocketBeta,
		"originator":              "yah",
		codex.SessionIDHeader:     "conversation-1",
		codex.RoutingHintHeader:   "model=gpt-5.5",
		security.HeaderSession:    "",
		security.HeaderBackend:    "",
		"X-Yah-Unapproved-Header": "",
	} {
		if got := upgrades[0].Get(name); got != want {
			t.Errorf("upstream upgrade header %s = %q, want %q", name, got, want)
		}
	}
	var second struct {
		PreviousResponseID string            `json:"previous_response_id"`
		Input              []jsontext.Value  `json:"input"`
		ClientMetadata     map[string]string `json:"client_metadata"`
	}
	if err := json.Unmarshal(messages[1], &second); err != nil {
		t.Fatalf("decode second message: %v", err)
	}
	if got, want := second.PreviousResponseID, "resp_1"; got != want {
		t.Errorf("second previous_response_id = %q, want %q", got, want)
	}
	if got, want := len(second.Input), 1; got != want {
		t.Errorf("second input items = %d, want %d", got, want)
	}
	if got, want := second.ClientMetadata[codex.TurnStateHeader], "ts-up"; got != want {
		t.Errorf("second turn state = %q, want %q", got, want)
	}

	for i, resp := range []*llm.Response{resp1, resp2} {
		record := <-records
		if got, want := recordAttr(record, "transport"), "websocket"; got != want {
			t.Errorf("record %d transport = %q, want %q", i, got, want)
		}
		if got, want := recordAttr(record, "outcome"), string(outcomeOK); got != want {
			t.Errorf("record %d outcome = %q, want %q", i, got, want)
		}
		g := <-generations
		if g.FirstOutputMillis == nil {
			t.Errorf("generation %d first_output_millis missing", i)
		}
		if got, want := resp.Provenance.YahGenerationID, g.UUID; got != want || got == "" {
			t.Errorf("response %d yah generation id = %q, want published %q", i, got, want)
		}
		if got, want := g.ProviderGenerationID, fmt.Sprintf("resp_%d", i+1); got != want {
			t.Errorf("generation %d provider id = %q, want %q", i, got, want)
		}
		if g.InputTokens == nil || *g.InputTokens != 10 || g.CachedInputTokens == nil || *g.CachedInputTokens != 4 {
			t.Errorf("generation %d tokens = %v/%v, want 10/4", i, g.InputTokens, g.CachedInputTokens)
		}
		if got, want := g.SessionID, testSession; got != want {
			t.Errorf("generation %d session = %q, want %q", i, got, want)
		}
	}
	panel := p.inferencePanel()
	if panel.Active != 0 || panel.Requests != 2 || panel.InputTotal != "20" || panel.OutputTotal != "4" || panel.CacheRate != "40%" {
		t.Errorf("unexpected inference panel after two responses: %+v", panel)
	}
}

func TestCodexWebSocketFallsBackThroughProxy(t *testing.T) {
	tests := []struct {
		name         string
		upgrade      func(w http.ResponseWriter, r *http.Request) bool
		respond      func(ctx context.Context, conn *websocket.Conn, call int) bool
		wantUpgrades int
	}{
		{name: "upgrade rejected", upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, "no websocket", http.StatusUpgradeRequired)
			return false
		}, wantUpgrades: 1},
		{name: "overload before output", respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
			if call == 1 {
				return sendEvents(ctx, conn,
					`{"type":"response.created","response":{"id":"r"}}`,
					`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"busy"}}}`)
			}
			return sendEvents(ctx, conn, codexWSResponse("resp_ws", "ws")...)
		}, wantUpgrades: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			up := &codexWSUpstream{
				t:       t,
				upgrade: tt.upgrade,
				respond: tt.respond,
				sse:     codexSSESuccess,
			}
			p := newCodexProxyHandler(t, up)
			client := codexWSClient(t, p)

			resp, err := client.Complete(t.Context(), &llm.Request{Messages: userTurn("hi")})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got, want := resp.Text, "sse"; got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
			if _, err := client.Complete(t.Context(), &llm.Request{Messages: userTurn("hi")}); err != nil {
				t.Fatalf("second Complete: %v", err)
			}
			upgrades, posts, _ := up.snapshot()
			if got, want := len(upgrades), tt.wantUpgrades; got != want {
				t.Errorf("upstream upgrades = %d, want %d", got, want)
			}
			if got, want := posts, 3-tt.wantUpgrades; got != want {
				t.Errorf("upstream posts = %d, want %d", got, want)
			}
		})
	}
}

func TestCodexWebSocketUpgradeRefreshesCredentials(t *testing.T) {
	var (
		mu     sync.Mutex
		tokens []string
	)
	up := &codexWSUpstream{t: t,
		upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			mu.Lock()
			tokens = append(tokens, r.Header.Get("Authorization"))
			mu.Unlock()
			if r.Header.Get("Authorization") == "Bearer expired-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return false
			}
			return true
		},
		respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
			return sendEvents(ctx, conn, codexWSResponse("resp_1", "ok")...)
		},
	}
	combined := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "auth.openai.com" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"access_token":"refreshed-token","refresh_token":"new-refresh","expires_in":3600}`))
			return
		}
		up.ServeHTTP(w, r)
	}))
	p, err := testProxy(t, "", combined.Client())
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	tokenPath := filepath.Join(t.TempDir(), "codex_tokens.json")
	tokenJSON := `{"access_token":"expired-token","refresh_token":"r","account_id":"acct-123","expires_at":"2099-01-01T00:00:00Z"}`
	if err := os.WriteFile(tokenPath, []byte(tokenJSON), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	p.codexAccounts = primaryCodexAccount(codex.AuthOptions{TokenPath: tokenPath, HTTPClient: p.client})
	client := codexWSClient(t, p)

	resp, err := client.Complete(t.Context(), &llm.Request{Messages: userTurn("hi")})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := resp.Text, "ok"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if got, want := strings.Join(tokens, ","), "Bearer expired-token,Bearer refreshed-token"; got != want {
		t.Errorf("upgrade tokens = %q, want %q", got, want)
	}
}

func TestCodexWebSocketUnauthorizedAfterRefresh(t *testing.T) {
	const completed = `{"type":"response.completed","response":{"id":"after","status":"completed"}}`
	var (
		upgrades, refreshes atomic.Int64
		acceptUpgrade       atomic.Bool
	)
	up := &codexWSUpstream{
		t:      t,
		closed: make(chan struct{}),
		upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			attempt := upgrades.Add(1)
			wantAuth := "Bearer refreshed-token"
			if attempt == 1 {
				wantAuth = "Bearer test-codex-token"
			}
			if got, want := r.Header.Get("Authorization") == wantAuth, true; got != want {
				t.Errorf("upgrade %d bearer token matched fixture = %t, want %t", attempt, got, want)
			}
			if !acceptUpgrade.Load() {
				http.Error(w, "private upstream detail", http.StatusUnauthorized)
				return false
			}
			return true
		},
		respond: func(ctx context.Context, conn *websocket.Conn, _ int) bool {
			return sendEvents(ctx, conn, completed)
		},
		sse: codexSSESuccess,
	}
	p := newCodexProxyHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "auth.openai.com" {
			refreshes.Add(1)
			writeCodexTestBody(t, w, http.StatusOK, "application/json",
				`{"access_token":"refreshed-token","refresh_token":"new-refresh","expires_in":3600}`)
			return
		}
		up.ServeHTTP(w, r)
	}))
	client := codexWSClient(t, p)
	_, err := client.Complete(t.Context(), &llm.Request{Messages: userTurn("hi")})
	if !errors.Is(err, codex.ErrAuthorizationRejectedAfterRefresh) || errors.Is(err, codex.ErrReauthenticationRequired) {
		t.Errorf("Complete error = %v, want authorization rejection without operator reauthentication", err)
	}
	if got, want := upgrades.Load(), int64(2); got != want {
		t.Errorf("first request upgrades = %d, want %d", got, want)
	}
	if _, posts, _ := up.snapshot(); posts != 0 {
		t.Errorf("SSE fallback attempts = %d, want 0", posts)
	}

	acceptUpgrade.Store(true)
	conn := dialCodexWS(t, p)
	if err := conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5","input":[]}`)); err != nil {
		t.Fatalf("write response.create: %v", err)
	}
	if _, _, err := conn.Read(t.Context()); err != nil {
		t.Fatalf("read generation announcement: %v", err)
	}
	if typ, data, err := conn.Read(t.Context()); err != nil || typ != websocket.MessageText || string(data) != completed {
		t.Errorf("recovery frame = (%v, %s, %v), want completed text frame", typ, data, err)
	}
	conn.CloseNow()
	<-up.closed
	if got, want := upgrades.Load(), int64(3); got != want {
		t.Errorf("total upgrades = %d, want %d", got, want)
	}
	if got, want := refreshes.Load(), int64(1); got != want {
		t.Errorf("auth refreshes = %d, want %d", got, want)
	}
}

func TestCodexWebSocketClientCancelClosesUpstream(t *testing.T) {
	up := &codexWSUpstream{t: t, closed: make(chan struct{}),
		respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
			return sendEvents(ctx, conn, `{"type":"response.output_text.delta","delta":"partial"}`)
		},
	}
	p := newCodexProxyHandler(t, up)
	records, _ := observeCodexWS(t, p)
	client := codexWSClient(t, p)

	ctx, cancel := context.WithCancel(t.Context())
	_, err := client.StreamComplete(ctx, &llm.Request{Messages: userTurn("hi")}, func(string) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("StreamComplete error = %v, want %v", err, context.Canceled)
	}
	<-up.closed
	record := <-records
	if got, want := recordAttr(record, "outcome"), string(outcomeCanceled); got != want {
		t.Errorf("outcome = %q, want %q", got, want)
	}
	if got, want := recordAttr(record, "transport"), "websocket"; got != want {
		t.Errorf("transport = %q, want %q", got, want)
	}
}

func TestCodexWebSocketRejectsInvalidClientEvent(t *testing.T) {
	for _, tt := range []struct {
		name string
		typ  websocket.MessageType
		data string
	}{
		{"duplicate member", websocket.MessageText, `{"type":"test","n":1,"n":2}`},
		{"missing type", websocket.MessageText, `{}`},
		{"invalid model", websocket.MessageText, `{"type":"test","model":1}`},
		{"binary", websocket.MessageBinary, `{"type":"test"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			up := &codexWSUpstream{t: t, closed: make(chan struct{}),
				respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
					return sendEvents(ctx, conn, `{"type":"unexpected"}`)
				},
			}
			conn := dialCodexWS(t, newCodexProxyHandler(t, up))
			if err := conn.Write(t.Context(), tt.typ, []byte(tt.data)); err != nil {
				t.Fatal(err)
			}
			_, _, err := conn.Read(t.Context())
			if got := websocket.CloseStatus(err); got != websocket.StatusPolicyViolation {
				t.Fatalf("close status = %v, want policy violation (%v)", got, err)
			}
			<-up.closed
			if _, _, messages := up.snapshot(); len(messages) != 0 {
				t.Errorf("forwarded %d invalid messages", len(messages))
			}
		})
	}
}

func TestCodexWebSocketOneResponseAtATime(t *testing.T) {
	up := &codexWSUpstream{t: t, closed: make(chan struct{}),
		respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
			return true
		},
	}
	conn := dialCodexWS(t, newCodexProxyHandler(t, up))
	create := []byte(`{"type":"response.create","model":"gpt-5.5","input":[]}`)
	for range 2 {
		if err := conn.Write(t.Context(), websocket.MessageText, create); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	for {
		_, data, err := conn.Read(t.Context())
		if err != nil {
			if got, want := websocket.CloseStatus(err), websocket.StatusPolicyViolation; got != want {
				t.Errorf("close status = %v, want %v (%v)", got, want, err)
			}
			break
		}
		if !strings.Contains(string(data), codex.GenerationEvent) {
			t.Errorf("unexpected message %s", data)
		}
	}
	<-up.closed
	if _, _, messages := up.snapshot(); len(messages) != 1 {
		t.Errorf("upstream messages = %d, want 1", len(messages))
	}
}

func dialCodexWS(t *testing.T, p *proxy) *websocket.Conn {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.servePeer(w, r, "sandbox-1")
	}))
	header := http.Header{}
	header.Set(security.HeaderBackend, string(llm.Codex))
	conn, _, err := websocket.Dial(t.Context(), srv.URL+"/v1/responses", &websocket.DialOptions{HTTPClient: srv.Client(), HTTPHeader: header})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func TestCodexWebSocketStatuslessErrorFinishesResponse(t *testing.T) {
	for _, tt := range []struct {
		name  string
		frame string
	}{
		{name: "Typed", frame: `{"type":"error","error":{"code":"invalid_request_error","message":"Request blocked."}}`},
		{name: "Typeless", frame: `{"error":{"code":"invalid_request_error","message":"Request blocked."}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const completed = `{"type":"response.completed","response":{"id":"after","status":"completed"}}`
			up := &codexWSUpstream{t: t,
				respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
					if call == 1 {
						return sendEvents(ctx, conn, tt.frame)
					}
					return sendEvents(ctx, conn, completed)
				},
			}
			p := newCodexProxyHandler(t, up)
			p.inference = make(chan struct{}, 1)
			conn := dialCodexWS(t, p)
			exchangeCodexWebSocketResponse(t, conn, tt.frame)
			exchangeCodexWebSocketResponse(t, conn, completed)
			if got, want := p.inferencePanel().Errors, int64(1); got != want {
				t.Errorf("panel errors = %d, want %d", got, want)
			}
		})
	}
}

func exchangeCodexWebSocketResponse(t *testing.T, conn *websocket.Conn, want string) {
	t.Helper()
	create := []byte(`{"type":"response.create","model":"gpt-5.5","input":[]}`)
	if err := conn.Write(t.Context(), websocket.MessageText, create); err != nil {
		t.Fatalf("write response.create: %v", err)
	}
	typ, data, err := conn.Read(t.Context())
	if err != nil {
		t.Fatalf("read generation announcement: %v", err)
	}
	var event struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatalf("decode generation announcement: %v", err)
	}
	if typ != websocket.MessageText || event.Type != codex.GenerationEvent {
		t.Errorf("generation announcement = (%v, %s), want text %q event", typ, data, codex.GenerationEvent)
	}
	typ, data, err = conn.Read(t.Context())
	if err != nil {
		t.Fatalf("read upstream frame: %v", err)
	}
	if typ != websocket.MessageText || string(data) != want {
		t.Errorf("upstream frame = (%v, %s), want text %s", typ, data, want)
	}
}

func TestCodexWebSocketForwardsUnauthorizedErrors(t *testing.T) {
	tests := []struct {
		name  string
		frame string
	}{
		{name: "status", frame: `{"type":"error","status":401,"error":{"code":"invalid_api_key","message":"expired"}}`},
		{name: "status code", frame: `{"type":"error","status_code":401,"error":{"code":"invalid_api_key","message":"expired"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const completed = `{"type":"response.completed","response":{"id":"after","status":"completed"}}`
			up := &codexWSUpstream{t: t,
				respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
					if call == 1 {
						return sendEvents(ctx, conn, tt.frame)
					}
					return sendEvents(ctx, conn, completed)
				},
			}
			p := newCodexProxyHandler(t, up)
			records, _ := observeCodexWS(t, p)
			conn := dialCodexWS(t, p)

			exchangeCodexWebSocketResponse(t, conn, tt.frame)
			record := <-records
			if got, want := recordAttr(record, "status"), "401"; got != want {
				t.Errorf("journal status = %q, want %q", got, want)
			}
			if got, want := recordAttr(record, "outcome"), string(outcomeUpstreamError); got != want {
				t.Errorf("journal outcome = %q, want %q", got, want)
			}
			if got := recordAttr(record, "attempts"); !strings.Contains(got, "auth") {
				t.Errorf("attempts = %s, want auth error class", got)
			}

			exchangeCodexWebSocketResponse(t, conn, completed)
			if record := <-records; recordAttr(record, "status") != "200" {
				t.Errorf("journal status after upstream error = %q, want 200", recordAttr(record, "status"))
			}
		})
	}
}

func TestCodexWebSocketTurnStateThroughProxy(t *testing.T) {
	var (
		up       *codexWSUpstream
		sseState string
	)
	up = &codexWSUpstream{t: t,
		upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			if upgrades, _, _ := up.snapshot(); len(upgrades) > 1 {
				http.Error(w, "no", http.StatusBadGateway)
				return false
			}
			return true
		},
		respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
			sendEvents(ctx, conn, append([]string{`{"type":"response.metadata","headers":{"x-codex-turn-state":"ts-1"}}`}, codexWSResponse("resp_1", "ws")...)...)
			return false
		},
		sse: func(w http.ResponseWriter, r *http.Request) {
			sseState = r.Header.Get(codex.TurnStateHeader)
			codexSSESuccess(w, r)
		},
	}
	client := codexWSClient(t, newCodexProxyHandler(t, up))
	ctx := codex.WithTurn(t.Context())
	if _, err := client.Complete(ctx, &llm.Request{Messages: userTurn("hi")}); err != nil {
		t.Fatalf("first Complete: %v", err)
	}
	resp, err := client.Complete(ctx, &llm.Request{Messages: userTurn("hi")})
	if err != nil {
		t.Fatalf("fallback Complete: %v", err)
	}
	if got, want := resp.Text, "sse"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if got, want := sseState, "ts-1"; got != want {
		t.Errorf("upstream SSE turn state = %q, want %q", got, want)
	}
}

func TestCodexWebSocketUpgradeRejectsUltraFastThroughProxy(t *testing.T) {
	up := &codexWSUpstream{t: t,
		upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.Header.Get(codex.RoutingHintHeader), ";tier=ultrafast") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"detail":"Unsupported service_tier: ultrafast"}`))
				return false
			}
			return true
		},
		respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
			return sendEvents(ctx, conn, codexWSResponse("resp_1", "ok")...)
		},
	}
	client := codexWSClient(t, newCodexProxyHandler(t, up))
	resp, err := client.Complete(t.Context(), &llm.Request{SpeedMode: llm.UltraFast, Messages: userTurn("hi")})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := resp.Text, "ok"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	upgrades, _, _ := up.snapshot()
	var hints []string
	for _, h := range upgrades {
		hints = append(hints, h.Get(codex.RoutingHintHeader))
	}
	if want := []string{"model=gpt-5.5;tier=ultrafast", "model=gpt-5.5;tier=priority"}; !slices.Equal(hints, want) {
		t.Errorf("upstream upgrade hints = %q, want %q", hints, want)
	}
}

func TestCodexWebSocketStreamRejectsUltraFastThroughProxy(t *testing.T) {
	var up *codexWSUpstream
	up = &codexWSUpstream{t: t,
		respond: func(ctx context.Context, conn *websocket.Conn, call int) bool {
			_, _, messages := up.snapshot()
			var create struct {
				ServiceTier string `json:"service_tier"`
			}
			if err := json.Unmarshal(messages[call-1], &create); err != nil {
				t.Errorf("decode response.create: %v", err)
				return false
			}
			if create.ServiceTier == "ultrafast" {
				return sendEvents(ctx, conn, `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"Unsupported service_tier: ultrafast"}}`)
			}
			return sendEvents(ctx, conn, codexWSResponse("resp_2", create.ServiceTier)...)
		},
	}
	client := codexWSClient(t, newCodexProxyHandler(t, up))
	resp, err := client.Complete(t.Context(), &llm.Request{SpeedMode: llm.UltraFast, Messages: userTurn("hi")})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := resp.Text, "priority"; got != want {
		t.Errorf("served tier = %q, want %q", got, want)
	}
	if _, posts, messages := up.snapshot(); len(messages) != 2 || posts != 0 {
		t.Errorf("upstream messages, posts = %d, %d; want 2, 0", len(messages), posts)
	}
}

func TestCodexBlockNotification(t *testing.T) {
	for _, tt := range []struct {
		name, frame, reason string
		status              int
	}{
		{"WebSocket", `{"type":"error","error":{"code":"invalid_request_error","message":"Request blocked."}}`, "Request blocked", 0},
		{"SSE", `{"type":"response.failed","response":{"error":{"code":"cyber_policy","message":"private"}}}`, "Cyber policy", 200},
		{"HTTP", `{"error":{"code":"cyber_policy"}}`, "Cyber policy", 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			alerts := make(chan string, 2)
			up := &codexWSUpstream{t: t,
				upgrade: func(w http.ResponseWriter, r *http.Request) bool {
					if tt.status == 0 {
						return true
					}
					w.WriteHeader(http.StatusNotFound)
					return false
				},
				respond: func(ctx context.Context, conn *websocket.Conn, call int) bool { return sendEvents(ctx, conn, tt.frame) },
				sse: func(w http.ResponseWriter, r *http.Request) {
					if tt.status == 200 {
						writeCodexTestBody(t, w, 200, "text/event-stream", "data: "+tt.frame+"\n\n")
					} else {
						writeCodexTestBody(t, w, tt.status, "application/json", tt.frame)
					}
				}}
			p := newCodexProxyHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/bottest/sendRichMessage" {
					up.ServeHTTP(w, r)
					return
				}
				var msg struct {
					RichMessage struct {
						Markdown string `json:"markdown"`
					} `json:"rich_message"`
				}
				if err := json.UnmarshalRead(r.Body, &msg); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `{"ok":true}`)
				alerts <- msg.RichMessage.Markdown
			}))
			p.telegramToken = "test"
			p.telegramChatID = 42
			p.sessions.registry.upsert(sessionEntry{
				UUID:    testSession,
				Machine: "sandbox-1",
				Port:    10042,
			})
			client := codexWSClient(t, p)
			if _, err := client.Complete(codex.WithTurn(t.Context()), &llm.Request{Messages: userTurn("hello")}); err == nil {
				t.Fatal("expected rejection")
			}
			select {
			case got := <-alerts:
				want := "Codex: " + tt.reason + "\n[http://sandbox-1:10042/yah/chat](http://sandbox-1.tail.ts.net:10042/yah/chat)"
				if got != want {
					t.Errorf("alert = %q, want %q", got, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing Telegram alert")
			}
		})
	}
}
