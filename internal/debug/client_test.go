package debug

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestNewReportingHTTPClient(t *testing.T) {
	if NewReportingHTTPClient().Transport.(*http.Transport).Proxy != nil {
		t.Error("reporting transport has a proxy, want none")
	}
}

func testReportingRedirects(t *testing.T, call func(context.Context, *http.Client, string) error) {
	t.Helper()
	for _, status := range []int{302} {
		t.Run("Status"+strconv.Itoa(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var followed atomic.Bool
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/target" {
						followed.Store(true)
						w.WriteHeader(http.StatusNoContent)
						return
					}
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Errorf("read request: %v", err)
						return
					}
					w.Header().Set("Location", "/target")
					w.WriteHeader(status)
				}))
				client := NewReportingHTTPClient()
				client.Transport = server.Client().Transport
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				err := call(ctx, client, server.URL)
				if !errors.Is(err, ErrRemoteStatus) {
					t.Errorf("redirect error = %v, want remote status error", err)
				}
				if got, want := followed.Load(), false; got != want {
					t.Errorf("redirect followed = %t, want %t", got, want)
				}
			})
		})
	}
}

func testReportingDeadline(t *testing.T, phase string, call func(context.Context, *http.Client, string) error) {
	t.Helper()
	for _, tc := range []struct {
		name  string
		limit time.Duration
		want  time.Duration
	}{
		{
			name:  "OwnerDeadline",
			limit: 31 * time.Second,
			want:  30 * time.Second,
		},
		{
			name:  "CallerDeadline",
			limit: time.Second,
			want:  time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tc.limit)
				defer cancel()
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						return
					}
					if phase == "Body" {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
					} else if phase == "Drain" {
						w.WriteHeader(http.StatusBadRequest)
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				client := NewReportingHTTPClient()
				client.Transport = server.Client().Transport
				start := time.Now()
				err := call(ctx, client, server.URL)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("request error = %v, want %v", err, context.DeadlineExceeded)
				}
				if got, want := time.Since(start), tc.want; got != want {
					t.Errorf("elapsed = %v, want %v", got, want)
				}
			})
		})
	}
}
