package supermarket

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/client/local"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

const (
	refreshInterval = 24 * time.Hour
	gitPullTimeout  = 3 * time.Minute
)

type refreshed struct {
	At    time.Time         `json:"at"`
	Pulls map[string]string `json:"pulls"`
}

// Run serves supermarket until ctx is canceled.
func Run(ctx context.Context) (runErr error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}

	storeRoot := filepath.Join(home, ".supermarket")
	lock := security.LockProcess(storeRoot)
	defer lock.Close()

	runtime.SetBlockProfileRate(1_000_000)
	runtime.SetMutexProfileFraction(100)

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	store, err := NewStore(ctx, storeRoot)
	if err != nil {
		return fmt.Errorf("open log store: %w", err)
	}
	storeClosed := false
	defer func() {
		if !storeClosed {
			stop()
			runErr = errors.Join(runErr, store.Close())
		}
	}()
	sse := new(Broadcaster)
	logger, stopLogs := NewLogger(ctx, os.Stderr, "supermarket", LoggerOptions{Central: NewStoreHandler(store, sse)})
	defer stopLogs()

	var lastRefresh atomic.Pointer[refreshed]
	wikiMax := WikiMaxResults()
	stores := NewStores(logger, wikiMax, 50, 20)
	var live atomic.Pointer[Stores]
	live.Store(stores)

	healthFunc := func() map[string]string {
		m := make(map[string]string, 5)
		m[security.PathLogs] = "ok"
		m[security.PathDebug] = "ok"
		snap := live.Load()
		if snap == nil {
			return m
		}
		for _, ps := range snap.PluginStatuses() {
			p := path.Join("/", ps.Name)
			if ps.Err != nil {
				m[p] = "degraded: " + ps.Err.Error()
			} else {
				m[p] = "ok"
			}
		}
		return m
	}

	httpErrLog := slog.NewLogLogger(logger.Handler(), slog.LevelError)
	localClient := new(local.Client)
	policy, err := loadYFSPolicy(home)
	if err != nil {
		return fmt.Errorf("load YFS policy: %w", err)
	}
	authority, err := openYFS(ctx, policy)
	if err != nil {
		return fmt.Errorf("open YFS authority: %w", err)
	}
	defer func() { runErr = errors.Join(runErr, authority.close()) }()
	srv, err := yetwork.NewYetworkServer(ctx, localClient, stop, httpErrLog, healthFunc)
	if err != nil {
		return err
	}
	srv.GuardUntrusted(localClient)
	authority.routeYFS(srv, localClient)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/", pprof.Index)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	srv.TrustedMux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	srv.TrustedMux.Handle("GET /logs", sseHandler(store, sse, logger))
	srv.TrustedMux.HandleFunc("GET /refreshed", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		snap := lastRefresh.Load()
		if snap == nil {
			_, _ = w.Write([]byte("null\n"))
			return
		}
		_ = json.MarshalWrite(w, snap)
	})

	erdosDir, err := ErdosCloneDir()
	if err != nil {
		logger.Warn("resolve Erdos refresh directory", "err", err)
	}
	oeisDir, err := OeisCloneDir()
	if err != nil {
		logger.Warn("resolve OEIS refresh directory", "err", err)
	}
	var background sync.WaitGroup
	for _, project := range []string{"go", "build", "net", "crypto", "playground", "sys", "text", "tools", "vulndb", "website"} {
		background.Go(func() { newGoRefresher(storeRoot, project, logger).run(ctx) })
	}
	defer func() {
		stop()
		background.Wait()
	}()

	background.Go(func() { authority.pruneLoop(ctx, logger) })

	go refreshLoop(ctx, logger, &live, &lastRefresh, []string{erdosDir, oeisDir}, wikiMax)

	client := new(http.Client)
	h := newHandlers(store, &live, logger, sse, client)
	go newCLWatcher(localClient, logger).run(ctx)
	srv.TrustedMux.Handle("/gerrit/", h.gerritProxy(gerritHuman))
	srv.UntrustedMux.Handle("/gerrit/", h.gerritProxy(gerritAgent))
	srv.UntrustedMux.HandleFunc("POST /logs", h.serveLogs)
	srv.UntrustedMux.HandleFunc("POST /logs/query", h.serveLogQuery)
	h.routeDeposits(srv.UntrustedMux)
	srv.UntrustedMux.HandleFunc("POST "+security.PathWikipedia, h.serveWikipedia)
	srv.UntrustedMux.HandleFunc("POST "+security.PathOeis, h.serveOeis)
	srv.UntrustedMux.HandleFunc("POST "+security.PathErdos, h.serveErdos)
	srv.UntrustedMux.HandleFunc("GET /generations/{uuid}", h.serveGeneration)
	srv.UntrustedMux.HandleFunc("GET /usage", h.serveUsage)
	srv.UntrustedMux.HandleFunc("POST /generations", h.serveGenerationIngest)
	h.routeClaude(srv.UntrustedMux)
	h.routeFeedback(srv.UntrustedMux)

	go WatchDisk(ctx, storeRoot, logger)
	logger.Info("supermarket listening")
	serveErr := srv.Serve(ctx)
	stop()
	background.Wait()
	closeErr := store.Close()
	storeClosed = true
	return errors.Join(serveErr, closeErr)
}

func refreshLoop(ctx context.Context, logger *slog.Logger, live *atomic.Pointer[Stores], lastRefresh *atomic.Pointer[refreshed], cloneDirs []string, wikiMax int) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			logger.Info("refresh: starting cycle")

			live.Store(nil)

			pulls := make(map[string]string, len(cloneDirs))
			for _, dir := range cloneDirs {
				if dir == "" {
					continue
				}
				info, err := os.Stat(dir)
				if err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						logger.Warn("inspect refresh directory", "dir", dir, "err", err)
					}
					continue
				}
				if !info.IsDir() {
					continue
				}
				name := filepath.Base(dir)
				logger.Debug("refresh: pulling", "dir", dir)
				pullCtx, cancel := context.WithTimeout(ctx, gitPullTimeout)
				out, err := exec.CommandContext(pullCtx, "git", "-C", dir, "pull", "--ff-only").CombinedOutput()
				cancel()
				if err != nil {
					logger.Warn("refresh: git pull failed", "dir", dir, "err", err, "output", string(out))
					pulls[name] = err.Error()
				} else {
					logger.Debug("refresh: pull complete", "dir", dir)
					pulls[name] = "ok"
				}
			}

			stores := NewStores(logger, wikiMax, 50, 20)
			live.Store(stores)
			lastRefresh.Store(&refreshed{At: time.Now(), Pulls: pulls})
			logger.Info("refresh: cycle complete")
		}
	}
}

type subscriber struct {
	lines chan []byte
	done  chan struct{}
}

// Broadcaster fans out log lines to connected SSE clients.
type Broadcaster struct {
	mu      sync.Mutex
	clients map[*subscriber]struct{}
}

func (b *Broadcaster) subscribe() *subscriber {
	s := &subscriber{lines: make(chan []byte, 1024), done: make(chan struct{})}
	b.mu.Lock()
	if b.clients == nil {
		b.clients = make(map[*subscriber]struct{})
	}
	b.clients[s] = struct{}{}
	b.mu.Unlock()
	return s
}

func (b *Broadcaster) unsubscribe(s *subscriber) {
	close(s.done)
	b.mu.Lock()
	delete(b.clients, s)
	b.mu.Unlock()
}

// Broadcast sends data to all connected SSE clients.
func (b *Broadcaster) Broadcast(data []byte) {
	b.mu.Lock()
	clients := make([]*subscriber, 0, len(b.clients))
	for s := range b.clients {
		clients = append(clients, s)
	}
	b.mu.Unlock()
	for _, s := range clients {
		select {
		case s.lines <- data:
		case <-s.done:
		}
	}
}

type handlers struct {
	store  *Store
	logger *slog.Logger
	sse    *Broadcaster

	whoisFunc      func(ctx context.Context, addr string) (string, error)
	authorizeProxy func(ctx context.Context, addr string) (bool, error)

	claudeQuota  atomic.Pointer[float64]
	logs         chan struct{}
	logQueries   chan struct{}
	debug        chan struct{}
	maxDebugBody int64

	stores *atomic.Pointer[Stores]

	wiki  chan struct{}
	oeis  chan struct{}
	erdos chan struct{}

	gerritTarget *url.URL
	// Gerrit ReverseProxy uses only
	// Transport; Timeout and CheckRedirect
	// do not apply.
	client *http.Client
}

const (
	MaxConcurrentLogQueries = 4
	responseWriteTimeout    = 30 * time.Second
)

func newHandlers(store *Store, stores *atomic.Pointer[Stores], logger *slog.Logger, sse *Broadcaster, client *http.Client) *handlers {
	localClient := new(local.Client)
	whois := func(ctx context.Context, addr string) (string, error) {
		return yetwork.Whois(ctx, localClient, addr)
	}
	authorizeProxy := func(ctx context.Context, addr string) (bool, error) {
		peer, err := localClient.WhoIs(ctx, addr)
		if err != nil {
			return false, err
		}
		return peer.Node != nil && slices.Contains(peer.Node.Tags, security.TagProxy), nil
	}

	return &handlers{
		store:          store,
		logger:         logger,
		sse:            sse,
		whoisFunc:      whois,
		authorizeProxy: authorizeProxy,
		logs:           make(chan struct{}, security.MaxConcurrentLogs),
		logQueries:     make(chan struct{}, MaxConcurrentLogQueries),
		debug:          make(chan struct{}, security.MaxConcurrentDebug),
		maxDebugBody:   security.MaxDebugBody,
		stores:         stores,
		wiki:           make(chan struct{}, security.MaxConcurrentWiki),
		oeis:           make(chan struct{}, security.MaxConcurrentOeis),
		erdos:          make(chan struct{}, security.MaxConcurrentErdos),
		gerritTarget:   defaultGerritTarget(),
		client:         client,
	}
}

func sseHandler(store *Store, sse *Broadcaster, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		replayRecent(r.Context(), store, logger, w, flusher)

		subscriber := sse.subscribe()
		defer sse.unsubscribe(subscriber)

		for {
			select {
			case <-r.Context().Done():
				return
			case line := <-subscriber.lines:
				fmt.Fprintf(w, "data: %s\n\n", line)
				flusher.Flush()
			}
		}
	})
}

type LogQuery struct {
	Host      string `json:"host,omitempty"`
	HostMatch string `json:"host_match,omitempty"`
	Level     string `json:"level,omitempty"`
	After     int64  `json:"after,omitzero"`
	Before    int64  `json:"before,omitzero"`
	Match     string `json:"match,omitempty"`
	Limit     int    `json:"limit,omitzero"`
}

// At most four non-streaming log queries run concurrently; this is the
// only intentional resource bound on log queries. Waiting stops with
// the request.
func (h *handlers) serveLogQuery(w http.ResponseWriter, r *http.Request) {
	body, err := security.ReadAllLimited(r.Body, 4<<10)
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}

	var q LogQuery
	if len(body) > 0 {
		if err := json.Unmarshal(body, &q); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
	}
	if q.Limit < 0 {
		http.Error(w, "negative limit", http.StatusBadRequest)
		return
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.Limit > 500 {
		q.Limit = 500
	}
	if q.Level != "" {
		q.Level = ParseLevel(q.Level)
		if q.Level == "" {
			http.Error(w, "invalid level", http.StatusBadRequest)
			return
		}
	}

	var matchRE *regexp.Regexp
	if q.Match != "" {
		matchRE, err = regexp.Compile(q.Match)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid match regex: %v", err), http.StatusBadRequest)
			return
		}
	}
	if q.Host != "" && !security.HostnameRE.MatchString(q.Host) {
		http.Error(w, "invalid host", http.StatusBadRequest)
		return
	}
	var hostRE *regexp.Regexp
	if q.HostMatch != "" {
		hostRE, err = regexp.Compile(q.HostMatch)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid host_match regex: %v", err), http.StatusBadRequest)
			return
		}
	}

	select {
	case h.logQueries <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-h.logQueries }()
	lines, err := h.store.Query(r.Context(), &q, matchRE, hostRE)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		h.logger.Error("log query", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(responseWriteTimeout)); err != nil {
		h.logger.Warn("set log query write deadline", "err", err)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, line := range lines {
		if r.Context().Err() != nil {
			return
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			return
		}
	}
}

func (h *handlers) serveLogs(w http.ResponseWriter, r *http.Request) {
	select {
	case h.logs <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-h.logs }()

	body, err := security.ReadAllLimited(r.Body, security.MaxLogBody)
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}

	peer := h.resolvePeer(r)
	if len(bytes.TrimSpace(body)) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if err := h.store.AppendLog(peer, body); err != nil {
		if errors.Is(err, ErrInvalidRecord) {
			http.Error(w, "invalid canonical json", http.StatusBadRequest)
			return
		}
		h.logger.Error("append log", "peer", peer, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	records, _ := parseCanonicalJSONL(body)
	for _, record := range records {
		rendered := renderPayloadToText(peer, strconv.FormatInt(record.ts, 10), record.payload)
		h.sse.Broadcast(rendered)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handlers) serveWikipedia(w http.ResponseWriter, r *http.Request) {
	select {
	case h.wiki <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-h.wiki }()
	h.handleWikipedia(w, r)
}

func (h *handlers) serveOeis(w http.ResponseWriter, r *http.Request) {
	select {
	case h.oeis <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-h.oeis }()
	h.handleOeis(w, r)
}

func (h *handlers) serveErdos(w http.ResponseWriter, r *http.Request) {
	select {
	case h.erdos <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-h.erdos }()
	h.handleErdos(w, r)
}

func replayRecent(ctx context.Context, store *Store, logger *slog.Logger, w http.ResponseWriter, flusher http.Flusher) {
	lines, err := store.Query(ctx, &LogQuery{Limit: 10}, nil, nil)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		logger.Error("replay recent", "err", err)
		return
	}
	for _, line := range lines {
		fmt.Fprintf(w, "data: %s\n\n", line)
	}
	flusher.Flush()
}

func (h *handlers) resolvePeer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	name, err := h.whoisFunc(ctx, host)
	if err != nil {
		h.logger.Warn("whois failed", "remote", host, "err", err)
		return "unknown"
	}
	return name
}

func renderPayloadToText(host, ts string, payload []byte) []byte {
	prefix := fmt.Appendf(nil, "host=%s ts=%s ", host, ts)
	text := jsonlToText(payload)
	return append(prefix, text...)
}

func jsonlToText(data []byte) []byte {
	var m map[string]any
	if err := json.Unmarshal(data, &m, jsontext.AllowDuplicateNames(true)); err != nil {
		return nil
	}

	var buf bytes.Buffer
	writeField := func(k string, v any) {
		fmt.Fprintf(&buf, "%s=%s ", logToken(k), logToken(fmt.Sprint(v)))
	}
	for _, k := range [...]string{"time", "level", "msg"} {
		if v, ok := m[k]; ok {
			writeField(k, v)
			delete(m, k)
		}
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writeField(k, m[k])
	}

	return bytes.TrimRight(buf.Bytes(), " ")
}

func logToken(s string) string {
	for _, r := range s {
		if r == ' ' || r == '"' || r == '=' || !strconv.IsPrint(r) {
			return strconv.Quote(s)
		}
	}
	return s
}

func (h *handlers) serveGenerationIngest(w http.ResponseWriter, r *http.Request) {
	allowed, err := h.authorizeProxy(r.Context(), r.RemoteAddr)
	if err != nil || !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	body, err := security.ReadAllLimited(r.Body, 16<<10)
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	var generation Generation
	if err := json.Unmarshal(body, &generation); err != nil {
		http.Error(w, "invalid generation", http.StatusBadRequest)
		return
	}
	if err := h.store.PutGeneration(r.Context(), &generation); err != nil {
		if errors.Is(err, ErrInvalidRecord) {
			http.Error(w, "invalid generation", http.StatusBadRequest)
			return
		}
		h.logger.Error("generation ingest", "uuid", generation.UUID, "err", err)
		http.Error(w, "generation ingest failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handlers) serveGeneration(w http.ResponseWriter, r *http.Request) {
	generation, err := h.store.Generation(r.Context(), r.PathValue("uuid"))
	if err != nil {
		if isNotFound(err) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("generation lookup", "uuid", r.PathValue("uuid"), "err", err)
		http.Error(w, "generation lookup failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.MarshalWrite(w, generation); err != nil {
		h.logger.Error("generation response", "uuid", generation.UUID, "err", err)
	}
}

func (h *handlers) serveUsage(w http.ResponseWriter, r *http.Request) {
	usage, err := h.store.Usage(r.Context(), r.URL.Query().Get("session"), r.URL.Query().Get("host"))
	if err != nil {
		h.logger.Error("usage query", "err", err)
		http.Error(w, "usage query failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.MarshalWrite(w, usage); err != nil {
		h.logger.Error("usage response", "err", err)
	}
}
