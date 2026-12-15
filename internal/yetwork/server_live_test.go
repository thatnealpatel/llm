package yetwork

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestYetworkServerInfo(t *testing.T) {
	var healthCalls atomic.Int32
	server, err := NewYetworkServer(t.Context(), testYetworkClient(t), func() {}, nil, func() map[string]string {
		healthCalls.Add(1)
		return map[string]string{"/ready": "ok"}
	})
	if err != nil {
		t.Fatalf("NewYetworkServer: %v", err)
	}

	response := httptest.NewRecorder()
	server.UntrustedMux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/status", nil))
	if got, want := response.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	if got, want := response.Header().Get("Content-Type"), "application/json"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	var info ServerInfo
	if err := json.UnmarshalRead(response.Body, &info); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	if got, want := info.Version, security.BuildVersion(); got != want {
		t.Errorf("version = %q, want %q", got, want)
	}
	if got, want := info.Health["/ready"], "ok"; got != want {
		t.Errorf("health = %q, want %q", got, want)
	}
	if info.Util.Cores == 0 || info.Util.MemTotalBytes == 0 || info.Util.DiskTotalBytes == 0 {
		t.Errorf("util = %+v, want machine capacity", info.Util)
	}

	head := httptest.NewRecorder()
	server.UntrustedMux.ServeHTTP(head, httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/status", nil))
	if got, want := head.Code, http.StatusOK; got != want {
		t.Errorf("HEAD status = %d, want %d", got, want)
	}
	if got, want := healthCalls.Load(), int32(2); got != want {
		t.Errorf("health calls = %d, want %d", got, want)
	}
}

func TestInfoEmptyHealth(t *testing.T) {
	mux := http.NewServeMux()
	installStatus(mux, func() map[string]string { return nil })
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/status", nil))
	var info ServerInfo
	if err := json.UnmarshalRead(w.Body, &info); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	if info.Health == nil || len(info.Health) != 0 {
		t.Errorf("health = %#v, want empty object", info.Health)
	}
}
