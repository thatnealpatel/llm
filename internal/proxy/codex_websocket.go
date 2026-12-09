package proxy

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"uuid"

	"github.com/coder/websocket"

	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

const (
	codexWebSocketUpstream    = "wss://chatgpt.com/backend-api/codex/responses"
	codexWebSocketBeta        = "responses_websockets=2026-02-06"
	codexWebSocketDialTimeout = 15 * time.Second
)

var errCodexWebSocketBusy = errors.New("codex websocket: response.create while a response is in flight")

func isWebSocketUpgrade(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// serveCodexWebSocket pairs one client Responses WebSocket with one
// upstream connection, so connection-local continuation stays coherent.
// Each response.create is admitted, accounted, and journaled like one HTTP
// inference. #1446
func (p *proxy) serveCodexWebSocket(w http.ResponseWriter, r *http.Request, peer string) {
	session := r.Header.Get(security.HeaderSession)
	if _, err := uuid.Parse(session); err != nil {
		session = "untagged:" + peer
	}
	auth := p.codexAuthForPeer(peer)
	if auth == nil {
		http.Error(w, "codex backend not configured", http.StatusServiceUnavailable)
		return
	}
	started := time.Now()
	upstream, resp, err := p.dialCodexWebSocket(r.Context(), auth, r.Header)
	if err != nil {
		if errors.Is(err, codex.ErrCredentialsRevoked) {
			p.writeCodexAuthError(w, codex.ErrorCodeCredentialsRevoked)
			return
		}
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		p.logger.Warn("codex websocket dial failed",
			"peer", peer, "session", session, "status", status,
			"dur", time.Since(started), "err", err)
		switch {
		case errors.Is(err, codex.ErrCredentialsMissing):
			p.writeCodexAuthError(w, codex.ErrorCodeCredentialsMissing)
		case errors.Is(err, codex.ErrAuthorizationRejectedAfterRefresh):
			p.writeCodexAuthError(w, codex.ErrorCodeAuthorizationRejectedAfterRefresh)
		case status >= http.StatusBadRequest:
			w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
			w.WriteHeader(status)
			io.Copy(w, resp.Body)
		default:
			http.Error(w, "codex upstream error", http.StatusBadGateway)
		}
		return
	}
	upstream.SetReadLimit(codex.MaxWebSocketMessage)
	if state := resp.Header.Get(codex.TurnStateHeader); state != "" {
		w.Header().Set(codex.TurnStateHeader, state)
	}
	client, err := websocket.Accept(w, r, nil)
	if err != nil {
		upstream.CloseNow()
		p.logger.Warn("codex websocket accept failed", "peer", peer, "session", session, "err", err)
		return
	}
	client.SetReadLimit(security.MaxBuildBody)
	p.logger.Debug("codex websocket open",
		"peer", peer, "session", session, "dial_ms", time.Since(started).Milliseconds(),
		"provider_request_id", upstreamRequestID(resp.Header))

	relay := &codexWebSocketRelay{
		p:        p,
		client:   client,
		upstream: upstream,
		peer:     peer,
		session:  session,
	}
	relay.run(r.Context())
	p.logger.Info("codex websocket close",
		"peer", peer, "session", session, "responses", relay.responses,
		"dur", time.Since(started), "client_close", websocket.CloseStatus(relay.clientErr),
		"upstream_close", websocket.CloseStatus(relay.upstreamErr), "upstream_err", relay.upstreamErr)
}

func (p *proxy) dialCodexWebSocket(ctx context.Context, auth *codex.Auth, client http.Header) (*websocket.Conn, *http.Response, error) {
	for refreshed := false; ; refreshed = true {
		token, err := auth.AccessToken(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("codex access token: %w", err)
		}
		header := http.Header{}
		header.Set("User-Agent", yetwork.UserAgent)
		header.Set("Authorization", "Bearer "+token)
		if id := auth.AccountID(); id != "" {
			header.Set("ChatGPT-Account-ID", id)
		}
		if conversation := client.Get(codex.SessionIDHeader); conversation != "" {
			header.Set(codex.SessionIDHeader, conversation)
		}
		if hint := client.Get(codex.RoutingHintHeader); hint != "" {
			header.Set(codex.RoutingHintHeader, hint)
		}
		header.Set("originator", codexOriginator)
		header.Set("OpenAI-Beta", codexWebSocketBeta)
		dialCtx, cancel := context.WithTimeout(ctx, codexWebSocketDialTimeout)
		conn, resp, err := websocket.Dial(dialCtx, codexWebSocketUpstream, &websocket.DialOptions{
			HTTPClient:      p.client,
			HTTPHeader:      header,
			CompressionMode: websocket.CompressionContextTakeover,
		})
		cancel()
		if resp == nil || resp.StatusCode != http.StatusUnauthorized {
			return conn, resp, err
		}
		if refreshed {
			return nil, resp, codex.ErrAuthorizationRejectedAfterRefresh
		}
		if err := auth.Refresh(ctx); err != nil {
			return nil, nil, err
		}
	}
}

func (p *proxy) admitCodexResponse(ctx context.Context, peer string) (func(), error) {
	var ownership *codexPacingOwnership
	if ticket := p.codexPacingForPeer(peer).offer(); ticket != nil {
		permit, err := ticket.reserve(ctx, p.notifyCodexPacing)
		if err != nil {
			return nil, err
		}
		ownership = &codexPacingOwnership{ticket: ticket, permit: permit}
	}
	defer ownership.complete()
	select {
	case p.inference <- struct{}{}:
		return sync.OnceFunc(p.releaseInference), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type codexWebSocketRelay struct {
	p        *proxy
	client   *websocket.Conn
	upstream *websocket.Conn
	peer     string
	session  string

	mu          sync.Mutex
	active      *codexWebSocketResponse
	responses   int
	clientErr   error
	upstreamErr error
}

type codexWebSocketResponse struct {
	meta       relayMeta
	idx        int
	release    func()
	dispatched time.Time
	firstEvent *time.Time
	events     int
	bytes      int64
}

func (r *codexWebSocketRelay) run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.pumpUpstream(ctx)
	}()
	err := r.pumpClient(ctx)
	r.mu.Lock()
	r.clientErr = err
	r.mu.Unlock()
	cancel()
	r.upstream.CloseNow()
	<-done
	r.client.CloseNow()

	r.mu.Lock()
	active, upstreamErr := r.active, r.upstreamErr
	r.active = nil
	r.mu.Unlock()
	if active == nil {
		return
	}
	if upstreamErr != nil {
		r.finish(active, http.StatusOK, "", "", upstreamErr)
		return
	}
	r.finish(active, 0, "canceled", "", nil)
}

func (r *codexWebSocketRelay) pumpClient(ctx context.Context) error {
	for {
		typ, data, err := r.client.Read(ctx)
		if err != nil {
			return err
		}
		if err := r.dispatch(ctx, typ, data); err != nil {
			return err
		}
	}
}

func (r *codexWebSocketRelay) dispatch(ctx context.Context, typ websocket.MessageType, data []byte) error {
	var head struct {
		Type  string `json:"type"`
		Model string `json:"model"`
	}
	if typ != websocket.MessageText || json.Unmarshal(data, &head) != nil || head.Type == "" {
		r.client.Close(websocket.StatusPolicyViolation, "expected a valid JSON event with a type")
		return errors.New("codex websocket: invalid client event")
	}
	if head.Type != "response.create" {
		return r.writeUpstream(ctx, typ, data)
	}
	r.mu.Lock()
	busy := r.active != nil
	r.mu.Unlock()
	if busy {
		r.client.Close(websocket.StatusPolicyViolation, "one response at a time")
		return errCodexWebSocketBusy
	}

	obs := r.p.journal.begin(time.Now(), r.peer, r.session, string(llm.Codex), len(data))
	obs.setModel(head.Model)
	obs.setTransport("websocket")
	idx := obs.beginAttempt(time.Now())
	release, err := r.p.admitCodexResponse(ctx, r.peer)
	if err != nil {
		obs.finalizeAttempt(idx, dispositionFinal, "canceled")
		obs.emit(time.Now(), 0)
		return err
	}
	dispatched := time.Now()
	obs.stampDispatch(idx, dispatched)
	active := &codexWebSocketResponse{
		meta: relayMeta{
			peer:    r.peer,
			session: r.session,
			backend: string(llm.Codex),
			obs:     obs,
		},
		idx:        idx,
		release:    release,
		dispatched: dispatched,
	}
	r.mu.Lock()
	r.active = active
	r.responses++
	r.mu.Unlock()
	r.p.logger.Debug("codex attempt dispatch",
		"transport", "websocket", "attempt", idx+1,
		"queue_ms", dispatched.Sub(obs.attemptStarts[idx]).Milliseconds())

	generation, _ := json.Marshal(map[string]string{"type": codex.GenerationEvent, "id": obs.attempts[idx].UUID})
	if err := r.client.Write(ctx, websocket.MessageText, generation); err != nil {
		return err
	}
	return r.writeUpstream(ctx, typ, data)
}

func (r *codexWebSocketRelay) writeUpstream(ctx context.Context, typ websocket.MessageType, data []byte) error {
	if err := r.upstream.Write(ctx, typ, data); err != nil {
		r.failUpstream(ctx, err)
		return err
	}
	return nil
}

func (r *codexWebSocketRelay) failUpstream(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	if r.upstreamErr == nil {
		r.upstreamErr = err
	}
	r.mu.Unlock()
}

func (r *codexWebSocketRelay) pumpUpstream(ctx context.Context) {
	for {
		typ, data, err := r.upstream.Read(ctx)
		if err != nil {
			r.failUpstream(ctx, err)
			if code := websocket.CloseStatus(err); code != -1 {
				r.client.Close(code, "upstream closed")
			} else {
				r.client.CloseNow()
			}
			return
		}
		var event struct {
			Type       string `json:"type"`
			Status     int    `json:"status"`
			StatusCode int    `json:"status_code"`
		}
		json.Unmarshal(data, &event)

		r.mu.Lock()
		active := r.active
		terminal := active != nil && (codexTerminalEvent(event.Type) || event.Type == "" && codexErrorCode(data) != "")
		if terminal {
			r.active = nil
		}
		r.mu.Unlock()
		if active != nil {
			active.observe(r.p, event.Type, data)
		}

		status := http.StatusOK
		if event.Type == "error" {
			status = event.Status
			if status == 0 {
				status = event.StatusCode
			}
			if status == 0 {
				status = http.StatusOK
			}
		}
		writeErr := r.client.Write(ctx, typ, data)
		if terminal {
			errClass := ""
			if status == http.StatusUnauthorized {
				errClass = "auth"
			} else if event.Type != "response.completed" && event.Type != "response.incomplete" {
				errClass = cmp.Or(codexErrorCode(data), "error")
			}
			r.finish(active, status, errClass, event.Type, writeErr)
		}
		if writeErr != nil {
			r.client.CloseNow()
			return
		}
	}
}

func codexTerminalEvent(event string) bool {
	switch event {
	case "response.completed", "response.incomplete", "response.failed", "error":
		return true
	}
	return false
}

func (a *codexWebSocketResponse) observe(p *proxy, event string, data []byte) {
	now := time.Now()
	if a.firstEvent == nil {
		a.firstEvent = &now
		a.meta.obs.stampHeaders(a.idx, now, http.StatusOK, "")
	}
	a.events++
	a.bytes += int64(len(data))
	p.extractCodexUsage(data, a.meta)
	if isOutputEvent(event, data, a.meta.backend) {
		a.meta.obs.stampFirstOutput(now)
	}
}

func (r *codexWebSocketRelay) finish(a *codexWebSocketResponse, status int, errClass, terminal string, relayErr error) {
	a.release()
	obs := a.meta.obs
	obs.attempts[a.idx].Status = status
	obs.finalizeAttempt(a.idx, dispositionFinal, errClass)
	obs.setRelayErr(relayErr)
	now := time.Now()
	obs.emit(now, status)

	level := slog.LevelDebug
	if relayErr != nil {
		level = slog.LevelError
	}
	attrs := []any{
		"transport", "websocket",
		"status", status,
		"bytes", a.bytes,
		"events", a.events,
		"terminal_event", terminal,
		"dur", now.Sub(a.dispatched),
		"err", relayErr,
		"uuid", obs.attempts[a.idx].UUID,
		"backend", a.meta.backend,
		"model", obs.model,
		"first_event_ms", millisAttr(a.dispatched, a.firstEvent),
		"first_output_ms", millisAttr(a.dispatched, obs.firstOutput),
	}
	if strings.HasPrefix(a.meta.session, "untagged:") {
		attrs = append(attrs, "peer", a.meta.peer)
	} else {
		attrs = append(attrs, "session", a.meta.session)
	}
	r.p.logger.Log(context.Background(), level, "relay complete", attrs...)
}
