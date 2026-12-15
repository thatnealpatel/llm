package proxy

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestNotify(t *testing.T) {
	const (
		chatID int64 = -1001234567890
		text         = "  **ready** ✓\nnext  "
	)
	for _, tt := range []struct {
		name     string
		session  string
		hostname string
		status   int
		markdown string
	}{
		{
			name: "with session", session: testUUIDA, hostname: "machine-a.tail1234.ts.net",
			status:   http.StatusNoContent,
			markdown: text + "\n\n[http://machine-a:10042/yah/chat](http://machine-a.tail1234.ts.net:10042/yah/chat)",
		},
		{
			name: "without session", hostname: "machine-a",
			status: http.StatusNoContent, markdown: text,
		},
		{
			name: "unknown session", session: "unknown", hostname: "machine-a.tail1234.ts.net",
			status: http.StatusNotFound,
		},
		{
			name: "wrong host", session: testUUIDA, hostname: "machine-a-other.tail1234.ts.net",
			status: http.StatusForbidden,
		},
		{
			name: "single-label host with session", session: testUUIDA, hostname: "machine-a",
			status: http.StatusServiceUnavailable,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			telegram := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.RequestURI() != "/bot123:test-token/sendRichMessage" {
					t.Errorf("Telegram request = %s %s, want POST /bot123:test-token/sendRichMessage", r.Method, r.URL.RequestURI())
				}
				if got, want := r.Header.Get("Content-Type"), "application/json"; got != want {
					t.Errorf("Telegram Content-Type = %q, want %q", got, want)
				}
				var payload struct {
					ChatID      int64 `json:"chat_id"`
					RichMessage struct {
						Markdown string `json:"markdown"`
					} `json:"rich_message"`
				}
				if err := json.UnmarshalRead(r.Body, &payload); err != nil {
					t.Errorf("decode Telegram request: %v", err)
				}
				if got, want := payload.ChatID, chatID; got != want {
					t.Errorf("Telegram chat_id = %d, want %d", got, want)
				}
				if got, want := payload.RichMessage.Markdown, tt.markdown; got != want {
					t.Errorf("Telegram markdown = %q, want %q", got, want)
				}
				io.WriteString(w, `{"ok":true}`)
			}))
			p, err := newConfiguredProxy(discardLogger(), "", "", nil, proxyTestClient(telegram.Client()), &security.ProxyConfig{TelegramChatID: chatID})
			if err != nil {
				t.Fatalf("new proxy: %v", err)
			}
			p.telegramToken = "123:test-token"
			p.sessions.registry.upsert(sessionEntry{
				UUID:    testUUIDA,
				Machine: "machine-a",
				Address: "100.64.0.8",
				Port:    10042,
			})

			request := map[string]string{"text": text}
			if tt.session != "" {
				request["session"] = tt.session
			}
			body, err := json.Marshal(request)
			if err != nil {
				t.Fatalf("encode notification: %v", err)
			}
			rec := httptest.NewRecorder()
			p.servePeer(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/notify", bytes.NewReader(body)), tt.hostname)
			if got, want := rec.Code, tt.status; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			var wantCalls int32
			if tt.status == http.StatusNoContent {
				wantCalls = 1
			}
			if got := calls.Load(); got != wantCalls {
				t.Errorf("Telegram calls = %d, want %d", got, wantCalls)
			}
		})
	}
}
