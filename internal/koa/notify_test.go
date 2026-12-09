package koa

import (
	"bytes"
	"encoding/json/v2"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRunNotify(t *testing.T) {
	t.Run("with session", func(t *testing.T) { testRunNotify(t, "session-123") })
	t.Run("without session", func(t *testing.T) { testRunNotify(t, "") })
}

func testRunNotify(t *testing.T, session string) {
	t.Helper()
	const text = "  ready \"now\"\n世界\t"
	t.Setenv("YAH_SESSION", session)
	var calls atomic.Int32
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/notify" {
			t.Errorf("request = %s %s, want POST /notify", r.Method, r.URL.RequestURI())
		}
		var body map[string]string
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		want := map[string]string{"text": text}
		if session != "" {
			want["session"] = session
		}
		if !maps.Equal(body, want) {
			t.Errorf("payload = %q, want %q", body, want)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	var out, stderr bytes.Buffer
	env := &Env{
		Tailscale: &koaStatus{},
		Client:    server.Client(),
		Stdout:    &out,
		Stderr:    &stderr,
	}
	if err := Run(t.Context(), env, []string{"notify", text}); err != nil {
		t.Errorf("Run() error = %v, want nil", err)
	}
	if got, want := calls.Load(), int32(1); got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
	if out.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("stdout = %q, stderr = %q, want empty", out.String(), stderr.String())
	}
}
