package supermarket

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type gerritRequest struct {
	method  string
	uri     string
	host    string
	header  http.Header
	trailer http.Header
	cookies []*http.Cookie
	body    string
	bodyErr error
}

func TestGerritProxyScrubsHeaders(t *testing.T) {
	for _, tt := range []struct {
		name            string
		identity        string
		preserveSession bool
	}{
		{
			name:            "PrivilegedHuman",
			identity:        gerritHuman,
			preserveSession: true,
		},
		{
			name:     "OpenAgent",
			identity: gerritAgent,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := make(chan gerritRequest, 1)
				frontend, client, targetHost := testGerritFrontend(t, tt.identity, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					requests <- gerritRequest{
						method:  r.Method,
						uri:     r.RequestURI,
						host:    r.Host,
						header:  r.Header.Clone(),
						trailer: r.Trailer.Clone(),
						cookies: r.Cookies(),
						body:    string(body),
						bodyErr: err,
					}
					w.Header().Add("Set-Cookie", "GerritAccount=new-session; Path=/gerrit/; HttpOnly; SameSite=Lax")
					w.WriteHeader(http.StatusCreated)
				}))

				requestURL := frontend.URL + "/gerrit/a/projects/go%2Ftools/branches/main?state=open%2Fready&n=1&n=2"
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, requestURL, strings.NewReader("request body"))
				if err != nil {
					t.Fatalf("new request: %v", err)
				}
				protocolHeaders := map[string]string{
					"Accept":          "application/x-git-upload-pack-result",
					"Accept-Encoding": "gzip",
					"Content-Type":    "application/x-git-upload-pack-request",
					"Git-Protocol":    "version=2",
					"If-None-Match":   "*",
					"User-Agent":      "git/2.49.0",
				}
				for name, value := range protocolHeaders {
					req.Header.Set(name, value)
				}
				req.Host = "spoofed.example"
				req.ContentLength = -1
				req.Trailer = http.Header{"X-Future-Trailer": {"spoofed"}}
				req.Header.Set("Connection", "Content-Encoding, X-Gerrit-User, X-Gerrit-RunAs")
				req.Header.Set("Content-Encoding", "identity")
				req.Header.Set("X-Future-Gerrit-Metadata", "spoofed")
				req.Header.Set("X-Gerrit-User", "Spoofed")
				req.Header.Set("X-Gerrit-RunAs", "Human")
				req.Header.Set("Authorization", "Basic c3Bvb2ZlZDpzZWNyZXQ=")
				req.Header.Set("Forwarded", "for=spoofed;host=spoofed;proto=https")
				req.Header.Set("X-Forwarded-For", "spoofed")
				req.Header.Set("X-Forwarded-Host", "spoofed")
				req.Header.Set("X-Forwarded-Port", "443")
				req.Header.Set("X-Forwarded-Proto", "https")
				req.Header.Set("X-Forwarded-Server", "spoofed")
				req.Header.Set("X-Proxied-Https", "on")
				req.Header.Set("Proxy-auth-cert", "spoofed-cipher")
				req.Header.Set("Proxy-ssl-id", "spoofed-session")
				req.Header.Set("Cookie", "GerritAccount=human-session; preference=compact")
				req.Header.Set("X-Gerrit-Auth", "xsrf-token")

				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("proxy request: %v", err)
				}
				defer resp.Body.Close()

				if got, want := resp.StatusCode, http.StatusCreated; got != want {
					t.Errorf("status = %d, want %d", got, want)
				}
				setCookies := resp.Cookies()
				if got, want := len(setCookies), 1; got != want {
					t.Fatalf("set-cookie count = %d, want %d", got, want)
				}
				if got, want := setCookies[0].Name, "GerritAccount"; got != want {
					t.Errorf("set-cookie name = %q, want %q", got, want)
				}
				if got, want := setCookies[0].Value, "new-session"; got != want {
					t.Errorf("set-cookie value = %q, want %q", got, want)
				}

				got := <-requests
				if got.bodyErr != nil {
					t.Fatalf("read backend body: %v", got.bodyErr)
				}
				if want := http.MethodPost; got.method != want {
					t.Errorf("method = %q, want %q", got.method, want)
				}
				if want := "/gerrit/a/projects/go%2Ftools/branches/main?state=open%2Fready&n=1&n=2"; got.uri != want {
					t.Errorf("request URI = %q, want %q", got.uri, want)
				}
				if want := "request body"; got.body != want {
					t.Errorf("body = %q, want %q", got.body, want)
				}
				if got.host != targetHost {
					t.Errorf("host = %q, want %q", got.host, targetHost)
				}
				if len(got.trailer) != 0 {
					t.Errorf("trailers = %v, want none", got.trailer)
				}
				if gotHeader := got.header.Get("X-Gerrit-User"); gotHeader != tt.identity {
					t.Errorf("X-Gerrit-User = %q, want %q", gotHeader, tt.identity)
				}
				for name, want := range protocolHeaders {
					if value := got.header.Get(name); value != want {
						t.Errorf("%s = %q, want %q", name, value, want)
					}
				}
				for _, name := range []string{
					"Authorization",
					"Connection",
					"Content-Encoding",
					"Forwarded",
					"Proxy-auth-cert",
					"Proxy-ssl-id",
					"X-Forwarded-For",
					"X-Forwarded-Host",
					"X-Forwarded-Port",
					"X-Forwarded-Proto",
					"X-Forwarded-Server",
					"X-Gerrit-RunAs",
					"X-Proxied-Https",
				} {
					if value := got.header.Get(name); value != "" {
						t.Errorf("%s = %q, want empty", name, value)
					}
				}
				cookies := make(map[string]string, len(got.cookies))
				for _, cookie := range got.cookies {
					cookies[cookie.Name] = cookie.Value
				}
				if tt.preserveSession {
					if gotHeader, want := got.header.Get("X-Future-Gerrit-Metadata"), "spoofed"; gotHeader != want {
						t.Errorf("X-Future-Gerrit-Metadata = %q, want %q", gotHeader, want)
					}
					if gotCookie, want := cookies["GerritAccount"], "human-session"; gotCookie != want {
						t.Errorf("GerritAccount = %q, want %q", gotCookie, want)
					}
					if gotCookie, want := cookies["preference"], "compact"; gotCookie != want {
						t.Errorf("preference cookie = %q, want %q", gotCookie, want)
					}
					if gotHeader, want := got.header.Get("X-Gerrit-Auth"), "xsrf-token"; gotHeader != want {
						t.Errorf("X-Gerrit-Auth = %q, want %q", gotHeader, want)
					}
				} else {
					if gotHeader := got.header.Get("X-Future-Gerrit-Metadata"); gotHeader != "" {
						t.Errorf("X-Future-Gerrit-Metadata = %q, want empty", gotHeader)
					}
					if len(cookies) != 0 {
						t.Errorf("cookies = %v, want none", cookies)
					}
					if gotHeader := got.header.Get("X-Gerrit-Auth"); gotHeader != "" {
						t.Errorf("X-Gerrit-Auth = %q, want empty", gotHeader)
					}
				}
			})
		})
	}
}

func TestGerritStripsAlternateAuthentication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan gerritRequest, 1)
		frontend, client, _ := testGerritFrontend(t, gerritAgent, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests <- gerritRequest{
				uri:     r.RequestURI,
				header:  r.Header.Clone(),
				cookies: r.Cookies(),
			}
			w.WriteHeader(http.StatusNoContent)
		}))

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, frontend.URL+"/gerrit/changes/?q=status%3Aopen&%61ccess_token=human-token&n=1&n=2", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Cookie", "GerritAccount=human-session")
		req.Header.Set("X-Gerrit-Auth", "human-xsrf")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("proxy request: %v", err)
		}
		defer resp.Body.Close()

		got := <-requests
		if got.header.Get("X-Gerrit-Auth") != "" {
			t.Errorf("X-Gerrit-Auth = %q, want empty", got.header.Get("X-Gerrit-Auth"))
		}
		if gotCookie := cookieValue(got.cookies, "GerritAccount"); gotCookie != "" {
			t.Errorf("GerritAccount = %q, want empty", gotCookie)
		}
		if gotURI, want := got.uri, "/gerrit/changes/?q=status%3Aopen&n=1&n=2"; gotURI != want {
			t.Errorf("request URI = %q, want %q", gotURI, want)
		}
		if gotIdentity, want := got.header.Get("X-Gerrit-User"), "Agent"; gotIdentity != want {
			t.Errorf("X-Gerrit-User = %q, want %q", gotIdentity, want)
		}
	})
}

func TestGerritUpstreamFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frontend, client, _ := testGerritFrontend(t, gerritAgent, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}))

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, frontend.URL+"/gerrit/", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("proxy request: %v", err)
		}
		defer resp.Body.Close()
		if got, want := resp.StatusCode, http.StatusBadGateway; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	})
}

func testGerritFrontend(t *testing.T, identity string, backendHandler http.Handler) (*httptest.Server, *http.Client, string) {
	t.Helper()
	backend := httptest.NewTestServer(t, backendHandler)
	backendClient := backend.Client()
	h := newHandlers(nil, new(atomic.Pointer[Stores]), slog.New(slog.DiscardHandler), new(Broadcaster), backendClient)
	mux := http.NewServeMux()
	mux.Handle("/gerrit/", h.gerritProxy(identity))
	frontend := httptest.NewTestServer(t, mux)
	return frontend, frontend.Client(), h.gerritTarget.Host
}

func cookieValue(cookies []*http.Cookie, name string) string {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}
