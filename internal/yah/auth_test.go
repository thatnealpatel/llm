package yah

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuthorizeCodexRemoteFirstAccountNeedsNoInput(t *testing.T) {
	var methods []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"credentials_exist":false}`)
			return
		}
		body := make([]byte, 1)
		if n, err := r.Body.Read(body); err == nil || n != 0 {
			t.Errorf("authorization body read = %d, %v, want 0, EOF", n, err)
		}
		w.Header().Add("Trailer", codexAuthStatusTrailer)
		fmt.Fprint(w, "Open device page.\n")
		w.Header().Set(codexAuthStatusTrailer, "authorized")
	})
	server := httptest.NewTestServer(t, handler)
	var output strings.Builder
	if err := AuthorizeCodexRemote(t.Context(), server.Client(), "http://proxy.test/auth/codex", nil, &output); err != nil {
		t.Fatalf("AuthorizeCodexRemote: %v", err)
	}
	if got, want := strings.Join(methods, ","), "GET /auth/codex,POST /auth/codex"; got != want {
		t.Errorf("requests = %q, want %q", got, want)
	}
	if got, want := output.String(), "Open device page.\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestAuthorizeCodexRemoteStatusSize(t *testing.T) {
	for _, test := range []struct {
		name, suffix string
		want         error
	}{
		{name: "AtLimit"},
		{
			name:   "PastLimit",
			suffix: "{}",
			want:   ErrCodexAuthorization,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			const status = `{"credentials_exist":false}`
			body := status + strings.Repeat(" ", (1<<20)-len(status)) + test.suffix
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, body)
					return
				}
				if test.want != nil {
					t.Errorf("request method = %s, want no authorization request after invalid status", r.Method)
				}
				w.Header().Add("Trailer", codexAuthStatusTrailer)
				w.Header().Set(codexAuthStatusTrailer, "authorized")
			}))
			if err := AuthorizeCodexRemote(t.Context(), server.Client(), "http://proxy.test/auth/codex", nil, nil); !errors.Is(err, test.want) {
				t.Errorf("AuthorizeCodexRemote error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestAuthorizeCodexRemoteAdditionalAccountPromptsAndSendsName(t *testing.T) {
	var posted string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"credentials_exist":true}`)
			return
		}
		data := make([]byte, 64)
		n, _ := r.Body.Read(data)
		posted = string(data[:n])
		w.Header().Add("Trailer", codexAuthStatusTrailer)
		w.Header().Set(codexAuthStatusTrailer, "authorized")
	})
	server := httptest.NewTestServer(t, handler)
	var output strings.Builder
	if err := AuthorizeCodexRemote(t.Context(), server.Client(), "http://proxy.test/auth/codex", strings.NewReader("research\n"), &output); err != nil {
		t.Fatalf("AuthorizeCodexRemote: %v", err)
	}
	if got, want := posted, "research"; got != want {
		t.Errorf("posted name = %q, want %q", got, want)
	}
	if got, want := output.String(), "Additional Codex account name: "; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestAuthorizeCodexRemoteRequiresPersistenceTrailer(t *testing.T) {
	for _, test := range []struct {
		name    string
		trailer string
	}{
		{name: "TrailerAbsent"},
		{name: "TrailerFailed", trailer: "failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `{"credentials_exist":false}`)
					return
				}
				if test.trailer != "" {
					w.Header().Add("Trailer", codexAuthStatusTrailer)
					w.Header().Set(codexAuthStatusTrailer, test.trailer)
				}
			})
			server := httptest.NewTestServer(t, handler)
			if err := AuthorizeCodexRemote(t.Context(), server.Client(), "http://proxy.test", nil, nil); !errors.Is(err, ErrCodexAuthorization) {
				t.Errorf("AuthorizeCodexRemote error = %v, want %v", err, ErrCodexAuthorization)
			}
		})
	}
}
