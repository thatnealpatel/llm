// Package proxy is the gas-station
// reverse proxy: the security boundary
// on a fixed tailnet node. It caps
// request bodies, validates headers and
// queries against the [security] wire
// contract, and resolves the caller's
// Tailscale identity for the audit log.
// Live credentialed retrieval routes
// terminate at this boundary.
package proxy

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"patel.codes/llm/internal/ant"
	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/ratelimit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
)

// Run serves the gas-station proxy until ctx is canceled.
func Run(ctx context.Context) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	stateDir := filepath.Join(home, ".proxy")
	lock := security.LockProcess(stateDir)
	defer lock.Close()

	runtime.SetBlockProfileRate(1_000_000)
	runtime.SetMutexProfileFraction(100)

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	logPath := filepath.Join(stateDir, "logs", "proxy.txt")
	secretsDir := filepath.Join(stateDir, "secrets")
	configPath := filepath.Join(stateDir, "config.toml")
	sessionsPath := filepath.Join(stateDir, "sessions.json")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return fmt.Errorf("create log directory: %w", err)
	}
	config, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	localClient := new(local.Client)
	client := newProxyHTTPClient()
	logger, logFile, flushLogs, err := newProxyLogger(ctx, logPath, localClient, client)
	if err != nil {
		return err
	}
	defer logFile.Close()
	defer flushLogs()

	h, err := newConfiguredProxy(logger, secretsDir, sessionsPath, localClient, client, config)
	if err != nil {
		return err
	}
	var quotas sync.WaitGroup
	quotas.Go(func() { h.pollCodexQuotas(ctx) })
	defer func() {
		stop()
		quotas.Wait()
	}()

	if h.github != nil {
		alerts := newAlertReporter(newGitHubAlertClient(h.client, h.github.pat), logger, alertQueueCapacity)
		alerts.start()
		h.codexAlerts = alerts
		defer alerts.close()
	}

	supermarketAddress, err := yetwork.ResolveService(ctx, localClient, security.TagSupermarket, security.UntrustedPort)
	if err != nil {
		return fmt.Errorf("resolve supermarket generation ingestion: %w", err)
	}
	h.journal = &inferenceJournal{
		logger: logger,
		publisher: &generationPublisher{
			endpoint: generationEndpoint(supermarketAddress),
			client:   h.client,
			logger:   logger,
		},
	}

	httpErrLog := slog.NewLogLogger(logger.Handler(), slog.LevelError)

	srv, err := yetwork.NewYetworkServer(ctx, localClient, stop, httpErrLog, h.health)
	if err != nil {
		return err
	}
	h.installRoutes(srv, configPath)

	sessionPollerDone := make(chan struct{})
	go func() {
		defer close(sessionPollerDone)
		h.sessions.runPoller(ctx)
	}()
	defer func() {
		stop()
		<-sessionPollerDone
	}()

	logger.Info("proxy listening", "rev", security.BuildVersion())
	return srv.Serve(ctx)
}

func (h *proxy) installRoutes(srv *yetwork.YetworkServer, configPath string) {
	srv.TrustedMux.HandleFunc("GET /debug/pprof/", pprof.Index)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	authHandler := &codexEnrollmentHandler{
		configPath: configPath,
		secretsDir: h.secretsDir,
		client:     h.client,
		owner:      h,
	}
	srv.TrustedMux.Handle(CodexAuthPath, requireController(h.localClient, authHandler))
	srv.TrustedMux.Handle("GET /yetwork/peers", h.sessions)
	srv.TrustedMux.Handle("GET /yetwork/sessions/{id}/chat", h.sessions)
	srv.UntrustedMux.Handle("POST /yetwork/peers", h.sessions)
	srv.UntrustedMux.Handle("/", h)
	srv.GuardUntrusted(h.localClient)
}

// newProxyLogger opens the `~/.proxy/logs/proxy.txt` sink in append mode and
// returns a slog logger writing there with a `component=proxy` attribute. The
// proxy logs the resolved peer identity to this file.
func newProxyLogger(ctx context.Context, logPath string, statusClient yetwork.StatusClient, httpClient *http.Client) (*slog.Logger, *os.File, func(), error) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open log %s: %w", logPath, err)
	}
	address, err := yetwork.ResolveService(ctx, statusClient, security.TagSupermarket, security.UntrustedPort)
	if err != nil {
		return nil, nil, nil, errors.Join(fmt.Errorf("resolve supermarket logs: %w", err), f.Close())
	}
	logsURL := (&url.URL{
		Scheme: "http",
		Host:   address,
		Path:   security.PathLogs,
	}).String()
	logger, cleanup := supermarket.NewLogger(ctx, f, "proxy", supermarket.LoggerOptions{
		Debug: true, RemoteURL: logsURL, Client: httpClient,
	})
	return logger, f, cleanup, nil
}

const maxConcurrentInference = 32

type proxy struct {
	client    *http.Client
	inference chan struct{}

	logger      *slog.Logger
	sessions    *sessionRouter
	gomotes     chan struct{}
	secretsDir  string
	localClient *local.Client

	gh chan struct{}

	github *githubConfig

	module *moduleRelay

	orKey             string
	orHostKeys        map[string]string
	orBannedProviders []string

	opencodeKey string
	paperKey    string
	antKey      string

	braveKey string

	openAlexKey   string
	openAlexPacer *ratelimit.Limiter

	telegramToken  string
	telegramChatID int64

	codexMu       sync.Mutex
	codexAccounts map[string]*codex.Auth
	codexQuotas   map[string]CodexQuotaSnapshot
	codexHosts    map[string]string
	codexPacing   map[string]*codexPacingCoordinator
	codexAlerts   *alertReporter

	journal *inferenceJournal

	// lastFiled gates issue creation to
	// one per RemoteAddr host per 10
	// seconds. Keyed on the host portion
	// of RemoteAddr; value is Unix seconds
	// of the last successful file. #368
	lastFiled sync.Map
}

func newProxyHTTPClient() *http.Client {
	return &http.Client{Transport: http.DefaultTransport, CheckRedirect: yetwork.RejectRedirect}
}

func newProxyBase(logger *slog.Logger, secretsDir, registryPath string, localClient *local.Client, client *http.Client) (*proxy, error) {
	var orKey, opencodeKey, paperKey, antKey, braveKey, openAlexKey, telegramToken string
	if secretsDir != "" {
		b, err := os.ReadFile(filepath.Join(secretsDir, "open_router_api_key"))
		if err == nil {
			orKey = strings.TrimSpace(string(b))
		}
		if orKey != "" {
			logger.Info("openrouter key loaded", "dir", secretsDir)
		}
		b, err = os.ReadFile(filepath.Join(secretsDir, "opencode_api_key"))
		if err == nil {
			opencodeKey = strings.TrimSpace(string(b))
		}
		if opencodeKey != "" {
			logger.Info("opencode key loaded", "dir", secretsDir)
		}
		b, err = os.ReadFile(filepath.Join(secretsDir, "paper_instruments_api_key"))
		if err == nil {
			paperKey = strings.TrimSpace(string(b))
		}
		b, err = os.ReadFile(filepath.Join(secretsDir, "anthropic_api_key"))
		if err == nil {
			antKey = strings.TrimSpace(string(b))
		}
		if antKey != "" {
			logger.Info("anthropic key loaded", "dir", secretsDir)
		}
		b, err = os.ReadFile(filepath.Join(secretsDir, "brave_search_api_key"))
		if err == nil {
			braveKey = strings.TrimSpace(string(b))
		}
		if braveKey != "" {
			logger.Info("brave search key loaded", "dir", secretsDir)
		}
		b, err = os.ReadFile(filepath.Join(secretsDir, "openalex_api_key"))
		if err == nil {
			openAlexKey = strings.TrimSpace(string(b))
		}
		if openAlexKey != "" {
			logger.Info("openalex key loaded", "dir", secretsDir)
		}
		b, err = os.ReadFile(filepath.Join(secretsDir, "within_telegram_secret"))
		if err == nil {
			telegramToken = strings.TrimSpace(string(b))
		}
	}

	whois := func(ctx context.Context, addr string) (string, error) {
		return yetwork.Whois(ctx, localClient, addr)
	}
	registry := newSessionRegistry(registryPath, logger)
	sessions := &sessionRouter{
		registry: registry,
		whois:    whois,
		client:   client,
		logger:   logger,
	}

	p := &proxy{
		logger:        logger,
		sessions:      sessions,
		inference:     make(chan struct{}, maxConcurrentInference),
		gh:            make(chan struct{}, security.MaxConcurrentGH),
		gomotes:       make(chan struct{}, 8),
		secretsDir:    secretsDir,
		localClient:   localClient,
		client:        client,
		orKey:         orKey,
		opencodeKey:   opencodeKey,
		paperKey:      paperKey,
		antKey:        antKey,
		braveKey:      braveKey,
		openAlexKey:   openAlexKey,
		openAlexPacer: ratelimit.New(time.Second),
		telegramToken: telegramToken,
		codexPacing:   make(map[string]*codexPacingCoordinator),
		codexAccounts: make(map[string]*codex.Auth),
	}

	return p, nil
}

func newConfiguredProxy(logger *slog.Logger, secretsDir, registryPath string, localClient *local.Client, client *http.Client, config *security.ProxyConfig) (*proxy, error) {
	p, err := newProxyBase(logger, secretsDir, registryPath, localClient, client)
	if err != nil {
		return nil, err
	}
	p.telegramChatID = config.TelegramChatID
	p.module, err = loadModuleRelay(config.MirrorURL)
	if err != nil {
		return nil, err
	}
	p.github, err = loadConfiguredGitHub(config.GitHub, secretsDir)
	if err != nil {
		return nil, err
	}
	for name, relativePath := range config.Codex {
		credentialPath, err := privateSecretPath(secretsDir, relativePath)
		if err != nil {
			return nil, fmt.Errorf("Codex account %q: %w", name, err)
		}
		p.codexAccounts[name] = codex.NewAuth(codex.AuthOptions{
			TokenPath:  credentialPath,
			HTTPClient: p.client,
			Logger:     p.logger.With("account", name),
		})
	}
	p.codexHosts = make(map[string]string, len(config.CodexHosts))
	for host, account := range config.CodexHosts {
		p.codexHosts[host] = account
	}
	p.orBannedProviders = config.OpenRouterBannedProviders
	p.orHostKeys = make(map[string]string, len(config.OpenRouterHosts))
	for host, relativePath := range config.OpenRouterHosts {
		key, err := readOpenRouterKey(secretsDir, relativePath)
		if err != nil {
			logger.Warn("openrouter host key unavailable", "host", host, "err", err)
		}
		p.orHostKeys[host] = key
	}
	return p, nil
}

func (p *proxy) registerCodexAccount(name, credentialPath string) {
	p.codexMu.Lock()
	p.codexAccounts[name] = codex.NewAuth(codex.AuthOptions{
		TokenPath:  credentialPath,
		HTTPClient: p.client,
		Logger:     p.logger.With("account", name),
	})
	p.codexMu.Unlock()
}

func (p *proxy) codexQuotasForPeer(peer string) CodexQuotasResponse {
	p.codexMu.Lock()
	defer p.codexMu.Unlock()
	accounts := make(map[string]CodexQuotaSnapshot, len(p.codexAccounts))
	for name := range p.codexAccounts {
		accounts[name] = p.codexQuotas[name]
	}
	return CodexQuotasResponse{
		SelectedAccount: codexAccountForPeer(peer, p.codexHosts),
		Accounts:        accounts,
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

func (p *proxy) health() map[string]string {
	status := map[string]string{
		"/v1/":       "ok",
		"/gh/":       "ok",
		"/mod/":      "ok",
		"/search/":   "ok",
		"/openalex/": "ok",
	}
	if p.braveKey == "" {
		status["/search/"] = "disabled"
	}
	if p.openAlexKey == "" {
		status["/openalex/"] = "disabled"
	}
	if p.module == nil {
		status["/mod/"] = "disabled"
	}
	if p.orKey == "" {
		status["/v1/models"] = "disabled"
	}
	if p.github == nil {
		status["/gh/"] = "disabled"
	}
	return status
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fqdn, ok := yetwork.PeerFQDN(r.Context())
	if !ok {
		http.Error(w, "peer identity unavailable", http.StatusServiceUnavailable)
		return
	}
	p.servePeer(w, r, fqdn)
}

// servePeer serves r for the authenticated tailnet node fqdn.
func (p *proxy) servePeer(w http.ResponseWriter, r *http.Request, fqdn string) {
	r.Body = http.MaxBytesReader(w, r.Body, security.MaxBuildBody)

	identity, _, _ := strings.Cut(fqdn, ".")
	p.logger.Info("proxy request", "path", r.URL.Path, "method", r.Method, "identity", identity, "remote", r.RemoteAddr)

	if r.URL.Path == security.PathGomoteCreate || r.URL.Path == security.PathGomoteBuilders {
		p.serveGomote(w, r)
		return
	}

	if r.URL.Path == CodexQuotasPath {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, p.codexQuotasForPeer(identity))
		return
	}

	if strings.HasPrefix(r.URL.Path, "/v1/") {
		if isWebSocketUpgrade(r) && llm.Backend(r.Header.Get(security.HeaderBackend)) == llm.Codex {
			p.serveCodexWebSocket(w, r, identity)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			p.serverOpenRouterModels(w, r)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p.serveInference(w, r, identity)
		return
	}

	if strings.HasPrefix(r.URL.Path, moduleRelayPrefix) {
		p.serveModule(w, r)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/gh/") {
		switch r.Method {
		case http.MethodGet, http.MethodPost, http.MethodPatch:
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p.serveGH(w, r)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/search/") {
		p.serveSearch(w, r)
		return
	}

	if r.URL.Path == "/openalex" || strings.HasPrefix(r.URL.Path, "/openalex/") {
		p.serveOpenAlex(w, r)
		return
	}

	if r.URL.Path == "/debug/openrouter/generation" {
		p.serveOpenRouterDebug(w, r, identity)
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.URL.Path == "/notify" {
		p.serveNotify(w, r, identity, fqdn)
		return
	}

	http.Error(w, "not found", http.StatusNotFound)
}

func (p *proxy) serveInference(w http.ResponseWriter, r *http.Request, identity string) {
	backend := r.Header.Get(security.HeaderBackend)
	session := r.Header.Get(security.HeaderSession)
	if _, err := uuid.Parse(session); err != nil {
		session = "untagged:" + identity
	}
	obs := p.journal.begin(time.Now(), identity, session, backend, int(r.ContentLength))
	sr := &statusRecorder{ResponseWriter: w}
	defer func() { obs.emit(time.Now(), sr.code) }()

	meta := relayMeta{
		peer:    identity,
		session: session,
		backend: backend,
		obs:     obs,
	}
	switch llm.Backend(backend) {
	case llm.OpenRouter:
		p.serveOpenRouterInference(sr, r, meta)
	case llm.Codex:
		p.serveInferenceCodex(sr, r, meta)
	case llm.PaperInstruments:
		p.servePaperInference(sr, r, meta)
	case llm.OpenCode:
		p.serveOpenCodeInference(sr, r, meta)
	case "ant":
		p.serveAntInference(sr, r, meta)
	default:
		http.Error(sr, "missing or unknown X-Backend header", http.StatusBadRequest)
	}
}

type inferenceModelField struct {
	Model string `json:"model"`
}

func (p *proxy) serveOpenRouterInference(w http.ResponseWriter, r *http.Request, meta relayMeta) {
	if r.URL.Path != "/v1/chat/completions" {
		http.NotFound(w, r)
		return
	}
	if r.URL.RawQuery != "" {
		http.Error(w, "unexpected query", http.StatusBadRequest)
		return
	}
	key := p.openRouterKeyForPeer(meta.peer)
	if key == "" {
		http.Error(w, "openrouter key unavailable", http.StatusServiceUnavailable)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, security.MaxBuildBody+1))
	if err != nil {
		http.Error(w, "inference body read error", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > security.MaxBuildBody {
		http.Error(w, "inference body too large", http.StatusRequestEntityTooLarge)
		return
	}
	meta.obs.setRequestBytes(len(body))

	select {
	case p.inference <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-p.inference }()

	body, err = security.ApplyOpenRouterPolicy(body, p.orBannedProviders)
	if err != nil {
		http.Error(w, "invalid OpenRouter request", http.StatusBadRequest)
		return
	}
	var mf inferenceModelField
	json.Unmarshal(body, &mf)
	meta.obs.setModel(mf.Model)

	transport := p.client.Transport
	resp, err := p.inferenceRoundTrip(r.Context(), transport, func() (*http.Request, error) {
		req, err := yetwork.NewRequest(r.Context(), http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-OpenRouter-Metadata", "enabled")
		req.Header.Set("Content-Type", "application/json")
		if acc := r.Header.Get("Accept"); acc != "" {
			req.Header.Set("Accept", acc)
		}
		req.ContentLength = int64(len(body))
		return req, nil
	}, "openrouter", meta.obs)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		p.logger.Error("openrouter upstream error", "err", err)
		http.Error(w, "openrouter upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		p.logger.Warn("openrouter upstream error", "status", resp.StatusCode)
	}
	p.relayResponse(w, resp, meta, p.extractUsage)
}

func (p *proxy) serveOpenCodeInference(w http.ResponseWriter, r *http.Request, meta relayMeta) {
	route := r.URL.EscapedPath()
	switch route {
	case "/v1/chat/completions", "/v1/decisions", "/v1/embeddings":
	default:
		http.NotFound(w, r)
		return
	}
	headers := http.Header{security.HeaderOpencodeSession: {opencodeSessionID(meta.session)}}
	p.serveChatRelay(w, r, meta, url.URL{
		Scheme: "https",
		Host:   "opencode.ai",
		Path:   "/inference/go/openai" + route,
	}, p.opencodeKey, headers)
}

func (p *proxy) servePaperInference(w http.ResponseWriter, r *http.Request, meta relayMeta) {
	const route = "/v1/chat/completions"
	if r.URL.EscapedPath() != route {
		http.NotFound(w, r)
		return
	}
	headers := make(http.Header)
	if _, err := uuid.Parse(meta.session); err == nil {
		headers.Set("x-session-id", meta.session)
	}
	p.serveChatRelay(w, r, meta, url.URL{
		Scheme: "https",
		Host:   "api.paperinstruments.com",
		Path:   route,
	}, p.paperKey, headers)
}

func (p *proxy) serveChatRelay(w http.ResponseWriter, r *http.Request, meta relayMeta, destination url.URL, key string, headers http.Header) {
	if key == "" {
		http.Error(w, meta.backend+" backend not configured", http.StatusServiceUnavailable)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, security.MaxBuildBody+1))
	if err != nil {
		http.Error(w, "inference body read error", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > security.MaxBuildBody {
		http.Error(w, "inference body too large", http.StatusRequestEntityTooLarge)
		return
	}
	meta.obs.setRequestBytes(len(body))

	select {
	case p.inference <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-p.inference }()

	destination.RawQuery = r.URL.RawQuery
	outURL := destination.String()

	var mf inferenceModelField
	if err := json.Unmarshal(body, &mf); err != nil {
		http.Error(w, "invalid inference request body", http.StatusBadRequest)
		return
	}
	meta.obs.setModel(mf.Model)

	transport := p.client.Transport
	resp, err := p.inferenceRoundTrip(r.Context(), transport, func() (*http.Request, error) {
		req, err := yetwork.NewRequest(r.Context(), r.Method, outURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		for name, values := range headers {
			req.Header[name] = values
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if acc := r.Header.Get("Accept"); acc != "" {
			req.Header.Set("Accept", acc)
		}
		req.ContentLength = int64(len(body))
		return req, nil
	}, meta.backend, meta.obs)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		p.logger.Error(meta.backend+" upstream error", "err", err)
		http.Error(w, meta.backend+" upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		p.logger.Warn(meta.backend+" upstream error", "status", resp.StatusCode)
	}
	p.relayResponse(w, resp, meta, p.extractUsage)
}

func (p *proxy) serveAntInference(w http.ResponseWriter, r *http.Request, meta relayMeta) {
	if r.URL.Path != "/v1/messages" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if p.antKey == "" {
		http.Error(w, "anthropic backend not configured", http.StatusServiceUnavailable)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, security.MaxBuildBody+1))
	if err != nil {
		http.Error(w, "inference body read error", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > security.MaxBuildBody {
		http.Error(w, "inference body too large", http.StatusRequestEntityTooLarge)
		return
	}
	meta.obs.setRequestBytes(len(body))

	select {
	case p.inference <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-p.inference }()

	var mf inferenceModelField
	if err := json.Unmarshal(body, &mf); err == nil {
		meta.obs.setModel(mf.Model)
	}

	transport := p.client.Transport
	resp, err := p.inferenceRoundTrip(r.Context(), transport, func() (*http.Request, error) {
		req, err := yetwork.NewRequest(r.Context(), http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-api-key", p.antKey)
		req.Header.Set("anthropic-version", r.Header.Get("anthropic-version"))
		req.Header.Set("anthropic-beta", r.Header.Get("anthropic-beta"))
		if ct := r.Header.Get("Content-Type"); ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if acc := r.Header.Get("Accept"); acc != "" {
			req.Header.Set("Accept", acc)
		}
		req.ContentLength = int64(len(body))
		return req, nil
	}, "anthropic", meta.obs)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		p.logger.Error("anthropic upstream error", "err", err)
		http.Error(w, "anthropic upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		p.logger.Warn("anthropic upstream error", "status", resp.StatusCode)
	}
	var decoder ant.UsageDecoder
	p.relayResponse(w, resp, meta, func(data []byte, meta relayMeta) {
		metadata, err := decoder.Decode(data)
		if err != nil || metadata == nil || meta.obs == nil {
			return
		}
		meta.obs.observeMetadata(metadata.ProviderGenerationID, metadata.ServingProvider,
			metadata.ReturnedModel, metadata.FinishReason, metadata.NativeFinishReason)
		meta.obs.setUsage(inferenceUsageFromMetadata(metadata))
	})
}

func opencodeSessionID(session string) string {
	digest := sha256.Sum256([]byte(session))
	return fmt.Sprintf("%x", digest)
}

func (p *proxy) serveOpenRouterDebug(w http.ResponseWriter, r *http.Request, identity string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key := p.openRouterKeyForPeer(identity)
	if key == "" {
		http.Error(w, "openrouter backend not configured", http.StatusServiceUnavailable)
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" || len(id) > 256 {
		http.Error(w, "missing or oversized id", http.StatusBadRequest)
		return
	}

	outURL := (&url.URL{
		Scheme:   "https",
		Host:     "openrouter.ai",
		Path:     "/api/v1/generation",
		RawQuery: url.Values{"id": {id}}.Encode(),
	}).String()
	outReq, err := yetwork.NewRequest(r.Context(), http.MethodGet, outURL, nil)
	if err != nil {
		http.Error(w, "failed to build upstream request", http.StatusInternalServerError)
		return
	}
	// Inject the proxy's OR key; never forward the
	// VM-supplied Authorization. #230
	outReq.Header.Set("Authorization", "Bearer "+key)
	outReq.Header.Set("X-OpenRouter-Metadata", "enabled")

	transport := p.client.Transport
	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		p.logger.Error("openrouter upstream error", "err", err)
		http.Error(w, "openrouter upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	p.relayResponse(w, resp, relayMeta{}, nil)
}

func (p *proxy) serverOpenRouterModels(w http.ResponseWriter, r *http.Request) {
	endpoint := "https://openrouter.ai/api/v1/models?yah_catalog=" + strconv.FormatInt(time.Now().UnixNano(), 10)
	outReq, err := yetwork.NewRequest(r.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		http.Error(w, "failed to build upstream request", http.StatusInternalServerError)
		return
	}
	outReq.Header.Set("X-OpenRouter-Metadata", "enabled")

	transport := p.client.Transport
	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		p.logger.Error("openrouter models upstream error", "err", err)
		http.Error(w, "openrouter upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	p.relayResponse(w, resp, relayMeta{}, nil)
}

const (
	codexDemandWindow = 30 * time.Second
	codexPaceInterval = time.Second / codexMaxQPS
	codexMaxQPS       = 3.0
)

type codexPacingCoordinator struct {
	mu      sync.Mutex
	demand  *ratelimit.WindowCounter
	limiter *ratelimit.Limiter
	queue   []*codexPacingTicket
	changed chan struct{}
}

type codexPacingTicket struct {
	coordinator *codexPacingCoordinator
	live        bool
}

type codexPacingOwnership struct {
	ticket *codexPacingTicket
	permit *ratelimit.Permit
}

// codexPacingTransport defines physical
// dispatch at outer [http.RoundTripper]
// entry.
type codexPacingTransport struct {
	next      http.RoundTripper
	ownership *codexPacingOwnership
}

func newCodexPacingCoordinator(demand *ratelimit.WindowCounter, limiter *ratelimit.Limiter) *codexPacingCoordinator {
	return &codexPacingCoordinator{
		demand:  demand,
		limiter: limiter,
		changed: make(chan struct{}),
	}
}

func (c *codexPacingCoordinator) offer() *codexPacingTicket {
	c.mu.Lock()
	defer c.mu.Unlock()

	rate := c.demand.Record()
	if rate <= codexMaxQPS && len(c.queue) == 0 && !c.limiter.Backlogged() {
		return nil
	}
	ticket := &codexPacingTicket{coordinator: c, live: true}
	c.queue = append(c.queue, ticket)
	c.signalLocked()
	return ticket
}

func (c *codexPacingCoordinator) signalLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (t *codexPacingTicket) reserve(ctx context.Context, notify func(time.Duration)) (*ratelimit.Permit, error) {
	for {
		if err := ctx.Err(); err != nil {
			t.retire()
			return nil, err
		}

		c := t.coordinator
		c.mu.Lock()
		if t.live && c.queue[0] == t {
			c.mu.Unlock()
			permit, err := c.limiter.Reserve(ctx, notify)
			if err != nil {
				t.retire()
			}
			return permit, err
		}
		changed := c.changed
		c.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
			t.retire()
			return nil, ctx.Err()
		}
	}
}

func (t *codexPacingTicket) retire() {
	if t == nil {
		return
	}
	c := t.coordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.live {
		return
	}
	for i, queued := range c.queue {
		if queued == t {
			c.queue = append(c.queue[:i], c.queue[i+1:]...)
			break
		}
	}
	t.live = false
	c.signalLocked()
}

func (o *codexPacingOwnership) complete() {
	if o == nil {
		return
	}
	o.permit.Complete()
	o.ticket.retire()
}

func (t *codexPacingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		t.ownership.complete()
		return nil, err
	}
	t.ownership.complete()
	return t.next.RoundTrip(req)
}

// codexUpstream is the Codex Responses API endpoint.
const (
	codexUpstream           = "https://chatgpt.com/backend-api/codex/responses"
	codexOverloadErrorCode  = "server_is_overloaded"
	codexMaxOverloadRetries = 5
)

// codexOriginator identifies yah in the
// Codex originator header.
const codexOriginator = "yah"

// serveInferenceCodex forwards to the Codex Responses API with OAuth
// credentials injected from the proxy's [codex.Auth]. It refreshes once after
// a 401 and retries an early structured overload five times. #284 #975
func (p *proxy) serveInferenceCodex(w http.ResponseWriter, r *http.Request, meta relayMeta) {
	auth := p.codexAuthForPeer(meta.peer)
	if auth == nil {
		http.Error(w, "codex backend not configured", http.StatusServiceUnavailable)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, security.MaxBuildBody+1))
	if err != nil {
		http.Error(w, "inference body read error", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > security.MaxBuildBody {
		http.Error(w, "inference body too large", http.StatusRequestEntityTooLarge)
		return
	}
	meta.obs.setRequestBytes(len(body))
	var mf inferenceModelField
	json.Unmarshal(body, &mf)
	meta.obs.setModel(mf.Model)
	meta.obs.setTransport("sse")

	refreshed := false
	overloadRetries := 0
	pendingAuthAttempt := -1
	for {
		if r.Context().Err() != nil {
			if pendingAuthAttempt >= 0 {
				meta.obs.finalizeAttempt(pendingAuthAttempt, dispositionFinal, "canceled")
			}
			return
		}
		idx := meta.obs.beginAttempt(time.Now())
		if pendingAuthAttempt >= 0 {
			meta.obs.finalizeAttempt(pendingAuthAttempt, dispositionSuperseded, "")
			pendingAuthAttempt = -1
		}
		resp, release, err := p.codexAttemptWithAuth(r.Context(), body, meta.obs, idx, auth, meta.peer, r.Header)
		if err != nil {
			meta.obs.finalizeAttempt(idx, dispositionFinal, p.codexAttemptErrClass(r.Context(), err))
			if r.Context().Err() != nil {
				return
			}
			if errors.Is(err, codex.ErrCredentialsMissing) {
				p.writeCodexAuthError(w, codex.ErrorCodeCredentialsMissing)
				return
			}
			if errors.Is(err, codex.ErrCredentialsRevoked) {
				p.writeCodexAuthError(w, codex.ErrorCodeCredentialsRevoked)
				return
			}
			p.logger.Error("codex upstream error", "err", err)
			http.Error(w, "codex upstream error", http.StatusBadGateway)
			return
		}

		if resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Type") == "" {
			resp.Header.Set("Content-Type", "text/event-stream")
		}

		if resp.StatusCode == http.StatusUnauthorized && !refreshed {
			p.observeDiscardedResponse(resp, meta, p.extractCodexUsage)
			p.closeCodexResponse(resp, idx+1, "auth refresh")
			release()
			refreshStarted := time.Now()
			p.logger.Debug("codex auth refresh started", "attempt", idx+1)
			if err := auth.Refresh(r.Context()); err != nil {
				meta.obs.finalizeAttempt(idx, dispositionFinal, p.codexAttemptErrClass(r.Context(), err))
				if r.Context().Err() != nil {
					return
				}
				if errors.Is(err, codex.ErrCredentialsMissing) {
					p.writeCodexAuthError(w, codex.ErrorCodeCredentialsMissing)
					return
				}
				if errors.Is(err, codex.ErrCredentialsRevoked) {
					p.writeCodexAuthError(w, codex.ErrorCodeCredentialsRevoked)
					return
				}
				p.logger.Error("codex auth refresh failed",
					"attempt", idx+1, "dur", time.Since(refreshStarted), "err", err)
				http.Error(w, "codex auth refresh failed", http.StatusBadGateway)
				return
			}
			if r.Context().Err() != nil {
				meta.obs.finalizeAttempt(idx, dispositionFinal, "canceled")
				return
			}
			refreshed = true
			pendingAuthAttempt = idx
			p.logger.Debug("codex auth refresh complete",
				"attempt", idx+1, "next_attempt", idx+2, "dur", time.Since(refreshStarted))
			continue
		}

		if resp.StatusCode == http.StatusUnauthorized && refreshed {
			meta.obs.finalizeAttempt(idx, dispositionFinal, codex.ErrorCodeAuthorizationRejectedAfterRefresh)
			p.closeCodexResponse(resp, idx+1, "authorization rejected after refresh")
			release()
			p.writeCodexAuthError(w, codex.ErrorCodeAuthorizationRejectedAfterRefresh)
			return
		}

		probe := codexProbeObservation{}
		overloaded := probeCodexOverload(r.Context(), resp, &probe)
		meta.obs.emitProbe(idx, probe)
		if overloaded && overloadRetries < codexMaxOverloadRetries {
			retry := overloadRetries + 1
			delay := codexOverloadBackoff(retry)
			meta.obs.finalizeAttempt(idx, dispositionSuperseded, codexOverloadErrorCode)
			p.observeDiscardedResponse(resp, meta, p.extractCodexUsage)
			p.closeCodexResponse(resp, idx+1, "overload retry")
			release()
			p.logger.Warn("codex overload retry",
				"backend", "codex",
				"cause", codexOverloadErrorCode,
				"attempt", idx+1,
				"retry", retry,
				"retries", codexMaxOverloadRetries,
				"backoff", delay)
			if !waitCodexOverloadRetry(r.Context(), delay) {
				return
			}
			overloadRetries = retry
			continue
		}

		if r.Context().Err() != nil {
			meta.obs.finalizeAttempt(idx, dispositionFinal, "canceled")
			p.closeCodexResponse(resp, idx+1, "cancellation")
			release()
			return
		}

		errClass := ""
		if overloaded {
			errClass = codexOverloadErrorCode
			p.logger.Warn("codex overload exhausted",
				"backend", "codex",
				"cause", codexOverloadErrorCode,
				"attempt", idx+1,
				"retry", false,
				"retries", codexMaxOverloadRetries)
		}
		meta.obs.finalizeAttempt(idx, dispositionFinal, errClass)

		defer release()
		defer p.closeCodexResponse(resp, idx+1, "relay")

		if resp.StatusCode >= 400 {
			prefix, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			p.logger.Warn("codex upstream error",
				"status", resp.StatusCode,
				"code", codexErrorCode(prefix),
				"read_bytes", len(prefix),
				"read_err", readErr)
			resp.Body = replayCodexResponseBody(prefix, nil, resp.Body, readErr)
		}
		p.relayResponse(w, resp, meta, p.extractCodexUsage)
		return
	}
}

func (p *proxy) writeCodexAuthError(w http.ResponseWriter, code string) {
	var message string
	switch code {
	case codex.ErrorCodeCredentialsRevoked:
		message = "Codex credentials were rejected and must be reprovisioned by an operator"
	case codex.ErrorCodeAuthorizationRejectedAfterRefresh:
		message = "Codex upstream rejected authorization after token refresh"
	default:
		message = "Codex credentials must be provisioned by an operator"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	if err := json.MarshalWrite(w, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	}); err != nil {
		p.logger.Error("codex auth response encode", "err", err)
	}
}

func (p *proxy) closeCodexResponse(resp *http.Response, attempt int, reason string) {
	if err := resp.Body.Close(); err != nil {
		p.logger.Warn("close codex upstream response",
			"attempt", attempt,
			"reason", reason,
			"err", err)
	}
}

func (p *proxy) codexAttemptErrClass(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return "canceled"
	}
	if errors.Is(err, codex.ErrReauthenticationRequired) {
		return "auth"
	}
	return "transport"
}

func codexAccountForPeer(peer string, hosts map[string]string) string {
	host, _, _ := strings.Cut(peer, ".")
	if account, exists := hosts[host]; exists {
		return account
	}
	return "primary"
}

func (p *proxy) openRouterKeyForPeer(peer string) string {
	host, _, _ := strings.Cut(peer, ".")
	if key, exists := p.orHostKeys[host]; exists {
		return key
	}
	return p.orKey
}

func (p *proxy) codexAuthForPeer(peer string) *codex.Auth {
	p.codexMu.Lock()
	defer p.codexMu.Unlock()
	return p.codexAccounts[codexAccountForPeer(peer, p.codexHosts)]
}

func (p *proxy) codexPacingForPeer(peer string) *codexPacingCoordinator {
	p.codexMu.Lock()
	defer p.codexMu.Unlock()
	if coordinator, ok := p.codexPacing[peer]; ok {
		return coordinator
	}
	coordinator := newCodexPacingCoordinator(
		ratelimit.NewWindowCounter(codexDemandWindow),
		ratelimit.New(codexPaceInterval),
	)
	p.codexPacing[peer] = coordinator
	return coordinator
}

func (p *proxy) codexAttemptWithAuth(ctx context.Context, body []byte, obs *inferenceObs, idx int, auth *codex.Auth, peer string, client http.Header) (*http.Response, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	ticket := p.codexPacingForPeer(peer).offer()
	outReq, transport, err := p.prepareCodexRequestWithAuth(ctx, body, auth, client)
	if err != nil {
		ticket.retire()
		return nil, nil, err
	}

	var permit *ratelimit.Permit
	if ticket != nil {
		permit, err = ticket.reserve(ctx, p.notifyCodexPacing)
		if err != nil {
			return nil, nil, err
		}
	}
	return p.codexDispatchRequest(ctx, outReq, transport, ticket, permit, obs, idx)
}

func (p *proxy) notifyCodexPacing(delay time.Duration) {
	if p.codexAlerts == nil {
		return
	}
	p.codexAlerts.enqueue(alertEvent{
		slug:    proxyCodexPacingSlug,
		message: "Codex upstream pacing reservation",
		delay:   delay,
	})
}

func (p *proxy) codexDispatchRequest(ctx context.Context, outReq *http.Request, transport http.RoundTripper, ticket *codexPacingTicket, permit *ratelimit.Permit, obs *inferenceObs, idx int) (*http.Response, func(), error) {
	var ownership *codexPacingOwnership
	if permit != nil {
		ownership = &codexPacingOwnership{ticket: ticket, permit: permit}
	}
	if err := ctx.Err(); err != nil {
		ownership.complete()
		return nil, nil, err
	}
	select {
	case p.inference <- struct{}{}:
	case <-ctx.Done():
		ownership.complete()
		return nil, nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		p.releaseInference()
		ownership.complete()
		return nil, nil, err
	}

	if ownership != nil {
		transport = &codexPacingTransport{
			next:      transport,
			ownership: ownership,
		}
	}
	dispatched := time.Now()
	obs.stampDispatch(idx, dispatched)
	queueMS := dispatched.Sub(obs.attemptStarts[idx]).Milliseconds()
	p.logger.Debug("codex attempt dispatch", "attempt", idx+1, "queue_ms", queueMS)
	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		p.releaseInference()
		return nil, nil, err
	}
	headers := time.Now()
	obs.stampHeaders(idx, headers, resp.StatusCode, upstreamRequestID(resp.Header))
	p.logger.Debug("codex attempt headers",
		"attempt", idx+1, "headers_ms", headers.Sub(dispatched).Milliseconds(), "status", resp.StatusCode)
	return resp, p.releaseInference, nil
}

func (p *proxy) releaseInference() {
	<-p.inference
}

type codexErrorEnvelope struct {
	Type  string `json:"type"`
	Code  string `json:"code"`
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
	Response struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	} `json:"response"`
}

type codexProbeBody struct {
	io.Reader
	io.Closer
}

type codexReadError struct {
	err error
}

func (r *codexReadError) Read([]byte) (int, error) {
	if r.err == nil {
		return 0, io.EOF
	}
	err := r.err
	r.err = nil
	return 0, err
}

type codexProbeDecision uint8

const (
	codexProbeContinue codexProbeDecision = iota
	codexProbeRelay
	codexProbeOverload
)

func codexOverloadBackoff(retry int) time.Duration {
	delay := time.Second
	for range retry {
		delay *= 5
	}
	return delay
}

func waitCodexOverloadRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		if ctx.Err() != nil {
			return false
		}
		deadline, ok := ctx.Deadline()
		return !ok || deadline.After(time.Now())
	}
}

func replayCodexResponseBody(prefix []byte, unread io.Reader, body io.ReadCloser, readErr error) io.ReadCloser {
	readers := make([]io.Reader, 0, 4)
	if len(prefix) != 0 {
		readers = append(readers, bytes.NewReader(prefix))
	}
	if unread != nil {
		readers = append(readers, unread)
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		readers = append(readers, &codexReadError{err: readErr})
	}
	readers = append(readers, body)
	return &codexProbeBody{
		Reader: io.MultiReader(readers...),
		Closer: body,
	}
}

type codexProbeExit string

const (
	codexProbeExitRelay     codexProbeExit = "relay"
	codexProbeExitOverload  codexProbeExit = "overload"
	codexProbeExitEOF       codexProbeExit = "eof"
	codexProbeExitReadError codexProbeExit = "read_error"
	codexProbeExitCanceled  codexProbeExit = "canceled"
)

type codexProbeObservation struct {
	start          time.Time
	end            time.Time
	firstByte      *time.Time
	firstEvent     *time.Time
	exit           codexProbeExit
	readErr        error
	bytes          int64
	eventCount     int
	firstEventType string
	lastEventType  string
}

func (o *codexProbeObservation) noteRead(n int) {
	o.bytes += int64(n)
	if n > 0 && o.firstByte == nil {
		now := time.Now()
		o.firstByte = &now
	}
}

func (o *codexProbeObservation) noteEvent(event string) {
	if o.firstEvent == nil {
		now := time.Now()
		o.firstEvent = &now
		o.firstEventType = event
	}
	o.lastEventType = event
	o.eventCount++
}

type codexProbeReader struct {
	body  io.Reader
	probe *codexProbeObservation
}

func (r *codexProbeReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if r.probe != nil {
		r.probe.noteRead(n)
	}
	return n, err
}

func probeCodexOverload(ctx context.Context, resp *http.Response, probe *codexProbeObservation) bool {
	probe.start = time.Now()
	reader := &codexProbeReader{body: resp.Body, probe: probe}
	defer func() {
		probe.end = time.Now()
		reader.probe = nil
		if probe.exit != "" {
			return
		}
		switch {
		case ctx.Err() != nil:
			probe.exit = codexProbeExitCanceled
		case errors.Is(probe.readErr, io.EOF):
			probe.exit = codexProbeExitEOF
		default:
			probe.exit = codexProbeExitReadError
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body := resp.Body
		prefix, err := io.ReadAll(reader)
		resp.Body = replayCodexResponseBody(prefix, nil, body, err)
		if err != nil {
			probe.readErr = err
			return false
		}
		if codexIsOverload(prefix) {
			probe.exit = codexProbeExitOverload
			return true
		}
		probe.exit = codexProbeExitRelay
		return false
	}
	if !isSSE(resp) {
		probe.exit = codexProbeExitRelay
		return false
	}
	return probeCodexSSEOverload(resp, reader, probe)
}

func readSSELine(reader *bufio.Reader) (record, line []byte, terminated bool, err error) {
	for {
		b, readErr := reader.ReadByte()
		if readErr != nil {
			return record, record, false, readErr
		}
		record = append(record, b)
		switch b {
		case '\n':
			return record, record[:len(record)-1], true, nil
		case '\r':
			next, peekErr := reader.Peek(1)
			if len(next) != 0 && next[0] == '\n' {
				if _, readErr := reader.ReadByte(); readErr != nil {
					return record, record[:len(record)-1], true, readErr
				}
				record = append(record, '\n')
				return record, record[:len(record)-2], true, nil
			}
			return record, record[:len(record)-1], true, peekErr
		}
	}
}

func probeCodexSSEOverload(resp *http.Response, reader *codexProbeReader, probe *codexProbeObservation) bool {
	body := resp.Body
	buffered := bufio.NewReader(reader)
	var (
		retained bytes.Buffer
		frame    bytes.Buffer
		probeErr error
	)
	defer func() {
		resp.Body = replayCodexResponseBody(retained.Bytes(), buffered, body, probeErr)
	}()

	for {
		record, line, terminated, err := readSSELine(buffered)
		retained.Write(record)
		if err != nil && !errors.Is(err, io.EOF) {
			probeErr = err
		}
		if !terminated || probeErr != nil {
			probe.readErr = err
			return false
		}
		if len(line) != 0 {
			frame.Write(line)
			frame.WriteByte('\n')
			if err != nil {
				probe.readErr = err
				return false
			}
			continue
		}

		decision, event, dataFrame := probeCodexSSEFrame(frame.Bytes())
		if dataFrame {
			probe.noteEvent(event)
		}
		switch decision {
		case codexProbeContinue:
			frame.Reset()
			if err != nil {
				probe.readErr = err
				return false
			}
		case codexProbeOverload:
			probe.exit = codexProbeExitOverload
			return true
		default:
			probe.exit = codexProbeExitRelay
			return false
		}
	}
}

func probeCodexSSEFrame(frame []byte) (codexProbeDecision, string, bool) {
	var (
		event string
		data  bytes.Buffer
	)
	eventSeen := false
	dataSeen := false
	for _, rawLine := range bytes.Split(frame, []byte("\n")) {
		line := bytes.TrimSuffix(rawLine, []byte("\r"))
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		field, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			return codexProbeRelay, "", dataSeen
		}
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		switch string(field) {
		case "event":
			eventSeen = true
			event = string(value)
		case "data":
			if dataSeen {
				data.WriteByte('\n')
			}
			dataSeen = true
			data.Write(value)
		default:
			return codexProbeRelay, "", dataSeen
		}
	}
	if !dataSeen {
		if eventSeen {
			return codexProbeRelay, event, false
		}
		return codexProbeContinue, "", false
	}

	var envelope codexErrorEnvelope
	if err := json.Unmarshal(data.Bytes(), &envelope); err != nil {
		return codexProbeRelay, event, true
	}
	if event != "" && envelope.Type != "" && event != envelope.Type {
		return codexProbeRelay, event, true
	}
	if event == "" {
		event = envelope.Type
	}
	if codexEnvelopeIsOverload(envelope) {
		if event == "" || event == "error" || event == "response.failed" {
			return codexProbeOverload, event, true
		}
		return codexProbeRelay, event, true
	}

	if event == "response.created" || event == "response.in_progress" {
		return codexProbeContinue, event, true
	}
	return codexProbeRelay, event, true
}

func codexIsOverload(body []byte) bool {
	var envelope codexErrorEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return false
	}
	return codexEnvelopeIsOverload(envelope)
}

func codexEnvelopeIsOverload(envelope codexErrorEnvelope) bool {
	return envelope.Error.Code == codexOverloadErrorCode ||
		envelope.Response.Error.Code == codexOverloadErrorCode
}

func codexErrorCode(body []byte) string {
	var envelope codexErrorEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	code := cmp.Or(envelope.Error.Code, envelope.Response.Error.Code, envelope.Code)
	if len(code) == 0 || len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') &&
			(r < '0' || r > '9') && !strings.ContainsRune("_.:-", r) {
			return ""
		}
	}
	return code
}

func (p *proxy) prepareCodexRequestWithAuth(ctx context.Context, body []byte, auth *codex.Auth, client http.Header) (*http.Request, http.RoundTripper, error) {
	if auth == nil {
		return nil, nil, codex.ErrCredentialsMissing
	}
	token, err := auth.AccessToken(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("codex access token: %w", err)
	}

	outReq, err := yetwork.NewRequest(ctx, http.MethodPost, codexUpstream, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("codex build request: %w", err)
	}
	outReq.Header.Set("Authorization", "Bearer "+token)
	if id := auth.AccountID(); id != "" {
		outReq.Header.Set("ChatGPT-Account-ID", id)
	}
	for _, name := range []string{codex.SessionIDHeader, codex.TurnStateHeader} {
		if value := client.Get(name); value != "" {
			outReq.Header.Set(name, value)
		}
	}
	// Preserve /fast's priority tier in
	// the unchanged body and routing hint.
	// This path works as intended despite
	// response service_tier=default; consult
	// https://github.com/openai/codex/blob/main/codex-rs/core/src/client.rs
	// before changing it.
	var routing struct {
		Model       string `json:"model"`
		ServiceTier string `json:"service_tier"`
	}
	if err := json.Unmarshal(body, &routing); err != nil {
		return nil, nil, fmt.Errorf("codex decode routing: %w", err)
	}
	outReq.Header.Set(codex.RoutingHintHeader, codex.RoutingHint(routing.Model, routing.ServiceTier))
	outReq.Header.Set("originator", codexOriginator)
	outReq.Header.Set("Content-Type", "application/json")
	outReq.Header.Set("Accept", "text/event-stream")
	outReq.ContentLength = int64(len(body))

	transport := p.client.Transport
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return outReq, transport, nil
}

func (p *proxy) extractCodexUsage(data []byte, meta relayMeta) {
	if meta.obs == nil {
		return
	}
	metadata, err := codex.DecodeUsage(data)
	if err != nil {
		return
	}
	meta.obs.observeMetadata(
		metadata.ProviderGenerationID,
		metadata.ServingProvider,
		metadata.ReturnedModel,
		metadata.FinishReason,
		metadata.NativeFinishReason,
	)
	if metadata.Usage != nil {
		meta.obs.setUsage(inferenceUsageFromMetadata(metadata))
	}
}

// braveSearchBase is the Brave Search API origin.
const braveSearchBase = "https://api.search.brave.com"

const (
	openAlexBase              = "https://api.openalex.org"
	openAlexMaxResponse int64 = 1 << 20
)

func (p *proxy) serveOpenAlex(w http.ResponseWriter, r *http.Request) {
	if p.openAlexKey == "" {
		http.Error(w, "openalex backend not configured", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	query, status := validateOpenAlexRequest(r)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1))
	if err != nil {
		http.Error(w, "openalex body read error", http.StatusBadRequest)
		return
	}
	if len(body) != 0 {
		http.Error(w, "openalex request body not allowed", http.StatusBadRequest)
		return
	}
	outURL := openAlexBase + (&url.URL{Path: strings.TrimPrefix(r.URL.Path, "/openalex"), RawQuery: query.Encode()}).String()
	singleton := r.URL.Path != "/openalex/works"
	var (
		resp         *http.Response
		responseBody []byte
	)
	for attempt := 0; ; attempt++ {
		if err := p.openAlexPacer.Wait(r.Context()); err != nil {
			return
		}
		outReq, err := yetwork.NewRequest(r.Context(), http.MethodGet, outURL, nil)
		if err != nil {
			http.Error(w, "failed to build upstream request", http.StatusInternalServerError)
			return
		}
		outReq.Header.Set("Authorization", "Bearer "+p.openAlexKey)
		outReq.Header.Set("Accept", "application/json")
		resp, err = p.client.Transport.RoundTrip(outReq)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			p.logger.Error("openalex upstream error", "err", err)
			http.Error(w, "openalex upstream error", http.StatusBadGateway)
			return
		}
		responseBody, err = security.ReadAllLimited(resp.Body, openAlexMaxResponse)
		resp.Body.Close()
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			p.logger.Warn("openalex response rejected", "err", err)
			http.Error(w, "openalex upstream response too large or unreadable", http.StatusBadGateway)
			return
		}
		if !singleton || resp.StatusCode < 300 || resp.StatusCode >= 400 || resp.StatusCode == http.StatusNotModified {
			break
		}
		target := openAlexCanonicalLocation(outReq.URL, resp.Header.Get("Location"))
		if attempt != 0 || len(resp.Header.Values("Location")) != 1 || (resp.StatusCode != http.StatusMovedPermanently && resp.StatusCode != http.StatusPermanentRedirect) || target == "" || target == outURL {
			http.Error(w, "openalex upstream redirect rejected", http.StatusBadGateway)
			return
		}
		outURL = target
	}

	copyOpenAlexResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Length", strconv.Itoa(len(responseBody)))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(responseBody); err != nil {
		p.logger.Warn("openalex response write failed", "err", err)
	}
}

func validateOpenAlexRequest(r *http.Request) (url.Values, int) {
	if r.URL.Path != "/openalex/works" {
		if !strings.HasPrefix(r.URL.Path, "/openalex/works/") || !validOpenAlexID(strings.TrimPrefix(r.URL.Path, "/openalex/works/")) || r.URL.RawPath != "" {
			return nil, http.StatusNotFound
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			return nil, http.StatusBadRequest
		}
		return nil, 0
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || r.URL.RawPath != "" {
		return nil, http.StatusBadRequest
	}
	for _, values := range query {
		if len(values) != 1 {
			return nil, http.StatusBadRequest
		}
	}
	if query.Get("per_page") != "5" {
		return nil, http.StatusBadRequest
	}
	valid := false
	if search, ok := query["search"]; ok {
		valid = len(query) == 2 && validOpenAlexSearchText(search[0])
	} else if filter, ok := query["filter"]; ok {
		switch {
		case strings.HasPrefix(filter[0], "doi:"):
			valid = len(query) == 2 && validOpenAlexDOI(strings.TrimPrefix(filter[0], "doi:"))
		case strings.HasPrefix(filter[0], "openalex:"):
			ids := strings.Split(strings.TrimPrefix(filter[0], "openalex:"), "|")
			valid = len(query) == 2 && len(ids) <= 5
			seen := make(map[string]bool)
			for _, id := range ids {
				valid = valid && validOpenAlexID(id) && !seen[id]
				seen[id] = true
			}
		case strings.HasPrefix(filter[0], "cites:"):
			valid = len(query) == 3 && query.Get("sort") == "publication_date:desc" && validOpenAlexID(strings.TrimPrefix(filter[0], "cites:"))
		}
	}
	outURL := openAlexBase + (&url.URL{Path: "/works", RawQuery: query.Encode()}).String()
	if !valid || len(outURL) > 4094 {
		return nil, http.StatusBadRequest
	}
	return query, 0
}

func validOpenAlexID(id string) bool {
	if len(id) < 2 || id[0] != 'W' || id[1] < '1' || id[1] > '9' {
		return false
	}
	for _, digit := range id[2:] {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return len(openAlexBase+"/works/"+id) <= 4094
}

func validOpenAlexDOI(value string) bool {
	if !strings.HasPrefix(value, "https://doi.org/10.") || !utf8.ValidString(value) || value != strings.ToLower(value) {
		return false
	}
	digits, suffix, ok := strings.Cut(strings.TrimPrefix(value, "https://doi.org/10."), "/")
	if !ok || len(digits) < 4 || len(digits) > 9 || suffix == "" {
		return false
	}
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	for _, ch := range suffix {
		if unicode.IsSpace(ch) || unicode.IsControl(ch) || strings.ContainsRune(`\,|:!+&?#=%;`, ch) {
			return false
		}
	}
	for _, segment := range strings.Split(suffix, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func openAlexCanonicalLocation(origin *url.URL, location string) string {
	if location == "" || strings.Contains(location, "#") {
		return ""
	}
	target, err := url.Parse(location)
	if err != nil {
		return ""
	}
	target = origin.ResolveReference(target)
	if target.Scheme != "https" || target.Host != "api.openalex.org" || target.User != nil || target.RawQuery != "" || target.ForceQuery || target.Fragment != "" || target.RawPath != "" || !strings.HasPrefix(target.Path, "/works/") || !validOpenAlexID(strings.TrimPrefix(target.Path, "/works/")) {
		return ""
	}
	return target.String()
}

func validOpenAlexSearchText(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && utf8.ValidString(value) && utf8.RuneCountInString(value) <= 2000
}

func copyOpenAlexResponseHeaders(dst, src http.Header) {
	for _, name := range []string{
		"Content-Type",
		"Retry-After",
		"X-RateLimit-Limit",
		"X-RateLimit-Remaining",
		"X-RateLimit-Reset",
		"X-RateLimit-Credits-Used",
		"X-OpenAlex-Cost",
		"X-OpenAlex-Cost-USD",
		"X-Request-ID",
	} {
		for _, value := range src.Values(name) {
			dst.Add(name, value)
		}
	}
}

// serveSearch forwards to the Brave Search API with
// the proxy's key injected. The path has its `/search`
// prefix stripped so `/search/res/v1/web/search` becomes
// `https://api.search.brave.com/res/v1/web/search`. Both GET (web
// search) and POST (llm/context) are forwarded. Fails closed when
// the Brave key is absent. #230
func (p *proxy) serveSearch(w http.ResponseWriter, r *http.Request) {
	if p.braveKey == "" {
		http.Error(w, "search backend not configured", http.StatusServiceUnavailable)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, security.MaxBuildBody+1))
	if err != nil {
		http.Error(w, "search body read error", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > security.MaxBuildBody {
		http.Error(w, "search body too large", http.StatusRequestEntityTooLarge)
		return
	}

	bravePath := strings.TrimPrefix(r.URL.Path, "/search")
	outURL := braveSearchBase + bravePath
	if r.URL.RawQuery != "" {
		outURL += "?" + r.URL.RawQuery
	}
	outReq, err := yetwork.NewRequest(r.Context(), r.Method, outURL, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "failed to build upstream request", http.StatusInternalServerError)
		return
	}
	outReq.Header.Set("X-Subscription-Token", p.braveKey)
	outReq.Header.Set("Accept", "application/json")
	if ct := r.Header.Get("Content-Type"); ct != "" {
		outReq.Header.Set("Content-Type", ct)
	}
	outReq.ContentLength = int64(len(body))

	transport := p.client.Transport
	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		p.logger.Error("brave search upstream error", "err", err)
		http.Error(w, "brave search upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		p.logger.Warn("brave search upstream error", "status", resp.StatusCode)
	}
	p.relayResponse(w, resp, relayMeta{}, nil)
}

const proxyMaxRetries = 3

func upstreamRequestID(header http.Header) string {
	for _, name := range []string{"X-Request-ID", "Request-ID", "OpenAI-Request-ID"} {
		if id := header.Get(name); id != "" {
			return id
		}
	}
	return ""
}

// inferenceRoundTrip retries pre-stream server-side failures (5xx, overloaded,
// dial error) up to [proxyMaxRetries] times with exponential backoff. Only
// failures where no stream bytes were emitted are retried. See #783.
func (p *proxy) inferenceRoundTrip(ctx context.Context, transport http.RoundTripper, makeReq func() (*http.Request, error), backend string, obs *inferenceObs) (*http.Response, error) {
	var lastErr error
	for attempt := range proxyMaxRetries {
		idx := obs.beginAttempt(time.Now())

		req, err := makeReq()
		if err != nil {
			obs.finalizeAttempt(idx, dispositionFinal, "")
			return nil, err
		}
		obs.stampDispatch(idx, time.Now())
		resp, err := transport.RoundTrip(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				obs.finalizeAttempt(idx, dispositionFinal, "canceled")
				return nil, ctx.Err()
			}
			p.logger.Warn("proxy: pre-stream transport error, retrying",
				"attempt", attempt+1, "of", proxyMaxRetries,
				"backend", backend, "err", err)
			if attempt < proxyMaxRetries-1 {
				obs.finalizeAttempt(idx, dispositionSuperseded, "transport")
				if !llm.SleepWithContext(ctx, llm.BackoffDelay(attempt, time.Second)) {
					obs.finalizeAttempt(idx, dispositionFinal, "canceled")
					return nil, ctx.Err()
				}
			} else {
				obs.finalizeAttempt(idx, dispositionFinal, "transport")
			}
			continue
		}
		obs.stampHeaders(idx, time.Now(), resp.StatusCode, upstreamRequestID(resp.Header))
		if resp.StatusCode >= 500 && attempt < proxyMaxRetries-1 {
			n := p.observeDiscardedResponse(resp, relayMeta{backend: backend, obs: obs}, p.extractUsage)
			if err := resp.Body.Close(); err != nil {
				p.logger.Warn("close retried upstream response", "uuid", obs.attempts[idx].UUID, "err", err)
			}
			p.logger.Warn("proxy: pre-stream 5xx, retrying",
				"attempt", attempt+1, "of", proxyMaxRetries,
				"backend", backend, "status", resp.StatusCode,
				"body_bytes", n)
			if !llm.SleepWithContext(ctx, llm.BackoffDelay(attempt, time.Second)) {
				obs.finalizeAttempt(idx, dispositionFinal, "canceled")
				return nil, ctx.Err()
			}
			obs.finalizeAttempt(idx, dispositionSuperseded, "")
			continue
		}
		obs.finalizeAttempt(idx, dispositionFinal, "")
		return resp, nil
	}
	return nil, lastErr
}

// relayMeta carries per-request context
// from serveInference* to relayResponse
// so the accountant can tag usage
// records. Zero value disables accounting
// for non-inference relays.
type relayMeta struct {
	peer    string
	session string
	backend string
	obs     *inferenceObs
}

func copyHeaders(dst http.ResponseWriter, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Header().Add(k, v)
		}
	}
}

const proxyMaxSSEData = 1 << 20

func observeResponsePayload(resp *http.Response, payload []byte, meta relayMeta, extract func([]byte, relayMeta)) error {
	if extract == nil || len(payload) == 0 {
		return nil
	}
	if !isSSE(resp) {
		extract(bytes.TrimSpace(payload), meta)
		return nil
	}
	_, err := llm.ReadSSE(context.Background(), bytes.NewReader(payload), proxyMaxSSEData, func(_ string, data []byte) (bool, error) {
		extract(data, meta)
		return false, nil
	})
	return err
}

type flushingRelayWriter struct {
	writer  io.Writer
	flusher http.Flusher
	bytes   int64
	err     error
}

func (w *flushingRelayWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	w.bytes += int64(n)
	w.err = err
	if err == nil {
		w.flusher.Flush()
	}
	return n, err
}

func (p *proxy) observeDiscardedResponse(resp *http.Response, meta relayMeta, extract func([]byte, relayMeta)) int {
	body, readErr := io.ReadAll(resp.Body)
	observeErr := observeResponsePayload(resp, body, meta, extract)
	var generationID string
	if meta.obs != nil {
		if attempt := meta.obs.finalAttempt(); attempt != nil {
			generationID = attempt.UUID
		}
	}
	if readErr != nil {
		p.logger.Warn("read discarded upstream response", "uuid", generationID, "err", readErr)
	}
	if observeErr != nil {
		p.logger.Warn("observe discarded upstream response", "uuid", generationID, "err", observeErr)
	}
	return len(body)
}

func (p *proxy) relayResponse(w http.ResponseWriter, resp *http.Response, meta relayMeta, extract func([]byte, relayMeta)) {
	start := time.Now()
	copyHeaders(w, resp.Header)
	if meta.obs != nil {
		if attempt := meta.obs.finalAttempt(); attempt != nil {
			w.Header().Set(llm.GenerationIDHeader, attempt.UUID)
		}
	}
	w.WriteHeader(resp.StatusCode)

	var (
		relayed  int64
		relayErr error
	)
	sse := false

	if flusher, ok := w.(http.Flusher); ok && isSSE(resp) {
		sse = true
		relay := &flushingRelayWriter{writer: w, flusher: flusher}
		_, observeErr := llm.ReadSSE(context.Background(), io.TeeReader(resp.Body, relay), proxyMaxSSEData, func(event string, data []byte) (bool, error) {
			if extract != nil {
				extract(data, meta)
			}
			if meta.obs != nil && isOutputEvent(event, data, meta.backend) {
				meta.obs.stampFirstOutput(time.Now())
			}
			return false, nil
		})
		if relay.err != nil {
			relayErr = relay.err
		} else if observeErr != nil {
			_, relayErr = io.Copy(relay, resp.Body)
		}
		relayed = relay.bytes
	} else {
		body, readErr := io.ReadAll(resp.Body)
		relayErr = readErr
		if len(body) > 0 {
			if err := observeResponsePayload(resp, body, meta, extract); err != nil {
				var generationID string
				if meta.obs != nil {
					if attempt := meta.obs.finalAttempt(); attempt != nil {
						generationID = attempt.UUID
					}
				}
				p.logger.Warn("observe buffered upstream response", "uuid", generationID, "err", err)
			}
			n, writeErr := w.Write(body)
			relayed = int64(n)
			if writeErr != nil {
				relayErr = writeErr
			}
		}
	}
	if meta.obs != nil {
		meta.obs.setRelayErr(relayErr)
	}
	level := slog.LevelDebug
	if relayErr != nil {
		level = slog.LevelError
	}
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if len(contentType) > 256 {
		contentType = contentType[:256]
	}
	attrs := []any{
		"status", resp.StatusCode,
		"sse", sse,
		"bytes", relayed,
		"dur", time.Since(start),
		"err", relayErr,
		"content_type", contentType,
	}
	if meta.obs != nil {
		var firstOutputMS any
		if meta.obs.firstOutput != nil && !meta.obs.finalDispatch.IsZero() {
			firstOutputMS = meta.obs.firstOutput.Sub(meta.obs.finalDispatch).Milliseconds()
		}
		attrs = append(attrs,
			"uuid", meta.obs.finalAttempt().UUID,
			"provider_request_id", upstreamRequestID(resp.Header),
			"backend", meta.backend,
			"model", meta.obs.model,
			"first_output_ms", firstOutputMS)
		if strings.HasPrefix(meta.session, "untagged:") || meta.session == "" {
			attrs = append(attrs, "peer", meta.peer)
		} else {
			attrs = append(attrs, "session", meta.session)
		}
	}
	p.logger.Log(context.Background(), level, "relay complete", attrs...)
}

func (p *proxy) extractUsage(data []byte, meta relayMeta) {
	if meta.obs == nil {
		return
	}
	metadata, err := llm.DecodeOpenAIUsage(data)
	if err != nil {
		return
	}
	meta.obs.observeMetadata(
		metadata.ProviderGenerationID,
		metadata.ServingProvider,
		metadata.ReturnedModel,
		metadata.FinishReason,
		metadata.NativeFinishReason,
	)
	if metadata.Usage != nil {
		meta.obs.setUsage(inferenceUsageFromMetadata(metadata))
	}
}

func inferenceUsageFromMetadata(metadata *llm.GenerationMetadata) *inferenceUsage {
	u := metadata.Usage
	return &inferenceUsage{
		ProviderGenerationID: metadata.ProviderGenerationID,
		ServingProvider:      metadata.ServingProvider,
		ReturnedModel:        metadata.ReturnedModel,
		InputTokens:          u.InputTokens,
		OutputTokens:         u.OutputTokens,
		TotalTokens:          u.TotalTokens,
		CacheReadTokens:      u.CacheReadTokens,
		CacheWriteTokens:     u.CacheWriteTokens,
		ReasoningTokens:      u.ReasoningTokens,
		InputAudioTokens:     u.InputAudioTokens,
		InputVideoTokens:     u.InputVideoTokens,
		OutputAudioTokens:    u.OutputAudioTokens,
		OutputImageTokens:    u.OutputImageTokens,
	}
}

func isSSE(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
}

type githubConfig struct {
	pat string
	acl *security.ACL
}

// readOpenRouterKey loads an OpenRouter API key from a credential path
// beneath the secrets directory. A missing or empty file yields an empty
// key so callers fail closed.
func readOpenRouterKey(secretsDir, relativePath string) (string, error) {
	credentialPath, err := privateSecretPath(secretsDir, relativePath)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(credentialPath)
	if err != nil {
		return "", fmt.Errorf("read credential %q: %w", relativePath, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func privateSecretPath(root, relativePath string) (string, error) {
	if err := security.ValidateCredentialPath(relativePath); err != nil {
		return "", err
	}
	rootPath, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve secrets directory: %w", err)
	}
	credentialPath, err := filepath.EvalSymlinks(filepath.Join(root, relativePath))
	if err != nil {
		return "", fmt.Errorf("resolve credential %q: %w", relativePath, err)
	}
	within, err := filepath.Rel(rootPath, credentialPath)
	if err != nil || !filepath.IsLocal(within) || within == "." {
		return "", fmt.Errorf("%w: credential %q escapes the secrets directory", security.ErrProxyConfig, relativePath)
	}
	return credentialPath, nil
}

func loadConfiguredGitHub(config security.GitHubConfig, secretsDir string) (*githubConfig, error) {
	if config.PAT == "" && len(config.Capabilities) == 0 {
		return nil, nil
	}
	patPath, err := privateSecretPath(secretsDir, config.PAT)
	if err != nil {
		return nil, fmt.Errorf("GitHub PAT: %w", err)
	}
	b, err := os.ReadFile(patPath)
	if err != nil {
		return nil, fmt.Errorf("read GitHub PAT: %w", err)
	}
	pat := strings.TrimSpace(string(b))
	if pat == "" {
		return nil, fmt.Errorf("read GitHub PAT: PAT file %s is empty", patPath)
	}
	acl, err := security.ParseACLConfig(config.Capabilities)
	if err != nil {
		return nil, fmt.Errorf("load GitHub ACL: %w", err)
	}
	return &githubConfig{pat: pat, acl: acl}, nil
}

func ghRepoPath(apiPath string) (owner, repo string) {
	rest, ok := strings.CutPrefix(apiPath, "/repos/")
	if !ok {
		return "", ""
	}
	owner, rest, _ = strings.Cut(rest, "/")
	repo, _, _ = strings.Cut(rest, "/")
	if owner == "" || repo == "" {
		return "", ""
	}
	return strings.ToLower(owner), strings.ToLower(repo)
}

// ghQueryRepos extracts all repo:owner/repo
// references from the q query parameter.
func ghQueryRepos(query url.Values) []string {
	q := query.Get("q")
	var repos []string
	for token := range strings.FieldsSeq(q) {
		if strings.HasPrefix(token, "repo:") {
			candidate := token[len("repo:"):]
			if strings.Contains(candidate, "/") {
				repos = append(repos, candidate)
			}
		}
	}
	return repos
}

// ghScopeHeaders are response headers
// that disclose PAT scope and client ID.
// They are stripped before writing the
// response to the caller.
var ghScopeHeaders = []string{
	"X-OAuth-Scopes",
	"X-OAuth-Client-Id",
	"X-Accepted-OAuth-Scopes",
}

const (
	ghGraphQLURL = "https://api.github.com/graphql"

	ghCommentsEnrichQuery = `query($owner: String!, $repo: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $repo) {
    issueOrPullRequest(number: $number) {
      ... on Issue {
        comments(first: 100, after: $after) {
          nodes { databaseId isMinimized minimizedReason }
          pageInfo { hasNextPage endCursor }
        }
      }
      ... on PullRequest {
        comments(first: 100, after: $after) {
          nodes { databaseId isMinimized minimizedReason }
          pageInfo { hasNextPage endCursor }
        }
      }
    }
  }
}`
)

type commentMinimized struct {
	DatabaseID      int    `json:"databaseId"`
	IsMinimized     bool   `json:"isMinimized"`
	MinimizedReason string `json:"minimizedReason"`
}

// ghCommentsEnrichTimeout bounds the total time
// spent on GraphQL enrichment. On timeout the
// un-annotated REST response is returned.
const ghCommentsEnrichTimeout = 10 * time.Second

// ghEnrichComments fetches isMinimized metadata via GraphQL and annotates
// the buffered REST comment body. On any error it returns the original body
// unchanged. #323
func (p *proxy) ghEnrichComments(ctx context.Context, pat, owner, repo string, number int, restBody []byte) []byte {
	ctx, cancel := context.WithTimeout(ctx, ghCommentsEnrichTimeout)
	defer cancel()

	minimized, err := p.ghFetchMinimized(ctx, pat, owner, repo, number)
	if err != nil {
		p.logger.Warn("gh graphql enrichment failed", "err", err)
		return restBody
	}

	index := make(map[int]commentMinimized, len(minimized))
	for _, m := range minimized {
		index[m.DatabaseID] = m
	}

	var comments []jsontext.Value
	if err := json.Unmarshal(restBody, &comments); err != nil {
		p.logger.Warn("gh graphql enrichment failed", "err", err)
		return restBody
	}

	for i, raw := range comments {
		var stub struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(raw, &stub); err != nil {
			continue
		}
		m, ok := index[stub.ID]
		if !ok {
			m = commentMinimized{}
		}
		annotated := make(map[string]jsontext.Value)
		if err := json.Unmarshal(raw, &annotated); err != nil {
			continue
		}
		b, _ := json.Marshal(m.IsMinimized)
		annotated["is_minimized"] = b
		b, _ = json.Marshal(m.MinimizedReason)
		annotated["minimized_reason"] = b
		if enc, err := json.Marshal(annotated); err == nil {
			comments[i] = enc
		}
	}

	out, err := json.Marshal(comments)
	if err != nil {
		return restBody
	}
	return out
}

// ghFetchMinimized paginates the GraphQL comments enrichment query, returning
// all commentMinimized nodes for the given issue/PR.
func (p *proxy) ghFetchMinimized(ctx context.Context, pat, owner, repo string, number int) ([]commentMinimized, error) {
	var (
		all   []commentMinimized
		after *string
	)

	type ghMinimizedVars struct {
		Owner  string  `json:"owner"`
		Repo   string  `json:"repo"`
		Number int     `json:"number"`
		After  *string `json:"after,omitzero"`
	}
	for {
		payload := struct {
			Query     string `json:"query"`
			Variables any    `json:"variables,omitzero"`
		}{
			Query: ghCommentsEnrichQuery,
			Variables: ghMinimizedVars{
				Owner:  owner,
				Repo:   repo,
				Number: number,
				After:  after,
			},
		}
		reqBody, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal: %w", err)
		}

		req, err := yetwork.NewRequest(ctx, http.MethodPost, ghGraphQLURL, bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+pat)
		req.Header.Set("Content-Type", "application/json")

		resp, err := p.client.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			return nil, fmt.Errorf("graphql status %d: %s", resp.StatusCode, bytes.TrimSpace(body))
		}

		var envelope struct {
			Data   jsontext.Value `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.UnmarshalRead(resp.Body, &envelope); err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("decode: %w", err)
		}
		resp.Body.Close()

		if len(envelope.Errors) > 0 {
			return nil, fmt.Errorf("graphql: %s", envelope.Errors[0].Message)
		}

		var data struct {
			Repository struct {
				IssueOrPullRequest struct {
					Comments struct {
						Nodes    []commentMinimized `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"comments"`
				} `json:"issueOrPullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			return nil, fmt.Errorf("decode data: %w", err)
		}

		comments := data.Repository.IssueOrPullRequest.Comments
		all = append(all, comments.Nodes...)

		if !comments.PageInfo.HasNextPage {
			break
		}
		cursor := comments.PageInfo.EndCursor
		after = &cursor
	}
	return all, nil
}

func splitPath(value string) []string {
	value = strings.TrimPrefix(value, "/")
	if value == "" {
		return nil
	}
	return strings.Split(value, "/")
}

func isIssueCreate(method, apiPath string) bool {
	if method != http.MethodPost {
		return false
	}
	segs := splitPath(apiPath)
	return len(segs) == 4 && segs[0] == "repos" && segs[3] == "issues"
}

func (p *proxy) validateIssueLabels(ctx context.Context, pat, owner, repo string, body []byte) error {
	if len(body) == 0 {
		return nil
	}
	var req struct {
		Labels []string `json:"labels"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return fmt.Errorf("invalid issue body: %w", err)
	}
	if len(req.Labels) == 0 {
		return nil
	}

	labelsURL := (&url.URL{
		Scheme:   "https",
		Host:     "api.github.com",
		Path:     path.Join("/repos", owner, repo, "labels"),
		RawQuery: "per_page=100",
	}).String()
	lr, err := yetwork.NewRequest(ctx, http.MethodGet, labelsURL, nil)
	if err != nil {
		return fmt.Errorf("build labels request: %w", err)
	}
	lr.Header.Set("Authorization", "Bearer "+pat)
	lr.Header.Set("Accept", "application/vnd.github+json")

	resp, err := p.client.Do(lr)
	if err != nil {
		return fmt.Errorf("fetch labels: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch labels: status %d", resp.StatusCode)
	}

	var ghLabels []struct {
		Name string `json:"name"`
	}
	if err := json.UnmarshalRead(resp.Body, &ghLabels); err != nil {
		return fmt.Errorf("decode labels: %w", err)
	}
	valid := make(map[string]bool, len(ghLabels))
	for _, l := range ghLabels {
		valid[l.Name] = true
	}

	var bad []string
	for _, l := range req.Labels {
		if !valid[l] {
			bad = append(bad, l)
		}
	}
	if len(bad) > 0 {
		names := make([]string, 0, len(valid))
		for n := range valid {
			names = append(names, n)
		}
		slices.Sort(names)
		return fmt.Errorf("invalid labels %q; valid labels: %s", bad, strings.Join(names, ", "))
	}
	return nil
}

// isCommentsGET reports whether the request is a GET for issue/PR comments.
func isCommentsGET(method, apiPath string) (owner, repo string, number int, ok bool) {
	if method != http.MethodGet {
		return "", "", 0, false
	}
	segs := splitPath(apiPath)
	// /repos/{owner}/{repo}/issues/{number}/comments
	// -> 6 segments
	if len(segs) != 6 {
		return "", "", 0, false
	}
	if segs[0] != "repos" || segs[3] != "issues" || segs[5] != "comments" {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(segs[4])
	if err != nil {
		return "", "", 0, false
	}
	return segs[1], segs[2], n, true
}

func isIssueGET(method, apiPath string) (owner, repo string, number int, ok bool) {
	if method != http.MethodGet {
		return "", "", 0, false
	}
	segs := splitPath(apiPath)
	if len(segs) != 5 || segs[0] != "repos" || segs[3] != "issues" {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(segs[4])
	if err != nil {
		return "", "", 0, false
	}
	return segs[1], segs[2], n, true
}

func isIssueSearchGET(method, apiPath string) bool {
	return method == http.MethodGet && apiPath == "/search/issues"
}

type ghSearchUser struct {
	Login string `json:"login"`
	ID    int    `json:"id"`
}

type ghSearchLabel struct {
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type ghSearchIssueMetadata struct {
	Number    int             `json:"number"`
	Title     string          `json:"title"`
	Labels    []ghSearchLabel `json:"labels"`
	State     string          `json:"state"`
	Locked    bool            `json:"locked"`
	Assignees []ghSearchUser  `json:"assignees"`
	Milestone *jsontext.Value `json:"milestone"`
	Comments  int             `json:"comments"`
	CreatedAt string          `json:"created_at"`
	UpdatedAt string          `json:"updated_at"`
	ClosedAt  *string         `json:"closed_at"`
	Assignee  *ghSearchUser   `json:"assignee"`
	ClosedBy  *ghSearchUser   `json:"closed_by"`
}

type ghSearchIssue struct {
	ghSearchIssueMetadata
	Body *string `json:"body"`
}

type shapedGHSearchIssue struct {
	ghSearchIssueMetadata
	BodyPresent bool `json:"body_present"`
	BodyBytes   int  `json:"body_bytes"`
}

func shapeGHSearch(body []byte) ([]byte, error) {
	var object map[string]jsontext.Value
	if err := json.Unmarshal(body, &object); err != nil || object == nil {
		return nil, errors.New("invalid search envelope")
	}
	var upstream struct {
		TotalCount        int              `json:"total_count"`
		IncompleteResults bool             `json:"incomplete_results"`
		Items             []jsontext.Value `json:"items"`
	}
	if raw, ok := object["total_count"]; !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &upstream.TotalCount) != nil {
		return nil, errors.New("invalid search total_count")
	}
	if raw, ok := object["incomplete_results"]; !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &upstream.IncompleteResults) != nil {
		return nil, errors.New("invalid search incomplete_results")
	}
	if raw, ok := object["items"]; !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &upstream.Items) != nil || upstream.Items == nil {
		return nil, errors.New("invalid search items")
	}
	items := make([]shapedGHSearchIssue, len(upstream.Items))
	for i, raw := range upstream.Items {
		var itemObject map[string]jsontext.Value
		if err := json.Unmarshal(raw, &itemObject); err != nil || itemObject == nil {
			return nil, errors.New("invalid search item")
		}
		var item ghSearchIssue
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		var decodedBody string
		if item.Body != nil {
			decodedBody = *item.Body
		}
		items[i] = shapedGHSearchIssue{
			ghSearchIssueMetadata: item.ghSearchIssueMetadata,
			BodyPresent:           decodedBody != "",
			BodyBytes:             len([]byte(decodedBody)),
		}
	}
	return json.Marshal(struct {
		TotalCount        int                   `json:"total_count"`
		IncompleteResults bool                  `json:"incomplete_results"`
		Items             []shapedGHSearchIssue `json:"items"`
	}{upstream.TotalCount, upstream.IncompleteResults, items}, json.FormatNilSliceAsNull(true))
}

func ghNextLink(header string) string {
	for part := range strings.SplitSeq(header, ",") {
		fields := strings.Split(part, ";")
		if len(fields) < 2 {
			continue
		}
		next := false
		for _, field := range fields[1:] {
			if strings.TrimSpace(field) == `rel="next"` {
				next = true
				break
			}
		}
		if next {
			return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(fields[0]), "<"), ">")
		}
	}
	return ""
}

type ghTimelineUser struct {
	Login *string `json:"login"`
}

type ghTimelineLabel struct {
	Name *string `json:"name"`
}

type ghTimelineRename struct {
	From *string `json:"from"`
	To   *string `json:"to"`
}

type ghTimelineRepository struct {
	FullName *string `json:"full_name"`
}

type ghTimelineSourceIssue struct {
	Number     *int                  `json:"number"`
	Title      *string               `json:"title"`
	State      *string               `json:"state"`
	HTMLURL    *string               `json:"html_url"`
	Repository *ghTimelineRepository `json:"repository"`
}

type ghTimelineSource struct {
	Type  *string                `json:"type"`
	Issue *ghTimelineSourceIssue `json:"issue"`
}

type ghTimelineReactions struct {
	PlusOne  int `json:"+1,omitzero"`
	MinusOne int `json:"-1,omitzero"`
	Laugh    int `json:"laugh,omitzero"`
	Hooray   int `json:"hooray,omitzero"`
	Confused int `json:"confused,omitzero"`
	Heart    int `json:"heart,omitzero"`
	Rocket   int `json:"rocket,omitzero"`
	Eyes     int `json:"eyes,omitzero"`
}

func (r ghTimelineReactions) compact() *ghTimelineReactions {
	compact := ghTimelineReactions{
		PlusOne:  max(r.PlusOne, 0),
		MinusOne: max(r.MinusOne, 0),
		Laugh:    max(r.Laugh, 0),
		Hooray:   max(r.Hooray, 0),
		Confused: max(r.Confused, 0),
		Heart:    max(r.Heart, 0),
		Rocket:   max(r.Rocket, 0),
		Eyes:     max(r.Eyes, 0),
	}
	if compact == (ghTimelineReactions{}) {
		return nil
	}
	return &compact
}

type ghTimelineID struct {
	value   int64
	present bool
}

func (id *ghTimelineID) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		return errors.New("invalid timeline id")
	}
	var value int64
	if err := json.UnmarshalDecode(dec, &value); err != nil {
		return err
	}
	id.value = value
	id.present = true
	return nil
}

func (id ghTimelineID) output() *int64 {
	if !id.present {
		return nil
	}
	return &id.value
}

type ghTimelineEvent struct {
	ID          ghTimelineID        `json:"id"`
	Event       string              `json:"event"`
	Actor       *ghTimelineUser     `json:"actor"`
	User        *ghTimelineUser     `json:"user"`
	CreatedAt   *string             `json:"created_at"`
	UpdatedAt   *string             `json:"updated_at"`
	Body        *string             `json:"body"`
	HTMLURL     *string             `json:"html_url"`
	Reactions   ghTimelineReactions `json:"reactions"`
	Assignee    *ghTimelineUser     `json:"assignee"`
	Assigner    *ghTimelineUser     `json:"assigner"`
	Label       *ghTimelineLabel    `json:"label"`
	Rename      *ghTimelineRename   `json:"rename"`
	StateReason *string             `json:"state_reason"`
	LockReason  *string             `json:"lock_reason"`
	CommitID    *string             `json:"commit_id"`
	CommitURL   *string             `json:"commit_url"`
	Source      *ghTimelineSource   `json:"source"`
}

func validGHTimelineEvent(event ghTimelineEvent) bool {
	if event.Event == "" {
		return false
	}
	if event.ID.present {
		return event.ID.value > 0
	}
	switch event.Event {
	case "committed", "line-commented", "commit-commented", "cross-referenced":
		return true
	default:
		return false
	}
}

type ghNullableString struct {
	value *string
}

func (s ghNullableString) MarshalJSONTo(enc *jsontext.Encoder) error {
	return json.MarshalEncode(enc, s.value)
}

type shapedGHSourceIssue struct {
	Number     *int    `json:"number,omitzero"`
	Title      *string `json:"title,omitzero"`
	State      *string `json:"state,omitzero"`
	HTMLURL    *string `json:"html_url,omitzero"`
	Repository *string `json:"repository,omitzero"`
}

type shapedGHSource struct {
	Type  *string              `json:"type,omitzero"`
	Issue *shapedGHSourceIssue `json:"issue,omitzero"`
}

type shapedGHTimelineEvent struct {
	ID              *int64               `json:"id,omitzero"`
	Event           string               `json:"event"`
	Actor           *string              `json:"actor,omitzero"`
	CreatedAt       *string              `json:"created_at,omitzero"`
	UpdatedAt       *string              `json:"updated_at,omitzero"`
	Body            *string              `json:"body,omitzero"`
	HTMLURL         *string              `json:"html_url,omitzero"`
	IsMinimized     *bool                `json:"is_minimized,omitzero"`
	MinimizedReason *ghNullableString    `json:"minimized_reason,omitzero"`
	Reactions       *ghTimelineReactions `json:"reactions,omitzero"`
	Assignee        *string              `json:"assignee,omitzero"`
	Assigner        *string              `json:"assigner,omitzero"`
	Label           *string              `json:"label,omitzero"`
	From            *string              `json:"from,omitzero"`
	To              *string              `json:"to,omitzero"`
	Reason          *string              `json:"reason,omitzero"`
	CommitID        *string              `json:"commit_id,omitzero"`
	CommitURL       *string              `json:"commit_url,omitzero"`
	Source          *shapedGHSource      `json:"source,omitzero"`
}

func (p *proxy) ghFetchTimeline(ctx context.Context, pat, owner, repo string, number int) ([]ghTimelineEvent, error) {
	next := (&url.URL{
		Scheme:   "https",
		Host:     "api.github.com",
		Path:     path.Join("/repos", owner, repo, "issues", strconv.Itoa(number), "timeline"),
		RawQuery: "per_page=100",
	}).String()
	var timeline []ghTimelineEvent
	requested := make(map[string]struct{})
	for next != "" {
		if _, ok := requested[next]; ok {
			return nil, errors.New("repeated timeline pagination URL")
		}
		requested[next] = struct{}{}
		req, err := yetwork.NewRequest(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+pat)
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := p.client.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("timeline status %d", resp.StatusCode)
		}
		var page []ghTimelineEvent
		if err := json.Unmarshal(body, &page); err != nil || page == nil {
			return nil, errors.New("invalid timeline page")
		}
		for _, event := range page {
			if !validGHTimelineEvent(event) {
				return nil, errors.New("invalid timeline event")
			}
		}
		timeline = append(timeline, page...)
		next = ghNextLink(resp.Header.Get("Link"))
	}
	return timeline, nil
}

func ghTimelineLogin(user *ghTimelineUser) *string {
	if user == nil {
		return nil
	}
	return user.Login
}

func shapeGHSource(source *ghTimelineSource) *shapedGHSource {
	if source == nil {
		return nil
	}
	shaped := &shapedGHSource{Type: source.Type}
	if source.Issue != nil {
		shaped.Issue = &shapedGHSourceIssue{
			Number:  source.Issue.Number,
			Title:   source.Issue.Title,
			State:   source.Issue.State,
			HTMLURL: source.Issue.HTMLURL,
		}
		if source.Issue.Repository != nil {
			shaped.Issue.Repository = source.Issue.Repository.FullName
		}
	}
	return shaped
}

func shapeGHComment(event ghTimelineEvent, minimized map[int64]commentMinimized) shapedGHTimelineEvent {
	actor := ghTimelineLogin(event.Actor)
	if actor == nil {
		actor = ghTimelineLogin(event.User)
	}
	shaped := shapedGHTimelineEvent{
		ID:        event.ID.output(),
		Event:     event.Event,
		Actor:     actor,
		CreatedAt: event.CreatedAt,
		Body:      event.Body,
		HTMLURL:   event.HTMLURL,
		Reactions: event.Reactions.compact(),
	}
	if event.UpdatedAt != nil && (event.CreatedAt == nil || *event.UpdatedAt != *event.CreatedAt) {
		shaped.UpdatedAt = event.UpdatedAt
	}
	if minimized != nil {
		metadata := minimized[event.ID.value]
		shaped.IsMinimized = &metadata.IsMinimized
		shaped.MinimizedReason = &ghNullableString{}
		if metadata.IsMinimized && metadata.MinimizedReason != "" {
			shaped.MinimizedReason.value = &metadata.MinimizedReason
		}
	}
	return shaped
}

func shapeGHTimeline(timeline []ghTimelineEvent, minimized map[int64]commentMinimized) []shapedGHTimelineEvent {
	shaped := make([]shapedGHTimelineEvent, len(timeline))
	for i, event := range timeline {
		if event.Event == "commented" {
			shaped[i] = shapeGHComment(event, minimized)
			continue
		}

		compact := shapedGHTimelineEvent{
			ID:        event.ID.output(),
			Event:     event.Event,
			Actor:     ghTimelineLogin(event.Actor),
			CreatedAt: event.CreatedAt,
		}
		recognized := true
		switch event.Event {
		case "assigned", "unassigned":
			compact.Assignee = ghTimelineLogin(event.Assignee)
			compact.Assigner = ghTimelineLogin(event.Assigner)
		case "labeled", "unlabeled":
			if event.Label != nil {
				compact.Label = event.Label.Name
			}
		case "renamed":
			if event.Rename != nil {
				compact.From = event.Rename.From
				compact.To = event.Rename.To
			}
		case "closed", "reopened":
			compact.Reason = event.StateReason
		case "locked", "unlocked":
			compact.Reason = event.LockReason
		case "mentioned":
		case "committed", "referenced":
		case "cross-referenced":
			compact.Source = shapeGHSource(event.Source)
		default:
			recognized = false
		}
		if recognized {
			compact.CommitID = event.CommitID
			compact.CommitURL = event.CommitURL
		}
		shaped[i] = compact
	}
	return shaped
}

func (p *proxy) composeGHIssue(ctx context.Context, pat, owner, repo string, number int, issueBody []byte) ([]byte, error) {
	var issue map[string]jsontext.Value
	if err := json.Unmarshal(issueBody, &issue); err != nil || issue == nil {
		return nil, errors.New("invalid issue response")
	}
	timeline, err := p.ghFetchTimeline(ctx, pat, owner, repo, number)
	if err != nil {
		return nil, err
	}

	var minimized map[int64]commentMinimized
	hasComments := false
	for _, event := range timeline {
		if event.Event == "commented" {
			hasComments = true
		}
	}
	if hasComments {
		enrichCtx, cancel := context.WithTimeout(ctx, ghCommentsEnrichTimeout)
		metadata, fetchErr := p.ghFetchMinimized(enrichCtx, pat, owner, repo, number)
		cancel()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if fetchErr != nil {
			p.logger.Warn("gh graphql enrichment failed", "err", fetchErr)
		} else {
			minimized = make(map[int64]commentMinimized, len(metadata))
			for _, item := range metadata {
				minimized[int64(item.DatabaseID)] = item
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	shapedTimeline := shapeGHTimeline(timeline, minimized)
	return json.Marshal(struct {
		Issue    jsontext.Value          `json:"issue"`
		Timeline []shapedGHTimelineEvent `json:"timeline"`
	}{issueBody, shapedTimeline})
}

func writeGHBadGateway(w http.ResponseWriter) {
	w.Header().Del("Content-Length")
	w.Header().Del("Content-Encoding")
	w.Header().Del("Content-Type")
	http.Error(w, "upstream response invalid", http.StatusBadGateway)
}

// serveGH forwards a /gh request to api.github.com after
// enforcing the ACL and acquiring a concurrency permit. The /gh
// prefix is stripped, the PAT is injected as a Bearer token,
// and GitHub-standard headers are set.
func (p *proxy) serveGH(w http.ResponseWriter, r *http.Request) {
	if p.github == nil {
		http.Error(w, "GitHub integration disabled", http.StatusServiceUnavailable)
		return
	}

	// Strip the /gh prefix and clean traversal segments so the
	// ACL check runs against the resolved path.
	apiPath := path.Clean(strings.TrimPrefix(r.URL.Path, "/gh"))

	owner, repo := ghRepoPath(apiPath)
	queryRepos := ghQueryRepos(r.URL.Query())

	// Must have at least one repo reference (path or query).
	if owner == "" && len(queryRepos) == 0 {
		http.Error(w, "could not extract owner/repo from request", http.StatusBadRequest)
		return
	}

	if owner != "" {
		switch p.github.acl.Check(r.Method, apiPath, owner, repo) {
		case security.ACLDenyUnknown:
			http.Error(w, "repo not authorized", http.StatusForbidden)
			return
		case security.ACLDenyUnmapped:
			http.Error(w, "permission denied: endpoint not mapped", http.StatusForbidden)
			return
		}
	}

	// Query-only (search): consult the ACL
	// using the first query repo to resolve
	// the endpoint. The repo: qualifiers
	// rely on PAT scope for authorization;
	// the ACL only gates the endpoint shape.
	if owner == "" {
		qr := queryRepos[0]
		slash := strings.IndexByte(qr, '/')
		if slash <= 0 || slash >= len(qr)-1 {
			http.Error(w, "invalid repo qualifier", http.StatusBadRequest)
			return
		}
		qOwner, qRepo := strings.ToLower(qr[:slash]), strings.ToLower(qr[slash+1:])
		switch p.github.acl.Check(r.Method, apiPath, qOwner, qRepo) {
		case security.ACLDenyUnknown, security.ACLDenyUnmapped:
			http.Error(w, "path not authorized", http.StatusForbidden)
			return
		}
	}

	p.logger.Info("gh forward", "owner", owner, "repo", repo, "queryRepos", queryRepos, "apiPath", apiPath)

	select {
	case p.gh <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-p.gh }()

	var issueHost string
	if isIssueCreate(r.Method, apiPath) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		issueHost = host
		now := time.Now().Unix()
		if prev, loaded := p.lastFiled.Swap(host, now); loaded && now-prev.(int64) < 10 {
			p.lastFiled.Store(host, prev)
			w.Header().Set("Retry-After", "10")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": "issue filing is rate limited to one per 10 seconds",
			})
			return
		}
	}

	pat := p.github.pat

	if isIssueCreate(r.Method, apiPath) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			p.lastFiled.Delete(issueHost)
			http.Error(w, "issue body read error", http.StatusBadRequest)
			return
		}
		if err := p.validateIssueLabels(r.Context(), pat, owner, repo, body); err != nil {
			p.lastFiled.Delete(issueHost)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	ghURL := "https://api.github.com" + apiPath
	if r.URL.RawQuery != "" {
		ghURL += "?" + r.URL.RawQuery
	}
	outReq, err := yetwork.NewRequest(r.Context(), r.Method, ghURL, r.Body)
	if err != nil {
		http.Error(w, "failed to build upstream request", http.StatusInternalServerError)
		return
	}
	outReq.Header.Set("Authorization", "Bearer "+pat)
	outReq.Header.Set("Accept", "application/vnd.github+json")

	resp, err := p.client.Do(outReq)
	if err != nil {
		if issueHost != "" {
			p.lastFiled.Delete(issueHost)
		}
		p.logger.Error("gh upstream error", "err", err)
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if issueHost != "" && resp.StatusCode >= 300 {
		p.lastFiled.Delete(issueHost)
	}

	copyHeaders(w, resp.Header)
	for _, h := range ghScopeHeaders {
		w.Header().Del(h)
	}
	// Keep pagination on-proxy: clients
	// follow Link rel="next" verbatim.
	rewriteGHLinks(w.Header(), r.Host)

	if isIssueSearchGET(r.Method, apiPath) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			p.logger.Warn("gh search shaping failed", "err", err)
			writeGHBadGateway(w)
			return
		}
		shaped, err := shapeGHSearch(body)
		if err != nil {
			p.logger.Warn("gh search shaping failed", "err", err)
			writeGHBadGateway(w)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(shaped)))
		w.WriteHeader(resp.StatusCode)
		w.Write(shaped)
		return
	}

	iOwner, iRepo, iNumber, isIssue := isIssueGET(r.Method, apiPath)
	if isIssue && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		issueBody, err := io.ReadAll(resp.Body)
		if err != nil {
			p.logger.Warn("gh issue composition failed", "err", err)
			writeGHBadGateway(w)
			return
		}
		composed, err := p.composeGHIssue(r.Context(), pat, iOwner, iRepo, iNumber, issueBody)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			p.logger.Warn("gh issue composition failed", "err", err)
			writeGHBadGateway(w)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(composed)))
		w.WriteHeader(resp.StatusCode)
		w.Write(composed)
		return
	}

	// Enrich comments GET responses with isMinimized metadata from GraphQL.
	// Non-matching or non-2xx responses stream through. #323
	cOwner, cRepo, cNumber, isComments := isCommentsGET(r.Method, apiPath)
	if isComments && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			p.logger.Warn("gh graphql enrichment failed", "err", err)
			w.WriteHeader(resp.StatusCode)
			return
		}
		enriched := p.ghEnrichComments(r.Context(), pat, cOwner, cRepo, cNumber, body)
		w.Header().Set("Content-Length", strconv.Itoa(len(enriched)))
		w.WriteHeader(resp.StatusCode)
		w.Write(enriched)
		return
	}

	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func rewriteGHLinks(h http.Header, host string) {
	base := (&url.URL{
		Scheme: "http",
		Host:   host,
		Path:   "/gh/",
	}).String()
	links := h["Link"]
	for i, v := range links {
		links[i] = strings.ReplaceAll(v, "https://api.github.com/", base)
	}
}
