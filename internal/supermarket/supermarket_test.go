package supermarket

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/security"
)

func TestLogQueryWire(t *testing.T) {
	for _, test := range []struct {
		name  string
		query LogQuery
		want  string
	}{
		{"Zero", LogQuery{}, `{}`},
		{"Bounds", LogQuery{
			After:  9007199254740993,
			Before: 9007199254740994,
			Limit:  1,
		}, `{"after":9007199254740993,"before":9007199254740994,"limit":1}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			data, err := json.Marshal(test.query)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(data); got != test.want {
				t.Errorf("query = %s, want %s", got, test.want)
			}
		})
	}
}

func fakeWhois(name string) func(context.Context, string) (string, error) {
	return func(context.Context, string) (string, error) {
		return name, nil
	}
}

func failWhois() func(context.Context, string) (string, error) {
	return func(context.Context, string) (string, error) {
		return "", errors.New("whois failed")
	}
}

func testHandlers(t *testing.T) (*handlers, *http.ServeMux, string) {
	t.Helper()
	root := t.TempDir()
	store, err := newStore(t.Context(), root, filepath.Join(root, "spool"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close store: %v", err)
		}
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var stores atomic.Pointer[Stores]
	h := newHandlers(store, &stores, logger, new(Broadcaster), new(http.Client))
	h.whoisFunc = fakeWhois("sandbox-1")
	mux := http.NewServeMux()
	mux.HandleFunc("POST /logs", h.serveLogs)
	mux.HandleFunc("POST /logs/query", h.serveLogQuery)
	h.routeDeposits(mux)
	mux.HandleFunc("POST "+security.PathWikipedia, h.serveWikipedia)
	mux.HandleFunc("POST "+security.PathOeis, h.serveOeis)
	mux.HandleFunc("POST "+security.PathErdos, h.serveErdos)
	return h, mux, root
}

func testPrivilegedMux(t *testing.T) (*handlers, *http.ServeMux, string) {
	t.Helper()
	root := t.TempDir()
	store, err := newStore(t.Context(), root, filepath.Join(root, "spool"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close store: %v", err)
		}
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sse := new(Broadcaster)
	h := newHandlers(store, new(atomic.Pointer[Stores]), logger, sse, new(http.Client))
	mux := http.NewServeMux()
	mux.Handle("GET /logs", sseHandler(store, sse, logger))
	return h, mux, root
}

func seedDirect(t *testing.T, s *Store, host string, created int64, level int, payload string) {
	t.Helper()
	_, err := s.writer.Exec(
		"INSERT INTO logs (created, host, level, payload) VALUES (?, ?, ?, ?)",
		created, host, level, payload)
	if err != nil {
		t.Fatalf("seedDirect %s: %v", host, err)
	}
}

func TestServeLogsStampsIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, mux, _ := testHandlers(t)
		body := `{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"hello"}` + "\n" + `{"time":"2025-01-01T00:00:01Z","level":"ERROR","msg":"bad"}` + "\n"
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, security.PathLogs, strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if got, want := rec.Code, http.StatusNoContent; got != want {
			t.Fatalf("status = %d, want %d", got, want)
		}
		fillActiveShard(t, h.store)

		lines, err := h.store.Query(t.Context(), &LogQuery{Host: "sandbox-1", Limit: 100}, nil, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if len(lines) == 0 {
			t.Fatal("expected stored lines")
		}
		for _, line := range lines {
			if !strings.Contains(string(line), "host=sandbox-1") {
				t.Errorf("missing host stamp in %q", line)
			}
			if !strings.Contains(string(line), "ts=") {
				t.Errorf("missing ts stamp in %q", line)
			}
		}
	})
}

func TestServeLogsUnknownPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, mux, _ := testHandlers(t)
		h.whoisFunc = failWhois()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, security.PathLogs, strings.NewReader(`{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"data"}`+"\n"))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if got, want := rec.Code, http.StatusNoContent; got != want {
			t.Fatalf("status = %d, want %d", got, want)
		}
		fillActiveShard(t, h.store)

		lines, err := h.store.Query(t.Context(), &LogQuery{Host: "unknown", Limit: 100}, nil, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if len(lines) == 0 {
			t.Fatal("expected stored lines")
		}
		if !strings.Contains(string(lines[0]), "host=unknown") {
			t.Errorf("stored line: got %q, want line containing %q", lines[0], "host=unknown")
		}
	})
}

func TestServeLogsBodyTooLarge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, mux, _ := testHandlers(t)

		big := make([]byte, security.MaxLogBody+1)
		for i := range big {
			big[i] = 'x'
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, security.PathLogs, bytes.NewReader(big))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if got, want := rec.Code, http.StatusRequestEntityTooLarge; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	})
}

func TestServeLogsEmptyBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, mux, _ := testHandlers(t)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, security.PathLogs, strings.NewReader(""))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if got, want := rec.Code, http.StatusNoContent; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	})
}

func TestServeDebugRejectsInvalidUUID(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, mux, _ := testHandlers(t)
				req := httptest.NewRequestWithContext(t.Context(), method, "/debug/not-a-uuid.tar.gz", strings.NewReader("body"))
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if got, want := rec.Code, http.StatusBadRequest; got != want {
					t.Errorf("status = %d, want %d", got, want)
				}
			})
		})
	}
}

func TestServeDebugUUIDTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, mux, _ := testHandlers(t)
		first := string(depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":1}\n"}))
		second := string(depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":2}\n"}))
		h.maxDebugBody = int64(max(len(first), len(second)))
		srv := httptest.NewTestServer(t, mux)
		client := srv.Client()
		path := "/debug/0196f83f-0f7b-7cc7-9d5f-8f860fc73a20.tar.gz"
		endpoint := srv.URL + path

		post := func(body io.Reader) (int, error) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, body)
			if err != nil {
				return 0, err
			}
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			return resp.StatusCode, resp.Body.Close()
		}
		get := func() (string, error) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
			if err != nil {
				return "", err
			}
			resp, err := client.Do(req)
			if err != nil {
				return "", err
			}
			body, readErr := io.ReadAll(resp.Body)
			return string(body), errors.Join(readErr, resp.Body.Close())
		}

		if got, err := post(strings.NewReader(first)); err != nil {
			t.Fatalf("first POST: %v", err)
		} else if want := http.StatusNoContent; got != want {
			t.Fatalf("first status = %d, want %d", got, want)
		}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodHead, endpoint, nil)
		if err != nil {
			t.Fatalf("HEAD request: %v", err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("HEAD: %v", err)
		}
		body, readErr := io.ReadAll(response.Body)
		if err := errors.Join(readErr, response.Body.Close()); err != nil {
			t.Fatalf("HEAD body: %v", err)
		}
		if got, want := response.StatusCode, http.StatusOK; got != want {
			t.Errorf("HEAD status = %d, want %d", got, want)
		}
		if got, want := len(body), 0; got != want {
			t.Errorf("HEAD body length = %d, want %d", got, want)
		}
		if got, err := get(); err != nil {
			t.Fatalf("first GET: %v", err)
		} else if want := first; got != want {
			t.Errorf("first GET = %q, want %q", got, want)
		}

		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		finished := make(chan struct{})
		result := make(chan struct {
			status int
			err    error
		}, 1)
		reader := io.MultiReader(strings.NewReader(second[:2]), &blockingReader{
			started: started,
			release: release,
			rest:    second[2:],
		})
		go func() {
			defer close(finished)
			status, err := post(reader)
			result <- struct {
				status int
				err    error
			}{status, err}
		}()
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(release) })
			<-finished
		})
		<-started
		synctest.Wait()
		if got, err := get(); err != nil {
			t.Fatalf("GET during POST: %v", err)
		} else if want := first; got != want {
			t.Errorf("GET during POST = %q, want %q", got, want)
		}
		releaseOnce.Do(func() { close(release) })
		got := <-result
		if got.err != nil {
			t.Fatalf("replacement POST: %v", got.err)
		}
		if got, want := got.status, http.StatusNoContent; got != want {
			t.Fatalf("replacement status = %d, want %d", got, want)
		}
		if got, err := get(); err != nil {
			t.Fatalf("replacement GET: %v", err)
		} else if want := second; got != want {
			t.Errorf("replacement GET = %q, want %q", got, want)
		}
		if got, err := post(strings.NewReader(strings.Repeat("x", int(h.maxDebugBody)+1))); err != nil {
			t.Fatalf("oversize POST: %v", err)
		} else if want := http.StatusRequestEntityTooLarge; got != want {
			t.Errorf("oversize status = %d, want %d", got, want)
		}
		if got, err := get(); err != nil {
			t.Fatalf("GET after oversize: %v", err)
		} else if want := second; got != want {
			t.Errorf("GET after oversize = %q, want %q", got, want)
		}
	})
}

type blockingReader struct {
	started chan struct{}
	release chan struct{}
	rest    string
	once    sync.Once
}

func (r *blockingReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.release
	if r.rest == "" {
		return 0, io.EOF
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

func TestPrivilegedLogsSSEReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, mux, _ := testPrivilegedMux(t)

		seedDirect(t, h.store, "hostA", 1000, 0, `{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"fromA"}`)
		seedDirect(t, h.store, "hostB", 1001, 0, `{"time":"2025-01-01T00:00:01Z","level":"INFO","msg":"fromB"}`)

		srv := httptest.NewTestServer(t, mux)
		client := srv.Client()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/logs", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		defer resp.Body.Close()

		if got, want := resp.Header.Get("Content-Type"), "text/event-stream"; got != want {
			t.Fatalf("content-type = %q, want %q", got, want)
		}

		sc := bufio.NewScanner(resp.Body)
		var lines []string
		for sc.Scan() {
			text := sc.Text()
			if strings.HasPrefix(text, "data: ") {
				lines = append(lines, text[len("data: "):])
			}
			if len(lines) == 2 {
				break
			}
		}

		if err := sc.Err(); err != nil {
			t.Fatalf("scan response: %v", err)
		}

		if len(lines) != 2 {
			t.Fatalf("got %d data lines, want 2", len(lines))
		}
		combined := strings.Join(lines, "\n")
		if !strings.Contains(combined, "fromA") || !strings.Contains(combined, "fromB") {
			t.Errorf("replay missing hosts: %q", combined)
		}
	})
}

func TestPrivilegedLogsSSELive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, mux, _ := testPrivilegedMux(t)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/logs", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		go mux.ServeHTTP(rec, req)
		synctest.Wait()

		h.sse.Broadcast([]byte("live-line"))
		synctest.Wait()

		cancel()
		synctest.Wait()

		if got, want := rec.Code, http.StatusOK; got != want {
			t.Fatalf("status = %d, want %d", got, want)
		}
		if !strings.Contains(rec.Body.String(), "data: live-line") {
			t.Errorf("body missing broadcast line, got %q", rec.Body.String())
		}
	})
}

func TestServeLogQuery(t *testing.T) {
	type seed struct {
		host    string
		created int64
		level   int
		payload string
	}
	tests := []struct {
		name       string
		seed       []seed
		seedMany   func(*testing.T, *Store)
		body       string
		wantStatus int
		wantLines  []string
		wantAbsent []string
		wantCount  int
	}{
		{
			name:       "UnknownLevel",
			body:       `{"level":"notice"}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "MinimumLevelAndHostPredicates",
			seed: []seed{
				{"sandbox-1", 1000, 4, `{"time":"2025-01-01T00:00:00Z","level":"WARN","msg":"warn line"}`},
				{"sandbox-1", 1001, 8, `{"time":"2025-01-01T00:00:01Z","level":"ERROR","msg":"error line"}`},
				{"sandbox-2", 1002, 8, `{"time":"2025-01-01T00:00:02Z","level":"ERROR","msg":"other host"}`},
			},
			body: `{"host_match":"^sandbox-1$","level":"warn"}`, wantStatus: http.StatusOK,
			wantLines: []string{"warn line", "error line"}, wantAbsent: []string{"other host"}, wantCount: 2,
		},
		{
			name: "TimestampOrdering",
			seed: []seed{
				{"sandbox-1", 3000, 0, `{"time":"2025-01-01T00:00:03Z","level":"INFO","msg":"third"}`},
				{"sandbox-1", 1000, 0, `{"time":"2025-01-01T00:00:01Z","level":"INFO","msg":"first"}`},
				{"sandbox-1", 2000, 0, `{"time":"2025-01-01T00:00:02Z","level":"INFO","msg":"second"}`},
			},
			body: `{}`, wantStatus: http.StatusOK, wantLines: []string{"first", "second", "third"}, wantCount: 3,
		},
		{
			name: "LevelFilter",
			seed: []seed{
				{"sandbox-1", 1000, 0, `{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"info line"}`},
				{"sandbox-1", 1001, 8, `{"time":"2025-01-01T00:00:01Z","level":"ERROR","msg":"error line"}`},
				{"sandbox-1", 1002, levelSentinel, `{"time":"2025-01-01T00:00:02Z","msg":"no level"}`},
			},
			body: `{"level":"error"}`, wantStatus: http.StatusOK, wantLines: []string{"error line"},
			wantAbsent: []string{"info line", "no level"}, wantCount: 1,
		},
		{
			name: "TimeWindow",
			seed: []seed{
				{"sandbox-1", 100, 0, `{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"too early"}`},
				{"sandbox-1", 200, 0, `{"time":"2025-01-01T00:00:01Z","level":"INFO","msg":"in window"}`},
				{"sandbox-1", 300, 0, `{"time":"2025-01-01T00:00:02Z","level":"INFO","msg":"too late"}`},
			},
			body: `{"after":200,"before":200}`, wantStatus: http.StatusOK, wantLines: []string{"in window"},
			wantAbsent: []string{"too early", "too late"}, wantCount: 1,
		},
		{
			name: "MatchRegex",
			seed: []seed{
				{"sandbox-1", 1000, 0, `{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"hello world"}`},
				{"sandbox-1", 1001, 0, `{"time":"2025-01-01T00:00:01Z","level":"INFO","msg":"goodbye world"}`},
			},
			body: `{"match":"^.*hello"}`, wantStatus: http.StatusOK, wantLines: []string{"hello world"},
			wantAbsent: []string{"goodbye world"}, wantCount: 1,
		},
		{
			name:       "InvalidRegex",
			body:       `{"match":"[invalid"}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "DefaultLimit",
			seedMany: func(t *testing.T, store *Store) {
				for i := range 150 {
					seedDirect(t, store, "sandbox-1", int64(1000+i), 0, fmt.Sprintf(`{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"line %d"}`, i))
				}
			},
			body: `{}`, wantStatus: http.StatusOK, wantLines: []string{"line 50"}, wantCount: 100,
		},
		{
			name: "LimitCap",
			seedMany: func(t *testing.T, store *Store) {
				for i := range 600 {
					seedDirect(t, store, "sandbox-1", int64(1000+i), 0, fmt.Sprintf(`{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"line %d"}`, i))
				}
			},
			body: `{"limit":999}`, wantStatus: http.StatusOK, wantLines: []string{"line 100"}, wantCount: 500,
		},
		{
			name:       "InvalidHost",
			body:       `{"host":"../../../etc"}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "NegativeLimit",
			body:       `{"limit":-1}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "CombinedFilters",
			seed: []seed{
				{"gas-station", 100, 8, `{"time":"2025-01-01T00:00:00Z","level":"ERROR","msg":"trusted error early"}`},
				{"gas-station", 200, 8, `{"time":"2025-01-01T00:00:01Z","level":"ERROR","msg":"trusted error match"}`},
				{"gas-station", 200, 0, `{"time":"2025-01-01T00:00:01Z","level":"INFO","msg":"trusted info match"}`},
				{"sandbox-1", 200, 8, `{"time":"2025-01-01T00:00:01Z","level":"ERROR","msg":"untrusted error match"}`},
			},
			body:       `{"host":"gas-station","level":"error","after":200,"before":200,"match":"match"}`,
			wantStatus: http.StatusOK, wantLines: []string{"trusted error match"}, wantCount: 1,
		},
		{name: "EmptyBody", wantStatus: http.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, mux, _ := testHandlers(t)
				for _, row := range test.seed {
					seedDirect(t, h.store, row.host, row.created, row.level, row.payload)
				}
				if test.seedMany != nil {
					test.seedMany(t, h.store)
				}
				var body io.Reader
				if test.body != "" {
					body = strings.NewReader(test.body)
				}
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/logs/query", body)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)

				if got, want := rec.Code, test.wantStatus; got != want {
					t.Fatalf("status = %d, want %d", got, want)
				}
				if test.wantStatus != http.StatusOK {
					return
				}
				var lines []string
				if body := strings.TrimSpace(rec.Body.String()); body != "" {
					lines = strings.Split(body, "\n")
				}
				if got, want := len(lines), test.wantCount; got != want {
					t.Fatalf("lines = %d, want %d", got, want)
				}
				for i, want := range test.wantLines {
					if !strings.Contains(lines[i], want) {
						t.Errorf("line %d = %q, want content %q", i, lines[i], want)
					}
				}
				for _, absent := range test.wantAbsent {
					if got := rec.Body.String(); strings.Contains(got, absent) {
						t.Errorf("body = %q, want content %q absent", got, absent)
					}
				}
			})
		})
	}
}

func TestLogQueryPermitWaitStopsOnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, mux, _ := testHandlers(t)
		for range MaxConcurrentLogQueries {
			h.logQueries <- struct{}{}
		}
		defer func() {
			for range MaxConcurrentLogQueries {
				<-h.logQueries
			}
		}()

		ctx, cancel := context.WithCancel(t.Context())
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/logs/query", nil)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			mux.ServeHTTP(rec, req)
		}()
		synctest.Wait()

		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Errorf("handler did not stop while permits remained unavailable")
		}
		if got, want := rec.Code, http.StatusOK; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	})
}

func TestBroadcasterDisconnectUnblocksBroadcast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := new(Broadcaster)
		s := b.subscribe()
		for range cap(s.lines) {
			s.lines <- []byte("full")
		}
		done := make(chan struct{})
		go func() {
			b.Broadcast([]byte("blocked"))
			close(done)
		}()
		synctest.Wait()
		b.unsubscribe(s)
		synctest.Wait()
		<-done
	})
}
