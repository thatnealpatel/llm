package codex

import (
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type failingDeviceInstructionWriter struct {
	err error
}

func (w failingDeviceInstructionWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestAuthorizeDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		claims, err := json.Marshal(map[string]any{"exp": now.Add(time.Hour).Unix(), "https://api.openai.com/auth": map[string]string{"chatgpt_account_id": "acct"}})
		if err != nil {
			t.Fatalf("marshal claims: %v", err)
		}
		jwt := "x." + base64.RawURLEncoding.EncodeToString(claims) + ".x"
		polls := 0
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/accounts/deviceauth/usercode":
				fmt.Fprint(w, `{"device_auth_id":"device","user_code":"CODE","interval":"1"}`)
			case "/api/accounts/deviceauth/token":
				polls++
				if polls == 1 {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				fmt.Fprint(w, `{"authorization_code":"authorization","code_verifier":"verifier"}`)
			case "/oauth/token":
				want, err := url.JoinPath(authBaseURL, "deviceauth/callback")
				if err != nil {
					t.Errorf("join redirect URI: %v", err)
					return
				}
				if got := r.FormValue("redirect_uri"); got != want {
					t.Errorf("redirect URI got %q, want %q", got, want)
				}
				fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"refresh"}`, jwt)
			default:
				http.NotFound(w, r)
			}
		})
		srv := httptest.NewTestServer(t, h)
		var output strings.Builder
		data, err := AuthorizeDevice(t.Context(), srv.Client(), &output)
		if err != nil {
			t.Fatalf("authorize device: %v", err)
		}
		var got tokens
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("decode credentials: %v", err)
		}
		if got.AccountID != "acct" || got.RefreshToken != "refresh" || !got.ExpiresAt.After(now) {
			t.Errorf("credentials got %+v, want account, refresh token, and future expiry", got)
		}
		if got, want := output.String(), "Open "+authBaseURL+"/codex/device and enter: CODE\n"; got != want {
			t.Errorf("instructions got %q, want %q", got, want)
		}
	})
}

func TestAuthorizeDeviceRejectsOversizedResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const device = `{"device_auth_id":"device","user_code":"CODE"}`
		body := device + strings.Repeat(" ", (1<<16)+1-len(device))
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, body)
		}))
		var output strings.Builder
		if _, err := AuthorizeDevice(t.Context(), srv.Client(), &output); !errors.Is(err, ErrDeviceAuthorization) {
			t.Errorf("AuthorizeDevice error = %v, want %v", err, ErrDeviceAuthorization)
		}
		if got := output.String(); got != "" {
			t.Errorf("instructions = %q, want empty", got)
		}
	})
}

func TestAuthorizeDeviceReturnsInstructionWriteFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/accounts/deviceauth/usercode":
				if _, err := fmt.Fprint(w, `{"device_auth_id":"device","user_code":"CODE","interval":"1"}`); err != nil {
					t.Errorf("write user code response: %v", err)
				}
			case "/api/accounts/deviceauth/token":
				polls.Add(1)
				http.Error(w, "unexpected poll", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		})
		server := httptest.NewTestServer(t, handler)
		client := server.Client()
		writeErr := errors.New("instruction write failed")
		_, err := AuthorizeDevice(t.Context(), client, failingDeviceInstructionWriter{err: writeErr})
		if !errors.Is(err, ErrDeviceAuthorization) {
			t.Errorf("AuthorizeDevice error = %v, want %v", err, ErrDeviceAuthorization)
		}
		if !errors.Is(err, writeErr) {
			t.Errorf("AuthorizeDevice error = %v, want %v", err, writeErr)
		}
		if got, want := polls.Load(), int32(0); got != want {
			t.Errorf("token polls = %d, want %d", got, want)
		}
	})
}

func TestAuthorizeDeviceRejectsIncompleteAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/accounts/deviceauth/usercode":
				fmt.Fprint(w, `{"device_auth_id":"device","user_code":"CODE","interval":"1"}`)
			case "/api/accounts/deviceauth/token":
				fmt.Fprint(w, `{}`)
			default:
				http.NotFound(w, r)
			}
		})
		server := httptest.NewTestServer(t, handler)
		if _, err := AuthorizeDevice(t.Context(), server.Client(), io.Discard); !errors.Is(err, ErrDeviceAuthorization) {
			t.Errorf("AuthorizeDevice error = %v, want %v", err, ErrDeviceAuthorization)
		}
	})
}
