package proxy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/websocket"
	"patel.codes/llm/internal/security"
)

const (
	testUUIDA = "550e8400-e29b-41d4-a716-446655440000"
	testUUIDB = "550e8400-e29b-41d4-a716-446655440001"
	testUUIDC = "550e8400-e29b-41d4-a716-446655440002"
)

func probeForPorts(ports map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		_, port, err := net.SplitHostPort(req.Host)
		uuid, ok := ports[port]
		if err != nil || !ok {
			panic(http.ErrAbortHandler)
		}
		writeJSON(w, http.StatusOK, VersionResponse{Version: "test", UUID: uuid})
	}
}

func newSessionTestRouter(t *testing.T, client *http.Client) *sessionRouter {
	t.Helper()
	p, err := newProxyBase(discardLogger(), "", filepath.Join(t.TempDir(), "sessions.json"), nil, proxyTestClient(client))
	if err != nil {
		t.Fatalf("new session proxy: %v", err)
	}
	p.sessions.whois = func(context.Context, string) (string, error) { return "machine-a", nil }
	return p.sessions
}

func registerRequest(t *testing.T, router *sessionRouter, uuid string, port int) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(RegisterRequest{UUID: uuid, Port: port})
	if err != nil {
		t.Fatalf("marshal registration: %v", err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/yetwork/peers", bytes.NewReader(body))
	req.RemoteAddr = "100.64.0.8:43210"
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestSessionRouterServeRegister(t *testing.T) {
	var gotProbeHost string
	router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotProbeHost = req.Host
		writeJSON(w, http.StatusOK, VersionResponse{Version: "test", UUID: testUUIDA})
	})).Client())
	var gotWhois string
	router.whois = func(_ context.Context, addr string) (string, error) {
		gotWhois = addr
		return "machine-a", nil
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/yetwork/peers", strings.NewReader(`{"uuid":"`+testUUIDA+`","port":10000}`))
	req.RemoteAddr = "100.64.0.8:43210"
	rec := httptest.NewRecorder()
	p := newTestProxy(t)
	p.sessions = router
	proxyListenerRoutes(t, p, nil).UntrustedMux.ServeHTTP(rec, req)
	if got, want := rec.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	if got, want := gotWhois, "100.64.0.8"; got != want {
		t.Errorf("whois address = %q, want %q", got, want)
	}
	if got, want := gotProbeHost, "100.64.0.8:10000"; got != want {
		t.Errorf("probe host = %q, want %q", got, want)
	}
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got, want := len(response), 2; got != want {
		t.Errorf("response fields = %d, want %d", got, want)
	}
	if got, want := response["machine"], any("machine-a"); got != want {
		t.Errorf("machine = %v, want %v", got, want)
	}
	if _, ok := response["address"]; ok {
		t.Errorf("response contains address")
	}
	if _, ok := response["port"]; ok {
		t.Errorf("response contains port")
	}
	entry, ok := router.registry.lookup(testUUIDA)
	if !ok {
		t.Fatalf("registered entry missing")
	}
	if got, want := entry.Address, "100.64.0.8"; got != want {
		t.Errorf("entry address = %q, want %q", got, want)
	}
	data, err := os.ReadFile(router.registry.path)
	if err != nil {
		t.Fatalf("read registry: %v", err)
	}
	var persisted sessionRegistry
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("decode registry: %v", err)
	}
	want := sessionEntry{
		UUID:    testUUIDA,
		Machine: "machine-a",
		Address: "100.64.0.8",
		Port:    security.SessionPortMin,
	}
	if got := persisted.Sessions[testUUIDA]; got != want {
		t.Errorf("persisted entry = %v, want %v", got, want)
	}
}

func TestSessionRouterServeRegisterRejects(t *testing.T) {
	errWhois := errors.New("whois unavailable")
	errProbe := errors.New("probe unavailable")
	tests := []struct {
		name      string
		uuid      string
		port      int
		whoisErr  error
		probeUUID string
		probeErr  error
	}{
		{
			name:      "InvalidUUID",
			uuid:      "bad",
			port:      security.SessionPortMin,
			probeUUID: testUUIDA,
		},
		{
			name:      "LowPort",
			uuid:      testUUIDA,
			port:      security.SessionPortMin - 1,
			probeUUID: testUUIDA,
		},
		{
			name:      "HighPort",
			uuid:      testUUIDA,
			port:      security.SessionPortMax + 1,
			probeUUID: testUUIDA,
		},
		{
			name:      "WhoisFailure",
			uuid:      testUUIDA,
			port:      security.SessionPortMin,
			whoisErr:  errWhois,
			probeUUID: testUUIDA,
		},
		{
			name:     "ProbeFailure",
			uuid:     testUUIDA,
			port:     security.SessionPortMin,
			probeErr: errProbe,
		},
		{
			name:      "ProbeMismatch",
			uuid:      testUUIDA,
			port:      security.SessionPortMin,
			probeUUID: testUUIDB,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if tt.probeErr != nil {
					panic(http.ErrAbortHandler)
				}
				writeJSON(w, http.StatusOK, VersionResponse{Version: "test", UUID: tt.probeUUID})
			})).Client())
			router.whois = func(context.Context, string) (string, error) {
				return "machine-a", tt.whoisErr
			}
			rec := registerRequest(t, router, tt.uuid, tt.port)
			if got := rec.Code; got == http.StatusOK {
				t.Errorf("status = %d, want non-200", got)
			}
			if got, want := len(router.registry.snapshot()), 0; got != want {
				t.Errorf("registry length = %d, want %d", got, want)
			}
		})
	}
}

func TestSessionRegistryUpsertLastWriteWins(t *testing.T) {
	r := newSessionRegistry(filepath.Join(t.TempDir(), "sessions.json"), discardLogger())
	r.upsert(sessionEntry{
		UUID:    testUUIDA,
		Machine: "a",
		Address: "100.64.0.1",
		Port:    10000,
	})
	r.upsert(sessionEntry{
		UUID:    testUUIDB,
		Machine: "b",
		Address: "100.64.0.1",
		Port:    10000,
	})
	if _, ok := r.lookup(testUUIDA); ok {
		t.Errorf("displaced UUID remains registered")
	}
	if _, ok := r.lookup(testUUIDB); !ok {
		t.Errorf("replacement UUID missing")
	}
	r.upsert(sessionEntry{
		UUID:    testUUIDB,
		Machine: "c",
		Address: "100.64.0.2",
		Port:    10001,
	})
	entry, ok := r.lookup(testUUIDB)
	if !ok {
		t.Fatalf("reassigned UUID missing")
	}
	if got, want := entry.Machine, "c"; got != want {
		t.Errorf("machine = %q, want %q", got, want)
	}
}

func TestSessionRegistryPersistenceFailuresKeepMemory(t *testing.T) {
	for _, name := range []string{"CreateMissingDirectory", "CreatePermission", "RenameCollision"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sessions.json")
			switch name {
			case "CreateMissingDirectory":
				path = filepath.Join(dir, "missing", "sessions.json")
			case "CreatePermission":
				newSessionRegistry(path, discardLogger()).upsert(sessionEntry{UUID: testUUIDB, Port: 10001})
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatalf("restrict registry directory: %v", err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(dir, 0o700); err != nil {
						t.Errorf("restore registry directory: %v", err)
					}
				})
			case "RenameCollision":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatalf("create registry collision: %v", err)
				}
			}
			r := newSessionRegistry(path, discardLogger())
			r.upsert(sessionEntry{UUID: testUUIDA})
			if _, ok := r.lookup(testUUIDA); !ok {
				t.Errorf("entry retained = %t, want true", ok)
			}
			reloaded := newSessionRegistry(path, discardLogger())
			if _, ok := reloaded.lookup(testUUIDA); ok {
				t.Errorf("failed registration persisted = %t, want false", ok)
			}
			if name == "CreatePermission" {
				if _, ok := reloaded.lookup(testUUIDB); !ok {
					t.Errorf("previous registration persisted = %t, want true", ok)
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read registry directory: %v", err)
			}
			for _, entry := range entries {
				if strings.Contains(entry.Name(), ".tmp-") {
					t.Errorf("temporary file remains = %q, want none", entry.Name())
				}
			}
		})
	}
}

func TestNewSessionRegistryLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	want := sessionEntry{
		UUID:    testUUIDA,
		Machine: "a",
		Address: "100.64.0.1",
		Port:    10000,
	}
	data, err := json.Marshal(&sessionRegistry{Sessions: map[string]sessionEntry{testUUIDA: want}})
	if err != nil {
		t.Fatalf("marshal registry: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write registry: %v", err)
	}
	r := newSessionRegistry(path, discardLogger())
	if got, ok := r.lookup(testUUIDA); !ok || got != want {
		t.Errorf("loaded entry = %v, %v, want %v, true", got, ok, want)
	}

	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("restrict registry file: %v", err)
	}
	unreadable := newSessionRegistry(path, discardLogger())
	if got, want := len(unreadable.snapshot()), 0; got != want {
		t.Errorf("unreadable registry length = %d, want %d", got, want)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("restore registry file: %v", err)
	}

	missing := newSessionRegistry(filepath.Join(t.TempDir(), "missing.json"), discardLogger())
	if got, want := len(missing.snapshot()), 0; got != want {
		t.Errorf("missing registry length = %d, want %d", got, want)
	}
	corruptPath := filepath.Join(t.TempDir(), "sessions.json")
	if err := os.WriteFile(corruptPath, []byte("{"), 0o600); err != nil {
		t.Fatalf("write corrupt registry: %v", err)
	}
	corrupt := newSessionRegistry(corruptPath, discardLogger())
	if got, want := len(corrupt.snapshot()), 0; got != want {
		t.Errorf("corrupt registry length = %d, want %d", got, want)
	}
}

func TestSessionRouterServePeersDoesNotProbe(t *testing.T) {
	var probes int
	router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		probes++
		panic(http.ErrAbortHandler)
	})).Client())
	router.registry.upsert(sessionEntry{
		UUID:    testUUIDB,
		Machine: "z-machine",
		Address: "100.64.0.2",
		Port:    10001,
	})
	router.registry.upsert(sessionEntry{
		UUID:    testUUIDA,
		Machine: "a-machine",
		Address: "100.64.0.1",
		Port:    10000,
	})
	deadUUID := "550e8400-e29b-41d4-a716-446655440002"
	router.registry.upsert(sessionEntry{
		UUID:    deadUUID,
		Machine: "a-machine",
		Address: "100.64.0.3",
		Port:    10002,
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/yetwork/peers", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if got, want := rec.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	var peers []PeerSessions
	if err := json.Unmarshal(rec.Body.Bytes(), &peers); err != nil {
		t.Fatalf("decode peers: %v", err)
	}
	if got, want := len(peers), 2; got != want {
		t.Fatalf("peer groups = %d, want %d", got, want)
	}
	if body := rec.Body.String(); strings.Contains(body, "address") || strings.Contains(body, "port") {
		t.Errorf("discovery leaked routing coordinates: %s", body)
	}
	want := []PeerSessions{
		{Machine: "a-machine", Sessions: []SessionInfo{{UUID: testUUIDA}, {UUID: deadUUID}}},
		{Machine: "z-machine", Sessions: []SessionInfo{{UUID: testUUIDB}}},
	}
	if !reflect.DeepEqual(peers, want) {
		t.Errorf("peers = %+v, want %+v", peers, want)
	}
	if got, want := probes, 0; got != want {
		t.Errorf("probes = %d, want %d", got, want)
	}
}

func TestSessionRouterBrokerChatWebSocket(t *testing.T) {
	observed := make(chan string, 1)
	backend := httptest.NewTestServer(t, websocket.Server{Handler: func(socket *websocket.Conn) {
		observed <- socket.Request().URL.RequestURI()
		if err := websocket.Message.Send(socket, "ready"); err != nil {
			return
		}
		var message string
		if err := websocket.Message.Receive(socket, &message); err != nil {
			return
		}
		if err := websocket.Message.Send(socket, "reply:"+message); err != nil {
			return
		}
	}})
	backend.Start()
	host, portText, err := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	if err != nil {
		t.Fatalf("split backend address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse backend port: %v", err)
	}
	router := newSessionTestRouter(t, backend.Client())
	router.registry.upsert(sessionEntry{
		UUID:    testUUIDA,
		Machine: "machine-a",
		Address: host,
		Port:    port,
	})
	p := newTestProxy(t)
	p.sessions = router
	broker := httptest.NewTestServer(t, proxyListenerRoutes(t, p, nil).TrustedMux)
	broker.Start()
	config, err := websocket.NewConfig("ws"+strings.TrimPrefix(broker.URL, "http")+"/yetwork/sessions/"+testUUIDA+"/chat?after=17", broker.URL)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	socket, err := config.DialContext(t.Context())
	if err != nil {
		t.Fatalf("dial broker: %v", err)
	}
	defer socket.Close()
	var ready string
	if err := websocket.Message.Receive(socket, &ready); err != nil {
		t.Fatalf("receive ready: %v", err)
	}
	if got, want := ready, "ready"; got != want {
		t.Errorf("ready = %q, want %q", got, want)
	}
	if err := websocket.Message.Send(socket, "ping"); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	var reply string
	if err := websocket.Message.Receive(socket, &reply); err != nil {
		t.Fatalf("receive reply: %v", err)
	}
	if got, want := reply, "reply:ping"; got != want {
		t.Errorf("reply = %q, want %q", got, want)
	}
	if got, want := <-observed, "/yah/chat?after=17"; got != want {
		t.Errorf("backend request = %q, want %q", got, want)
	}
}

func TestSessionRouterRejectsInvalidChatRoutes(t *testing.T) {
	hits := 0
	router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		panic(http.ErrAbortHandler)
	})).Client())
	upgrade := func(method, path string) *http.Request {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), method, path, nil)
		request.Header.Set("Connection", "Upgrade")
		request.Header.Set("Upgrade", "websocket")
		return request
	}
	tests := []struct {
		name    string
		request *http.Request
		want    int
	}{
		{
			name:    "MissingUUID",
			request: httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/yetwork/sessions/", nil),
			want:    http.StatusNotFound,
		},
		{
			name:    "MalformedRoute",
			request: httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/yetwork/sessions/"+testUUIDA+"/other", nil),
			want:    http.StatusBadRequest,
		},
		{
			name:    "MalformedUUID",
			request: upgrade(http.MethodGet, "/yetwork/sessions/not-a-uuid/chat"),
			want:    http.StatusBadRequest,
		},
		{
			name:    "NotWebSocket",
			request: httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/yetwork/sessions/"+testUUIDA+"/chat", nil),
			want:    http.StatusUpgradeRequired,
		},
		{
			name:    "WrongMethod",
			request: upgrade(http.MethodPost, "/yetwork/sessions/"+testUUIDA+"/chat"),
			want:    http.StatusMethodNotAllowed,
		},
		{
			name:    "Absent",
			request: upgrade(http.MethodGet, "/yetwork/sessions/"+testUUIDA+"/chat"),
			want:    http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, tt.request)
			if got := recorder.Code; got != tt.want {
				t.Errorf("status = %d, want %d", got, tt.want)
			}
		})
	}
	if got, want := hits, 0; got != want {
		t.Errorf("transport hits = %d, want %d", got, want)
	}
}

func TestSessionRouterPollerEvictsFailedSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			panic(http.ErrAbortHandler)
		})).Client())
		router.registry.upsert(sessionEntry{
			UUID:    testUUIDA,
			Machine: "machine-a",
			Address: "100.64.0.1",
			Port:    10000,
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			router.runPoller(ctx)
		}()
		synctest.Wait()
		if _, ok := router.registry.lookup(testUUIDA); !ok {
			t.Errorf("entry evicted before poll interval")
		}
		for attempt := 1; attempt <= 3; attempt++ {
			time.Sleep(sessionProbeInterval)
			synctest.Wait()
			if _, got := router.registry.lookup(testUUIDA); got != (attempt < 3) {
				t.Errorf("probe %d registered = %t, want %t", attempt, got, attempt < 3)
			}
			persisted := newSessionRegistry(router.registry.path, discardLogger())
			if _, got := persisted.lookup(testUUIDA); got != (attempt < 3) {
				t.Errorf("probe %d persisted = %t, want %t", attempt, got, attempt < 3)
			}
		}
		cancel()
		<-done
	})
}

func TestSessionRouterPollCancellationKeepsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			close(started)
			<-req.Context().Done()
			panic(http.ErrAbortHandler)
		})).Client())
		router.registry.upsert(sessionEntry{
			UUID:    testUUIDA,
			Machine: "machine-a",
			Address: "100.64.0.1",
			Port:    10000,
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			router.poll(ctx)
		}()
		<-started
		cancel()
		<-done
		if entry, got := router.registry.lookup(testUUIDA); !got {
			t.Errorf("registered = %t, want true", got)
		} else if got, want := entry.failures, 0; got != want {
			t.Errorf("failures = %d, want %d", got, want)
		}
	})
}

func TestSessionRouterServePeersGroupsSortsAndReplacesRouting(t *testing.T) {
	router := newSessionTestRouter(t, httptest.NewTestServer(t, probeForPorts(map[string]string{"10001": testUUIDB, "10003": testUUIDC, "10042": testUUIDA})).Client())
	router.registry.upsert(sessionEntry{
		UUID:    testUUIDA,
		Machine: "machine-a",
		Address: "100.64.0.1",
		Port:    10000,
	})
	router.registry.upsert(sessionEntry{
		UUID:    testUUIDA,
		Machine: "machine-b",
		Address: "100.64.0.8",
		Port:    10042,
	})
	router.registry.upsert(sessionEntry{
		UUID:    testUUIDB,
		Machine: "machine-b",
		Address: "100.64.0.8",
		Port:    10001,
	})
	router.registry.upsert(sessionEntry{
		UUID:    testUUIDC,
		Machine: "machine-b",
		Address: "100.64.0.9",
		Port:    10003,
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/yetwork/peers", nil))
	var peers []PeerSessions
	if err := json.Unmarshal(rec.Body.Bytes(), &peers); err != nil {
		t.Fatalf("decode peers: %v", err)
	}
	want := []PeerSessions{
		{Machine: "machine-b", Sessions: []SessionInfo{{UUID: testUUIDA}, {UUID: testUUIDB}, {UUID: testUUIDC}}},
	}
	if !reflect.DeepEqual(peers, want) {
		t.Errorf("peers = %+v, want %+v", peers, want)
	}
}

func TestSessionRouterProbeSuccessResetsFailures(t *testing.T) {
	for _, name := range []string{"Poll", "Registration"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				healthy := false
				router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if !healthy {
						panic(http.ErrAbortHandler)
					}
					writeJSON(w, http.StatusOK, VersionResponse{UUID: testUUIDA})
				})).Client())
				router.registry.upsert(sessionEntry{
					UUID:    testUUIDA,
					Machine: "machine-a",
					Address: "100.64.0.8",
					Port:    security.SessionPortMin,
				})
				router.poll(t.Context())
				router.poll(t.Context())
				healthy = true
				switch name {
				case "Poll":
					router.poll(t.Context())
				case "Registration":
					if got, want := registerRequest(t, router, testUUIDA, security.SessionPortMin).Code, http.StatusOK; got != want {
						t.Fatalf("registration status = %d, want %d", got, want)
					}
				}
				healthy = false
				for attempt := 1; attempt <= 3; attempt++ {
					router.poll(t.Context())
					if _, got := router.registry.lookup(testUUIDA); got != (attempt < 3) {
						t.Errorf("probe %d registered = %t, want %t", attempt, got, attempt < 3)
					}
				}
			})
		})
	}
}

func TestSessionRouterPollCannotStaleDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		probes := 0
		router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			probes++
			attempt := probes
			if attempt == 3 {
				close(started)
				<-release
			}
			if attempt == 4 {
				writeJSON(w, http.StatusOK, VersionResponse{UUID: testUUIDA})
				return
			}
			panic(http.ErrAbortHandler)
		})).Client())
		registration := sessionEntry{
			UUID:    testUUIDA,
			Machine: "machine-a",
			Address: "100.64.0.8",
			Port:    security.SessionPortMin,
		}
		router.registry.upsert(registration)
		router.poll(t.Context())
		router.poll(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			router.poll(t.Context())
		}()
		<-started
		if got, want := registerRequest(t, router, testUUIDA, security.SessionPortMin).Code, http.StatusOK; got != want {
			t.Fatalf("registration status = %d, want %d", got, want)
		}
		close(release)
		<-done
		got, ok := router.registry.lookup(testUUIDA)
		got.generation = 0
		if !ok || got != registration {
			t.Errorf("entry = %v, %v, want %v, true", got, ok, registration)
		}
	})
}

func TestSessionRouterOnlyRegistrationRoutes(t *testing.T) {
	var hits int
	router := newSessionTestRouter(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		writeJSON(w, http.StatusOK, VersionResponse{Version: "test", UUID: testUUIDA})
	})).Client())
	tests := []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{
			name:   "PeerTargetAbsent",
			method: http.MethodGet,
			path:   "/yetwork/peers/client-supplied",
			want:   http.StatusNotFound,
		},
		{
			name:   "PeersWrongMethod",
			method: http.MethodPut,
			path:   "/yetwork/peers",
			want:   http.StatusMethodNotAllowed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, nil))
			if got := rec.Code; got != tt.want {
				t.Errorf("status = %d, want %d", got, tt.want)
			}
		})
	}
	if hits != 0 {
		t.Errorf("transport hits = %d, want 0", hits)
	}
}

func TestSessionRegistrationWire(t *testing.T) {
	const (
		request  = `{"uuid":"` + testUUIDA + `","port":10000}`
		response = `{"uuid":"` + testUUIDA + `","version":"test"}`
	)
	for _, test := range []struct {
		name    string
		request string
		probe   string
		status  int
	}{
		{"Document", request + "\n", response + "\n", http.StatusOK},
		{"DuplicateRequest", `{"uuid":"` + testUUIDA + `","port":10000,"port":10001}`, response, http.StatusBadRequest},
		{"WrongCaseRequest", `{"UUID":"` + testUUIDA + `","port":10000}`, response, http.StatusBadRequest},
		{"SecondRequest", request + ` {}`, response, http.StatusBadRequest},
		{"TrailingRequestJunk", request + ` junk`, response, http.StatusBadRequest},
		{"DuplicateProbe", request, `{"uuid":"` + testUUIDA + `","uuid":"` + testUUIDA + `"}`, http.StatusBadGateway},
		{"WrongCaseProbe", request, `{"UUID":"` + testUUIDA + `"}`, http.StatusBadGateway},
		{"SecondProbe", request, response + ` {}`, http.StatusBadGateway},
		{"TrailingProbeJunk", request, response + ` junk`, http.StatusBadGateway},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, test.probe)
			}))
			router := newSessionTestRouter(t, upstream.Client())
			server := httptest.NewTestServer(t, router)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://proxy.test/yetwork/peers", strings.NewReader(test.request))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if got := resp.StatusCode; got != test.status {
				t.Errorf("status = %d, want %d", got, test.status)
			}
			_, admitted := router.registry.lookup(testUUIDA)
			if got, want := admitted, test.status == http.StatusOK; got != want {
				t.Errorf("admitted = %t, want %t", got, want)
			}
		})
	}
}
