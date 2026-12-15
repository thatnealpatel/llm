package proxy

import (
	"errors"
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
	return &inferenceJournal{
		traffic: new(inferenceTraffic),
		logger:  logger,
		publisher: &generationPublisher{
			endpoint: generationEndpoint("supermarket"),
			client:   server.Client(),
			logger:   logger,
		},
	}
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

func TestInferenceDeriveOutcome(t *testing.T) {
	finalError := inferenceAttempt{
		UUID:        "final",
		Status:      http.StatusOK,
		Disposition: dispositionFinal,
		Error:       "invalid_request_error",
	}
	supersededError := inferenceAttempt{
		UUID:        "superseded",
		Disposition: dispositionSuperseded,
		Error:       codexOverloadErrorCode,
	}
	for _, tt := range []struct {
		name     string
		status   int
		attempts []inferenceAttempt
		relayErr error
		want     inferenceOutcome
	}{
		{
			name:     "FinalClassifiedError",
			status:   http.StatusOK,
			attempts: []inferenceAttempt{finalError},
			want:     outcomeUpstreamError,
		},
		{
			name:   "ExhaustedOverload",
			status: http.StatusOK,
			attempts: []inferenceAttempt{{
				UUID:        "final",
				Status:      http.StatusOK,
				Disposition: dispositionFinal,
				Error:       codexOverloadErrorCode,
			}},
			want: outcomeUpstreamError,
		},
		{
			name:     "SuccessAfterSupersededError",
			status:   http.StatusOK,
			attempts: []inferenceAttempt{supersededError, {UUID: "success", Disposition: dispositionFinal}},
			want:     outcomeOK,
		},
		{
			name:     "SupersededOnly",
			status:   http.StatusOK,
			attempts: []inferenceAttempt{supersededError},
			want:     outcomeOK,
		},
		{
			name:     "RelayErrorPrecedence",
			status:   http.StatusOK,
			attempts: []inferenceAttempt{finalError},
			relayErr: errors.New("relay failed"),
			want:     outcomeRelayError,
		},
		{
			name:     "CancellationPrecedence",
			status:   0,
			attempts: []inferenceAttempt{finalError},
			want:     outcomeCanceled,
		},
		{
			name:   "NoAttempts",
			status: http.StatusOK,
			want:   outcomeRejected,
		},
		{
			name:     "HTTPError",
			status:   http.StatusBadGateway,
			attempts: []inferenceAttempt{{UUID: "final", Disposition: dispositionFinal}},
			want:     outcomeUpstreamError,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			obs := inferenceObs{attempts: tt.attempts, relayErr: tt.relayErr}
			if got := obs.deriveOutcome(tt.status); got != tt.want {
				t.Errorf("outcome = %q, want %q", got, tt.want)
			}
		})
	}
}
