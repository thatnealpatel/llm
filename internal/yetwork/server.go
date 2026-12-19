package yetwork

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"tailscale.com/client/local"

	"patel.codes/llm/internal/machine"
	"patel.codes/llm/internal/security"
)

// YetworkServer serves separate trusted
// and untrusted routes on the fixed
// security ports.
type YetworkServer struct {
	TrustedMux   *http.ServeMux
	UntrustedMux *http.ServeMux

	host netip.Addr

	trusted   http.Server
	untrusted http.Server
}

// NewYetworkServer resolves the local
// tailnet address and constructs the
// paired server. Net/http may invoke
// health concurrently, so health must
// be safe for concurrent calls.
func NewYetworkServer(
	ctx context.Context,
	client *local.Client,
	terminate func(),
	errorLog *log.Logger,
	health func() map[string]string,
) (*YetworkServer, error) {
	host, _, err := security.Self(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("resolve tailscale address: %w", err)
	}
	s := newYetworkServer(host, terminate, errorLog)
	installStatus(s.UntrustedMux, health)
	return s, nil
}

func installStatus(mux *http.ServeMux, health func() map[string]string) {
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		info := ServerInfo{Version: security.BuildVersion(), Health: health()}
		utilization, err := machine.Snapshot()
		if err != nil {
			http.Error(w, "read system utilization", http.StatusInternalServerError)
			return
		}
		info.Util = utilization
		w.Header().Set("Content-Type", "application/json")
		if err := json.MarshalWrite(w, info); err != nil {
			http.Error(w, "encode server info", http.StatusInternalServerError)
		}
	})
}

func newYetworkServer(host netip.Addr, terminate func(), errorLog *log.Logger) *YetworkServer {
	trustedMux := http.NewServeMux()
	untrustedMux := http.NewServeMux()
	s := &YetworkServer{
		TrustedMux:   trustedMux,
		UntrustedMux: untrustedMux,
		host:         host,
		trusted:      http.Server{Handler: trustedMux, ErrorLog: errorLog},
		untrusted:    http.Server{Handler: untrustedMux, ErrorLog: errorLog},
	}
	s.TrustedMux.HandleFunc("POST /term", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"terminated": true})
		terminate()
	})
	return s
}

// ServerInfo describes a service and the
// machine running it.
type ServerInfo struct {
	Version string              `json:"version"`
	Health  map[string]string   `json:"health"`
	Util    machine.Utilization `json:"util"`
}

// GuardUntrusted requires a named tailnet peer on the
// untrusted listener. Handlers can retrieve the authenticated
// name with [PeerFQDN] and apply their own authorization.
// Call before Serve.
func (s *YetworkServer) GuardUntrusted(peers *local.Client) {
	s.untrusted.Handler = RequirePeer(peers, s.UntrustedMux)
}

// RequirePeer rejects unknown and unnamed callers and records the
// authenticated tailnet name for PeerFQDN.
func RequirePeer(peers *local.Client, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		name, err := security.WhoisFQDN(ctx, peers, r.RemoteAddr)
		cancel()
		if err != nil {
			http.Error(w, "peer identity unavailable", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerFQDNKey{}, name)))
	})
}

// UntrustedHandler returns the handler the untrusted listener serves.
func (s *YetworkServer) UntrustedHandler() http.Handler { return s.untrusted.Handler }

type peerFQDNKey struct{}

// PeerFQDN returns the tailnet node name, without
// its trailing dot, that the untrusted peer gate
// authenticated for the request carrying ctx. It
// reports false outside the gate.
func PeerFQDN(ctx context.Context) (string, bool) {
	name, ok := ctx.Value(peerFQDNKey{}).(string)
	return name, ok && name != ""
}

// Serve listens on the fixed trusted and untrusted ports
// until cancellation or failure. It may be called once.
func (s *YetworkServer) Serve(ctx context.Context) error {
	host := s.host.String()
	trustedAddress := net.JoinHostPort(host, strconv.Itoa(security.TrustedPort))
	untrustedAddress := net.JoinHostPort(host, strconv.Itoa(security.UntrustedPort))

	var listenConfig net.ListenConfig
	trustedListener, err := listenConfig.Listen(ctx, "tcp", trustedAddress)
	if err != nil {
		return fmt.Errorf("listen trusted %s: %w", trustedAddress, err)
	}
	untrustedListener, err := listenConfig.Listen(ctx, "tcp", untrustedAddress)
	if err != nil {
		return errors.Join(fmt.Errorf("listen untrusted %s: %w", untrustedAddress, err), trustedListener.Close())
	}

	requestCtx, cancelRequests := context.WithCancel(ctx)
	defer cancelRequests()
	s.trusted.BaseContext = func(net.Listener) context.Context { return requestCtx }
	s.untrusted.BaseContext = func(net.Listener) context.Context { return requestCtx }

	serveResults := make(chan error, 2)
	go func() {
		err := s.trusted.Serve(trustedListener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		} else if err != nil {
			err = fmt.Errorf("serve trusted: %w", err)
		}
		serveResults <- err
	}()
	go func() {
		err := s.untrusted.Serve(untrustedListener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		} else if err != nil {
			err = fmt.Errorf("serve untrusted: %w", err)
		}
		serveResults <- err
	}()

	var serveErrors [2]error
	serveCount := 0
	select {
	case serveErrors[0] = <-serveResults:
		serveCount = 1
	case <-ctx.Done():
	}
	cancelRequests()

	shutdownCtx, stopShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopShutdown()
	shutdownResults := make(chan error, 2)
	go func() {
		err := s.trusted.Shutdown(shutdownCtx)
		if err != nil {
			closeErr := s.trusted.Close()
			if closeErr != nil {
				closeErr = fmt.Errorf("close trusted: %w", closeErr)
			}
			err = errors.Join(fmt.Errorf("shutdown trusted: %w", err), closeErr)
		}
		shutdownResults <- err
	}()
	go func() {
		err := s.untrusted.Shutdown(shutdownCtx)
		if err != nil {
			closeErr := s.untrusted.Close()
			if closeErr != nil {
				closeErr = fmt.Errorf("close untrusted: %w", closeErr)
			}
			err = errors.Join(fmt.Errorf("shutdown untrusted: %w", err), closeErr)
		}
		shutdownResults <- err
	}()

	var shutdownErrors [2]error
	shutdownErrors[0] = <-shutdownResults
	shutdownErrors[1] = <-shutdownResults
	for serveCount < len(serveErrors) {
		serveErrors[serveCount] = <-serveResults
		serveCount++
	}
	return errors.Join(serveErrors[0], serveErrors[1], shutdownErrors[0], shutdownErrors[1])
}
