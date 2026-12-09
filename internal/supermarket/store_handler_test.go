package supermarket

import (
	"bytes"
	"log/slog"
	"testing"
)

func TestStoreHandlerWritesCanonicalRecord(t *testing.T) {
	store := newTestStore(t)
	logger := slog.New(NewStoreHandler(store, new(Broadcaster)))
	logger.Info("hello world", "key", "val")
	fillActiveShard(t, store)
	lines, err := store.Query(t.Context(), &LogQuery{Host: "supermarket", Limit: 100}, nil, nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if got, want := len(lines), 1; got != want {
		t.Fatalf("len(lines) = %d, want %d", got, want)
	}
	if !bytes.Contains(lines[0], []byte("hello world")) {
		t.Errorf("line = %q, want hello world", lines[0])
	}
}
