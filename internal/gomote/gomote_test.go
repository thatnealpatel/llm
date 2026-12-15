package gomote

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/security"
	"tailscale.com/client/tailscale/v2"
)

func TestBuilderPlatform(t *testing.T) {
	for _, tt := range []struct {
		builder string
		goos    string
		goarch  string
	}{
		{
			builder: "gotip-linux-riscv64",
			goos:    "linux",
			goarch:  "riscv64",
		},
		{
			builder: "x_tools-go1.27-darwin-arm64_15-longtest-race",
			goos:    "darwin",
			goarch:  "arm64",
		},
		{
			builder: "gotip-windows-amd64-race",
			goos:    "windows",
			goarch:  "amd64",
		},
		{builder: "gotip-linux"},
		{builder: "gotip-linux-_host"},
	} {
		goos, goarch, ok := builderPlatform(tt.builder)
		wantOK := tt.goos != ""
		if goos != tt.goos || goarch != tt.goarch || ok != wantOK {
			t.Errorf("builderPlatform(%q) = %q, %q, %t; want %q, %q, %t", tt.builder, goos, goarch, ok, tt.goos, tt.goarch, wantOK)
		}
	}
}

func TestProvisionMissingOAuth(t *testing.T) {
	secrets := t.TempDir()
	started, err := Provision(t.Context(), nil, secrets, "gotip-linux-riscv64", "runner")
	if started {
		t.Error("Provision started create without OAuth credentials")
	}
	want := filepath.Join(secrets, "mote_oauth_client_id")
	var pe *os.PathError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &pe) || pe.Path != want {
		t.Errorf("Provision error = %v; want missing OAuth client ID at %s", err, want)
	}
}

func TestMintBuilderKey(t *testing.T) {
	dir := t.TempDir()
	for name, value := range map[string]string{"mote_oauth_client_id": "client", "mote_oauth_client_secret": "secret"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	config, err := moteOAuth(dir)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var reusable, persistent bool
		api := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.Host != "api.tailscale.com" {
				t.Errorf("unexpected request: %s %s", r.Method, r.Host)
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v2/oauth/token":
				if r.PostFormValue("client_id") != "client" || r.PostFormValue("client_secret") != "secret" || r.PostFormValue("scope") != "auth_keys" {
					t.Error("wrong OAuth credentials or scope")
				}
				json.MarshalWrite(w, map[string]string{"access_token": "token"})
			case "/api/v2/tailnet/-/keys":
				if r.Header.Get("Authorization") != "Bearer token" {
					t.Error("missing OAuth token")
				}
				var req tailscale.CreateKeyRequest
				if err := json.UnmarshalRead(r.Body, &req); err != nil {
					t.Error(err)
				}
				grant := req.Capabilities.Devices.Create
				if req.ExpirySeconds != 300 || grant.Reusable || !grant.Ephemeral || !grant.Preauthorized || !slices.Equal(grant.Tags, []string{"tag:mote"}) {
					t.Errorf("unexpected key request: %+v", req)
				}
				req.Capabilities.Devices.Create.Reusable = reusable
				req.Capabilities.Devices.Create.Ephemeral = !persistent
				json.MarshalWrite(w, tailscale.Key{
					KeyType:      "auth",
					Key:          "builder-key",
					Capabilities: req.Capabilities,
					Created:      time.Now(),
					Expires:      time.Now().Add(5 * time.Minute),
				})
			default:
				t.Errorf("unexpected API path %s", r.URL.Path)
			}
		}))
		if key, err := mintKey(t.Context(), api.Client(), config); err != nil || key != "builder-key" {
			t.Fatalf("builder key: %q, %v", key, err)
		}
		reusable = true
		if key, err := mintKey(t.Context(), api.Client(), config); key != "" || !errors.Is(err, security.ErrInvalidSecret) {
			t.Errorf("reusable key: %q, %v", key, err)
		}
		reusable, persistent = false, true
		if key, err := mintKey(t.Context(), api.Client(), config); key != "" || !errors.Is(err, security.ErrInvalidSecret) {
			t.Errorf("persistent key: %q, %v", key, err)
		}
	})
}
