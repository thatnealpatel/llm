package codex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// makeJWT builds an unsigned three-segment JWT with the
// given payload claims.
func makeJWT(t *testing.T, payload map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal jwt part: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	header := map[string]any{"alg": "none", "typ": "JWT"}
	return enc(header) + "." + enc(payload) + ".sig"
}

// accountClaims wraps an account id in the auth
// claim shape the API mints.
func accountClaims(id string) map[string]any {
	return map[string]any{
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": id},
	}
}

func TestDecodeJWTPayload(t *testing.T) {
	const expVal float64 = 1720000000
	tests := []struct {
		name     string
		payload  map[string]any
		wantAcct string
		wantExp  float64
	}{
		{
			name:     "BothClaims",
			payload:  map[string]any{"exp": expVal, "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-42"}},
			wantAcct: "acct-42",
			wantExp:  expVal,
		},
		{
			name:     "ExpOnly",
			payload:  map[string]any{"exp": expVal},
			wantAcct: "",
			wantExp:  expVal,
		},
		{
			name:     "AccountOnly",
			payload:  map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-99"}},
			wantAcct: "acct-99",
			wantExp:  0,
		},
		{
			name:     "Empty",
			payload:  map[string]any{},
			wantAcct: "",
			wantExp:  0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jwt := makeJWT(t, tt.payload)
			claims, err := decodeJWTPayload(jwt)
			if err != nil {
				t.Fatalf("decodeJWTPayload: got %v, want nil", err)
			}
			if got, want := claims.Auth.ChatGPTAccountID, tt.wantAcct; got != want {
				t.Errorf("account id: got %q, want %q", got, want)
			}
			if got, want := claims.Exp, tt.wantExp; got != want {
				t.Errorf("exp: got %v, want %v", got, want)
			}
		})
	}

	t.Run("MalformedJWT", func(t *testing.T) {
		if _, err := decodeJWTPayload("not-a-jwt"); err == nil {
			t.Errorf("malformed jwt: got nil, want error")
		}
	})
}

func writeTokenFile(t *testing.T, path string, tk tokens) {
	t.Helper()
	data, err := json.Marshal(tk)
	if err != nil {
		t.Fatalf("marshal seed tokens: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir seed dir: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write seed tokens: %v", err)
	}
}

func readTokenFile(t *testing.T, path string) tokens {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read tokens: %v", err)
	}
	var tk tokens
	if err := json.Unmarshal(data, &tk); err != nil {
		t.Fatalf("unmarshal tokens: %v", err)
	}
	return tk
}

func TestRefreshPersistenceUsesRestrictivePermissions(t *testing.T) {
	access := makeJWT(t, accountClaims("acct-perm"))
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.MarshalWrite(w, map[string]any{
			"access_token": access, "refresh_token": "refresh-new", "expires_in": 3600,
		})
	}))

	dir := filepath.Join(t.TempDir(), "secrets")
	path := filepath.Join(dir, "codex_tokens.json")
	a := NewAuth(AuthOptions{HTTPClient: srv.Client(), TokenPath: path})
	a.toks = &tokens{
		AccessToken:  "old",
		RefreshToken: "refresh-old",
		AccountID:    "acct-perm",
	}
	if err := a.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if got, want := fi.Mode().Perm(), os.FileMode(0o600); got != want {
		t.Errorf("token file mode = %o, want %o", got, want)
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat secrets dir: %v", err)
	}
	if got, want := di.Mode().Perm(), os.FileMode(0o700); got != want {
		t.Errorf("secrets dir mode = %o, want %o", got, want)
	}
}

func TestRefreshRespectsContextCancellation(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	a := NewAuth(AuthOptions{
		HTTPClient: server.Client(),
		TokenPath:  filepath.Join(t.TempDir(), "codex_tokens.json"),
	})
	a.toks = &tokens{AccessToken: "old", RefreshToken: "refresh-old"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := a.Refresh(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Refresh error = %v, want %v", err, context.Canceled)
	}
	if errors.Is(err, ErrReauthenticationRequired) {
		t.Errorf("Refresh error = %v, want transient cancellation", err)
	}
}

func TestRefreshRotatesAndPersists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		newAccess := makeJWT(t, accountClaims("acct-refresh"))
		mux := http.NewServeMux()
		mux.HandleFunc(oauthTokenPath, func(w http.ResponseWriter, r *http.Request) {
			var body refreshReq
			if err := json.UnmarshalRead(r.Body, &body); err != nil {
				t.Errorf("decode refresh body: %v", err)
			}
			if got, want := body.GrantType, "refresh_token"; got != want {
				t.Errorf("refresh grant_type: got %q, want %q", got, want)
			}
			if got, want := body.RefreshToken, "refresh-old"; got != want {
				t.Errorf("refresh token sent: got %q, want %q", got, want)
			}
			json.MarshalWrite(w, map[string]any{
				"access_token": newAccess, "refresh_token": "refresh-new", "expires_in": 3600,
			})
		})
		srv := httptest.NewTestServer(t, mux)

		path := filepath.Join(t.TempDir(), "secrets", "codex_tokens.json")
		writeTokenFile(t, path, tokens{
			AccessToken: "access-old", RefreshToken: "refresh-old",
			AccountID: "acct-refresh", ExpiresAt: time.Now().Add(-time.Hour),
		})
		a := NewAuth(AuthOptions{HTTPClient: srv.Client(), TokenPath: path})

		tok, err := a.AccessToken(t.Context())
		if err != nil {
			t.Fatalf("access token: got %v, want nil", err)
		}
		if got, want := tok, newAccess; got != want {
			t.Errorf("rotated access: got %q, want %q", got, want)
		}
		persisted := readTokenFile(t, path)
		if got, want := persisted.AccessToken, newAccess; got != want {
			t.Errorf("persisted access: got %q, want %q", got, want)
		}
		if got, want := persisted.RefreshToken, "refresh-new"; got != want {
			t.Errorf("persisted refresh: got %q, want %q", got, want)
		}
	})
}

func TestAccountIDSurvivesRefreshDroppingClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The refreshed token carries no chatgpt_account_id claim.
		bareAccess := makeJWT(t, map[string]any{"sub": "user-1"})
		mux := http.NewServeMux()
		mux.HandleFunc(oauthTokenPath, func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			json.MarshalWrite(w, map[string]any{
				"access_token": bareAccess, "refresh_token": "refresh-new", "expires_in": 3600,
			})
		})
		srv := httptest.NewTestServer(t, mux)

		path := filepath.Join(t.TempDir(), "secrets", "codex_tokens.json")
		writeTokenFile(t, path, tokens{
			AccessToken: "access-old", RefreshToken: "refresh-old",
			AccountID: "acct-cached", ExpiresAt: time.Now().Add(-time.Hour),
		})
		a := NewAuth(AuthOptions{HTTPClient: srv.Client(), TokenPath: path})

		if _, err := a.AccessToken(t.Context()); err != nil {
			t.Fatalf("access token: got %v, want nil", err)
		}
		if got, want := a.AccountID(), "acct-cached"; got != want {
			t.Errorf("account id after refresh: got %q, want %q", got, want)
		}
		if got, want := readTokenFile(t, path).AccountID, "acct-cached"; got != want {
			t.Errorf("persisted account id after refresh: got %q, want %q", got, want)
		}
	})
}

func TestRefreshDeadGrantRequiresOperatorReauthentication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			privateDetail = "private upstream detail"
			accessToken   = "fixture-access-token"
			refreshToken  = "fixture-refresh-token"
		)
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			json.MarshalWrite(w, map[string]any{"error": "invalid_grant", "error_description": privateDetail})
		}))

		path := filepath.Join(t.TempDir(), "secrets", "codex_tokens.json")
		writeTokenFile(t, path, tokens{
			AccessToken:  accessToken,
			RefreshToken: refreshToken,
			AccountID:    "acct-x",
			ExpiresAt:    time.Now().Add(-time.Hour),
		})
		var log bytes.Buffer
		a := NewAuth(AuthOptions{
			HTTPClient: srv.Client(),
			TokenPath:  path,
			Logger:     slog.New(slog.NewJSONHandler(&log, nil)),
		})

		_, err := a.AccessToken(t.Context())
		if !errors.Is(err, ErrCredentialsRevoked) {
			t.Errorf("AccessToken error = %v, want %v", err, ErrCredentialsRevoked)
		}
		if !errors.Is(err, ErrReauthenticationRequired) {
			t.Errorf("AccessToken error = %v, want %v", err, ErrReauthenticationRequired)
		}
		if errors.Is(err, ErrCredentialsMissing) {
			t.Errorf("AccessToken error = %v, want revoked rather than missing", err)
		}
		_, err = a.AccessToken(t.Context())
		if !errors.Is(err, ErrCredentialsRevoked) {
			t.Errorf("second AccessToken error = %v, want %v", err, ErrCredentialsRevoked)
		}
		if got, want := calls.Load(), int32(1); got != want {
			t.Errorf("refresh requests = %d, want %d", got, want)
		}
		checkRevocationLog(t, log.String(), "token_endpoint", http.StatusUnauthorized, "invalid_grant")
		for _, private := range []string{privateDetail, accessToken, refreshToken, path} {
			if got := strings.Contains(log.String(), private); got {
				t.Errorf("transition log contains private response or credential detail = %t, want false", got)
			}
		}
	})
}

func checkRevocationLog(t *testing.T, log, source string, status int, code string) {
	t.Helper()
	var event struct {
		Time   time.Time `json:"time"`
		Level  string    `json:"level"`
		Source string    `json:"source"`
		Status *int      `json:"status"`
		Code   *string   `json:"oauth_code"`
	}
	if err := json.Unmarshal([]byte(log), &event); err != nil {
		t.Fatalf("transition log has %d lines; want one JSON record", strings.Count(log, "\n"))
	}
	if event.Time.IsZero() {
		t.Errorf("transition timestamp = %v, want nonzero", event.Time)
	}
	if got, want := event.Level, "ERROR"; got != want {
		t.Errorf("transition level = %q, want %q", got, want)
	}
	if event.Source != source {
		t.Errorf("transition source = %q, want %q", event.Source, source)
	}
	if status == 0 {
		if event.Status != nil || event.Code != nil {
			t.Errorf("local transition has endpoint attributes, want none")
		}
		return
	}
	if event.Status == nil || *event.Status != status {
		t.Errorf("transition HTTP status did not match %d", status)
	}
	if event.Code == nil || *event.Code != code {
		t.Errorf("transition OAuth code did not match %q", code)
	}
}

func TestMissingRefreshTokenStaysRevoked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		path := filepath.Join(t.TempDir(), "codex_tokens.json")
		a := NewAuth(AuthOptions{TokenPath: path, Logger: slog.New(slog.NewJSONHandler(&log, nil))})
		a.toks = &tokens{AccessToken: "fresh", ExpiresAt: time.Now().Add(time.Hour)}

		if err := a.Refresh(t.Context()); !errors.Is(err, ErrCredentialsRevoked) {
			t.Errorf("Refresh error = %v, want %v", err, ErrCredentialsRevoked)
		}
		got, err := a.AccessToken(t.Context())
		if !errors.Is(err, ErrCredentialsRevoked) {
			t.Errorf("AccessToken error = %v, want %v", err, ErrCredentialsRevoked)
		}
		if got != "" {
			t.Errorf("AccessToken is nonempty, want empty")
		}
		checkRevocationLog(t, log.String(), "missing_refresh_token", 0, "")
	})
}

func TestAccessTokenMissingCredentialRequiresOperatorReauthentication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets", "codex_tokens.json")
	a := NewAuth(AuthOptions{TokenPath: path})
	_, err := a.AccessToken(t.Context())
	if !errors.Is(err, ErrCredentialsMissing) {
		t.Errorf("AccessToken error = %v, want %v", err, ErrCredentialsMissing)
	}
	if !errors.Is(err, ErrReauthenticationRequired) {
		t.Errorf("AccessToken error = %v, want %v", err, ErrReauthenticationRequired)
	}
	if errors.Is(err, ErrCredentialsRevoked) {
		t.Errorf("AccessToken error = %v, want missing rather than revoked", err)
	}
}

func TestRefreshDeadGrantCode(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		code   string
		want   string
	}{
		{"Unavailable", http.StatusServiceUnavailable, "invalid_grant", ""},
		{"RateLimited", http.StatusTooManyRequests, "rate_limited", ""},
		{"UnknownBadRequest", http.StatusBadRequest, "unknown", ""},
		{"Expired", http.StatusBadRequest, "refresh_token_expired", "refresh_token_expired"},
		{"Reused", http.StatusUnauthorized, "refresh_token_reused", "refresh_token_reused"},
		{"Invalidated", http.StatusBadRequest, "refresh_token_invalidated", "refresh_token_invalidated"},
		{"InvalidGrant", http.StatusUnauthorized, "invalid_grant", "invalid_grant"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Appendf(nil, `{"error":%q}`, tt.code)
			if got := refreshDeadGrantCode(tt.status, body); got != tt.want {
				t.Errorf("dead grant code = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRefreshErrorsDoNotExposeResponseDetail(t *testing.T) {
	const private = "private-response-detail"
	for _, tt := range []struct {
		name   string
		status int
		body   string
	}{
		{"UnknownError", http.StatusBadRequest, `{"error":{"code":"` + private + `"}}`},
		{"MalformedSuccess", http.StatusOK, `{"expires_in":"` + private + `"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			var log bytes.Buffer
			a := NewAuth(AuthOptions{
				HTTPClient: srv.Client(),
				Logger:     slog.New(slog.NewJSONHandler(&log, nil)),
			})
			a.toks = &tokens{RefreshToken: "fixture-refresh-token"}
			err := a.Refresh(t.Context())
			if err == nil || errors.Is(err, ErrReauthenticationRequired) {
				t.Errorf("Refresh returned permanent failure or no error, want transient error")
			}
			if err != nil && strings.Contains(err.Error(), private) { //yah:exempt errprose: Provider response text must not be disclosed in the error.
				t.Errorf("Refresh error contains private response detail, want none")
			}
			if got := log.Len(); got != 0 {
				t.Errorf("transition log size = %d, want 0", got)
			}
		})
	}
}

func TestConcurrentRefreshSingleFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		newAccess := makeJWT(t, accountClaims("acct-1"))
		respBody, err := json.Marshal(tokenResp{
			AccessToken:  newAccess,
			RefreshToken: "r2",
			ExpiresIn:    3600,
		})
		if err != nil {
			t.Fatalf("marshal refresh body: %v", err)
		}
		var calls atomic.Int32
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Errorf("drain request body: %v", err)
				}
				if err := r.Body.Close(); err != nil {
					t.Errorf("close request body: %v", err)
				}
			}
			calls.Add(1)
			if _, err := w.Write(respBody); err != nil {
				t.Errorf("write response: %v", err)
			}
		}))
		a := NewAuth(AuthOptions{
			HTTPClient: server.Client(),
			TokenPath:  filepath.Join(t.TempDir(), "codex_tokens.json"),
		})
		a.toks = &tokens{
			AccessToken:  "old",
			RefreshToken: "r1",
			AccountID:    "acct-1",
			ExpiresAt:    time.Now(),
		}

		// A single expired credential
		// shared by a concurrent burst: the
		// double-checked lock must fold all
		// callers onto one refresh. Mutex
		// waits are not durably blocking, so
		// this cannot be gated on the fake
		// clock — a start barrier releases
		// the burst at once and the assertion
		// is the call count. synctest gives
		// the deterministic schedule.
		const n = 5
		start := make(chan struct{})
		var wg sync.WaitGroup
		got := make([]string, n)
		for i := range n {
			wg.Go(func() {
				<-start
				tok, err := a.AccessToken(t.Context())
				if err == nil {
					got[i] = tok
				}
			})
		}
		close(start)
		wg.Wait()

		if c := calls.Load(); c != 1 {
			t.Errorf("refresh calls: got %d, want 1", c)
		}
		for i := range n {
			if got[i] != newAccess {
				t.Errorf("caller %d token: got %q, want refreshed", i, got[i])
			}
		}
	})
}
