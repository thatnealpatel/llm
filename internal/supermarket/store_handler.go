package supermarket

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
)

// StoreHandler writes supermarket's own
// log records to the [Store]. Routing
// write errors through slog would
// re-enter this handler.
type StoreHandler struct {
	json slog.Handler
}

func NewStoreHandler(store *Store, sse *Broadcaster) *StoreHandler {
	return &StoreHandler{json: slog.NewJSONHandler(&storeWriter{store: store, sse: sse}, nil)}
}

func (h *StoreHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.json.Enabled(ctx, level)
}

func (h *StoreHandler) Handle(ctx context.Context, r slog.Record) error {
	if err := h.json.Handle(ctx, r); err != nil {
		fmt.Fprintf(os.Stderr, "supermarket: store log: %v\n", err)
	}
	return nil
}

func (h *StoreHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &StoreHandler{json: h.json.WithAttrs(attrs)}
}

func (h *StoreHandler) WithGroup(name string) slog.Handler {
	return &StoreHandler{json: h.json.WithGroup(name)}
}

// storeWriter adapts [slog.JSONHandler]
// output into [Store.AppendLog] calls.
// Each Write call from JSONHandler is a
// single complete JSONL record.
type storeWriter struct {
	store *Store
	sse   *Broadcaster
}

func (w *storeWriter) Write(p []byte) (int, error) {
	data := bytes.TrimSuffix(p, []byte{'\n'})
	if err := w.store.AppendLog("supermarket", p); err != nil {
		return 0, err
	}
	record, err := parseCanonicalRecord(data)
	if err != nil {
		return 0, err
	}
	w.sse.Broadcast(renderPayloadToText("supermarket", fmt.Sprint(record.ts), data))
	return len(p), nil
}
