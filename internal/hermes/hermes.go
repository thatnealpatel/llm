// Package hermes submits chat messages to live sessions through the proxy.
package hermes

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/websocket"
	"patel.codes/llm/internal/store"
)

const chatTimeout = 30 * time.Second

// ErrIndeterminate reports a connection that failed after the message
// was sent but before the acknowledgement.
var ErrIndeterminate = errors.New("submission outcome is indeterminate")

// SubmitError reports a rejected submission code.
type SubmitError struct {
	Code string
}

func (e *SubmitError) Error() string { return "submission rejected: " + e.Code }

// Chatter submits messages through a proxy.
type Chatter struct {
	client *http.Client
	proxy  string
}

func NewChatter(client *http.Client, proxy string) *Chatter {
	return &Chatter{client: client, proxy: proxy}
}

// Chat submits text to the live session and waits for its acknowledgement.
func (c *Chatter) Chat(ctx context.Context, session, text string) error {
	if err := store.ValidateSessionID(session); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, chatTimeout)
	defer cancel()
	socket, err := dialChat(ctx, c.client, c.proxy, session)
	if err != nil {
		return err
	}
	defer socket.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			socket.Close()
		case <-done:
		}
	}()
	if err := Frame.Send(socket, chatRequest{Text: text}); err != nil {
		return fmt.Errorf("send chat message: %w", err)
	}
	return awaitSubmit(socket)
}

// Frame encodes one chat message per WebSocket text frame.
var Frame = websocket.Codec{
	Marshal: func(v any) ([]byte, byte, error) {
		b, err := json.Marshal(v)
		return b, websocket.TextFrame, err
	},
	Unmarshal: func(b []byte, _ byte, v any) error {
		return json.Unmarshal(b, v)
	},
}

type chatRequest struct {
	Text string `json:"text"`
}

type chatResponse struct {
	Type   string `json:"type"`
	Result string `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

func dialChat(ctx context.Context, client *http.Client, proxy, session string) (*websocket.Conn, error) {
	target, err := url.JoinPath("ws://"+proxy, "yetwork", "sessions", session, "chat")
	if err != nil {
		return nil, fmt.Errorf("build chat websocket URL: %w", err)
	}
	config, err := websocket.NewConfig(target, "http://"+proxy+"/")
	if err != nil {
		return nil, fmt.Errorf("build chat websocket: %w", err)
	}
	if transport, ok := client.Transport.(*http.Transport); ok && transport.DialContext != nil {
		conn, err := transport.DialContext(ctx, "tcp", proxy)
		if err != nil {
			return nil, fmt.Errorf("dial brokered chat websocket: %w", err)
		}
		return newWebsocketClient(ctx, config, conn)
	}
	socket, err := config.DialContext(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return nil, fmt.Errorf("dial brokered chat websocket: %w", err)
	}
	return socket, nil
}

func newWebsocketClient(ctx context.Context, config *websocket.Config, conn net.Conn) (*websocket.Conn, error) {
	type result struct {
		socket *websocket.Conn
		err    error
	}
	done := make(chan result, 1)
	go func() {
		socket, err := websocket.NewClient(config, conn)
		done <- result{socket: socket, err: err}
	}()
	select {
	case result := <-done:
		if result.err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("dial brokered chat websocket: %w", result.err)
		}
		return result.socket, nil
	case <-ctx.Done():
		_ = conn.Close()
		<-done
		return nil, fmt.Errorf("dial brokered chat websocket: %w", ctx.Err())
	}
}

func awaitSubmit(socket *websocket.Conn) error {
	for {
		var response chatResponse
		if err := Frame.Receive(socket, &response); err != nil {
			return fmt.Errorf("%w: read submission acknowledgement: %w", ErrIndeterminate, err)
		}
		if response.Type != "submit" {
			continue
		}
		if response.Error != "" {
			return &SubmitError{Code: response.Error}
		}
		if response.Result != "accepted" && response.Result != "queued" {
			return &SubmitError{Code: response.Result}
		}
		return nil
	}
}
