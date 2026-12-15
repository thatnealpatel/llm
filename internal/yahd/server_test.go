package yahd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func readStatus(t *testing.T, s *Server) Status {
	t.Helper()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /status = %d, want 200", w.Code)
	}
	var status Status
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	return status
}

func TestStatusWire(t *testing.T) {
	s := New(&Executor{Config: &Config{}, BinDir: t.TempDir()}, "")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/status", nil))
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	for name, want := range map[string]string{"version": `""`, "roles": `[]`} {
		if got := string(fields[name]); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	var util map[string]uint64
	if err := json.Unmarshal(fields["util"], &util); err != nil {
		t.Fatalf("decode util: %v", err)
	}
	for _, key := range []string{"cores", "cpu_busy_ticks", "cpu_total_ticks", "mem_total_bytes", "mem_available_bytes", "disk_total_bytes", "disk_free_bytes"} {
		if _, ok := util[key]; !ok {
			t.Errorf("util[%q] missing, want counter", key)
		}
	}
	if got, ok := fields["operation"]; ok {
		t.Errorf("operation = %s, want omitted", got)
	}
}

func TestActiveUpgradeAdmission(t *testing.T) {
	executor := &Executor{Config: &Config{Roles: []string{"sandbox"}}, BinDir: t.TempDir()}
	s := New(executor, "v1.0.0")
	defer s.Close()
	s.latest = &Operation{
		ID:        "active",
		State:     "running",
		Target:    "v2.0.0",
		StartedAt: time.Unix(1, 0).UTC(),
	}
	for _, test := range []struct {
		name, version string
		code          int
	}{
		{"SameVersion", "v2.0.0", http.StatusAccepted},
		{"DifferentVersion", "v3.0.0", http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/upgrade", strings.NewReader(`{"version":"`+test.version+`"}`)))
			if w.Code != test.code {
				t.Fatalf("POST /upgrade = %d, want %d", w.Code, test.code)
			}
			if w.Code == http.StatusAccepted {
				var op Operation
				if err := json.Unmarshal(w.Body.Bytes(), &op); err != nil {
					t.Fatalf("decode operation: %v", err)
				}
				if op.ID != "active" || op.Target != "v2.0.0" || op.State != "running" {
					t.Errorf("operation = %+v, want existing active v2.0.0 operation", op)
				}
			}
		})
	}
	status := readStatus(t, s)
	if status.Operation == nil || status.Operation.ID != "active" || status.Operation.State != "running" {
		t.Errorf("status operation = %+v, want existing active operation", status.Operation)
	}
	if status.Version != "v1.0.0" || !slices.Equal(status.Roles, executor.Config.Roles) || len(status.Installed) != 2 {
		t.Errorf("status = %+v, want running v1.0.0, sandbox role and two installed binary reports", status)
	}
}

func TestUpgradeFailureAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		executor := &Executor{Config: &Config{MirrorURL: "http://mirror:9001", Roles: []string{"sandbox"}}, BinDir: t.TempDir()}
		s := New(executor, "v1.0.0")
		defer s.Close()
		op := &Operation{
			ID:        "canceled",
			State:     "running",
			Target:    "v2.0.0",
			StartedAt: time.Now().UTC(),
		}
		s.latest = op
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s.cancel, s.done = cancel, make(chan struct{})
		go s.run(ctx, cancel, op, s.done)
		s.Close()
		status := readStatus(t, s)
		if status.Operation == nil {
			t.Fatalf("operation = nil, want failed operation")
		}
		if got := status.Operation; got.ID != op.ID || got.State != "failed" || got.Error == "" || got.FinishedAt == nil {
			t.Errorf("operation = %+v, want completed failure", got)
		}
		select {
		case <-s.done:
		default:
			t.Errorf("operation completion not signaled after Close")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/upgrade", strings.NewReader(`{"version":"v3.0.0"}`)))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("admission after Close = %d, want 503", w.Code)
		}
		restarted := New(executor, "v1.0.0")
		defer restarted.Close()
		if got := readStatus(t, restarted).Operation; got != nil {
			t.Errorf("operation after daemon restart = %+v, want nil", got)
		}
	})
}

func TestUpgradeRoutesAndValidation(t *testing.T) {
	s := New(&Executor{Config: &Config{Roles: []string{"sandbox"}}, BinDir: t.TempDir()}, "test")
	defer s.Close()
	for _, test := range []struct {
		name, method, path, body string
		code                     int
	}{
		{"MalformedJSON", "POST", "/upgrade", `{`, 400},
		{"WrongCase", "POST", "/upgrade", `{"VERSION":"v1.2.3"}`, 400},
		{"DuplicateVersion", "POST", "/upgrade", `{"version":"v1.2.3","version":"v1.2.3"}`, 400},
		{"TrailingValue", "POST", "/upgrade", `{"version":"v1.2.3"} {}`, 400},
		{"MissingVersion", "POST", "/upgrade", `{}`, 400},
		{"Noncanonical", "POST", "/upgrade", `{"version":"v1.2"}`, 400},
		{"Prerelease", "POST", "/upgrade", `{"version":"v1.2.3-rc.1"}`, 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), test.method, test.path, strings.NewReader(test.body)))
			if w.Code != test.code {
				t.Errorf("status = %d, want %d", w.Code, test.code)
			}
		})
	}
}
