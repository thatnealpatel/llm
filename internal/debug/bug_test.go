package debug

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/yetwork"
)

func TestReportingDisabled(t *testing.T) {
	_, _, err := FileBug(t.Context(), nil, "", "title", "body")
	if got, want := errors.Is(err, ErrReportingDisabled), true; got != want {
		t.Errorf("disabled error = %t, want %t", got, want)
	}
}

func TestExtractBugReport(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		wantTitle string
		wantBody  string
		wantOK    bool
	}{
		{"Heading", "# Foo\n\nbody line\nmore", "Foo", "\nbody line\nmore", true},
		{"HeadingOnly", "# Foo", "Foo", "", true},
		{"NoHeading", "plain title\nrest", "plain title", "rest", true},
		{"Empty", "", "", "", false},
		{"WhitespaceOnly", "   \n\t\n", "", "", false},
		{"PreambleBeforeHeading", "> preamble\n# Real Title\n\nbody", "Real Title", "> preamble\n\nbody", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			title, body, ok := ExtractBugReport(tt.in)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if title != tt.wantTitle {
				t.Errorf("title = %q, want %q", title, tt.wantTitle)
			}
			if body != tt.wantBody {
				t.Errorf("body = %q, want %q", body, tt.wantBody)
			}
		})
	}
}

func TestFileBug(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got, want := r.Method, http.MethodPost; got != want {
				t.Errorf("method = %q, want %q", got, want)
			}
			if got, want := r.URL.Path, "/gh/repos/thatnealpatel/yah/issues"; got != want {
				t.Errorf("path = %q, want %q", got, want)
			}
			if got, want := r.Header.Get("Content-Type"), "application/json"; got != want {
				t.Errorf("content-type = %q, want %q", got, want)
			}
			if got, want := r.Header.Get("User-Agent"), yetwork.UserAgent; got != want {
				t.Errorf("User-Agent = %q, want %q", got, want)
			}
			var body struct {
				Title  string   `json:"title"`
				Body   string   `json:"body"`
				Labels []string `json:"labels"`
			}
			if err := json.UnmarshalRead(r.Body, &body); err != nil {
				t.Errorf("decode request body: %v", err)
				http.Error(w, "invalid request body", http.StatusBadRequest)
				return
			}
			if got, want := body.Title, "crash"; got != want {
				t.Errorf("title = %q, want %q", got, want)
			}
			if got, want := body.Body, "details"; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
			if got, want := body.Labels, []string{"bug", "auto-filed"}; !slices.Equal(got, want) {
				t.Errorf("labels = %v, want %v", got, want)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.MarshalWrite(w, map[string]any{
				"number":   42,
				"html_url": "https://github.com/thatnealpatel/yah/issues/42",
			}); err != nil {
				t.Errorf("encode response: %v", err)
			}
		}))

		client := srv.Client()
		addr := srv.URL + "/gh/repos/thatnealpatel/yah/issues"
		num, url, err := FileBug(t.Context(), client, addr, "crash", "details")
		if err != nil {
			t.Fatalf("FileBug: %v", err)
		}
		if got, want := num, 42; got != want {
			t.Errorf("number = %d, want %d", got, want)
		}
		if got, want := url, "https://github.com/thatnealpatel/yah/issues/42"; got != want {
			t.Errorf("url = %q, want %q", got, want)
		}
	})
}

func TestFileBugNon2xx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unprocessable", http.StatusUnprocessableEntity)
		}))

		client := srv.Client()
		addr := srv.URL + "/gh/repos/thatnealpatel/yah/issues"
		_, _, err := FileBug(t.Context(), client, addr, "t", "b")
		if !errors.Is(err, ErrRemoteStatus) {
			t.Errorf("FileBug error = %v, want %v", err, ErrRemoteStatus)
		}
	})
}

func fileBugRequest(ctx context.Context, client *http.Client, address string) error {
	_, _, err := FileBug(ctx, client, address, "title", "body")
	return err
}

func TestFileBugDeadlines(t *testing.T) {
	t.Run("Headers", func(t *testing.T) { testReportingDeadline(t, "Headers", fileBugRequest) })
	t.Run("Body", func(t *testing.T) { testReportingDeadline(t, "Body", fileBugRequest) })
}
