package supermarket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

const logPostTimeout = 5 * time.Second

// TeeHandler tees slog records:
// synchronously to a local handler and
// asynchronously (JSONL) to a bounded
// channel drained by [TeeHandler.Push].
// Overflow drops silently; push failures
// never propagate.
type TeeHandler struct {
	local     slog.Handler
	json      slog.Handler
	queue     chan []byte
	client    *http.Client
	remoteURL string
}

type LoggerOptions struct {
	Debug     bool
	Central   slog.Handler
	RemoteURL string
	Client    *http.Client
}

// NewLogger writes local text logs and optionally tees them to one explicit
// sink.
func NewLogger(ctx context.Context, local io.Writer, component string, options LoggerOptions) (*slog.Logger, func()) {
	level := slog.LevelInfo
	if options.Debug {
		level = slog.LevelDebug
	}
	h := &TeeHandler{local: slog.NewTextHandler(local, &slog.HandlerOptions{Level: level}), json: options.Central}
	if options.RemoteURL != "" {
		queue := make(chan []byte, 128)
		h.json = slog.NewJSONHandler(queueWriter{queue}, nil)
		h.queue = queue
		h.client = options.Client
		h.remoteURL = options.RemoteURL
	}
	logger := slog.New(h).With("component", component)
	if options.RemoteURL == "" {
		return logger, noLogCleanup
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); h.Push(ctx) }()
	return logger, func() { cancel(); <-done }
}

func noLogCleanup() {}

func (h *TeeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.local.Enabled(ctx, level)
}

func (h *TeeHandler) Handle(ctx context.Context, r slog.Record) error {
	if h.json == nil {
		return h.local.Handle(ctx, r)
	}
	return errors.Join(h.local.Handle(ctx, r), h.json.Handle(ctx, r))
}

func (h *TeeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	derived := &TeeHandler{local: h.local.WithAttrs(attrs)}
	if h.json != nil {
		derived.json = h.json.WithAttrs(attrs)
	}
	return derived
}

func (h *TeeHandler) WithGroup(name string) slog.Handler {
	derived := &TeeHandler{local: h.local.WithGroup(name)}
	if h.json != nil {
		derived.json = h.json.WithGroup(name)
	}
	return derived
}

// Push blocks, draining the queue every 1s via
// flush. On ctx.Done it performs one final flush
// then returns. Push returning is the flush
// barrier — callers that must not exit before
// the tail is pushed wait for Push to return.
func (h *TeeHandler) Push(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			h.flush()
			return
		case <-ticker.C:
			h.flush()
		}
	}
}

func (h *TeeHandler) flush() {
	var batch bytes.Buffer
	for {
		select {
		case line := <-h.queue:
			if len(line) > security.MaxLogBody {
				// Oversized line: drop. Pushing is best-effort.
				continue
			}
			if batch.Len()+len(line) > security.MaxLogBody {
				h.post(batch.Bytes())
				batch.Reset()
			}
			batch.Write(line)
		default:
			if batch.Len() > 0 {
				h.post(batch.Bytes())
			}
			return
		}
	}
}

// queueWriter implements [io.Writer]
// for the JSON handler output. slog
// documents "Each call to Handle
// results in a single serialized call
// to io.Writer.Write" for JSONHandler,
// so each Write call is one complete
// JSONL record. Write clones p (slog
// reuses its internal buffer) and does
// a nonblocking send; full queue drops
// the record.
type queueWriter struct {
	queue chan []byte
}

func (w queueWriter) Write(p []byte) (int, error) {
	line := bytes.Clone(p)
	select {
	case w.queue <- line:
	default:
		// Pushing is best-effort; drop on overflow.
	}
	return len(p), nil
}

func (h *TeeHandler) post(body []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), logPostTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(ctx, http.MethodPost, h.remoteURL, bytes.NewReader(body))
	if err != nil {
		// Malformed URL at construction time; nothing to do.
		return
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	resp, err := h.client.Do(req)
	if err != nil {
		// Network failure; pushing is best-effort.
		return
	}
	// Drain and close body to reuse the
	// connection. Error is irrelevant — we
	// never act on the response payload.
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}
