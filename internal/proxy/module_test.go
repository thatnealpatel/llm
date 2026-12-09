package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/security"
)

func configuredModuleProxy(t *testing.T, mirrorURL string, client *http.Client) *proxy {
	t.Helper()
	secretsDir := t.TempDir()
	config := security.DefaultProxyConfig()
	config.MirrorURL = mirrorURL
	p, err := newConfiguredProxy(slog.New(slog.NewTextHandler(io.Discard, nil)), secretsDir, "", nil, proxyTestClient(client), config)
	if err != nil {
		t.Fatalf("newConfiguredProxy: %v", err)
	}
	return p
}

func TestModuleRelayTargetsConfiguredMirrorWithoutAuth(t *testing.T) {
	var upstream *http.Request
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream = r
		w.Header().Set("Content-Type", "application/zip")
		if _, err := io.WriteString(w, "module zip"); err != nil {
			t.Errorf("write zip: %v", err)
		}
	}))
	p := configuredModuleProxy(t, "http://mirror.example/base", server.Client())

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/mod/patel.codes/llm/@v/v1.2.3.zip", nil)
	r.Header.Set("Authorization", "Bearer client-secret")
	r.Header.Set("Cookie", "session=client-secret")
	r.Header.Set("Proxy-Authorization", "Basic client-secret")
	r.Header.Set("Forwarded", "for=client")
	r.Header.Set("X-Forwarded-For", "192.0.2.1")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if upstream == nil {
		t.Fatalf("upstream request = nil, want request")
	}
	if got, want := "http://"+upstream.Host+upstream.URL.RequestURI(), "http://mirror.example/base/patel.codes/llm/@v/v1.2.3.zip"; got != want {
		t.Errorf("upstream URL = %q, want %q", got, want)
	}
	for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "Forwarded", "X-Forwarded-For"} {
		if got := upstream.Header.Get(name); got != "" {
			t.Errorf("upstream %s = %q, want empty", name, got)
		}
	}
	if got, want := w.Body.String(), "module zip"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestModuleRelayAllowsGoProxyPathsAndMethods(t *testing.T) {
	var calls int
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	p := configuredModuleProxy(t, "https://mirror.example", server.Client())

	for _, tt := range []struct {
		name   string
		method string
		path   string
	}{
		{"List", http.MethodGet, "/mod/patel.codes/llm/@v/list"},
		{"Latest", http.MethodGet, "/mod/patel.codes/llm/@latest"},
		{"Info", http.MethodGet, "/mod/patel.codes/llm/@v/v1.2.3.info"},
		{"Mod", http.MethodGet, "/mod/patel.codes/llm/@v/v1.2.3.mod"},
		{"Zip", http.MethodGet, "/mod/patel.codes/llm/@v/v1.2.3.zip"},
		{"Head", http.MethodHead, "/mod/patel.codes/llm/@v/v1.2.3.zip"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, nil), "sandbox-1")
			if got, want := w.Code, http.StatusOK; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
	if got, want := calls, 6; got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestModuleRelayRejectsOtherRequests(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	p := configuredModuleProxy(t, "https://mirror.example", server.Client())

	for _, tt := range []struct {
		name   string
		method string
		target string
		status int
	}{
		{"OtherModule", http.MethodGet, "/mod/example.com/other/@v/list", http.StatusNotFound},
		{"Submodule", http.MethodGet, "/mod/patel.codes/llm/sub/@v/list", http.StatusNotFound},
		{"MissingOperation", http.MethodGet, "/mod/patel.codes/llm", http.StatusNotFound},
		{"UnknownOperation", http.MethodGet, "/mod/patel.codes/llm/@v/v1.2.3.txt", http.StatusNotFound},
		{"InvalidVersion", http.MethodGet, "/mod/patel.codes/llm/@v/latest.zip", http.StatusNotFound},
		{"Query", http.MethodGet, "/mod/patel.codes/llm/@v/list?module=example.com/other", http.StatusBadRequest},
		{"Post", http.MethodPost, "/mod/patel.codes/llm/@v/list", http.StatusMethodNotAllowed},
		{"Delete", http.MethodDelete, "/mod/patel.codes/llm/@latest", http.StatusMethodNotAllowed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), tt.method, tt.target, nil), "sandbox-1")
			if got := w.Code; got != tt.status {
				t.Errorf("status = %d, want %d", got, tt.status)
			}
			if tt.status == http.StatusMethodNotAllowed {
				if got, want := w.Header().Get("Allow"), "GET, HEAD"; got != want {
					t.Errorf("Allow = %q, want %q", got, want)
				}
			}
		})
	}
}

func TestModuleRelayPreservesFallbackStatusesAndReportsUpstreamFailure(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				if _, err := io.WriteString(w, "not available"); err != nil {
					t.Errorf("write fallback: %v", err)
				}
			}))
			p := configuredModuleProxy(t, "https://mirror.example", server.Client())
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/mod/patel.codes/llm/@v/v1.2.3.mod", nil), "sandbox-1")
			if got := w.Code; got != status {
				t.Errorf("status = %d, want %d", got, status)
			}
		})
	}

	server := httptest.NewTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	p := configuredModuleProxy(t, "https://mirror.example", server.Client())
	w := httptest.NewRecorder()
	p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/mod/patel.codes/llm/@v/list", nil), "sandbox-1")
	if got, want := w.Code, http.StatusBadGateway; got != want {
		t.Errorf("transport failure status = %d, want %d", got, want)
	}

	disabled := newTestProxy(t)
	w = httptest.NewRecorder()
	disabled.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/mod/patel.codes/llm/@v/list", nil))
	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("disabled status = %d, want %d", got, want)
	}
}

type streamingModuleWriter struct {
	header http.Header
	status int
	body   strings.Builder
	wrote  chan struct{}
	once   sync.Once
}

func (w *streamingModuleWriter) Header() http.Header { return w.header }

func (w *streamingModuleWriter) WriteHeader(status int) { w.status = status }

func (w *streamingModuleWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.wrote) })
	return w.body.Write(p)
}

func TestModuleRelayStreamsResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &streamingModuleWriter{header: make(http.Header), wrote: make(chan struct{})}
		server := httptest.NewTestServer(t, http.HandlerFunc(func(upstream http.ResponseWriter, r *http.Request) {
			upstream.Header().Set("Content-Length", "23")
			if _, err := io.WriteString(upstream, "first chunk"); err != nil {
				t.Errorf("write first chunk: %v", err)
			}
			if err := http.NewResponseController(upstream).Flush(); err != nil {
				t.Errorf("flush first chunk: %v", err)
			}
			<-w.wrote
			if _, err := io.WriteString(upstream, "second chunk"); err != nil {
				t.Errorf("write second chunk: %v", err)
			}
		}))
		p := configuredModuleProxy(t, "https://mirror.example", server.Client())
		p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/mod/patel.codes/llm/@v/v1.2.3.zip", nil), "sandbox-1")
		if got, want := w.status, http.StatusOK; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
		if got, want := w.body.String(), "first chunksecond chunk"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
		if got, want := w.header.Get("Content-Length"), "23"; got != want {
			t.Errorf("Content-Length = %q, want %q", got, want)
		}
	})
}

func TestModuleRelayReturnsRawRedirect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = io.WriteString(w, "redirect body")
		}))
		p := configuredModuleProxy(t, "https://mirror.example", server.Client())
		response := httptest.NewRecorder()
		p.servePeer(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/mod/patel.codes/llm/@v/v1.2.3.mod", nil), "sandbox-1")
		if got, want := calls, 1; got != want {
			t.Errorf("upstream calls = %d, want %d", got, want)
		}
		if got, want := response.Code, http.StatusTemporaryRedirect; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
		if got, want := response.Body.String(), "redirect body"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
	})
}
