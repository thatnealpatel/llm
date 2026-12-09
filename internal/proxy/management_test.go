package proxy

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/security"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

const validCodexCredentials = `{"access_token":"secret","refresh_token":"refresh","account_id":"","expires_at":"2099-01-01T00:00:00Z"}` + "\n"

func validCodexCredentialFilename() string {
	return security.CodexCredentialFilename([]byte(validCodexCredentials))
}

type flushErrorResponseWriter struct {
	http.ResponseWriter
	err error
}

func (w flushErrorResponseWriter) FlushError() error { return w.err }

func enrollmentRequest(t *testing.T, method, body string) *http.Request {
	t.Helper()
	return httptest.NewRequestWithContext(t.Context(), method, CodexAuthPath, strings.NewReader(body))
}

func serveDeviceAuthorization(w http.ResponseWriter, r *http.Request, now time.Time) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/accounts/deviceauth/usercode":
		if _, err := io.WriteString(w, `{"device_auth_id":"device","user_code":"CODE","interval":"1"}`); err != nil {
			http.Error(w, "write device code", http.StatusInternalServerError)
		}
	case "/api/accounts/deviceauth/token":
		if _, err := io.WriteString(w, `{"authorization_code":"authorized","code_verifier":"verifier"}`); err != nil {
			http.Error(w, "write device token", http.StatusInternalServerError)
		}
	case "/oauth/token":
		expires := time.Date(2099, time.January, 1, 0, 0, 0, 0, time.UTC)
		if err := json.MarshalWrite(w, map[string]any{"access_token": "secret", "refresh_token": "refresh", "expires_in": int64(expires.Sub(now) / time.Second)}); err != nil {
			http.Error(w, "write auth token", http.StatusInternalServerError)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newEnrollmentHandler(t *testing.T, client *http.Client) (*codexEnrollmentHandler, *proxy) {
	t.Helper()
	root := t.TempDir()
	configPath := filepath.Join(root, "config.toml")
	if err := os.WriteFile(configPath, nil, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	p, err := newProxyBase(discardLogger(), "", "", nil, proxyTestClient(client))
	if err != nil {
		t.Fatalf("new enrollment proxy: %v", err)
	}
	return &codexEnrollmentHandler{
		configPath: configPath,
		secretsDir: filepath.Join(root, "secrets"),
		client:     p.client,
		owner:      p,
	}, p
}

func TestCodexEnrollmentStatusTracksCredentialFiles(t *testing.T) {
	h, _ := newEnrollmentHandler(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("upstream request = %s %s, want none", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusBadGateway)
	})).Client())
	response := httptest.NewRecorder()
	h.ServeHTTP(response, enrollmentRequest(t, http.MethodGet, ""))
	var status CodexAuthStatus
	if err := json.UnmarshalRead(response.Body, &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.CredentialsExist {
		t.Errorf("credentials_exist = true, want false")
	}
}

func TestCodexInstructionWriterReturnsFlushFailure(t *testing.T) {
	flushErr := errors.New("flush failed")
	response := httptest.NewRecorder()
	writer := codexInstructionWriter{response: flushErrorResponseWriter{ResponseWriter: response, err: flushErr}}
	if _, err := io.WriteString(writer, "instructions\n"); !errors.Is(err, flushErr) {
		t.Errorf("write error = %v, want %v", err, flushErr)
	}
	if got, want := response.Body.String(), "instructions\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestCodexEnrollmentStreamsInstructionsBeforeAuthorizationCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		authorizeDone := make(chan struct{})
		deviceClient := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/accounts/deviceauth/token" {
				defer close(authorizeDone)
				select {
				case <-release:
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			serveDeviceAuthorization(w, r, time.Now())
		})).Client()
		h, _ := newEnrollmentHandler(t, deviceClient)

		server := httptest.NewTestServer(t, h)
		client := server.Client()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.com/", strings.NewReader(""))
		if err != nil {
			close(release)
			t.Fatalf("build request: %v", err)
		}
		response, err := client.Do(request)
		if err != nil {
			close(release)
			t.Fatalf("post enrollment request: %v", err)
		}
		line, err := bufio.NewReader(response.Body).ReadString('\n')
		if err != nil {
			close(release)
			t.Fatalf("read instructions: %v", err)
		}
		synctest.Wait()
		select {
		case <-authorizeDone:
			t.Errorf("authorization completion = closed, want open")
		default:
		}
		close(release)
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Errorf("read enrollment response: %v", err)
		}
		if err := response.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
		if want := "Open https://auth.openai.com/codex/device and enter: CODE\n"; line != want {
			t.Errorf("instructions = %q, want %q", line, want)
		}
	})
}

func TestCodexEnrollmentPersistsAndRegistersPrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, p := newEnrollmentHandler(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveDeviceAuthorization(w, r, time.Now())
		})).Client())

		response := httptest.NewRecorder()
		h.ServeHTTP(response, enrollmentRequest(t, http.MethodPost, ""))
		if got, want := response.Code, http.StatusOK; got != want {
			t.Fatalf("status = %d, want %d", got, want)
		}
		if got, want := response.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusAuthorized; got != want {
			t.Errorf("trailer = %q, want %q", got, want)
		}
		config, err := loadConfig(h.configPath)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if got, want := config.Codex["primary"], validCodexCredentialFilename(); got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		p.codexMu.Lock()
		auth := p.codexAccounts["primary"]
		count := len(p.codexAccounts)
		p.codexMu.Unlock()
		if auth == nil {
			t.Fatalf("registered primary auth = nil, want account")
		}
		if got, want := count, 1; got != want {
			t.Errorf("registered accounts = %d, want %d", got, want)
		}
		token, err := auth.AccessToken(t.Context())
		if err != nil {
			t.Fatalf("access token: %v", err)
		}
		if got, want := token, "secret"; got != want {
			t.Errorf("access token = %q, want %q", got, want)
		}
		info, err := os.Stat(filepath.Join(h.secretsDir, validCodexCredentialFilename()))
		if err != nil {
			t.Fatalf("stat credential: %v", err)
		}
		if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
			t.Errorf("mode = %o, want %o", got, want)
		}
	})
}

func TestCodexEnrollmentRejectsInvalidCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deviceClient := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/oauth/token" {
				if _, err := io.WriteString(w, `{"access_token":"secret"}`); err != nil {
					t.Errorf("write invalid credentials: %v", err)
				}
				return
			}
			serveDeviceAuthorization(w, r, time.Now())
		})).Client()
		h, p := newEnrollmentHandler(t, deviceClient)

		response := httptest.NewRecorder()
		h.ServeHTTP(response, enrollmentRequest(t, http.MethodPost, ""))
		config, err := loadConfig(h.configPath)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if got, want := len(config.Codex), 0; got != want {
			t.Errorf("accounts = %d, want %d", got, want)
		}
		if got, want := response.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusFailed; got != want {
			t.Errorf("trailer = %q, want %q", got, want)
		}
		p.codexMu.Lock()
		count := len(p.codexAccounts)
		p.codexMu.Unlock()
		if got, want := count, 0; got != want {
			t.Errorf("registered accounts = %d, want %d", got, want)
		}
		if _, err := os.Stat(filepath.Join(h.secretsDir, validCodexCredentialFilename())); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("credential stat error = %v, want %v", err, os.ErrNotExist)
		}
	})
}

func TestCodexEnrollmentConfigReloadFailurePreventsCredentialWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var h *codexEnrollmentHandler
		calls := 0
		deviceClient := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/oauth/token" {
				calls++
				if calls == 1 {
					if err := os.Remove(h.configPath); err != nil {
						t.Errorf("remove config: %v", err)
					}
					if err := os.Mkdir(h.configPath, 0o700); err != nil {
						t.Errorf("block config: %v", err)
					}
				}
			}
			serveDeviceAuthorization(w, r, time.Now())
		})).Client()
		var p *proxy
		h, p = newEnrollmentHandler(t, deviceClient)

		failed := httptest.NewRecorder()
		h.ServeHTTP(failed, enrollmentRequest(t, http.MethodPost, ""))
		if got, want := failed.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusFailed; got != want {
			t.Errorf("failed trailer = %q, want %q", got, want)
		}
		credentialPath := filepath.Join(h.secretsDir, validCodexCredentialFilename())
		if _, err := os.Stat(credentialPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("credential stat error = %v, want %v", err, os.ErrNotExist)
		}
		p.codexMu.Lock()
		count := len(p.codexAccounts)
		p.codexMu.Unlock()
		if got, want := count, 0; got != want {
			t.Errorf("registered accounts = %d, want %d", got, want)
		}

		if err := os.Remove(h.configPath); err != nil {
			t.Fatalf("remove blocked config: %v", err)
		}
		if err := os.WriteFile(h.configPath, nil, 0o600); err != nil {
			t.Fatalf("restore config: %v", err)
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, enrollmentRequest(t, http.MethodPost, ""))
		if got, want := response.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusAuthorized; got != want {
			t.Errorf("retry trailer = %q, want %q", got, want)
		}
		config, err := loadConfig(h.configPath)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if got, want := config.Codex["primary"], validCodexCredentialFilename(); got != want {
			t.Errorf("primary path = %q, want %q", got, want)
		}
	})
}

func TestCodexEnrollmentUsesSuppliedAccountName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, p := newEnrollmentHandler(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveDeviceAuthorization(w, r, time.Now())
		})).Client())
		config := security.DefaultProxyConfig()
		config.Codex["primary"] = "existing.json"
		if err := saveConfig(config, h.configPath); err != nil {
			t.Fatalf("save config: %v", err)
		}

		response := httptest.NewRecorder()
		h.ServeHTTP(response, enrollmentRequest(t, http.MethodPost, " research \n"))
		if got, want := response.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusAuthorized; got != want {
			t.Fatalf("trailer = %q, want %q", got, want)
		}
		config, err := loadConfig(h.configPath)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if got, want := config.Codex["research"], validCodexCredentialFilename(); got != want {
			t.Errorf("research path = %q, want %q", got, want)
		}
		if _, exists := config.Codex["secondary"]; exists {
			t.Errorf("secondary account exists = true, want false")
		}
		p.codexMu.Lock()
		auth := p.codexAccounts["research"]
		count := len(p.codexAccounts)
		p.codexMu.Unlock()
		if auth == nil {
			t.Fatalf("registered research auth = nil, want account")
		}
		if got, want := count, 1; got != want {
			t.Errorf("registered accounts = %d, want %d", got, want)
		}
	})
}

func TestCodexEnrollmentRejectsAccountCollisionBeforeAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		called := false
		deviceClient := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			serveDeviceAuthorization(w, r, time.Now())
		})).Client()
		h, _ := newEnrollmentHandler(t, deviceClient)
		config := security.DefaultProxyConfig()
		config.Codex["primary"] = "existing.json"
		if err := saveConfig(config, h.configPath); err != nil {
			t.Fatalf("save config: %v", err)
		}

		response := httptest.NewRecorder()
		h.ServeHTTP(response, enrollmentRequest(t, http.MethodPost, ""))
		if got, want := response.Code, http.StatusConflict; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
		if called {
			t.Errorf("authorize called = true, want false")
		}
	})
}

func TestCodexEnrollmentRejectsConfiguredPathCollision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, p := newEnrollmentHandler(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveDeviceAuthorization(w, r, time.Now())
		})).Client())
		config := security.DefaultProxyConfig()
		config.Codex["primary"] = validCodexCredentialFilename()
		if err := saveConfig(config, h.configPath); err != nil {
			t.Fatalf("save config: %v", err)
		}

		response := httptest.NewRecorder()
		h.ServeHTTP(response, enrollmentRequest(t, http.MethodPost, "research"))
		if got, want := response.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusFailed; got != want {
			t.Errorf("trailer = %q, want %q", got, want)
		}
		config, err := loadConfig(h.configPath)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if _, exists := config.Codex["research"]; exists {
			t.Errorf("research account exists = true, want false")
		}
		p.codexMu.Lock()
		count := len(p.codexAccounts)
		p.codexMu.Unlock()
		if got, want := count, 0; got != want {
			t.Errorf("registered accounts = %d, want %d", got, want)
		}
	})
}

func TestCodexEnrollmentDoesNotOverwriteCredentialCollision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, p := newEnrollmentHandler(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveDeviceAuthorization(w, r, time.Now())
		})).Client())
		if err := os.MkdirAll(h.secretsDir, 0o700); err != nil {
			t.Fatalf("create secrets: %v", err)
		}
		if err := os.WriteFile(filepath.Join(h.secretsDir, validCodexCredentialFilename()), []byte(validCodexCredentials), 0o600); err != nil {
			t.Fatalf("write collision: %v", err)
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, enrollmentRequest(t, http.MethodPost, ""))
		if got, want := response.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusFailed; got != want {
			t.Errorf("trailer = %q, want %q", got, want)
		}
		p.codexMu.Lock()
		count := len(p.codexAccounts)
		p.codexMu.Unlock()
		if got, want := count, 0; got != want {
			t.Errorf("registered accounts = %d, want %d", got, want)
		}
		config, err := loadConfig(h.configPath)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if got, want := len(config.Codex), 0; got != want {
			t.Errorf("accounts = %d, want %d", got, want)
		}
		credentialPath := filepath.Join(h.secretsDir, validCodexCredentialFilename())
		credentials, err := os.ReadFile(credentialPath)
		if err != nil {
			t.Fatalf("read collision: %v", err)
		}
		if got, want := string(credentials), validCodexCredentials; got != want {
			t.Errorf("credential = %q, want %q", got, want)
		}
	})
}

func TestRequireController(t *testing.T) {
	for _, tt := range []struct {
		name     string
		identity *apitype.WhoIsResponse
		status   int
		want     int
		called   bool
	}{
		{"Missing", nil, http.StatusNotFound, http.StatusForbidden, false},
		{"Null", nil, http.StatusOK, http.StatusForbidden, false},
		{"MissingNode", &apitype.WhoIsResponse{}, http.StatusOK, http.StatusForbidden, false},
		{"Untagged", &apitype.WhoIsResponse{Node: &tailcfg.Node{}}, http.StatusOK, http.StatusForbidden, false},
		{"Privileged", &apitype.WhoIsResponse{Node: &tailcfg.Node{Tags: []string{security.TagPrivileged}}}, http.StatusOK, http.StatusOK, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got, want := r.URL.Path, "/localapi/v0/whois"; got != want {
					t.Errorf("path = %q, want %q", got, want)
				}
				if got, want := r.URL.Query().Get("addr"), "100.64.0.1:1234"; got != want {
					t.Errorf("address = %q, want %q", got, want)
				}
				w.WriteHeader(tt.status)
				if err := json.MarshalWrite(w, tt.identity); err != nil {
					t.Errorf("encode identity: %v", err)
				}
			}))
			client := &local.Client{Transport: server.Client().Transport, OmitAuth: true}
			called := false
			next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
			request := enrollmentRequest(t, http.MethodGet, "")
			request.RemoteAddr = "100.64.0.1:1234"
			response := httptest.NewRecorder()
			requireController(client, next).ServeHTTP(response, request)
			if got, want := response.Code, tt.want; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := called, tt.called; got != want {
				t.Errorf("called = %v, want %v", got, want)
			}
		})
	}
}

func TestCodexEnrollmentOperationLifetime(t *testing.T) {
	for _, name := range []string{"WholeFlow", "BeforeHeaders", "ResponseBody", "CallerCancellation"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if name == "WholeFlow" {
						if strings.HasSuffix(r.URL.Path, "/usercode") {
							select {
							case <-time.After(4 * time.Minute):
								serveDeviceAuthorization(w, r, time.Now())
							case <-r.Context().Done():
							}
						} else {
							w.WriteHeader(http.StatusForbidden)
						}
						return
					}
					if name == "ResponseBody" {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				h, p := newEnrollmentHandler(t, srv.Client())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				request := enrollmentRequest(t, http.MethodPost, "").WithContext(ctx)
				response := httptest.NewRecorder()
				done := make(chan struct{})
				go func() { defer close(done); h.ServeHTTP(response, request) }()
				synctest.Wait()
				if name == "CallerCancellation" {
					cancel()
				} else {
					time.Sleep(5*time.Minute + time.Second)
				}
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Errorf("enrollment completed = %t, want %t", false, true)
				}
				cancel()
				<-done
				if got, want := response.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusFailed; got != want {
					t.Errorf("trailer = %q, want %q", got, want)
				}
				p.codexMu.Lock()
				count := len(p.codexAccounts)
				p.codexMu.Unlock()
				if got, want := count, 0; got != want {
					t.Errorf("registered accounts = %d, want %d", got, want)
				}
			})
		})
	}
}

func TestCodexEnrollmentRejectsRedirect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var followed bool
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				followed = true
				serveDeviceAuthorization(w, r, time.Now())
				return
			}
			w.Header().Set("Location", "https://auth.openai.com/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		h, _ := newEnrollmentHandler(t, srv.Client())
		response := httptest.NewRecorder()
		h.ServeHTTP(response, enrollmentRequest(t, http.MethodPost, ""))
		if got, want := followed, false; got != want {
			t.Errorf("redirect followed = %t, want %t", got, want)
		}
		if got, want := response.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusFailed; got != want {
			t.Errorf("trailer = %q, want %q", got, want)
		}
	})
}
