package proxy

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newTestInferenceJournal(t *testing.T) *inferenceJournal {
	t.Helper()
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	logger := slog.New(slog.DiscardHandler)
	return &inferenceJournal{logger: logger, publisher: &generationPublisher{
		endpoint: generationEndpoint("supermarket"),
		client:   server.Client(),
		logger:   logger,
	}}
}

func TestStatusRecorderImplicitOK(t *testing.T) {
	w := httptest.NewRecorder()
	sr := &statusRecorder{ResponseWriter: w}
	if _, err := sr.Write([]byte("ok")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, want := sr.code, http.StatusOK; got != want {
		t.Errorf("code = %d, want %d", got, want)
	}
}

func TestIsOutputEventAnt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
		want  bool
	}{
		{"Start", "message_start", false},
		{"Ping", "ping", false},
		{"BlockStart", "content_block_start", true},
		{"BlockDelta", "content_block_delta", true},
		{"BlockStop", "content_block_stop", false},
		{"Delta", "message_delta", false},
		{"Stop", "message_stop", false},
		{"Error", "error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOutputEvent(tc.event, []byte(`{"type":"`+tc.event+`"}`), "ant"); got != tc.want {
				t.Errorf("output = %t, want %t", got, tc.want)
			}
		})
	}
}
