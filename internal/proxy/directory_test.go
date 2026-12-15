package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestSessionDirectory(t *testing.T) {
	p := newTestProxy(t)
	p.sessions = newSessionTestRouter(t, httptest.NewTestServer(t, http.NotFoundHandler()).Client())
	mux := proxyListenerRoutes(t, p, nil).TrustedMux
	get := func(path string) string {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if got, want := w.Code, http.StatusOK; got != want {
			t.Fatalf("GET %s = %d, want %d", path, got, want)
		}
		if got, want := w.Header().Get("Cache-Control"), "no-store"; got != want {
			t.Errorf("Cache-Control = %q, want %q", got, want)
		}
		return w.Body.String()
	}
	if body := get("/cc/"); !strings.Contains(body, "No active sessions.") {
		t.Errorf("missing empty state: %s", body)
	}
	for _, entry := range []sessionEntry{
		{
			UUID:    testUUIDA,
			Machine: "z",
			Address: "100.64.0.8",
			Port:    10001,
		},
		{
			UUID:    testUUIDB,
			Machine: "a",
			Address: "100.64.0.7",
			Port:    10002,
		},
		{
			UUID:    testUUIDC,
			Machine: "a",
			Address: "100.64.0.7",
			Port:    10003,
		},
	} {
		p.sessions.registry.upsert(entry)
	}
	fragment := get("/cc/sessions")
	if !strings.Contains(get("/cc/"), fragment) {
		t.Error("page and refresh disagree")
	}
	for _, want := range []string{
		`class="overlay-title">a <span class="host-count">(2)</span></li>`,
		`href="http://100.64.0.7:10003/yah/chat?session=` + testUUIDC,
		`href="http://100.64.0.7:10002/yah/chat?session=` + testUUIDB,
		`class="overlay-title">z <span class="host-count">(1)</span></li>`,
		`href="http://100.64.0.8:10001/yah/chat?session=` + testUUIDA,
	} {
		_, rest, ok := strings.Cut(fragment, want)
		if !ok {
			t.Fatalf("missing %q in remaining directory: %s", want, fragment)
		}
		fragment = rest
	}
	p.sessions.registry.upsert(sessionEntry{
		UUID:    testUUIDA,
		Machine: "z",
		Address: "100.64.0.8",
		Port:    10004,
	})
	if body := get("/cc/sessions"); strings.Contains(body, ":10001/") || !strings.Contains(body, ":10004/") {
		t.Errorf("directory after re-registration: %s", body)
	}
}

func TestSessionDirectoryMetadata(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls, probes atomic.Int32
		backend := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method == http.MethodGet && r.Host == "100.64.0.1:9998" && r.URL.RequestURI() == "/status" {
				probes.Add(1)
				w.Write([]byte(`{"util":{
                    "cpu_busy_ticks": 1, "cpu_total_ticks": 4,
                    "disk_total_bytes": 8589934592, "disk_free_bytes": 2684354560,
                    "mem_total_bytes": 1000, "mem_available_bytes": 580
                }}`))
				return
			}
			if r.Method != http.MethodHead || r.URL.RequestURI() != "/yah/chat" {
				t.Errorf("request = %s %s, want HEAD /yah/chat", r.Method, r.URL)
			}
			switch r.Host {
			case "100.64.0.1:10003":
				<-r.Context().Done()
			case "100.64.0.1:10002":
				w.Header().Set("Yah-Session", testUUIDB)
				w.Header().Set("Yah-Directory", "~/p/<yah>")
				w.Header().Set("Yah-Working", "true")
			case "100.64.0.1:10001":
				w.Header().Set("Yah-Session", testUUIDC)
				w.Header().Set("Yah-Directory", "Wrong session")
			}
		}))
		p := newTestProxy(t)
		p.sessions = newSessionTestRouter(t, backend.Client())
		for i, id := range []string{testUUIDA, testUUIDB, testUUIDC} {
			p.sessions.registry.upsert(sessionEntry{
				UUID:    id,
				Machine: "machine",
				Address: "100.64.0.1",
				Port:    10001 + i,
			})
		}
		get := func(path string) string {
			w := httptest.NewRecorder()
			p.serveDirectory(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			return w.Body.String()
		}
		if page := get("/cc/"); !strings.Contains(page, testUUIDB) || calls.Load() != 0 {
			t.Fatal("initial page did not render directly from the registry")
		}
		start := time.Now()
		body := get("/cc/sessions")
		if got, want := time.Since(start), 6*time.Second; got != want {
			t.Errorf("refresh took %v, want %v", got, want)
		}
		if got, want := probes.Load(), int32(1); got != want {
			t.Errorf("status probes = %d, want %d", got, want)
		}
		for _, want := range []string{
			`class="overlay-title"><span class="host-util">`, `</span>machine <span class="host-count">(3)</span>`, `69%</span>`, `25%</span>`, `42%</span>`,
			testUUIDA, testUUIDC, `class="agent working"`, `○</span> ~/p/&lt;yah&gt;`, `○</span> …`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %q in %s", want, body)
			}
		}
		if strings.Contains(body, "Wrong session") {
			t.Error("accepted metadata for a different session")
		}
	})
}

func TestUtilizationLevel(t *testing.T) {
	for used, want := range map[uint64]string{0: "", 50: "", 51: "warning", 85: "warning", 86: "critical", 100: "critical"} {
		if got := utilization(used, 100).Level; got != want {
			t.Errorf("level at %d%% = %q, want %q", used, got, want)
		}
	}
}
