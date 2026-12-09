package yetwork

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	_ "net/http/pprof"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"patel.codes/llm/internal/security"
)

const sessionRegistrationTimeout = 5 * time.Second

var (
	errSessionPortsExhausted = errors.New("session ports exhausted")
	errSessionRegistration   = errors.New("session registration failed")
	errSessionServerStopped  = errors.New("session server stopped during startup")
)

// Status is one coherent snapshot of a
// session worker's lifecycle.
type Status struct {
	Working        bool   `json:"working"`
	PendingWork    bool   `json:"pending_work"`
	Terminal       bool   `json:"terminal"`
	TurnsCompleted uint64 `json:"turns_completed"`
}

// Worker reports the lifecycle state
// exposed by a session server.
type Worker interface {
	Status(context.Context) (Status, error)
	Terminate()
}

type SessionStarter struct {
	client    *http.Client
	proxyAddr string
}

// NewSessionHTTPClient returns a client
// that rejects registration redirects.
// Request contexts bound registration
// timeouts.
func NewSessionHTTPClient() *http.Client {
	return &http.Client{
		Transport:     http.DefaultTransport,
		CheckRedirect: RejectRedirect,
	}
}

// NewSessionStarter builds a starter that can register with proxyAddr.
func NewSessionStarter(client *http.Client, proxyAddr string) *SessionStarter {
	return &SessionStarter{
		client:    client,
		proxyAddr: proxyAddr,
	}
}

type SessionServer struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
	port   int
}

// Port reports the tailnet port reserved for this session.
func (s *SessionServer) Port() int { return s.port }

// Stop shuts down the session server and
// reports whether it stopped cleanly.
func (s *SessionServer) Stop() error {
	s.cancel()
	<-s.done
	return s.err
}

// Start serves direct session routes and registers with the proxy.
func (s *SessionStarter) Start(ctx context.Context, ip netip.Addr, uuid string, wkr Worker, chat http.Handler) (*SessionServer, error) {
	listener, port, err := s.listen(ctx, ip)
	if err != nil {
		return nil, err
	}

	return s.start(ctx, listener, port, uuid, wkr, chat)
}

func (s *SessionStarter) start(ctx context.Context, listener net.Listener, port int, uuid string, wkr Worker, chat http.Handler) (*SessionServer, error) {
	serverCtx, cancel := context.WithCancel(ctx)
	httpServer := &http.Server{
		Handler:     SessionMux(uuid, wkr, chat),
		BaseContext: func(net.Listener) context.Context { return serverCtx },
	}
	server := &SessionServer{
		cancel: cancel,
		done:   make(chan struct{}),
		port:   port,
	}
	go func() {
		defer close(server.done)
		serveResult := make(chan error, 1)
		go func() { serveResult <- httpServer.Serve(listener) }()
		select {
		case err := <-serveResult:
			if !errors.Is(err, http.ErrServerClosed) {
				server.err = err
			}
			return
		case <-serverCtx.Done():
		}

		shutdownCtx, stopShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopShutdown()
		shutdownErr := httpServer.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			shutdownErr = errors.Join(shutdownErr, httpServer.Close())
		}
		err := <-serveResult
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		server.err = errors.Join(shutdownErr, err)
	}()

	select {
	case <-server.done:
		cancel()
		return nil, errors.Join(errSessionServerStopped, server.err)
	default:
	}

	if err := s.register(ctx, uuid, port); err != nil {
		cancel()
		<-server.done
		return nil, errors.Join(err, server.err)
	}
	select {
	case <-server.done:
		cancel()
		return nil, errors.Join(errSessionServerStopped, server.err)
	default:
	}
	return server, nil
}

func (s *SessionStarter) listen(ctx context.Context, ip netip.Addr) (net.Listener, int, error) {
	var listenConfig net.ListenConfig
	for port := security.SessionPortMin; port <= security.SessionPortMax; port++ {
		addr := net.JoinHostPort(ip.String(), strconv.Itoa(port))
		ln, err := listenConfig.Listen(ctx, "tcp", addr)
		if err == nil {
			return ln, port, nil
		}
	}
	return nil, 0, fmt.Errorf("bind %s ports %d-%d: %w", ip, security.SessionPortMin, security.SessionPortMax, errSessionPortsExhausted)
}

func (s *SessionStarter) register(ctx context.Context, sessionID string, port int) error {
	body, err := json.Marshal(struct {
		UUID string `json:"uuid"`
		Port int    `json:"port"`
	}{
		UUID: sessionID,
		Port: port,
	})
	if err != nil {
		return fmt.Errorf("encode session registration: %w", errors.Join(errSessionRegistration, err))
	}
	ctx, cancel := context.WithTimeout(ctx, sessionRegistrationTimeout)
	defer cancel()
	target := (&url.URL{
		Scheme: "http",
		Host:   s.proxyAddr,
		Path:   "/yetwork/peers",
	}).String()
	req, err := NewRequest(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build session registration: %w", errors.Join(errSessionRegistration, err))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("send session registration: %w", errors.Join(errSessionRegistration, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("session registration status %d: %w", resp.StatusCode, errSessionRegistration)
	}
	return nil
}

// SessionMux returns the direct listener routes for one session.
func SessionMux(uuid string, wkr Worker, chat http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/debug/pprof/", http.DefaultServeMux)
	version := security.BuildVersion()
	mux.HandleFunc("/yetwork/version", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Version string `json:"version"`
			UUID    string `json:"uuid"`
		}{Version: version, UUID: uuid})
	})
	mux.HandleFunc("/yetwork/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		status, err := wkr.Status(r.Context())
		if err != nil {
			http.Error(w, "status unavailable", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})
	mux.HandleFunc("/yetwork/term", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		wkr.Terminate()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/yah/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		chat.ServeHTTP(w, r)
	})
	return mux
}
