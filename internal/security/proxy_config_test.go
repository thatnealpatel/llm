package security

import (
	"errors"
	"testing"
)

func TestProxyConfigPreservesMirrorValidationError(t *testing.T) {
	config := DefaultProxyConfig()
	config.MirrorURL = "https://user:secret@mirror.example"
	if err := config.Validate(); !errors.Is(err, ErrProxyConfig) || !errors.Is(err, ErrMirrorURL) {
		t.Errorf("Validate error = %v, want %v and %v", err, ErrProxyConfig, ErrMirrorURL)
	}
}

func TestProxyConfigValidatesOpenRouterHosts(t *testing.T) {
	config := DefaultProxyConfig()
	config.OpenRouterHosts["designated"] = "open_router_designated_api_key"
	config.OpenRouterHosts["research"] = "keys/research.key"
	if err := config.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	for _, tt := range []struct{ name, hostname, path string }{
		{"InvalidHostname", "not.a.short.host", "open_router_designated_api_key"},
		{"UppercaseHostname", "Designated", "open_router_designated_api_key"},
		{"EmptyPath", "designated", ""},
		{"ParentEscape", "designated", "../secret"},
		{"AbsolutePath", "designated", "/etc/passwd"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultProxyConfig()
			config.OpenRouterHosts[tt.hostname] = tt.path
			if err := config.Validate(); !errors.Is(err, ErrProxyConfig) {
				t.Errorf("Validate error = %v, want %v", err, ErrProxyConfig)
			}
		})
	}
}

func TestNextCodexEnrollmentNamesAccounts(t *testing.T) {
	config := DefaultProxyConfig()
	if _, err := config.NextCodexEnrollment("named-first"); !errors.Is(err, ErrProxyConfig) {
		t.Errorf("named first account error = %v, want %v", err, ErrProxyConfig)
	}
	name, err := config.NextCodexEnrollment("")
	if err != nil {
		t.Fatalf("primary enrollment: %v", err)
	}
	if got, want := name, "primary"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	config.Codex[name] = "existing.json"

	name, err = config.NextCodexEnrollment("spare")
	if err != nil {
		t.Fatalf("named enrollment: %v", err)
	}
	if got, want := name, "spare"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	config.Codex[name] = "another.json"

	for _, supplied := range []string{"", "spare"} {
		if _, err := config.NextCodexEnrollment(supplied); !errors.Is(err, ErrCodexNameCollision) {
			t.Errorf("NextCodexEnrollment(%q) error = %v, want %v", supplied, err, ErrCodexNameCollision)
		}
	}
	if _, err := config.NextCodexEnrollment("Not Valid"); !errors.Is(err, ErrProxyConfig) {
		t.Errorf("invalid name error = %v, want %v", err, ErrProxyConfig)
	}
}

func TestCodexCredentialFilenameUsesExactDataHash(t *testing.T) {
	if got, want := CodexCredentialFilename([]byte("exact stored data")), "codex-ebde476a66b-tokens.json"; got != want {
		t.Errorf("filename = %q, want %q", got, want)
	}
}

func TestProxyConfigValidatesCodexHosts(t *testing.T) {
	tests := []struct {
		name     string
		hostname string
		account  string
		wantErr  error
	}{
		{
			name:     "KnownAccount",
			hostname: "designated",
			account:  "research",
		},
		{
			name:     "UnknownAccount",
			hostname: "unknown-account",
			account:  "missing",
			wantErr:  ErrProxyConfig,
		},
		{
			name:     "InvalidHostname",
			hostname: "not.a.short.host",
			account:  "research",
			wantErr:  ErrProxyConfig,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := DefaultProxyConfig()
			config.Codex["primary"] = "primary.json"
			config.Codex["research"] = "research.json"
			config.CodexHosts[test.hostname] = test.account
			if err := config.Validate(); !errors.Is(err, test.wantErr) {
				t.Errorf("Validate error = %v, want %v", err, test.wantErr)
			}
		})
	}
}
