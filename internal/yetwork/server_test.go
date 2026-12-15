package yetwork

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"tailscale.com/client/local"
)

func testYetworkClient(t *testing.T) *local.Client {
	t.Helper()
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, `{"TailscaleIPs":["100.64.0.8"],"Self":{"HostName":"machine-a"}}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	return &local.Client{Transport: server.Client().Transport}
}

func TestYetworkServerTermination(t *testing.T) {
	response := httptest.NewRecorder()
	var calls atomic.Int32
	terminate := func() {
		calls.Add(1)
		if got, want := response.Code, http.StatusOK; got != want {
			t.Errorf("status at termination = %d, want %d", got, want)
		}
		if got, want := response.Body.String(), `{"terminated":true}`; got != want {
			t.Errorf("body at termination = %q, want %q", got, want)
		}
	}
	server, err := NewYetworkServer(t.Context(), testYetworkClient(t), terminate, nil, func() map[string]string { return nil })
	if err != nil {
		t.Fatalf("NewYetworkServer: %v", err)
	}

	server.TrustedMux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/term", nil))
	if got, want := calls.Load(), int32(1); got != want {
		t.Errorf("termination calls = %d, want %d", got, want)
	}
	if got, want := response.Header().Get("Content-Type"), "application/json"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}

	for _, test := range []struct {
		name   string
		mux    *http.ServeMux
		method string
		want   int
	}{
		{
			name:   "Untrusted",
			mux:    server.UntrustedMux,
			method: http.MethodPost,
			want:   http.StatusNotFound,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			test.mux.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), test.method, "/term", nil))
			if got := recorder.Code; got != test.want {
				t.Errorf("status = %d, want %d", got, test.want)
			}
		})
	}
	if got, want := calls.Load(), int32(1); got != want {
		t.Errorf("termination calls after rejected requests = %d, want %d", got, want)
	}
}

func TestYetworkServerRouteSeparationAndMethods(t *testing.T) {
	server, err := NewYetworkServer(t.Context(), testYetworkClient(t), func() {}, nil, func() map[string]string { return nil })
	if err != nil {
		t.Fatalf("NewYetworkServer: %v", err)
	}
	for _, test := range []struct {
		name, method, path string
		mux                *http.ServeMux
		want               int
	}{
		{
			name:   "StatusTrustedMux",
			method: http.MethodGet,
			path:   "/status",
			mux:    server.TrustedMux,
			want:   http.StatusNotFound,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			test.mux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), test.method, test.path, nil))
			if got := response.Code; got != test.want {
				t.Errorf("status = %d, want %d", got, test.want)
			}
		})
	}
}
