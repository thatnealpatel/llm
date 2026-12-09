package supermarket

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/security"
)

func TestNewLoggerLocalOnlyNeedsNoRemoteService(t *testing.T) {
	var output bytes.Buffer
	logger, stop := NewLogger(t.Context(), &output, "test", LoggerOptions{})
	logger.Info("started")
	stop()
	if got, want := strings.Contains(output.String(), "started"), true; got != want {
		t.Errorf("local output contains message = %t, want %t", got, want)
	}
}

func TestNewLoggerUsesExplicitRemoteEndpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			path   string
			bodies [][]byte
		)
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
				return
			}
			bodies = append(bodies, body)
			if got, want := r.Header.Get("Content-Type"), "application/x-ndjson"; got != want {
				t.Errorf("Content-Type = %q, want %q", got, want)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		logger, stop := NewLogger(t.Context(), io.Discard, "yah", LoggerOptions{RemoteURL: srv.URL + "/explicit-logs", Client: srv.Client()})
		logger.Info("message")
		stop()

		gotPath := path
		gotBodies := append([][]byte(nil), bodies...)
		if got, want := gotPath, "/explicit-logs"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if got, want := postedMessages(t, gotBodies), []string{"message"}; !slices.Equal(got, want) {
			t.Errorf("posted messages = %q, want %q", got, want)
		}
	})
}

func TestNewLoggerRemoteFailureKeepsLocal(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
	}{{"StatusFailure", http.StatusServiceUnavailable}, {"TransportFailure", 0}} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tt.status == 0 {
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(tt.status)
				}))
				var local bytes.Buffer
				logger, stop := NewLogger(t.Context(), &local, "yah", LoggerOptions{RemoteURL: "http://supermarket.test/logs", Client: server.Client()})
				if err := logger.Handler().Handle(t.Context(), slog.NewRecord(time.Now(), slog.LevelInfo, "still local", 0)); err != nil {
					t.Errorf("Handle: %v", err)
				}
				stop()
				if got, want := strings.Contains(local.String(), "still local"), true; got != want {
					t.Errorf("local message = %t, want %t", got, want)
				}
			})
		})
	}
}

func TestTeeEnqueueAndFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, stop, sink := newTestRemoteLogger(t)
		defer stop()
		logger.Info("one")
		logger.Info("two")
		synctest.Wait()
		if got, want := len(sink.snapshot()), 0; got != want {
			t.Errorf("early posts = %d, want %d", got, want)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got, want := len(sink.snapshot()), 1; got != want {
			t.Errorf("batches = %d, want %d", got, want)
		}
		if got, want := postedMessages(t, sink.snapshot()), []string{"one", "two"}; !slices.Equal(got, want) {
			t.Errorf("messages = %q, want %q", got, want)
		}
	})
}

func TestTeeDropOnOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, stop, sink := newTestRemoteLogger(t)
		for i := range 133 {
			logger.Info("msg", "i", i)
		}
		stop()
		want := make([]string, 128)
		for i := range want {
			want[i] = "msg i=" + strconv.Itoa(i)
		}
		if got := postedMessages(t, sink.snapshot()); !slices.Equal(got, want) {
			t.Errorf("messages = %q, want %q", got, want)
		}
	})
}

func TestTeeBatchRespectsMaxLogBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, stop, sink := newTestRemoteLogger(t)
		message := strings.Repeat("x", security.MaxLogBody/2)
		for range 3 {
			logger.Info(message)
		}
		stop()
		if got, want := len(sink.snapshot()), 3; got != want {
			t.Errorf("batches = %d, want %d", got, want)
		}
		for i, body := range sink.snapshot() {
			if got := len(body); got > security.MaxLogBody {
				t.Errorf("batch %d size = %d, want <= %d", i, got, security.MaxLogBody)
			}
		}
		if got, want := postedMessages(t, sink.snapshot()), []string{message, message, message}; !slices.Equal(got, want) {
			t.Errorf("message count = %d, want %d", len(got), len(want))
		}
	})
}

func TestTeeOversizedLineDrop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, stop, sink := newTestRemoteLogger(t)
		logger.Info(strings.Repeat("x", security.MaxLogBody+1))
		logger.Info("small")
		stop()
		if got, want := postedMessages(t, sink.snapshot()), []string{"small"}; !slices.Equal(got, want) {
			t.Errorf("messages = %q, want %q", got, want)
		}
	})
}

func TestTeeWithAttrsAndGroupPreserved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, stop, sink := newTestRemoteLogger(t)
		logger.With("label", "proxy").WithGroup("request").With("id", 7).Info("tagged", "path", "/logs")
		stop()
		if got, want := len(sink.snapshot()), 1; got != want {
			t.Fatalf("batches = %d, want %d", got, want)
		}
		var rec struct {
			Component string `json:"component"`
			Label     string `json:"label"`
			Request   struct {
				ID   int    `json:"id"`
				Path string `json:"path"`
			} `json:"request"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(sink.snapshot()[0]), &rec); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got, want := rec.Component, "yah"; got != want {
			t.Errorf("component = %q, want %q", got, want)
		}
		if got, want := rec.Label, "proxy"; got != want {
			t.Errorf("label = %q, want %q", got, want)
		}
		if got, want := rec.Request.ID, 7; got != want {
			t.Errorf("request id = %d, want %d", got, want)
		}
		if got, want := rec.Request.Path, "/logs"; got != want {
			t.Errorf("request path = %q, want %q", got, want)
		}
	})
}

func postedMessages(t *testing.T, bodies [][]byte) []string {
	t.Helper()
	var messages []string
	for _, line := range bytes.Split(bytes.TrimSpace(bytes.Join(bodies, nil)), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("unmarshal posted record: %v", err)
		}
		message, ok := record["msg"].(string)
		if !ok {
			t.Fatalf("posted message = %v, want string", record["msg"])
		}
		if i, ok := record["i"].(float64); ok {
			message += " i=" + strconv.Itoa(int(i))
		}
		messages = append(messages, message)
	}
	return messages
}

type logSink struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (sink *logSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	sink.mu.Lock()
	sink.bodies = append(sink.bodies, body)
	sink.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (sink *logSink) snapshot() [][]byte {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return slices.Clone(sink.bodies)
}

func newTestRemoteLogger(t *testing.T) (*slog.Logger, func(), *logSink) {
	t.Helper()
	sink := new(logSink)
	server := httptest.NewTestServer(t, sink)
	logger, stop := NewLogger(t.Context(), io.Discard, "yah", LoggerOptions{RemoteURL: "http://supermarket.test/logs", Client: server.Client()})
	return logger, stop, sink
}

func TestTeeShutdownPostDeadline(t *testing.T) {
	for _, body := range []bool{false, true} {
		name := "BeforeHeaders"
		if body {
			name = "ResponseBody"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if body {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				logger, stop := NewLogger(t.Context(), io.Discard, "proxy", LoggerOptions{RemoteURL: "http://supermarket.test/logs", Client: srv.Client()})
				logger.Info("pending")
				done := make(chan struct{})
				start := time.Now()
				var elapsed time.Duration
				go func() { defer close(done); stop(); elapsed = time.Since(start) }()
				synctest.Wait()
				time.Sleep(6 * time.Second)
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Errorf("flush completed = %t, want %t", false, true)
				}
				srv.CloseClientConnections()
				<-done
				if got, want := elapsed, 5*time.Second; got != want {
					t.Errorf("elapsed = %v, want %v", got, want)
				}
			})
		})
	}
}

func TestTeeFinalFlushIndependentContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delivered string
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			payload, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read logs: %v", err)
				return
			}
			select {
			case <-time.After(time.Second):
				delivered = string(payload)
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
			}
		}))
		ctx, cancel := context.WithCancel(t.Context())
		logger, stop := NewLogger(ctx, io.Discard, "proxy", LoggerOptions{RemoteURL: "http://supermarket.test/logs", Client: srv.Client()})
		logger.Info("tail")
		cancel()
		stop()
		if got, want := strings.Contains(delivered, "tail"), true; got != want {
			t.Errorf("delivered tail = %t, want %t", got, want)
		}
	})
}
