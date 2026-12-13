package codex

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
)

func wsEvent(typ, data string) string {
	if data == "{}" {
		return `{"type":"` + typ + `"}`
	}
	return `{"type":"` + typ + `",` + data[1:]
}

func sseFrames(events []string) []string {
	frames := make([]string, len(events))
	for i, e := range events {
		frames[i] = "data: " + e + "\n\n"
	}
	return frames
}

type wsFake struct {
	t *testing.T

	respond func(ctx context.Context, conn *websocket.Conn, call int, msg wireRequest) bool
	sse     http.HandlerFunc
	upgrade func(w http.ResponseWriter, r *http.Request) bool

	mu       sync.Mutex
	upgrades int
	posts    int
	messages []wireRequest
	header   http.Header
}

func (f *wsFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		f.mu.Lock()
		f.posts++
		f.mu.Unlock()
		if f.sse == nil {
			f.t.Errorf("unexpected HTTP/SSE request")
			http.Error(w, "no sse", http.StatusInternalServerError)
			return
		}
		f.sse(w, r)
		return
	}
	f.mu.Lock()
	f.upgrades++
	f.header = r.Header.Clone()
	f.mu.Unlock()
	if f.upgrade != nil && !f.upgrade(w, r) {
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		f.t.Errorf("accept: %v", err)
		return
	}
	defer conn.CloseNow()
	for {
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var msg wireRequest
		if err := json.Unmarshal(data, &msg); err != nil {
			f.t.Errorf("decode message: %v", err)
			return
		}
		f.mu.Lock()
		f.messages = append(f.messages, msg)
		call := len(f.messages)
		f.mu.Unlock()
		if !f.respond(r.Context(), conn, call, msg) {
			return
		}
	}
}

func (f *wsFake) counts() (upgrades, posts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.upgrades, f.posts
}

func (f *wsFake) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

func (f *wsFake) message(i int) wireRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.messages) {
		f.t.Fatalf("message %d not received; got %d", i, len(f.messages))
	}
	return f.messages[i]
}

func send(ctx context.Context, conn *websocket.Conn, events ...string) bool {
	for _, e := range events {
		if conn.Write(ctx, websocket.MessageText, []byte(e)) != nil {
			return false
		}
	}
	return true
}

func completed(id string) string {
	return wsEvent(eventCompleted, `{"response":{"id":"`+id+`","status":"completed","usage":{"input_tokens":3,"output_tokens":2}}}`)
}

func textItem(text string) string {
	return wsEvent(eventOutputItemDone, `{"output_index":0,"item":{"type":"message","id":"msg_out","content":[{"type":"output_text","text":"`+text+`"}]}}`)
}

func newWSClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := New(&Config{
		Model:          "gpt-5.5",
		BaseURL:        srv.URL,
		Session:        "session-1",
		ConversationID: "conversation-1",
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if w := c.takeConn(""); w != nil {
			w.conn.CloseNow()
		}
	})
	return c
}

func userRequest(texts ...string) *llm.Request {
	req := &llm.Request{}
	for _, text := range texts {
		req.Messages = append(req.Messages, llm.Message{Role: llm.RoleUser, Text: text})
	}
	return req
}

func TestWebSocketTransportParity(t *testing.T) {
	tests := []struct {
		name   string
		events []string
	}{
		{"text", []string{
			wsEvent(eventCreated, `{"response":{"id":"r1"}}`),
			wsEvent(eventReasoningSummaryTextDelta, `{"delta":"think"}`),
			wsEvent(eventReasoningSummaryPartAdded, `{}`),
			wsEvent(eventReasoningSummaryTextDelta, `{"delta":"more"}`),
			wsEvent(eventOutputTextDelta, `{"delta":"Hel"}`),
			wsEvent(eventOutputTextDelta, `{"delta":"lo"}`),
			wsEvent(eventOutputItemDone, `{"output_index":1,"item":{"type":"message","id":"m1","content":[{"type":"output_text","text":"Hello"}]}}`),
			wsEvent(eventOutputItemDone, `{"output_index":0,"item":{"type":"reasoning","id":"rs1","encrypted_content":"enc","summary":[{"type":"summary_text","text":"think"}]}}`),
			wsEvent(eventCompleted, `{"response":{"id":"r1","status":"completed","service_tier":"priority","usage":{"input_tokens":12,"output_tokens":4,"input_tokens_details":{"cached_tokens":8},"output_tokens_details":{"reasoning_tokens":2}}}}`),
		}},
		{"tool call", []string{
			wsEvent(eventFunctionCallArgumentsDelta, `{"output_index":0,"delta":"{\"pa"}`),
			wsEvent(eventOutputItemDone, `{"output_index":0,"item":{"type":"function_call","id":"fc1","call_id":"call_1","name":"Read","arguments":"{\"path\":\"x\"}"}}`),
			wsEvent(eventCompleted, `{"response":{"id":"r2","status":"completed"}}`),
		}},
		{"incomplete", []string{
			wsEvent(eventOutputTextDelta, `{"delta":"cut"}`),
			wsEvent(eventIncomplete, `{"response":{"id":"r3","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`),
		}},
		{"context length", []string{
			wsEvent(eventFailed, `{"response":{"error":{"code":"context_length_exceeded","message":"too long"}}}`),
		}},
		{"usage limit", []string{
			wsEvent(eventError, `{"error":{"code":"usage_not_included","message":"upgrade"}}`),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run := func(c *Client) (*llm.Response, string, error) {
					var streamed strings.Builder
					resp, err := c.StreamComplete(t.Context(), userRequest("hi"), func(d string) { streamed.WriteString(d) })
					return resp, streamed.String(), err
				}
				sse := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeSSE(w, sseFrames(tt.events)...)
				}))
				wantResp, wantStreamed, wantErr := run(newClient(t, sse))

				fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, _ int, _ wireRequest) bool {
					return send(ctx, conn, tt.events...)
				}}
				ws := httptest.NewTestServer(t, fake)
				gotResp, gotStreamed, gotErr := run(newWSClient(t, ws))

				if upgrades, posts := fake.counts(); upgrades != 1 || posts != 0 {
					t.Errorf("upgrades, posts = %d, %d; want 1, 0", upgrades, posts)
				}
				if !reflect.DeepEqual(gotResp, wantResp) {
					t.Errorf("websocket response = %+v, want SSE response %+v", gotResp, wantResp)
				}
				if got, want := gotStreamed, wantStreamed; got != want {
					t.Errorf("websocket deltas = %q, want %q", got, want)
				}
				if got, want := errString(gotErr), errString(wantErr); got != want {
					t.Errorf("websocket error = %q, want %q", got, want)
				}
				if got, want := llm.IsContextCapacity(gotErr), llm.IsContextCapacity(wantErr); got != want {
					t.Errorf("websocket context capacity = %t, want %t", got, want)
				}
			})
		})
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestWebSocketDefaultPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, _ int, _ wireRequest) bool {
			return send(ctx, conn,
				`{"type":"yah.generation","id":"gen-1"}`,
				wsEvent(eventOutputTextDelta, `{"delta":"ok"}`),
				textItem("ok"),
				completed("resp_1"),
			)
		}}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		resp, err := c.StreamComplete(t.Context(), userRequest("hi"), nil)
		if err != nil {
			t.Fatalf("StreamComplete: %v", err)
		}
		if upgrades, posts := fake.counts(); upgrades != 1 || posts != 0 {
			t.Errorf("upgrades, posts = %d, %d; want 1, 0", upgrades, posts)
		}
		header := fake.header
		for name, want := range map[string]string{
			security.HeaderBackend: string(llm.Codex),
			security.HeaderSession: "session-1",
			SessionIDHeader:        "conversation-1",
			RoutingHintHeader:      "model=gpt-5.5",
		} {
			if got := header.Get(name); got != want {
				t.Errorf("upgrade header %s = %q, want %q", name, got, want)
			}
		}
		msg := fake.message(0)
		if got, want := msg.Type, eventResponseCreate; got != want {
			t.Errorf("message type = %q, want %q", got, want)
		}
		if msg.Store || !msg.Stream || msg.PreviousResponseID != "" {
			t.Errorf("store, stream, previous_response_id = %t, %t, %q; want false, true, empty", msg.Store, msg.Stream, msg.PreviousResponseID)
		}
		if got, want := resp.Text, "ok"; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
		if got, want := resp.Provenance.YahGenerationID, "gen-1"; got != want {
			t.Errorf("yah generation id = %q, want %q", got, want)
		}
		if got, want := resp.Provenance.GenerationID, "resp_1"; got != want {
			t.Errorf("generation id = %q, want %q", got, want)
		}
	})
}

func TestWebSocketDeveloperPrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, _ int, _ wireRequest) bool {
			return send(ctx, conn, textItem("ok"), completed("resp_prev"))
		}}
		c := newWSClient(t, httptest.NewTestServer(t, fake))
		req := userRequest("hello")
		for i, prompt := range []string{"initial", "initial", "updated"} {
			req.SystemPrompt = prompt
			resp, err := c.Complete(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			got := fake.message(i)
			for _, raw := range got.Input {
				item := probeEncoded(t, raw)
				if item.Role == llm.RoleUser || item.Role == "developer" {
					assertNoInputID(t, raw)
				} else if item.ID != "msg_out" {
					t.Errorf("replayed provider ID: got %q, want msg_out", item.ID)
				}
			}
			if i == 1 {
				if got.PreviousResponseID != "resp_prev" || len(got.Input) != 1 || probeEncoded(t, got.Input[0]).Role != llm.RoleUser {
					t.Errorf("continuation = %+v, want only the new user input", got)
				}
			} else if got.PreviousResponseID != "" || len(got.Input) != len(req.Messages)+1 || probeEncoded(t, got.Input[0]).Text != prompt {
				t.Errorf("full request = %+v, want current prompt and full history", got)
			}
			req.Messages = append(req.Messages, resp.Message, llm.UserMessage("again"))
		}
	})
}

func TestWebSocketContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const nativeCall = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"R\u0065ad","arguments":"{\"limit\":9007199254740993}"}`
		fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, call int, _ wireRequest) bool {
			switch call {
			case 1:
				return send(ctx, conn,
					wsEvent(eventOutputItemDone, `{"output_index":0,"item":{"type":"reasoning","id":"rs_1","encrypted_content":"enc","summary":[]}}`),
					wsEvent(eventOutputItemDone, `{"output_index":1,"item":`+nativeCall+`}`),
					completed("resp_1"),
				)
			case 3:
				return send(ctx, conn, textItem("cut"), wsEvent(eventIncomplete, `{"response":{"id":"resp_3","status":"incomplete"}}`))
			default:
				return send(ctx, conn, textItem("done"), completed("resp_n"))
			}
		}}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)

		first := userRequest("hi")
		resp, err := c.Complete(t.Context(), first)
		if err != nil {
			t.Fatalf("first Complete: %v", err)
		}
		history := append(first.Messages, resp.Message, llm.Message{
			Role:   llm.RoleTool,
			ToolID: "call_1",
			Text:   "contents",
		})

		if _, err := c.Complete(t.Context(), &llm.Request{Messages: history}); err != nil {
			t.Fatalf("continued Complete: %v", err)
		}
		continued := fake.message(1)
		if got, want := continued.PreviousResponseID, "resp_1"; got != want {
			t.Errorf("continued previous_response_id = %q, want %q", got, want)
		}
		if got, want := len(continued.Input), 1; got != want {
			t.Fatalf("continued input items = %d, want %d (only the tool output)", got, want)
		}
		if got, want := probeEncodedContent(t, continued.Input[0]), (encodedProbe{
			Type:   typeFunctionCallOutput,
			CallID: "call_1",
			Output: "contents",
		}); got != want {
			t.Errorf("continued input = %+v, want %+v", got, want)
		}

		// The continued response is the new baseline; changed tools invalidate it
		// but keep the connection.
		changed := &llm.Request{Messages: history, Tools: []llm.ToolDef{{Name: "Read", Schema: jsontext.Value(`{}`)}}}
		if _, err := c.Complete(t.Context(), changed); err != nil {
			t.Fatalf("changed Complete: %v", err)
		}
		if got := fake.message(2); got.PreviousResponseID != "" || len(got.Input) != 4 {
			t.Errorf("changed request previous_response_id, input = %q, %d; want empty, 4", got.PreviousResponseID, len(got.Input))
		} else if item := string(got.Input[2]); item != nativeCall {
			t.Errorf("replayed function call = %s, want %s", item, nativeCall)
		}

		// An incomplete response leaves no baseline.
		if _, err := c.Complete(t.Context(), changed); err != nil {
			t.Fatalf("after incomplete Complete: %v", err)
		}
		if got := fake.message(3); got.PreviousResponseID != "" || len(got.Input) != 4 {
			t.Errorf("after incomplete previous_response_id, input = %q, %d; want empty, 4", got.PreviousResponseID, len(got.Input))
		}
		if upgrades, posts := fake.counts(); upgrades != 1 || posts != 0 {
			t.Errorf("upgrades, posts = %d, %d; want 1, 0", upgrades, posts)
		}
	})
}

func TestWebSocketReconnect(t *testing.T) {
	tests := []struct {
		name       string
		closeFirst bool
		second     string
	}{
		{name: "closed while idle", closeFirst: true},
		{name: "connection limit", second: wsEvent(eventError, `{"status":400,"error":{"code":"websocket_connection_limit_reached","message":"limit"}}`)},
		{name: "previous response not found", second: wsEvent(eventError, `{"status":400,"error":{"code":"previous_response_not_found","message":"gone"}}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &wsFake{t: t}
				fake.respond = func(ctx context.Context, conn *websocket.Conn, call int, _ wireRequest) bool {
					switch {
					case call == 1:
						return send(ctx, conn, textItem("one"), completed("resp_1")) && !tt.closeFirst
					case call == 2 && tt.second != "":
						return send(ctx, conn, tt.second)
					default:
						return send(ctx, conn, textItem("two"), completed("resp_2"))
					}
				}
				srv := httptest.NewTestServer(t, fake)
				c := newWSClient(t, srv)
				first := userRequest("hi")
				resp, err := c.Complete(t.Context(), first)
				if err != nil {
					t.Fatalf("first Complete: %v", err)
				}
				synctest.Wait()
				history := append(first.Messages, resp.Message, llm.Message{Role: llm.RoleUser, Text: "again"})
				resp, err = c.Complete(t.Context(), &llm.Request{Messages: history})
				if err != nil {
					t.Fatalf("second Complete: %v", err)
				}
				if got, want := resp.Text, "two"; got != want {
					t.Errorf("text = %q, want %q", got, want)
				}
				if upgrades, posts := fake.counts(); upgrades != 2 || posts != 0 {
					t.Errorf("upgrades, posts = %d, %d; want 2, 0", upgrades, posts)
				}
				last := fake.message(fake.calls() - 1)
				if last.PreviousResponseID != "" || len(last.Input) != 3 {
					t.Errorf("reconnected previous_response_id, input = %q, %d; want empty, 3", last.PreviousResponseID, len(last.Input))
				}
			})
		})
	}
}

func TestWebSocketFallback(t *testing.T) {
	tests := []struct {
		name    string
		upgrade func(w http.ResponseWriter, r *http.Request) bool
		respond func(ctx context.Context, conn *websocket.Conn) bool
		sticky  bool
	}{
		{name: "upgrade required", upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, "no", http.StatusUpgradeRequired)
			return false
		}, sticky: true},
		{name: "method not allowed", upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, "no", http.StatusMethodNotAllowed)
			return false
		}, sticky: true},
		{name: "not found", upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, "no", http.StatusNotFound)
			return false
		}, sticky: true},
		{name: "bad gateway", upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, "no", http.StatusBadGateway)
			return false
		}},
		{name: "bad request", upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, `{"detail":"Invalid input"}`, http.StatusBadRequest)
			return false
		}},
		{name: "closed after metadata", respond: func(ctx context.Context, conn *websocket.Conn) bool {
			send(ctx, conn, turnMetadata("ts-1"))
			return false
		}},
		{name: "closed before event", respond: func(context.Context, *websocket.Conn) bool { return false }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &wsFake{t: t, upgrade: tt.upgrade,
					respond: func(ctx context.Context, conn *websocket.Conn, _ int, _ wireRequest) bool {
						return tt.respond(ctx, conn)
					},
					sse: func(w http.ResponseWriter, r *http.Request) {
						writeSSE(w, sseFrames([]string{wsEvent(eventOutputTextDelta, `{"delta":"sse"}`), textItem("sse"), completed("resp_sse")})...)
					},
				}
				srv := httptest.NewTestServer(t, fake)
				c := newWSClient(t, srv)
				var streamed strings.Builder
				resp, err := c.StreamComplete(t.Context(), userRequest("hi"), func(d string) { streamed.WriteString(d) })
				if err != nil {
					t.Fatalf("StreamComplete: %v", err)
				}
				if got, want := resp.Text+"/"+streamed.String(), "sse/sse"; got != want {
					t.Errorf("text/deltas = %q, want %q", got, want)
				}
				if upgrades, posts := fake.counts(); upgrades != 1 || posts != 1 {
					t.Errorf("first upgrades, posts = %d, %d; want 1, 1", upgrades, posts)
				}

				if _, err := c.Complete(t.Context(), userRequest("hi")); err != nil {
					t.Fatalf("suspended Complete: %v", err)
				}
				if upgrades, posts := fake.counts(); upgrades != 1 || posts != 2 {
					t.Errorf("suspended upgrades, posts = %d, %d; want 1, 2", upgrades, posts)
				}

				time.Sleep(wsEstablishmentSuspended)
				if _, err := c.Complete(t.Context(), userRequest("hi")); err != nil {
					t.Fatalf("resumed Complete: %v", err)
				}
				wantUpgrades := 2
				if tt.sticky {
					wantUpgrades = 1
				}
				if upgrades, posts := fake.counts(); upgrades != wantUpgrades || posts != 3 {
					t.Errorf("resumed upgrades, posts = %d, %d; want %d, 3", upgrades, posts, wantUpgrades)
				}
			})
		})
	}
}

func TestWebSocketOverloadBeforeOutputFallsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t,
			respond: func(ctx context.Context, conn *websocket.Conn, call int, _ wireRequest) bool {
				if call == 1 {
					return send(ctx, conn, wsEvent(eventCreated, `{"response":{"id":"r"}}`),
						wsEvent(eventFailed, `{"response":{"error":{"code":"server_is_overloaded","message":"busy"}}}`))
				}
				return send(ctx, conn, textItem("ws"), completed("resp_2"))
			},
			sse: func(w http.ResponseWriter, r *http.Request) {
				writeSSE(w, sseFrames([]string{textItem("sse"), completed("resp_sse")})...)
			},
		}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		resp, err := c.Complete(t.Context(), userRequest("hi"))
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got, want := resp.Text, "sse"; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
		resp, err = c.Complete(t.Context(), userRequest("hi"))
		if err != nil {
			t.Fatalf("second Complete: %v", err)
		}
		if got, want := resp.Text, "ws"; got != want {
			t.Errorf("second text = %q, want %q (overload must not suspend the websocket)", got, want)
		}
	})
}

func TestWebSocketLossAfterOutput(t *testing.T) {
	tests := []struct {
		name      string
		first     []string
		wantDelta string
	}{
		{"after delta", []string{
			wsEvent(eventOutputTextDelta, `{"delta":"par"}`),
			wsEvent(eventFunctionCallArgumentsDelta, `{"output_index":1,"delta":"{"}`),
		}, "par"},
		{"before delta", []string{
			wsEvent(eventCreated, `{"response":{"id":"r"}}`),
			wsEvent(eventFunctionCallArgumentsDelta, `{"output_index":1,"delta":"{"}`),
		}, "partial"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, call int, _ wireRequest) bool {
					if call == 1 {
						send(ctx, conn, tt.first...)
						return false
					}
					return send(ctx, conn,
						wsEvent(eventOutputTextDelta, `{"delta":"partial"}`),
						wsEvent(eventOutputItemDone, `{"output_index":0,"item":{"type":"message","id":"m","content":[{"type":"output_text","text":"partial"}]}}`),
						wsEvent(eventOutputItemDone, `{"output_index":1,"item":{"type":"function_call","id":"fc","call_id":"call_1","name":"Read","arguments":"{}"}}`),
						completed("resp_2"),
					)
				}}
				srv := httptest.NewTestServer(t, fake)
				c := newWSClient(t, srv)
				var deltas []string
				resp, err := c.StreamComplete(t.Context(), userRequest("hi"), func(d string) { deltas = append(deltas, d) })
				if err != nil {
					t.Fatalf("StreamComplete: %v", err)
				}
				if got, want := strings.Join(deltas, ""), tt.wantDelta; got != want {
					t.Errorf("delivered deltas = %q, want %q", got, want)
				}
				if got, want := len(resp.ToolCalls), 1; got != want {
					t.Fatalf("tool calls = %d, want %d", got, want)
				}
				if got, want := resp.ToolCalls[0].ID, "call_1"; got != want {
					t.Errorf("tool call id = %q, want %q", got, want)
				}
				if upgrades, posts := fake.counts(); upgrades != 2 || posts != 0 {
					t.Errorf("upgrades, posts = %d, %d; want 2, 0", upgrades, posts)
				}
			})
		})
	}
}

func TestWebSocketStatusErrors(t *testing.T) {
	tests := []struct {
		name      string
		event     string
		wantCalls int
		wantErr   bool
	}{
		{"retryable", wsEvent(eventError, `{"status":429,"error":{"code":"rate_limit_exceeded","message":"slow"},"headers":{"retry-after":"2"}}`), 2, false},
		{"terminal", wsEvent(eventError, `{"status":429,"error":{"code":"usage_not_included","message":"plan"}}`), 1, true},
		{"unretryable", wsEvent(eventError, `{"status":400,"error":{"code":"invalid_request","message":"bad"}}`), 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, call int, _ wireRequest) bool {
					if call == 1 {
						return send(ctx, conn, tt.event)
					}
					return send(ctx, conn, textItem("ok"), completed("resp_2"))
				}}
				srv := httptest.NewTestServer(t, fake)
				c := newWSClient(t, srv)
				_, err := c.Complete(t.Context(), userRequest("hi"))
				if got, want := err != nil, tt.wantErr; got != want {
					t.Errorf("Complete error = %v, want error %t", err, want)
				}
				if got, want := fake.calls(), tt.wantCalls; got != want {
					t.Errorf("response.create calls = %d, want %d", got, want)
				}
				if _, posts := fake.counts(); posts != 0 {
					t.Errorf("posts = %d, want 0", posts)
				}
			})
		})
	}
}

func TestWebSocketStatuslessErrorDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, _ int, _ wireRequest) bool {
			return send(ctx, conn,
				wsEvent(eventCreated, `{"response":{"id":"resp_blocked"}}`),
				wsEvent("response.frobnicate", `{"whatever":true}`),
				wsEvent(eventError, `{"error":{"code":"invalid_request_error","message":"Request blocked.","request_id":"req_1"}}`),
			)
		}}
		c := newWSClient(t, httptest.NewTestServer(t, fake))
		var log bytes.Buffer
		c.logger = slog.New(slog.NewJSONHandler(&log, nil))
		if _, err := c.Complete(t.Context(), userRequest("hi")); err == nil {
			t.Fatalf("Complete: got nil error, want blocked failure")
		}
		var record struct {
			Msg           string   `json:"msg"`
			ResponseID    string   `json:"response_id"`
			TerminalEvent string   `json:"terminal_event"`
			OtherEvents   []string `json:"other_events"`
			ErrorFields   []string `json:"error_fields"`
		}
		if err := json.Unmarshal(log.Bytes(), &record); err != nil {
			t.Fatalf("decode log %q: %v", log.String(), err)
		}
		if got, want := record.Msg, "codex: stream parse"; got != want {
			t.Errorf("log message = %q, want %q", got, want)
		}
		if got, want := record.ResponseID, "resp_blocked"; got != want {
			t.Errorf("response id = %q, want %q", got, want)
		}
		if got, want := record.TerminalEvent, eventError; got != want {
			t.Errorf("terminal event = %q, want %q", got, want)
		}
		if got, want := record.OtherEvents, []string{"response.frobnicate", eventError}; !slices.Equal(got, want) {
			t.Errorf("other events = %q, want %q", got, want)
		}
		if got, want := record.ErrorFields, []string{"code", "message", "request_id"}; !slices.Equal(got, want) {
			t.Errorf("error fields = %q, want %q", got, want)
		}
	})
}

func TestWebSocketUnauthorizedUpgrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t, upgrade: func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"code":"` + ErrorCodeCredentialsRevoked + `","message":"x"}}`))
			return false
		}}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		_, err := c.Complete(t.Context(), userRequest("hi"))
		if !errors.Is(err, ErrCredentialsRevoked) {
			t.Errorf("Complete error = %v, want %v", err, ErrCredentialsRevoked)
		}
		if upgrades, posts := fake.counts(); upgrades != 1 || posts != 0 {
			t.Errorf("upgrades, posts = %d, %d; want 1, 0", upgrades, posts)
		}
	})
}

func TestWebSocketCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, call int, _ wireRequest) bool {
			if call == 1 {
				send(ctx, conn, wsEvent(eventOutputTextDelta, `{"delta":"partial"}`))
				conn.Read(ctx)
				return false
			}
			return send(ctx, conn, textItem("ok"), completed("resp_2"))
		}}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		ctx, cancel := context.WithCancel(t.Context())
		errc := make(chan error, 1)
		go func() {
			_, err := c.StreamComplete(ctx, userRequest("hi"), func(string) { cancel() })
			errc <- err
		}()
		if err := <-errc; !errors.Is(err, context.Canceled) {
			t.Errorf("StreamComplete error = %v, want %v", err, context.Canceled)
		}
		if _, err := c.Complete(t.Context(), userRequest("hi")); err != nil {
			t.Fatalf("Complete after cancel: %v", err)
		}
		if upgrades, posts := fake.counts(); upgrades != 2 || posts != 0 {
			t.Errorf("upgrades, posts = %d, %d; want 2, 0 (a canceled connection is not reused)", upgrades, posts)
		}
	})
}

func TestWebSocketConcurrencyIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		release := make(chan struct{})
		waiting := 0
		fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, call int, msg wireRequest) bool {
			if call == 1 {
				return send(ctx, conn, textItem("one"), completed("resp_1"))
			}
			mu.Lock()
			waiting++
			if waiting == 2 {
				close(release)
			}
			mu.Unlock()
			<-release
			text := "full"
			if msg.PreviousResponseID != "" {
				text = "continued"
			}
			return send(ctx, conn, textItem(text), completed("resp_"+text))
		}}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		first := userRequest("hi")
		resp, err := c.Complete(t.Context(), first)
		if err != nil {
			t.Fatalf("first Complete: %v", err)
		}
		history := append(first.Messages, resp.Message, llm.Message{Role: llm.RoleUser, Text: "next"})

		var wg sync.WaitGroup
		texts := make([]string, 2)
		for i := range texts {
			wg.Go(func() {
				resp, err := c.Complete(t.Context(), &llm.Request{Messages: history})
				if err != nil {
					t.Errorf("concurrent Complete: %v", err)
					return
				}
				texts[i] = resp.Text
			})
		}
		wg.Wait()
		if got := strings.Join(texts, ","); got != "continued,full" && got != "full,continued" {
			t.Errorf("concurrent texts = %q, want one continued and one full", got)
		}
		if upgrades, posts := fake.counts(); upgrades != 2 || posts != 0 {
			t.Errorf("upgrades, posts = %d, %d; want 2, 0", upgrades, posts)
		}
	})
}

func turnMetadata(state string) string {
	return `{"type":"response.metadata","headers":{"x-codex-turn-state":"` + state + `"}}`
}

func TestWebSocketTurnState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, call int, _ wireRequest) bool {
			return send(ctx, conn, turnMetadata(fmt.Sprintf("ts-%d", call)), textItem("ok"), completed("resp"))
		}}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		first, second := WithTurn(t.Context()), WithTurn(t.Context())
		for _, ctx := range []context.Context{first, first, first, second, second, t.Context()} {
			if _, err := c.Complete(ctx, userRequest("hi")); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		}
		var got []string
		for i := range fake.calls() {
			got = append(got, fake.message(i).ClientMetadata[TurnStateHeader])
		}
		if want := []string{"", "ts-1", "ts-1", "", "ts-4", ""}; !slices.Equal(got, want) {
			t.Errorf("turn states = %q, want %q", got, want)
		}
		if upgrades, posts := fake.counts(); upgrades != 1 || posts != 0 {
			t.Errorf("upgrades, posts = %d, %d; want 1, 0", upgrades, posts)
		}
	})
}

func TestWebSocketTurnStateFromUpgrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t,
			upgrade: func(w http.ResponseWriter, r *http.Request) bool {
				w.Header().Set(TurnStateHeader, "ts-upgrade")
				return true
			},
			respond: func(ctx context.Context, conn *websocket.Conn, _ int, _ wireRequest) bool {
				return send(ctx, conn, turnMetadata("ts-later"), textItem("ok"), completed("resp"))
			},
		}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		ctx := WithTurn(t.Context())
		for range 2 {
			if _, err := c.Complete(ctx, userRequest("hi")); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		}
		if _, err := c.Complete(WithTurn(t.Context()), userRequest("hi")); err != nil {
			t.Fatalf("next turn Complete: %v", err)
		}
		var got []string
		for i := range fake.calls() {
			got = append(got, fake.message(i).ClientMetadata[TurnStateHeader])
		}
		if want := []string{"ts-upgrade", "ts-upgrade", ""}; !slices.Equal(got, want) {
			t.Errorf("turn states = %q, want %q", got, want)
		}
	})
}

func TestWebSocketTurnStateSurvivesFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			sseState string
			fake     *wsFake
		)
		fake = &wsFake{t: t,
			upgrade: func(w http.ResponseWriter, r *http.Request) bool {
				if got := r.Header.Get(TurnStateHeader); got != "" {
					t.Errorf("upgrade turn state = %q, want none", got)
				}
				if upgrades, _ := fake.counts(); upgrades > 1 {
					http.Error(w, "no", http.StatusBadGateway)
					return false
				}
				return true
			},
			respond: func(ctx context.Context, conn *websocket.Conn, _ int, _ wireRequest) bool {
				send(ctx, conn, turnMetadata("ts-1"), textItem("ws"), completed("resp_1"))
				return false
			},
			sse: func(w http.ResponseWriter, r *http.Request) {
				sseState = r.Header.Get(TurnStateHeader)
				writeSSE(w, sseFrames([]string{textItem("sse"), completed("resp_sse")})...)
			},
		}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		ctx := WithTurn(t.Context())
		if _, err := c.Complete(ctx, userRequest("hi")); err != nil {
			t.Fatalf("first Complete: %v", err)
		}
		synctest.Wait()
		resp, err := c.Complete(ctx, userRequest("hi"))
		if err != nil {
			t.Fatalf("fallback Complete: %v", err)
		}
		if got, want := resp.Text, "sse"; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
		if got, want := sseState, "ts-1"; got != want {
			t.Errorf("SSE turn state = %q, want %q", got, want)
		}
	})
}

func TestWebSocketStatusErrorAfterOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &wsFake{t: t, respond: func(ctx context.Context, conn *websocket.Conn, call int, _ wireRequest) bool {
			switch call {
			case 1:
				return send(ctx, conn, wsEvent(eventOutputTextDelta, `{"delta":"par"}`),
					wsEvent(eventError, `{"status":500,"error":{"code":"server_error","message":"boom"}}`))
			case 2:
				return send(ctx, conn, wsEvent(eventError, `{"status":503,"error":{"code":"server_error","message":"busy"}}`))
			default:
				return send(ctx, conn, wsEvent(eventOutputTextDelta, `{"delta":"full"}`), textItem("full"), completed("resp_3"))
			}
		}}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		var deltas []string
		resp, err := c.StreamComplete(t.Context(), userRequest("hi"), func(d string) { deltas = append(deltas, d) })
		if err != nil {
			t.Fatalf("StreamComplete: %v", err)
		}
		if got, want := strings.Join(deltas, "|"), "par"; got != want {
			t.Errorf("delivered deltas = %q, want %q", got, want)
		}
		if got, want := resp.Text, "full"; got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
		if got, want := fake.calls(), 3; got != want {
			t.Errorf("response.create calls = %d, want %d", got, want)
		}
	})
}

func TestWebSocketUpgradeRejectsUltraFast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hints []string
		fake := &wsFake{t: t,
			upgrade: func(w http.ResponseWriter, r *http.Request) bool {
				hint := r.Header.Get(RoutingHintHeader)
				hints = append(hints, hint)
				if strings.HasSuffix(hint, ";tier=ultrafast") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(`{"detail":"Unsupported service_tier: ultrafast"}`))
					return false
				}
				return true
			},
			respond: func(ctx context.Context, conn *websocket.Conn, _ int, msg wireRequest) bool {
				return send(ctx, conn, textItem(msg.ServiceTier), completed("resp"))
			},
		}
		srv := httptest.NewTestServer(t, fake)
		c := newWSClient(t, srv)
		resp, err := c.Complete(t.Context(), &llm.Request{SpeedMode: llm.UltraFast, Messages: userRequest("hi").Messages})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got, want := resp.Text, "priority"; got != want {
			t.Errorf("served tier = %q, want %q", got, want)
		}
		if want := []string{"model=gpt-5.5;tier=ultrafast", "model=gpt-5.5;tier=priority"}; !slices.Equal(hints, want) {
			t.Errorf("upgrade hints = %q, want %q", hints, want)
		}
		if _, posts := fake.counts(); posts != 0 {
			t.Errorf("posts = %d, want 0", posts)
		}
	})
}
