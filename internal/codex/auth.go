package codex

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
)

var (
	// ErrInvalidCredentials means flat codex_tokens.json is unusable.
	ErrInvalidCredentials = errors.New("codex: invalid credentials")
	// ErrReauthenticationRequired means Codex authorization cannot recover during
	// inference and a trusted operator must install new credentials.
	ErrReauthenticationRequired = errors.New("codex: operator reauthentication required")
	// ErrCredentialsMissing means no installed Codex credential was found.
	ErrCredentialsMissing = fmt.Errorf("%w: credentials missing", ErrReauthenticationRequired)
	// ErrCredentialsRevoked means the installed Codex credential was rejected.
	ErrCredentialsRevoked = fmt.Errorf("%w: credentials revoked", ErrReauthenticationRequired)
)

const (
	// ErrorCodeCredentialsMissing is the proxy wire code for
	// absent credentials.
	ErrorCodeCredentialsMissing = "codex_credentials_missing"
	// ErrorCodeCredentialsRevoked is the proxy wire code for
	// rejected credentials.
	ErrorCodeCredentialsRevoked = "codex_credentials_revoked"

	// authClientID is Codex CLI client ID.
	authClientID   = "app_EMoamEEZ73f0CkXaXp7hrann"
	authBaseURL    = "https://auth.openai.com"
	oauthTokenPath = "/oauth/token"

	defaultRefreshSkew = time.Minute
)

// Auth loads installed Codex OAuth
// credentials, refreshes them ahead of
// expiry, and persists rotations with
// restrictive permissions. Safe for
// concurrent use.
type Auth struct {
	tokenPath string
	hc        *http.Client
	logger    *slog.Logger

	mu        sync.Mutex
	toks      *tokens
	reauthErr error
}

// AuthOptions parameterizes [NewAuth].
type AuthOptions struct {
	// TokenPath is the codex token file.
	TokenPath string
	// HTTPClient sends refresh requests.
	HTTPClient *http.Client
	// Logger records revocation transitions.
	// Nil uses the default logger.
	Logger *slog.Logger
}

// NewAuth builds an [Auth] from opts.
// It performs no I/O; credentials load
// lazily on first [Auth.AccessToken].
func NewAuth(opts AuthOptions) *Auth {
	return &Auth{
		tokenPath: opts.TokenPath,
		hc:        opts.HTTPClient,
		logger:    cmp.Or(opts.Logger, slog.Default()),
	}
}

type tokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// AccessToken returns a valid bearer token, refreshing ahead
// of expiry. Missing credentials require trusted-operator
// reauthentication.
func (a *Auth) AccessToken(ctx context.Context) (string, error) {
	return a.accessToken(ctx, false)
}

// Refresh forces a token rotation for 401 recovery.
func (a *Auth) Refresh(ctx context.Context) error {
	_, err := a.accessToken(ctx, true)
	return err
}

// AccountID returns the cached ChatGPT
// account id. Empty when absent.
func (a *Auth) AccountID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.toks.AccountID
}

type refreshReq struct {
	ClientID     string `json:"client_id"`
	GrantType    string `json:"grant_type"`
	RefreshToken string `json:"refresh_token"`
}

func (a *Auth) accessToken(ctx context.Context, force bool) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.reauthErr != nil {
		return "", a.reauthErr
	}
	if a.toks == nil {
		data, err := os.ReadFile(a.tokenPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", fmt.Errorf("%w: no stored credentials", ErrCredentialsMissing)
			}
			return "", fmt.Errorf("codex: read token file: %w", err)
		}
		var toks tokens
		if err := json.Unmarshal(data, &toks); err != nil {
			return "", fmt.Errorf("codex: parse token file: %w", err)
		}
		a.toks = &toks
	}
	if !force && a.toks.fresh(time.Now(), defaultRefreshSkew) {
		return a.toks.AccessToken, nil
	}
	if a.toks.RefreshToken == "" {
		a.latchCredentialsRevoked(ctx, "missing_refresh_token", 0, "")
		return "", fmt.Errorf("%w: no refresh token", ErrCredentialsRevoked)
	}
	body, err := json.Marshal(refreshReq{
		ClientID: authClientID, GrantType: "refresh_token", RefreshToken: a.toks.RefreshToken,
	})
	if err != nil {
		return "", fmt.Errorf("codex: marshal refresh request: %w", err)
	}
	endpoint, err := url.JoinPath(authBaseURL, oauthTokenPath)
	if err != nil {
		return "", fmt.Errorf("codex: join refresh URL: %w", err)
	}
	req, err := yetwork.NewRequest(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("codex: build refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("codex: refresh token: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return "", fmt.Errorf("codex: read refresh response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		if code := refreshDeadGrantCode(resp.StatusCode, data); code != "" {
			a.latchCredentialsRevoked(ctx, "token_endpoint", resp.StatusCode, code)
			return "", fmt.Errorf("%w: refresh grant dead (%s)", ErrCredentialsRevoked, code)
		}
		return "", fmt.Errorf("codex: refresh failed: status %d", resp.StatusCode)
	}
	var tr tokenResp
	if err := json.Unmarshal(data, &tr); err != nil {
		return "", errors.New("codex: malformed refresh response")
	}
	if tr.AccessToken == "" {
		return "", errors.New("codex: refresh returned no access token")
	}
	now := time.Now()
	expiresAt := expiresAtFrom(tr.AccessToken, tr.ExpiresIn, now)
	if !expiresAt.After(now) {
		return "", fmt.Errorf("%w: refresh response has no future expiry", ErrInvalidCredentials)
	}
	a.toks.AccessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		a.toks.RefreshToken = tr.RefreshToken
	}
	if tr.IDToken != "" {
		a.toks.IDToken = tr.IDToken
	}
	a.toks.ExpiresAt = expiresAt
	if a.toks.AccountID == "" {
		a.toks.AccountID = cmp.Or(accountID(tr.AccessToken), accountID(tr.IDToken))
	}
	data, err = json.Marshal(a.toks, jsontext.WithIndent("  "))
	if err != nil {
		return "", fmt.Errorf("codex: marshal token file: %w", err)
	}
	if err := store.WriteFile(a.tokenPath, data); err != nil {
		return "", fmt.Errorf("codex: persist token file: %w", err)
	}
	return a.toks.AccessToken, nil
}

func (a *Auth) latchCredentialsRevoked(ctx context.Context, source string, status int, deadGrantCode string) {
	a.reauthErr = ErrCredentialsRevoked
	attrs := []slog.Attr{slog.String("source", source)}
	if deadGrantCode != "" {
		attrs = append(attrs, slog.Int("status", status), slog.String("oauth_code", deadGrantCode))
	}
	a.logger.LogAttrs(ctx, slog.LevelError, "codex credentials revoked", attrs...)
}

func refreshDeadGrantCode(status int, body []byte) string {
	if status != http.StatusBadRequest && status != http.StatusUnauthorized {
		return ""
	}
	code := extractErrorCode(body)
	switch code {
	case "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated", "invalid_grant":
		return code
	default:
		return ""
	}
}

func extractErrorCode(body []byte) string {
	var m map[string]jsontext.Value
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	if raw, ok := m["error"]; ok {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
		var obj struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(raw, &obj) == nil && obj.Code != "" {
			return obj.Code
		}
	}
	return ""
}

type tokens struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	IDToken      string    `json:"id_token,omitempty"`
	AccountID    string    `json:"account_id"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func (t *tokens) fresh(now time.Time, skew time.Duration) bool {
	return now.Before(t.ExpiresAt.Add(-skew))
}

func expiresAtFrom(accessToken string, expiresIn int, now time.Time) time.Time {
	if expiresIn > 0 {
		return now.Add(time.Duration(expiresIn) * time.Second)
	}
	if exp, ok := jwtExp(accessToken); ok {
		return exp
	}
	return time.Time{}
}

type jwtClaims struct {
	Exp  float64 `json:"exp"`
	Auth struct {
		ChatGPTAccountID string `json:"chatgpt_account_id"`
	} `json:"https://api.openai.com/auth"`
}

func accountID(jwt string) string {
	claims, err := decodeJWTPayload(jwt)
	if err != nil {
		return ""
	}
	return claims.Auth.ChatGPTAccountID
}

func jwtExp(jwt string) (time.Time, bool) {
	claims, err := decodeJWTPayload(jwt)
	if err != nil {
		return time.Time{}, false
	}
	if claims.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(claims.Exp), 0), true
}

// decodeJWTPayload does NOT verify the signature; the
// API checks it on every request.
func decodeJWTPayload(jwt string) (*jwtClaims, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, errors.New("codex: malformed JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("codex: decode JWT payload: %w", err)
	}
	var claims jwtClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("codex: parse JWT payload: %w", err)
	}
	return &claims, nil
}
