package supermarket

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"uuid"
)

func generationID(t *testing.T) string {
	t.Helper()
	return uuid.NewV7().String()
}

func tokenCount(n int64) *int64 { return &n }
func latencyMs(n int64) *int64  { return &n }

func pointerValue[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func validGeneration(t *testing.T, store *Store) *Generation {
	t.Helper()
	return &Generation{
		UUID:            generationID(t),
		CreatedAtMillis: store.lifetimeStartMillis + 1,
		SessionID:       "session-1",
		RequestingHost:  "proxy-1",
		Backend:         "openrouter",
		Model:           "returned-model",
	}
}

func TestGenerationValidationAndIdempotency(t *testing.T) {
	store := newTestStore(t)
	generation := validGeneration(t, store)
	generation.InputTokens = tokenCount(12)
	generation.ProviderGenerationID = "provider-1"
	if err := store.PutGeneration(t.Context(), generation); err != nil {
		t.Fatalf("PutGeneration: %v", err)
	}

	duplicate := *generation
	duplicate.InputTokens = tokenCount(99)
	if err := store.PutGeneration(t.Context(), &duplicate); err != nil {
		t.Fatalf("PutGeneration duplicate: %v", err)
	}
	got, err := store.Generation(t.Context(), generation.UUID)
	if err != nil {
		t.Fatalf("Generation: %v", err)
	}
	if got, want := pointerValue(got.InputTokens), any(int64(12)); got != want {
		t.Errorf("input tokens = %v, want %v", got, want)
	}

	second := validGeneration(t, store)
	second.ProviderGenerationID = generation.ProviderGenerationID
	if err := store.PutGeneration(t.Context(), second); err != nil {
		t.Fatalf("PutGeneration repeated provider ID: %v", err)
	}

	for _, test := range []struct {
		name   string
		mutate func(*Generation)
	}{
		{"BadUUID", func(g *Generation) { g.UUID = "not-a-uuid" }},
		{"EmptySession", func(g *Generation) { g.SessionID = "" }},
		{"NegativeOutputTokens", func(g *Generation) { g.OutputTokens = tokenCount(-1) }},
		{"NegativeFirstOutputMillis", func(g *Generation) { g.FirstOutputMillis = latencyMs(-1) }},
		{"NegativeTotalMillis", func(g *Generation) { g.TotalMillis = latencyMs(-1) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := *validGeneration(t, store)
			test.mutate(&invalid)
			if err := store.PutGeneration(t.Context(), &invalid); !errors.Is(err, ErrInvalidRecord) {
				t.Errorf("PutGeneration error = %v, want %v", err, ErrInvalidRecord)
			}
		})
	}
}

func TestUsagePreservesMissingAndReportedTotals(t *testing.T) {
	store := newTestStore(t)
	first := validGeneration(t, store)
	first.InputTokens = tokenCount(10)
	first.TotalTokens = tokenCount(99)
	if err := store.PutGeneration(t.Context(), first); err != nil {
		t.Fatalf("PutGeneration first: %v", err)
	}
	child := validGeneration(t, store)
	child.RequestingHost = "proxy-2"
	child.InputTokens = tokenCount(5)
	child.CachedInputTokens = tokenCount(3)
	child.OutputTokens = tokenCount(2)
	if err := store.PutGeneration(t.Context(), child); err != nil {
		t.Fatalf("PutGeneration child: %v", err)
	}
	otherSession := validGeneration(t, store)
	otherSession.SessionID = "session-2"
	otherSession.RequestingHost = "proxy-2"
	otherSession.InputTokens = tokenCount(20)
	otherSession.OutputTokens = tokenCount(7)
	if err := store.PutGeneration(t.Context(), otherSession); err != nil {
		t.Fatalf("PutGeneration other session: %v", err)
	}

	usage, err := store.Usage(t.Context(), "session-1", "proxy-2")
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if got, want := pointerValue(usage.Session.TotalTokens), any(int64(99)); got != want {
		t.Errorf("session total tokens = %v, want %v", got, want)
	}
	if got, want := pointerValue(usage.Session.InputTokens), any(int64(15)); got != want {
		t.Errorf("session input tokens = %v, want %v", got, want)
	}
	if got, want := pointerValue(usage.Session.CachedInputTokens), any(int64(3)); got != want {
		t.Errorf("session cached input tokens = %v, want %v", got, want)
	}
	if got, want := pointerValue(usage.Lifetime.InputTokens), any(int64(35)); got != want {
		t.Errorf("lifetime input tokens = %v, want %v", got, want)
	}
	if got, want := pointerValue(usage.Lifetime.TotalTokens), any(int64(99)); got != want {
		t.Errorf("lifetime total tokens = %v, want provider-reported %v", got, want)
	}
	if !slices.Contains(usage.Lifetime.Partial, "total_tokens") {
		t.Errorf("lifetime partial = %v, want total_tokens", usage.Lifetime.Partial)
	}
	if usage.Host == nil {
		t.Fatalf("host usage = nil, want value")
	}
	if got, want := pointerValue(usage.Host.OutputTokens), any(int64(9)); got != want {
		t.Errorf("host output tokens = %v, want %v", got, want)
	}
	if usage.LifetimeStartMillis != store.lifetimeStartMillis {
		t.Errorf("lifetime start = %d, want %d", usage.LifetimeStartMillis, store.lifetimeStartMillis)
	}
}

func TestGenerationStartupPreservesDataAndLifetimeBoundary(t *testing.T) {
	root := filepath.Join(t.TempDir(), "db")
	spool := filepath.Join(t.TempDir(), "spool")
	first, err := newStore(t.Context(), root, spool)
	if err != nil {
		t.Fatalf("newStore first: %v", err)
	}
	generation := validGeneration(t, first)
	generation.OutputTokens = tokenCount(7)
	if err := first.PutGeneration(t.Context(), generation); err != nil {
		t.Fatalf("PutGeneration: %v", err)
	}
	boundary := first.lifetimeStartMillis
	if err := first.Close(); err != nil {
		t.Fatalf("Close first: %v", err)
	}

	second, err := newStore(t.Context(), root, spool)
	if err != nil {
		t.Fatalf("newStore second: %v", err)
	}
	t.Cleanup(func() {
		if err := second.Close(); err != nil {
			t.Errorf("Close second: %v", err)
		}
	})
	if got, want := second.lifetimeStartMillis, boundary; got != want {
		t.Errorf("lifetime start = %d, want %d", got, want)
	}
	got, err := second.Generation(t.Context(), generation.UUID)
	if err != nil {
		t.Fatalf("Generation: %v", err)
	}
	if got, want := pointerValue(got.OutputTokens), any(int64(7)); got != want {
		t.Errorf("output tokens = %v, want %v", got, want)
	}
}

func TestGenerationLatencyRoundTrip(t *testing.T) {
	s := newTestStore(t)
	t.Run("WithLatency", func(t *testing.T) {
		g := validGeneration(t, s)
		g.FirstOutputMillis = latencyMs(42)
		g.TotalMillis = latencyMs(500)
		if err := s.PutGeneration(t.Context(), g); err != nil {
			t.Fatalf("PutGeneration: %v", err)
		}
		got, err := s.Generation(t.Context(), g.UUID)
		if err != nil {
			t.Fatalf("Generation: %v", err)
		}
		if got, want := pointerValue(got.FirstOutputMillis), any(int64(42)); got != want {
			t.Errorf("first_output_millis = %v, want %v", got, want)
		}
		if got, want := pointerValue(got.TotalMillis), any(int64(500)); got != want {
			t.Errorf("total_millis = %v, want %v", got, want)
		}
	})
	t.Run("WithoutLatency", func(t *testing.T) {
		g := validGeneration(t, s)
		if err := s.PutGeneration(t.Context(), g); err != nil {
			t.Fatalf("PutGeneration: %v", err)
		}
		got, err := s.Generation(t.Context(), g.UUID)
		if err != nil {
			t.Fatalf("Generation: %v", err)
		}
		if got, want := pointerValue(got.FirstOutputMillis), any(nil); got != want {
			t.Errorf("first_output_millis = %v, want %v", got, want)
		}
		if got, want := pointerValue(got.TotalMillis), any(nil); got != want {
			t.Errorf("total_millis = %v, want %v", got, want)
		}
	})
	t.Run("ZeroLatency", func(t *testing.T) {
		g := validGeneration(t, s)
		g.FirstOutputMillis = latencyMs(0)
		g.TotalMillis = latencyMs(0)
		if err := s.PutGeneration(t.Context(), g); err != nil {
			t.Fatalf("PutGeneration: %v", err)
		}
		got, err := s.Generation(t.Context(), g.UUID)
		if err != nil {
			t.Fatalf("Generation: %v", err)
		}
		if got, want := pointerValue(got.FirstOutputMillis), any(int64(0)); got != want {
			t.Errorf("first_output_millis = %v, want %v", got, want)
		}
		if got, want := pointerValue(got.TotalMillis), any(int64(0)); got != want {
			t.Errorf("total_millis = %v, want %v", got, want)
		}
	})
}

func TestGenerationLatencyMigration(t *testing.T) {
	root := filepath.Join(t.TempDir(), "db")
	spool := filepath.Join(t.TempDir(), "spool")

	dbPath := filepath.Join(root, "logs.db")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_txlock=immediate&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	oldSchema := schema + `
CREATE TABLE IF NOT EXISTS generations (
    uuid                    TEXT PRIMARY KEY NOT NULL,
    created_at_millis       INTEGER NOT NULL,
    session_id              TEXT NOT NULL,
    requesting_host         TEXT NOT NULL,
    backend                 TEXT NOT NULL,
    model                   TEXT NOT NULL,
    provider_generation_id  TEXT,
    serving_provider        TEXT,
    input_tokens            INTEGER,
    output_tokens           INTEGER,
    total_tokens            INTEGER,
    cached_input_tokens     INTEGER,
    cache_write_tokens      INTEGER,
    reasoning_tokens        INTEGER,
    input_audio_tokens      INTEGER,
    input_video_tokens      INTEGER,
    output_audio_tokens     INTEGER,
    output_image_tokens     INTEGER
) STRICT;
CREATE INDEX IF NOT EXISTS generations_session ON generations(session_id, created_at_millis);
CREATE INDEX IF NOT EXISTS generations_host ON generations(requesting_host, created_at_millis);
CREATE INDEX IF NOT EXISTS generations_provider_generation ON generations(backend, provider_generation_id);
CREATE TABLE IF NOT EXISTS generation_metadata (
    singleton             INTEGER PRIMARY KEY CHECK (singleton = 1),
    lifetime_start_millis INTEGER NOT NULL
) STRICT;
`
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatalf("Exec old schema: %v", err)
	}
	id := generationID(t)
	if _, err := db.Exec(`INSERT INTO generations (uuid, created_at_millis, session_id, requesting_host, backend, model, input_tokens)
		VALUES (?, 1000, 'sess', 'host', 'openrouter', 'model', 7)`, id); err != nil {
		t.Fatalf("Insert pre-migration row: %v", err)
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO generation_metadata (singleton, lifetime_start_millis) VALUES (1, 100)`); err != nil {
		t.Fatalf("Insert metadata: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err := newStore(t.Context(), root, spool)
	if err != nil {
		t.Fatalf("newStore after migration: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	got, err := s.Generation(t.Context(), id)
	if err != nil {
		t.Fatalf("Generation: %v", err)
	}
	if got, want := pointerValue(got.InputTokens), any(int64(7)); got != want {
		t.Errorf("input tokens = %v, want %v", got, want)
	}
	if got, want := pointerValue(got.FirstOutputMillis), any(nil); got != want {
		t.Errorf("first_output_millis = %v, want %v", got, want)
	}
	if got, want := pointerValue(got.TotalMillis), any(nil); got != want {
		t.Errorf("total_millis = %v, want %v", got, want)
	}

	fresh := &Generation{
		UUID:              generationID(t),
		CreatedAtMillis:   1001,
		SessionID:         "sess",
		RequestingHost:    "host",
		Backend:           "openrouter",
		Model:             "model",
		FirstOutputMillis: latencyMs(10),
		TotalMillis:       latencyMs(200),
	}
	if err := s.PutGeneration(t.Context(), fresh); err != nil {
		t.Fatalf("PutGeneration post-migration: %v", err)
	}
	got2, err := s.Generation(t.Context(), fresh.UUID)
	if err != nil {
		t.Fatalf("Generation post-migration: %v", err)
	}
	if got, want := pointerValue(got2.FirstOutputMillis), any(int64(10)); got != want {
		t.Errorf("first_output_millis = %v, want %v", got, want)
	}
	if got, want := pointerValue(got2.TotalMillis), any(int64(200)); got != want {
		t.Errorf("total_millis = %v, want %v", got, want)
	}
}

func TestGenerationIngestRequiresProxy(t *testing.T) {
	store := newTestStore(t)
	handlers := newHandlers(store, new(atomic.Pointer[Stores]), slog.New(slog.NewTextHandler(io.Discard, nil)), new(Broadcaster), new(http.Client))
	generation := validGeneration(t, store)
	body, err := json.Marshal(generation)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /generations", handlers.serveGenerationIngest)

	for _, test := range []struct {
		name    string
		allowed bool
		status  int
	}{
		{
			name:    "Proxy",
			allowed: true,
			status:  http.StatusNoContent,
		},
		{
			name:    "OtherRole",
			allowed: false,
			status:  http.StatusForbidden,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			handlers.authorizeProxy = func(_ context.Context, _ string) (bool, error) { return test.allowed, nil }
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/generations", bytes.NewReader(body))
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, req)
			if got := recorder.Code; got != test.status {
				t.Errorf("status = %d, want %d", got, test.status)
			}
		})
	}
}
