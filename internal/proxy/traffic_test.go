package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestInferencePanelWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTestProxy(t)
		traffic := p.journal.traffic
		empty := p.inferencePanel()
		now := time.Now()
		traffic.record(now.Add(-59*time.Second), inferenceCounts{Requests: 1, Output: 1})
		traffic.record(now.Add(-5*time.Second), inferenceCounts{Output: 600})
		traffic.record(now.Add(-4*time.Second), inferenceCounts{Requests: 1, Output: 300})
		traffic.record(now, inferenceCounts{Requests: 1})
		traffic.record(now.Add(-time.Minute), inferenceCounts{Requests: 10})
		panel := p.inferencePanel()
		if got, want := panel.RequestBars, [12]int64{0: 50, 11: 100}; got != want {
			t.Errorf("request bars = %v, want %v", got, want)
		}
		if got, want := panel.OutputBars, [12]int64{0: 1, 10: 100, 11: 50}; got != want {
			t.Errorf("output bars = %v, want %v", got, want)
		}
		if got, want := panel.RequestRate, 0.05; got != want {
			t.Errorf("requests/s = %v, want %v", got, want)
		}
		if got, want := panel.OutputRate, 901.0/60; got != want {
			t.Errorf("tokens/s = %v, want %v", got, want)
		}
		time.Sleep(time.Minute)
		if got := p.inferencePanel(); got != empty {
			t.Errorf("nonempty panel after idle minute: %+v", got)
		}
	})
}

func TestDirectoryInference(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		p := newCodexProxyHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch calls.Add(1) {
			case 1:
				writeCodexTestBody(t, w, http.StatusServiceUnavailable, "application/json", `{"error":{"code":"server_is_overloaded"}}`)
			case 2:
				close(started)
				<-release
				writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1240000,"input_tokens_details":{"cached_tokens":1041600},"output_tokens":23160}}}`+"\n\n")
			default:
				w.WriteHeader(http.StatusTooManyRequests)
			}
		}))
		mux := proxyListenerRoutes(t, p, nil).TrustedMux
		check := func(path string, text ...string) {
			t.Helper()
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			for _, want := range text {
				if !strings.Contains(w.Body.String(), want) {
					t.Errorf("%s missing %q", path, want)
				}
			}
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- serveCodexTestRequest(t, p, t.Context(), "test") }()
		<-started
		check("/cc/", "<strong>1</strong> / 128", "1 request", "1 retry", "0 errors", "n/a cached")
		close(release)
		if got, want := (<-done).Code, http.StatusOK; got != want {
			t.Fatalf("retry status = %d, want %d", got, want)
		}
		check("/cc/sessions", "<strong>0</strong> / 128", "<strong>386</strong> tok/s", "1.24M input", "23.2K output", "84% cached", "0 errors")
		serveCodexTestRequest(t, p, t.Context(), "again")
		check("/cc/sessions", "2 requests", "1 retry", "1 error", "HTTP 429: 1")
		time.Sleep(time.Minute)
		check("/cc/sessions", "0 requests", "0 retries", "0 errors", "n/a cached")
	})
}

type interruptedStream struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w interruptedStream) Write([]byte) (int, error) {
	if w.cancel != nil {
		w.cancel()
	}
	return 0, io.ErrClosedPipe
}

func TestInferencePanelInterruptedStream(t *testing.T) {
	p := newCodexProxyHandler(t, http.HandlerFunc(codexSSESuccess))
	for _, canceled := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		w := interruptedStream{ResponseRecorder: httptest.NewRecorder()}
		if canceled {
			w.cancel = cancel
		}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.5","input":"hello"}`))
		r.Header.Set("X-Backend", "codex")
		p.servePeer(w, r, "sandbox-1")
		cancel()
		want := int64(1)
		if canceled {
			want = 0
		}
		if got := p.inferencePanel().Errors; got != want {
			t.Errorf("canceled=%t: errors = %d, want %d", canceled, got, want)
		}
	}
}
