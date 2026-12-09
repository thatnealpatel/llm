package yetwork

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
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
	server.UntrustedMux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/info", nil))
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
	for key, suffix := range map[string]string{"mem": "G", "disk": "G"} {
		value, ok := info.Util[key]
		if !ok || !strings.HasSuffix(value, suffix) {
			t.Errorf("util[%q] = %q, want value ending in %q", key, value, suffix)
		}
	}
	if got, want := info.Util["cpu"], `^[0-9]+\.[0-9]%$`; !regexp.MustCompile(want).MatchString(got) {
		t.Errorf("util[cpu] = %q, want match %q", got, want)
	}
	if _, ok := info.Util["cores"]; !ok {
		t.Errorf("util missing cores, want core count")
	}
	if got, want := len(info.Util), 4; got != want {
		t.Errorf("util entries = %d, want %d", got, want)
	}

	head := httptest.NewRecorder()
	server.UntrustedMux.ServeHTTP(head, httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/info", nil))
	if got, want := head.Code, http.StatusOK; got != want {
		t.Errorf("HEAD status = %d, want %d", got, want)
	}
	if got, want := healthCalls.Load(), int32(2); got != want {
		t.Errorf("health calls = %d, want %d", got, want)
	}
}

func TestInfoEmptyHealth(t *testing.T) {
	mux := http.NewServeMux()
	installInfo(mux, func() map[string]string { return nil })
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/info", nil))
	var info ServerInfo
	if err := json.UnmarshalRead(w.Body, &info); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	if info.Health == nil || len(info.Health) != 0 {
		t.Errorf("health = %#v, want empty object", info.Health)
	}
}
