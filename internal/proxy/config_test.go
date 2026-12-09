package proxy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"patel.codes/llm/internal/security"
)

const testProxyConfigTOML = `telegram_chat_id = -1001234567890
openrouter_banned_providers = ['example-cloud']

[codex]
primary = 'codex.json'
research = 'research.json'

[codex_hosts]
host = 'research'

[openrouter_hosts]
designated = 'open_router_designated_api_key'

[github]
pat = 'pat'

[github.capabilities.issues]
repos = ['a/b']
endpoints = ['GET /repos/{owner}/{repo}/issues']
`

func TestLoadConfigTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(testProxyConfigTOML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	config, err := loadConfig(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got, want := config.TelegramChatID, int64(-1001234567890); got != want {
		t.Errorf("Telegram chat ID = %d, want %d", got, want)
	}
	if got, want := config.OpenRouterBannedProviders, []string{"example-cloud"}; !reflect.DeepEqual(got, want) {
		t.Errorf("OpenRouter bans = %q, want %q", got, want)
	}
	if got, want := config.Codex["primary"], "codex.json"; got != want {
		t.Errorf("primary = %q, want %q", got, want)
	}
	if got, want := config.CodexHosts["host"], "research"; got != want {
		t.Errorf("host account = %q, want %q", got, want)
	}
	if got, want := config.OpenRouterHosts["designated"], "open_router_designated_api_key"; got != want {
		t.Errorf("designated key = %q, want %q", got, want)
	}
	if got, want := config.GitHub.PAT, "pat"; got != want {
		t.Errorf("GitHub PAT path = %q, want %q", got, want)
	}
	if got, want := len(config.GitHub.Capabilities), 1; got != want {
		t.Errorf("capabilities = %d, want %d", got, want)
	}
	if err := saveConfig(config, path); err != nil {
		t.Fatalf("save config: %v", err)
	}
	reloaded, err := loadConfig(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if !reflect.DeepEqual(reloaded, config) {
		t.Errorf("reloaded config = %+v, want %+v", reloaded, config)
	}
}

func TestLoadConfigRejectsMalformedAndInvalidValues(t *testing.T) {
	for _, tt := range []struct{ name, body string }{
		{"Malformed", "[codex\nprimary='credential.json'\n"},
		{"CodexEscape", "[codex]\nprimary='../secret'\n"},
		{"OpenRouterDisplayName", "openrouter_banned_providers=['Example Cloud']\n"},
		{"PartialGitHub", "[github]\npat='pat'\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tt.body), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			_, err := loadConfig(path)
			if !errors.Is(err, security.ErrProxyConfig) {
				t.Errorf("error = %v, want %v", err, security.ErrProxyConfig)
			}
		})
	}
}

func TestLoadConfigRejectsUnsupportedGitHubGrants(t *testing.T) {
	for _, tt := range []struct{ name, endpoint string }{
		{"pr", "POST /repos/{owner}/{repo}/pulls"},
		{"fork", "POST /repos/{owner}/{repo}/forks"},
		{"list-forks", "GET /repos/{owner}/{repo}/forks"},
		{"clone", "GET /repos/{owner}/{repo}/tarball/{ref}"},
		{"renamed", "GET /repos/o/r/tarball"},
		{"broad", "POST /repos/{owner}/{repo}/{resource}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			body := fmt.Sprintf("[github]\npat='pat'\n[github.capabilities.%s]\nrepos=['*']\nendpoints=[%q]\n", tt.name, tt.endpoint)
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadConfig(path); !errors.Is(err, security.ErrProxyConfig) {
				t.Errorf("loadConfig error = %v, want invalid proxy config", err)
			}
		})
	}
}
