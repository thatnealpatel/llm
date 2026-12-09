package llm

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type failTransport struct { //yah:exempt testtransport: injects connection failures and counts transport-level retry attempts
	calls int
}

type roundTripFunc func(*http.Request) (*http.Response, error) //yah:exempt testtransport: wraps response-body reads to cancel after headers while preserving generation identity

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (t *failTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls++
	return nil, errors.New("connection refused")
}

func TestTransportErrorsRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("Stream%t", stream), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := new(failTransport)
				client := &http.Client{Transport: transport}
				var err error
				if stream {
					err = doSSE(t.Context(), slog.New(slog.DiscardHandler), client, "http://dead", struct{}{}, nil, time.Millisecond, func([]byte) error {
						return nil
					})
				} else {
					_, err = doHTTP(t.Context(), slog.New(slog.DiscardHandler), client, "http://dead", struct{}{}, nil, time.Millisecond)
				}
				if got, want := transport.calls, maxRetries; got != want {
					t.Errorf("attempts = %d, want %d", got, want)
				}
				if err == nil {
					t.Errorf("error = nil, want non-nil")
				}
			})
		})
	}
}

func statusServer(t *testing.T, code int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		if _, err := fmt.Fprint(w, body); err != nil {
			t.Errorf("write body: %v", err)
		}
	}))
	return srv
}

func TestErrorBodyDecoded(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	t.Run("Object", func(t *testing.T) {
		body := `{"error":{"message":"context length exceeded","type":"invalid_request_error"}}`
		srv := statusServer(t, http.StatusBadRequest, body)
		_, err := doHTTP(t.Context(), logger, srv.Client(), srv.URL, map[string]string{}, nil, time.Millisecond)
		if err == nil {
			t.Fatal("doHTTP: want error, got nil")
		}
		var he *httpError
		if !errors.As(err, &he) {
			t.Fatalf("errors.As: want *httpError, got %T", err)
		}
		if he.StatusCode != http.StatusBadRequest {
			t.Errorf("StatusCode = %d, want %d", he.StatusCode, http.StatusBadRequest)
		}
		if he.Message != "context length exceeded" {
			t.Errorf("Message = %q, want %q", he.Message, "context length exceeded")
		}
	})
	t.Run("String", func(t *testing.T) {
		body := `{"error":"model not found"}`
		srv := statusServer(t, http.StatusBadRequest, body)
		_, err := doHTTP(t.Context(), logger, srv.Client(), srv.URL, map[string]string{}, nil, time.Millisecond)
		if err == nil {
			t.Fatal("doHTTP: want error, got nil")
		}
		var he *httpError
		if !errors.As(err, &he) {
			t.Fatalf("errors.As: want *httpError, got %T", err)
		}
		if he.StatusCode != http.StatusBadRequest {
			t.Errorf("StatusCode = %d, want %d", he.StatusCode, http.StatusBadRequest)
		}
		if he.Message != "model not found" {
			t.Errorf("Message = %q, want %q", he.Message, "model not found")
		}
	})
	t.Run("RawFallback", func(t *testing.T) {
		body := "upstream is down"
		srv := statusServer(t, http.StatusBadRequest, body)
		_, err := doHTTP(t.Context(), logger, srv.Client(), srv.URL, map[string]string{}, nil, time.Millisecond)
		if err == nil {
			t.Fatal("doHTTP: want error, got nil")
		}
		var he *httpError
		if !errors.As(err, &he) {
			t.Fatalf("errors.As: want *httpError, got %T", err)
		}
		if he.StatusCode != http.StatusBadRequest {
			t.Errorf("StatusCode = %d, want %d", he.StatusCode, http.StatusBadRequest)
		}
		if !strings.Contains(he.Message, body) {
			t.Errorf("Message = %q, want substring %q", he.Message, body)
		}
	})
}

func TestSSEErrorBodyDecoded(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	body := `{"error":{"message":"rate limit reached"}}`
	srv := statusServer(t, http.StatusBadRequest, body)
	err := doSSE(t.Context(), logger, srv.Client(), srv.URL, map[string]string{}, nil, time.Millisecond, func([]byte) error {
		return nil
	})
	if err == nil {
		t.Fatal("doSSE: want error, got nil")
	}
	var he *httpError
	if !errors.As(err, &he) {
		t.Fatalf("errors.As: want *httpError, got %T", err)
	}
	if he.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %d, want %d", he.StatusCode, http.StatusBadRequest)
	}
	if he.Message != "rate limit reached" {
		t.Errorf("Message = %q, want %q", he.Message, "rate limit reached")
	}
}

func TestSSELargeFrameStreams(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	big := strings.Repeat("x", 2*1024*1024)
	srv := sseServer(t, []string{big})
	var got int
	err := doSSE(t.Context(), logger, srv.Client(), srv.URL, map[string]string{}, nil, time.Millisecond, func(d []byte) error {
		got = len(d)
		return nil
	})
	if err != nil {
		t.Fatalf("doSSE: %v", err)
	}
	if want := len(big); got != want {
		t.Errorf("got %d bytes, want %d", got, want)
	}
}

func TestDoSSESkipsEmptyFrames(t *testing.T) {
	stream := "event: ping\n\n" +
		"data:\n\n" +
		"data: {\"ok\":true}\n\n" +
		"data: [DONE]\n\n"
	srv := statusServer(t, http.StatusOK, stream)
	var got []bool
	err := doSSE(t.Context(), slog.New(slog.DiscardHandler), srv.Client(), srv.URL, map[string]string{}, nil, time.Millisecond, func(data []byte) error {
		var payload struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			return err
		}
		got = append(got, payload.OK)
		return nil
	})
	if err != nil {
		t.Fatalf("doSSE: %v", err)
	}
	if want := []bool{true}; !slices.Equal(got, want) {
		t.Errorf("payloads = %v, want %v", got, want)
	}
}

func TestReadSSEFramesAndBounds(t *testing.T) {
	stream := ": ping\r\nevent: response.created\r\ndata: {\"id\":\"one\",\r\ndata:\r\ndata: \"model\":\"joined\"}\r\n\r\n" +
		"data: " + strings.Repeat("x", 33) + "\n\n" +
		"data:{\"ok\":true}\n"
	var got []string
	done, err := ReadSSE(t.Context(), strings.NewReader(stream), 32, func(event string, data []byte) (bool, error) {
		got = append(got, event+"|"+string(data))
		return false, nil
	})
	if err != nil {
		t.Fatalf("ReadSSE: %v", err)
	}
	if done {
		t.Errorf("done = %t, want false", done)
	}
	if got, want := strings.Join(got, "\n"), "response.created|{\"id\":\"one\",\n\n\"model\":\"joined\"}\n|{\"ok\":true}"; got != want {
		t.Errorf("events = %q, want %q", got, want)
	}
}

func TestOrdinary429StillRetries(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("Stream%t", stream), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls int
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls++
					if calls == 1 {
						w.Header().Set("Retry-After", "2")
						w.WriteHeader(http.StatusTooManyRequests)
						if _, err := io.WriteString(w, `{"error":{"message":"busy"}}`); err != nil {
							t.Errorf("write response: %v", err)
						}
						return
					}
					w.WriteHeader(http.StatusBadRequest)
					if _, err := io.WriteString(w, `{"error":{"message":"stop"}}`); err != nil {
						t.Errorf("write response: %v", err)
					}
				}))
				client := server.Client()
				start := time.Now()
				var err error
				if stream {
					err = doSSE(t.Context(), slog.New(slog.DiscardHandler), client, "http://llm.test", struct{}{}, nil, time.Hour, func([]byte) error { return nil })
				} else {
					_, err = doHTTP(t.Context(), slog.New(slog.DiscardHandler), client, "http://llm.test", struct{}{}, nil, time.Hour)
				}
				if err == nil {
					t.Fatalf("request: got nil, want error")
				}
				if got, want := calls, 2; got != want {
					t.Errorf("calls = %d, want %d", got, want)
				}
				if got, want := time.Since(start), 2*time.Second; got != want {
					t.Errorf("elapsed = %v, want %v", got, want)
				}
			})
		})
	}
}

func TestContextCapacityClassification(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "ExactEnvelope",
			body: `{"error":{"message":"context length exceeded"}}`,
			want: true,
		},
		{
			name: "Substring",
			body: `{"error":{"message":"prompt context length exceeded"}}`,
			want: false,
		},
		{
			name: "CaseVariant",
			body: `{"error":{"message":"Context Length Exceeded"}}`,
			want: false,
		},
		{
			name: "WhitespaceVariant",
			body: `{"error":{"message":" context length exceeded "}}`,
			want: false,
		},
		{
			name: "RawBody",
			body: "context length exceeded",
			want: false,
		},
		{
			name: "MalformedEnvelope",
			body: `{"error":{"message":"context length exceeded"}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := statusServer(t, http.StatusRequestEntityTooLarge, tc.body)
			_, err := doHTTP(t.Context(), slog.New(slog.DiscardHandler), srv.Client(), srv.URL, map[string]string{}, nil, time.Microsecond)
			if got, want := err != nil, true; got != want {
				t.Fatalf("doHTTP failed = %t, want %t", got, want)
			}
			if got := IsContextCapacity(err); got != tc.want {
				t.Errorf("IsContextCapacity = %t, want %t", got, tc.want)
			}
		})
	}
}
