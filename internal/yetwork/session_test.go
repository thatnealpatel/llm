package yetwork

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akutz/memconn"
	"patel.codes/llm/internal/security"
)

const sessionTestUUID = "550e8400-e29b-41d4-a716-446655440000"

type sessionRegistrationRequestObservation struct {
	method      string
	path        string
	contentType string
	body        string
	readErr     error
}

type sessionRegistrationRecorder struct {
	calls        atomic.Int32
	observations chan sessionRegistrationRequestObservation
	status       int
}

func newSessionRegistrationRecorder(status int) *sessionRegistrationRecorder {
	return &sessionRegistrationRecorder{
		observations: make(chan sessionRegistrationRequestObservation, 4),
		status:       status,
	}
}

func (h *sessionRegistrationRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.calls.Add(1)
	body, err := io.ReadAll(r.Body)
	h.observations <- sessionRegistrationRequestObservation{
		method:      r.Method,
		path:        r.URL.Path,
		contentType: r.Header.Get("Content-Type"),
		body:        string(body),
		readErr:     err,
	}
	w.WriteHeader(h.status)
}

func TestSessionStarterPublishing(t *testing.T) {
	for _, tt := range []struct {
		name               string
		registrationStatus int
		wantCalls          int32
		wantErr            error
	}{
		{
			name:               "Default",
			registrationStatus: http.StatusOK,
			wantCalls:          1,
		},
		{
			name:               "RegistrationFailure",
			registrationStatus: http.StatusBadGateway,
			wantCalls:          1,
			wantErr:            errSessionRegistration,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				registration := newSessionRegistrationRecorder(tt.registrationStatus)
				proxy := httptest.NewTestServer(t, registration)
				client := NewSessionHTTPClient()
				client.Transport = proxy.Client().Transport
				starter := NewSessionStarter(client, "proxy.test:9001")
				provider := new(memconn.Provider)
				listener, err := provider.Listen("memu", "session")
				if err != nil {
					t.Fatalf("listen: %v", err)
				}
				chat := new(sessionChatRecorder)
				wkr := new(sessionWorkerStub)
				server, err := starter.start(t.Context(), listener, 10023, sessionTestUUID, wkr, chat)
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("start error = %v, want %v", err, tt.wantErr)
				}
				if got, want := registration.calls.Load(), tt.wantCalls; got != want {
					t.Errorf("registration calls = %d, want %d", got, want)
				}
				if tt.wantErr != nil {
					if server != nil {
						t.Errorf("server = %v, want nil", server)
					}
					if conn, err := provider.Dial("memu", "session"); err == nil {
						conn.Close()
						t.Errorf("dial error = %v, want closed listener error", err)
					}
					return
				}
				defer func() {
					if err := server.Stop(); err != nil {
						t.Errorf("stop session: %v", err)
					}
				}()
				if got, want := server.Port(), 10023; got != want {
					t.Errorf("port = %d, want %d", got, want)
				}
				transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return provider.DialContext(ctx, "memu", "session")
				}}
				defer transport.CloseIdleConnections()
				sessionClient := &http.Client{Transport: transport}
				for _, route := range []struct {
					method string
					path   string
					want   int
				}{
					{http.MethodGet, "/yetwork/version", http.StatusOK},
					{http.MethodGet, "/yetwork/status", http.StatusOK},
					{http.MethodGet, "/yah/chat", http.StatusNoContent},
					{http.MethodPost, "/yetwork/term", http.StatusNoContent},
				} {
					resp := doSessionRequest(t, sessionClient, route.method, "http://session"+route.path, nil)
					if _, err := io.Copy(io.Discard, resp.Body); err != nil {
						t.Fatalf("read %s: %v", route.path, err)
					}
					if err := resp.Body.Close(); err != nil {
						t.Fatalf("close %s: %v", route.path, err)
					}
					if got, want := resp.StatusCode, route.want; got != want {
						t.Errorf("%s status = %d, want %d", route.path, got, want)
					}
				}
				if got, want := registration.calls.Load(), tt.wantCalls; got != want {
					t.Errorf("registration calls after serving = %d, want %d", got, want)
				}
			})
		})
	}
}

func TestSessionServerStopReportsIncompleteShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registration := newSessionRegistrationRecorder(http.StatusOK)
		proxy := httptest.NewTestServer(t, registration)
		starter := NewSessionStarter(proxy.Client(), "proxy.test:9001")
		provider := new(memconn.Provider)
		listener, err := provider.Listen("memu", "session")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		chat := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(entered)
			<-release
		})
		server, err := starter.start(t.Context(), listener, 10023, sessionTestUUID, new(sessionWorkerStub), chat)
		if err != nil {
			t.Fatalf("start session: %v", err)
		}
		defer func() { close(release); server.Stop() }()
		conn, err := provider.DialContext(t.Context(), "memu", "session")
		if err != nil {
			t.Fatalf("dial session: %v", err)
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "GET /yah/chat HTTP/1.1\r\nHost: session\r\n\r\n"); err != nil {
			t.Fatalf("send chat request: %v", err)
		}
		<-entered
		if err := server.Stop(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("stop with active handler = %v, want deadline exceeded", err)
		}
	})
}

func TestSessionStarterRegisterRequest(t *testing.T) {
	handler := newSessionRegistrationRecorder(http.StatusOK)
	ts := httptest.NewTestServer(t, handler)
	client := NewSessionHTTPClient()
	client.Transport = ts.Client().Transport
	starter := NewSessionStarter(client, "proxy.test:9001")

	if err := starter.register(t.Context(), sessionTestUUID, 10023); err != nil {
		t.Fatalf("register: %v", err)
	}
	observation := <-handler.observations
	if observation.readErr != nil {
		t.Errorf("read registration body: %v", observation.readErr)
	}
	if got, want := observation.method, http.MethodPost; got != want {
		t.Errorf("method = %q, want %q", got, want)
	}
	if got, want := observation.path, "/yetwork/peers"; got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	if got, want := observation.contentType, "application/json"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	if got, want := observation.body, `{"uuid":"550e8400-e29b-41d4-a716-446655440000","port":10023}`; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if got, want := handler.calls.Load(), int32(1); got != want {
		t.Errorf("calls = %d, want %d", got, want)
	}
}

type countedHandler struct {
	calls   atomic.Int32
	handler http.Handler
}

func (h *countedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.calls.Add(1)
	h.handler.ServeHTTP(w, r)
}

func TestSessionStarterRegisterRejectsInvalidResponse(t *testing.T) {
	response := func(status int, body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
	}
	redirect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/again" {
			return
		}
		http.Redirect(w, r, "http://proxy.test/again", http.StatusTemporaryRedirect)
	})
	transportFailure := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})
	tests := []struct {
		name    string
		handler http.Handler
	}{
		{name: "NonSuccess", handler: response(http.StatusBadGateway, "")},
		{name: "RedirectRejected", handler: redirect},
		{name: "TransportFailure", handler: transportFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &countedHandler{handler: tt.handler}
			ts := httptest.NewTestServer(t, handler)
			client := NewSessionHTTPClient()
			client.Transport = ts.Client().Transport
			starter := NewSessionStarter(client, "proxy.test:9001")

			err := starter.register(t.Context(), sessionTestUUID, 10000)
			if !errors.Is(err, errSessionRegistration) {
				t.Errorf("register error = %v, want %v", err, errSessionRegistration)
			}
			if got, want := handler.calls.Load(), int32(1); got != want {
				t.Errorf("calls = %d, want %d", got, want)
			}
		})
	}
}

type sessionRegistrationTimeoutHandler struct {
	calls atomic.Int32
}

func (h *sessionRegistrationTimeoutHandler) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	h.calls.Add(1)
	select {
	case <-r.Context().Done():
	case <-time.After(sessionRegistrationTimeout + time.Second):
	}
}

func TestSessionStarterRegisterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := new(sessionRegistrationTimeoutHandler)
		ts := httptest.NewTestServer(t, handler)
		client := NewSessionHTTPClient()
		client.Transport = ts.Client().Transport
		starter := NewSessionStarter(client, "proxy.test:9001")

		start := time.Now()
		err := starter.register(t.Context(), sessionTestUUID, 10000)
		if !errors.Is(err, errSessionRegistration) {
			t.Errorf("register error = %v, want %v", err, errSessionRegistration)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("register error = %v, want %v", err, context.DeadlineExceeded)
		}
		if got, want := time.Since(start), sessionRegistrationTimeout; got != want {
			t.Errorf("registration duration = %v, want %v", got, want)
		}
		if got, want := handler.calls.Load(), int32(1); got != want {
			t.Errorf("calls = %d, want %d", got, want)
		}
		ts.Close()
	})
}

func doSessionRequest(t *testing.T, client *http.Client, method, target string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, body)
	if err != nil {
		t.Fatalf("build %s request: %v", method, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return resp
}

type sessionWorkerStub struct {
	status       Status
	err          error
	terminations atomic.Int32
}

func (wkr *sessionWorkerStub) Status(_ context.Context) (Status, error) {
	return wkr.status, wkr.err
}

func (wkr *sessionWorkerStub) Terminate() {
	wkr.terminations.Add(1)
}

type sessionChatRecorder struct {
	calls atomic.Int32
}

func (h *sessionChatRecorder) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.calls.Add(1)
	w.WriteHeader(http.StatusNoContent)
}

func TestSessionMuxRoutes(t *testing.T) {
	chat := new(sessionChatRecorder)
	wkr := &sessionWorkerStub{status: Status{
		Working:        true,
		PendingWork:    true,
		TurnsCompleted: 3,
	}}
	mux := SessionMux(sessionTestUUID, wkr, chat)
	ts := httptest.NewTestServer(t, mux)
	client := ts.Client()
	tests := []struct {
		name             string
		method           string
		path             string
		want             int
		wantAllow        string
		wantChatCalls    int32
		wantTerminations int32
	}{
		{
			name:   "Pprof",
			method: http.MethodGet,
			path:   "/debug/pprof/",
			want:   http.StatusOK,
		},
		{
			name:   "Version",
			method: http.MethodGet,
			path:   "/yetwork/version",
			want:   http.StatusOK,
		},
		{
			name:          "ChatGet",
			method:        http.MethodGet,
			path:          "/yah/chat",
			want:          http.StatusNoContent,
			wantChatCalls: 1,
		},
		{
			name:      "ChatPostRejected",
			method:    http.MethodPost,
			path:      "/yah/chat",
			want:      http.StatusMethodNotAllowed,
			wantAllow: "GET, HEAD",
		},
		{
			name:          "ChatHead",
			method:        http.MethodHead,
			path:          "/yah/chat",
			want:          http.StatusNoContent,
			wantChatCalls: 1,
		},
		{
			name:      "ChatPutRejected",
			method:    http.MethodPut,
			path:      "/yah/chat",
			want:      http.StatusMethodNotAllowed,
			wantAllow: "GET, HEAD",
		},
		{
			name:      "WrongVersionMethod",
			method:    http.MethodPost,
			path:      "/yetwork/version",
			want:      http.StatusMethodNotAllowed,
			wantAllow: "GET",
		},
		{
			name:      "HeadVersionRejected",
			method:    http.MethodHead,
			path:      "/yetwork/version",
			want:      http.StatusMethodNotAllowed,
			wantAllow: "GET",
		},
		{
			name:   "Status",
			method: http.MethodGet,
			path:   "/yetwork/status",
			want:   http.StatusOK,
		},
		{
			name:             "Terminate",
			method:           http.MethodPost,
			path:             "/yetwork/term",
			want:             http.StatusNoContent,
			wantTerminations: 1,
		},
		{
			name:      "TerminateGetRejected",
			method:    http.MethodGet,
			path:      "/yetwork/term",
			want:      http.StatusMethodNotAllowed,
			wantAllow: "POST",
		},
		{
			name:      "TerminateHeadRejected",
			method:    http.MethodHead,
			path:      "/yetwork/term",
			want:      http.StatusMethodNotAllowed,
			wantAllow: "POST",
		},
		{
			name:      "WrongStatusMethod",
			method:    http.MethodPost,
			path:      "/yetwork/status",
			want:      http.StatusMethodNotAllowed,
			wantAllow: "GET",
		},
		{
			name:   "Unknown",
			method: http.MethodGet,
			path:   "/yetwork/unknown",
			want:   http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chat.calls.Store(0)
			wkr.terminations.Store(0)
			resp := doSessionRequest(t, client, tt.method, ts.URL+tt.path, strings.NewReader("hello"))
			_, readErr := io.Copy(io.Discard, resp.Body)
			closeErr := resp.Body.Close()
			if readErr != nil {
				t.Errorf("read response: %v", readErr)
			}
			if closeErr != nil {
				t.Errorf("close response: %v", closeErr)
			}
			if got, want := resp.StatusCode, tt.want; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := resp.Header.Get("Allow"), tt.wantAllow; got != want {
				t.Errorf("Allow = %q, want %q", got, want)
			}
			if got, want := chat.calls.Load(), tt.wantChatCalls; got != want {
				t.Errorf("chat calls = %d, want %d", got, want)
			}
			if got, want := wkr.terminations.Load(), tt.wantTerminations; got != want {
				t.Errorf("terminations = %d, want %d", got, want)
			}
		})
	}
}

func TestSessionMuxVersion(t *testing.T) {
	ts := httptest.NewTestServer(t, SessionMux(sessionTestUUID, new(sessionWorkerStub), http.NotFoundHandler()))
	resp := doSessionRequest(t, ts.Client(), http.MethodGet, ts.URL+"/yetwork/version", nil)
	defer resp.Body.Close()
	var got map[string]string
	if err := json.UnmarshalRead(resp.Body, &got); err != nil {
		t.Fatalf("decode version: %v", err)
	}
	if gotVersion, want := got["version"], security.BuildVersion(); gotVersion != want {
		t.Errorf("version = %q, want %q", gotVersion, want)
	}
	if gotUUID, want := got["uuid"], sessionTestUUID; gotUUID != want {
		t.Errorf("UUID = %q, want %q", gotUUID, want)
	}
	if gotFields, want := len(got), 2; gotFields != want {
		t.Errorf("fields = %d, want %d", gotFields, want)
	}
}

func TestSessionMuxStatusUnavailable(t *testing.T) {
	wkr := &sessionWorkerStub{err: errors.New("closed")}
	ts := httptest.NewTestServer(t, SessionMux(sessionTestUUID, wkr, http.NotFoundHandler()))
	resp := doSessionRequest(t, ts.Client(), http.MethodGet, ts.URL+"/yetwork/status", nil)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if got, want := resp.StatusCode, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := string(body), "status unavailable\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestSessionMuxStatus(t *testing.T) {
	wkr := &sessionWorkerStub{status: Status{
		Working:        true,
		PendingWork:    true,
		TurnsCompleted: 9007199254740993,
	}}
	ts := httptest.NewTestServer(t, SessionMux(sessionTestUUID, wkr, http.NotFoundHandler()))
	resp := doSessionRequest(t, ts.Client(), http.MethodGet, ts.URL+"/yetwork/status", nil)
	defer resp.Body.Close()
	var fields map[string]jsontext.Value
	if err := json.UnmarshalRead(resp.Body, &fields); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	for key, want := range map[string]string{
		"working":         "true",
		"pending_work":    "true",
		"terminal":        "false",
		"turns_completed": "9007199254740993",
	} {
		if got := string(fields[key]); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if got, want := len(fields), 4; got != want {
		t.Errorf("fields = %d, want %d", got, want)
	}
}
