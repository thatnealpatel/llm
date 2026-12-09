package debug

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/yetwork"
)

func TestPostFeedbackSendsRecord(t *testing.T) {
	want := Feedback{
		SessionID: "018f1e2d-3c4b-7a69-8f0e-1d2c3b4a5f60",
		Feedback:  "agent feedback body",
	}
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got, want := r.Method, http.MethodPost; got != want {
				t.Errorf("method = %q, want %q", got, want)
			}
			if got, want := r.URL.Path, "/feedback"; got != want {
				t.Errorf("path = %q, want %q", got, want)
			}
			if got, want := r.Header.Get("Content-Type"), "application/json"; got != want {
				t.Errorf("content-type = %q, want %q", got, want)
			}
			if got, want := r.Header.Get("User-Agent"), yetwork.UserAgent; got != want {
				t.Errorf("User-Agent = %q, want %q", got, want)
			}
			var got Feedback
			if err := json.UnmarshalRead(r.Body, &got); err != nil {
				t.Errorf("decode feedback: %v", err)
			}
			if got != want {
				t.Errorf("feedback = %+v, want %+v", got, want)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		if err := PostFeedback(t.Context(), server.Client(), server.URL+"/feedback", want); err != nil {
			t.Fatalf("PostFeedback: %v", err)
		}
	})
}

func TestPostFeedbackErrors(t *testing.T) {
	if err := PostFeedback(t.Context(), nil, "", Feedback{}); !errors.Is(err, ErrReportingDisabled) {
		t.Errorf("disabled error = %v, want %v", err, ErrReportingDisabled)
	}
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "invalid", http.StatusBadRequest)
		}))
		if err := PostFeedback(t.Context(), server.Client(), server.URL, Feedback{Feedback: "text"}); !errors.Is(err, ErrRemoteStatus) {
			t.Errorf("non-2xx error = %v, want %v", err, ErrRemoteStatus)
		}
	})
}

func postFeedbackRequest(ctx context.Context, client *http.Client, address string) error {
	err := PostFeedback(ctx, client, address, Feedback{Feedback: "feedback"})
	return err
}

func TestPostFeedbackDeadlines(t *testing.T) {
	t.Run("Headers", func(t *testing.T) { testReportingDeadline(t, "Headers", postFeedbackRequest) })
}
