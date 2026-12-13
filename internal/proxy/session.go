package proxy

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"uuid"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

const (
	sessionProbeInterval = 30 * time.Second
	sessionProbeTimeout  = 5 * time.Second
)

var errInvalidSessionProbe = errors.New("invalid session probe")

// VersionResponse is returned by a
// session's version endpoint.
type VersionResponse struct {
	Version string `json:"version"`
	UUID    string `json:"uuid"`
}

// RegisterRequest identifies a session
// and its claimed listening port.
type RegisterRequest struct {
	UUID string `json:"uuid"`
	Port int    `json:"port"`
}

// RegisterResponse is the public identity
// admitted by the proxy.
type RegisterResponse struct {
	Machine string `json:"machine"`
	UUID    string `json:"uuid"`
}

// PeerSessions groups live sessions by machine.
type PeerSessions struct {
	Machine  string        `json:"machine"`
	Sessions []SessionInfo `json:"sessions"`
}

// SessionInfo identifies one live session.
type SessionInfo struct {
	UUID string `json:"uuid"`
}

type sessionEntry struct {
	UUID string `json:"uuid"`

	Machine string `json:"machine"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	// generation prevents an in-flight
	// stale probe snapshot from evicting
	// an identical re-registration.
	generation uint64
	failures   int
}

type sessionRegistry struct {
	Mu       sync.Mutex              `json:"-"`
	Sessions map[string]sessionEntry `json:"sessions"`

	path           string       `json:"-"`
	logger         *slog.Logger `json:"-"`
	nextGeneration uint64       `json:"-"`
}

func newSessionRegistry(path string, logger *slog.Logger) *sessionRegistry {
	r := &sessionRegistry{
		Sessions: make(map[string]sessionEntry),
		path:     path,
		logger:   logger,
	}
	if path == "" {
		return r
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r
	}
	if err != nil {
		logger.Warn("read session registry", "err", err)
		return r
	}
	loaded := &sessionRegistry{}
	if err := json.Unmarshal(data, loaded); err != nil {
		logger.Warn("decode session registry", "err", err)
		return r
	}
	if loaded.Sessions != nil {
		r.Sessions = loaded.Sessions
	}
	return r
}

func (r *sessionRegistry) persistLocked() {
	if r.path == "" {
		return
	}
	data, err := json.Marshal(r)
	if err != nil {
		r.logger.Error("marshal session registry", "err", err)
		return
	}
	f, err := os.CreateTemp(filepath.Dir(r.path), filepath.Base(r.path)+".tmp-")
	if err != nil {
		r.logger.Error("create session registry temp file", "err", err)
		return
	}
	tempPath := f.Name()
	remove := true
	defer func() {
		if remove {
			os.Remove(tempPath)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		r.logger.Error("write session registry", "err", err)
		return
	}
	if err := f.Close(); err != nil {
		r.logger.Error("close session registry", "err", err)
		return
	}
	if err := os.Rename(tempPath, r.path); err != nil {
		r.logger.Error("rename session registry", "err", err)
		return
	}
	remove = false
}

func (r *sessionRegistry) upsert(entry sessionEntry) {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	for id, current := range r.Sessions {
		if id != entry.UUID && current.Address == entry.Address && current.Port == entry.Port {
			delete(r.Sessions, id)
		}
	}
	r.nextGeneration++
	entry.generation = r.nextGeneration
	entry.failures = 0
	r.Sessions[entry.UUID] = entry
	r.persistLocked()
}

func (r *sessionRegistry) lookup(id string) (sessionEntry, bool) {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	entry, ok := r.Sessions[id]
	return entry, ok
}

func (r *sessionRegistry) snapshot() []sessionEntry {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	entries := make([]sessionEntry, 0, len(r.Sessions))
	for _, entry := range r.Sessions {
		entries = append(entries, entry)
	}
	return entries
}

func (r *sessionRegistry) recordProbe(snapshot sessionEntry, err error) bool {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	current, ok := r.Sessions[snapshot.UUID]
	if !ok || current.generation != snapshot.generation {
		return false
	}
	if err == nil {
		current.failures = 0
	} else {
		current.failures++
	}
	if current.failures < 3 {
		r.Sessions[snapshot.UUID] = current
		return false
	}
	delete(r.Sessions, snapshot.UUID)
	r.persistLocked()
	return true
}

type sessionRouter struct {
	registry *sessionRegistry
	whois    func(context.Context, string) (string, error)
	client   *http.Client
	logger   *slog.Logger
}

func (s *sessionRouter) probe(ctx context.Context, entry sessionEntry) error {
	ctx, cancel := context.WithTimeout(ctx, sessionProbeTimeout)
	defer cancel()
	target := (&url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(entry.Address, strconv.Itoa(entry.Port)),
		Path:   "/yetwork/version",
	}).String()
	req, err := yetwork.NewRequest(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("build session probe: %w", err)
	}
	// Probe the registered endpoint directly
	// without following redirects.
	resp, err := s.client.Transport.RoundTrip(req)
	if err != nil {
		return fmt.Errorf("session probe: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("session probe status %d: %w", resp.StatusCode, errInvalidSessionProbe)
	}
	var version VersionResponse
	if err := json.UnmarshalRead(resp.Body, &version); err != nil {
		return fmt.Errorf("decode session probe: %w", err)
	}
	if version.UUID != entry.UUID {
		return fmt.Errorf("session probe UUID mismatch: %w", errInvalidSessionProbe)
	}
	return nil
}

func (s *sessionRouter) serveRegister(w http.ResponseWriter, r *http.Request) {
	var request RegisterRequest
	if err := json.UnmarshalRead(r.Body, &request); err != nil {
		http.Error(w, "invalid registration", http.StatusBadRequest)
		return
	}
	if _, err := uuid.Parse(request.UUID); err != nil || request.Port < security.SessionPortMin || request.Port > security.SessionPortMax {
		http.Error(w, "invalid registration", http.StatusBadRequest)
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		http.Error(w, "invalid source address", http.StatusBadRequest)
		return
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		http.Error(w, "invalid source address", http.StatusBadRequest)
		return
	}
	machine, err := s.whois(r.Context(), address.String())
	if err != nil {
		s.logger.Warn("session registration whois failed", "remote", address, "err", err)
		http.Error(w, "source identity unavailable", http.StatusBadGateway)
		return
	}
	entry := sessionEntry{
		UUID: request.UUID,

		Machine: machine,
		Address: address.String(),
		Port:    request.Port,
	}
	if err := s.probe(r.Context(), entry); err != nil {
		s.logger.Warn("session registration probe failed", "uuid", request.UUID, "err", err)
		http.Error(w, "session probe failed", http.StatusBadGateway)
		return
	}
	s.registry.upsert(entry)
	writeJSON(w, http.StatusOK, RegisterResponse{Machine: machine, UUID: request.UUID})
}

func (s *sessionRouter) poll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, entry := range s.registry.snapshot() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.probe(ctx, entry)
			if ctx.Err() == nil && s.registry.recordProbe(entry, err) {
				s.logger.Warn("session probe eviction", "err", err, "uuid", entry.UUID, "machine", entry.Machine, "address", entry.Address, "port", entry.Port)
			}
		}()
	}
	wg.Wait()
}

func (s *sessionRouter) runPoller(ctx context.Context) {
	ticker := time.NewTicker(sessionProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.poll(ctx)
		}
	}
}

func (s *sessionRouter) servePeers(w http.ResponseWriter) {
	groups := make(map[string][]SessionInfo)
	for _, entry := range s.registry.snapshot() {
		groups[entry.Machine] = append(groups[entry.Machine], SessionInfo{
			UUID: entry.UUID,
		})
	}
	peers := make([]PeerSessions, 0, len(groups))
	for machine, sessions := range groups {
		slices.SortFunc(sessions, func(a, b SessionInfo) int { return cmp.Compare(a.UUID, b.UUID) })
		peers = append(peers, PeerSessions{Machine: machine, Sessions: sessions})
	}
	slices.SortFunc(peers, func(a, b PeerSessions) int { return cmp.Compare(a.Machine, b.Machine) })
	writeJSON(w, http.StatusOK, peers)
}

func websocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, value := range r.Header.Values("Connection") {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func (s *sessionRouter) serveChat(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !websocketUpgrade(r) {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		http.Error(w, "invalid session UUID", http.StatusBadRequest)
		return
	}
	entry, ok := s.registry.lookup(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(entry.Address, strconv.Itoa(entry.Port))}
	// The reverse proxy uses the transport
	// directly and relays redirects
	// unchanged.
	proxy := &httputil.ReverseProxy{
		Transport: s.client.Transport,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			request.Out.URL.Path = "/yah/chat"
			request.Out.URL.RawPath = ""
		},
	}
	proxy.ServeHTTP(w, r)
}

func (s *sessionRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rest, found := strings.CutPrefix(r.URL.Path, "/yetwork/sessions/"); found {
		if rest == "" {
			http.NotFound(w, r)
			return
		}
		id, operation, found := strings.Cut(rest, "/")
		if !found || id == "" || operation != "chat" {
			http.Error(w, "invalid session route", http.StatusBadRequest)
			return
		}
		s.serveChat(w, r, id)
		return
	}
	if r.URL.Path == "/yetwork/peers" {
		switch r.Method {
		case http.MethodPost:
			s.serveRegister(w, r)
		case http.MethodGet:
			s.servePeers(w)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}
	http.Error(w, "not found", http.StatusNotFound)
}
