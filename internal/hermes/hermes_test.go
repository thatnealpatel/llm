package hermes

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/net/websocket"
)

const chatUUID = "01a0c545-f3c7-704b-94b9-a341b126255c"

type chatScript struct {
	result    string
	errorCode string
	silent    bool
	rawAck    string
	received  chan string
}

func chatProxy(t *testing.T, script *chatScript) (*http.Client, string) {
	t.Helper()
	socket := websocket.Server{Handler: func(conn *websocket.Conn) {
		for _, frame := range []map[string]any{
			{"type": "status", "working": false},
			{"type": "record", "cursor": 1, "html": "<p>history</p>"},
			{"type": "reset"},
		} {
			if err := Frame.Send(conn, frame); err != nil {
				t.Errorf("send %v: %v", frame["type"], err)
				return
			}
		}
		var body string
		if err := websocket.Message.Receive(conn, &body); err != nil {
			t.Errorf("receive chat message: %v", err)
			return
		}
		script.received <- body
		if script.silent {
			return
		}
		if script.rawAck != "" {
			if err := websocket.Message.Send(conn, script.rawAck); err != nil {
				t.Errorf("send acknowledgement: %v", err)
			}
			return
		}
		frame := map[string]any{"type": "submit"}
		if script.errorCode != "" {
			frame["error"] = script.errorCode
		} else {
			frame["result"] = script.result
		}
		if err := Frame.Send(conn, frame); err != nil {
			t.Errorf("send submit: %v", err)
		}
	}}
	mux := http.NewServeMux()
	mux.Handle("/yetwork/sessions/"+chatUUID+"/chat", socket)
	server := httptest.NewTestServer(t, mux)
	return server.Client(), strings.TrimPrefix(server.URL, "http://")
}

func TestChatAcknowledgements(t *testing.T) {
	tests := []struct {
		name      string
		result    string
		errorCode string
		wantCode  string
	}{
		{name: "Accepted", result: "accepted"},
		{name: "Queued", result: "queued"},
		{
			name:      "Rejected",
			errorCode: "busy",
			wantCode:  "busy",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := &chatScript{
				result:    tt.result,
				errorCode: tt.errorCode,
				received:  make(chan string, 1),
			}
			client, proxy := chatProxy(t, script)
			err := NewChatter(client, proxy).Chat(t.Context(), chatUUID, "hello world")
			if got, want := <-script.received, `{"text":"hello world"}`; got != want {
				t.Errorf("payload = %q, want %q", got, want)
			}
			if tt.wantCode != "" {
				var rejected *SubmitError
				if !errors.As(err, &rejected) || rejected.Code != tt.wantCode {
					t.Fatalf("error = %v, want submission rejected %q", err, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Errorf("Chat: %v", err)
			}
		})
	}
}

func TestDialChatInjectedTransportCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	client := server.Client()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := dialChat(ctx, client, strings.TrimPrefix(server.URL, "http://"), chatUUID)
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want %v", err, context.Canceled)
	}
}

func TestDialChatDefaultTransportCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := dialChat(ctx, http.DefaultClient, "example.invalid:80", chatUUID); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want %v", err, context.Canceled)
	}
}

func TestChatIndeterminateWithoutAcknowledgement(t *testing.T) {
	script := &chatScript{silent: true, received: make(chan string, 1)}
	client, proxy := chatProxy(t, script)
	if err := NewChatter(client, proxy).Chat(t.Context(), chatUUID, "hello"); !errors.Is(err, ErrIndeterminate) {
		t.Errorf("error = %v, want %v", err, ErrIndeterminate)
	}
	if got, want := <-script.received, `{"text":"hello"}`; got != want {
		t.Errorf("payload = %q, want %q", got, want)
	}
}

func TestChatAmbiguousAcknowledgement(t *testing.T) {
	script := &chatScript{rawAck: `{"type":"submit","result":"busy","result":"accepted"}`, received: make(chan string, 1)}
	client, proxy := chatProxy(t, script)
	if err := NewChatter(client, proxy).Chat(t.Context(), chatUUID, "hello"); !errors.Is(err, ErrIndeterminate) || !errors.Is(err, jsontext.ErrDuplicateName) {
		t.Errorf("Chat = %v, want indeterminate due to duplicate name", err)
	}
}
