package security

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
)

// ApplyOpenRouterPolicy enforces the proxy privacy policy without widening
// caller routing restrictions.
func ApplyOpenRouterPolicy(body []byte, banned []string) ([]byte, error) {
	var request map[string]jsontext.Value
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	if request == nil {
		return nil, errors.New("expected OpenRouter request object")
	}
	provider := make(map[string]jsontext.Value)
	if raw, ok := request["provider"]; ok {
		if err := json.Unmarshal(raw, &provider); err != nil {
			return nil, err
		}
		if provider == nil {
			return nil, errors.New("expected OpenRouter provider object")
		}
	}
	provider["zdr"] = jsontext.Value(`true`)
	provider["data_collection"] = jsontext.Value(`"deny"`)
	provider["allow_fallbacks"] = jsontext.Value(`false`)
	var ignore []string
	if raw, ok := provider["ignore"]; ok {
		if err := json.Unmarshal(raw, &ignore); err != nil {
			return nil, err
		}
	}
	// Dragos's canary-token report explains the
	// supply-chain risk, not which providers to ban:
	// https://www.dragos.com/blog/ai-supply-chain-security-canary-tokens
	banned = append(slices.Clip(banned), "atlas-cloud", "gmicloud", "minimax", "novita", "phala", "streamlake", "together")
	for _, slug := range banned {
		if !slices.Contains(ignore, slug) {
			ignore = append(ignore, slug)
		}
	}
	var err error
	if provider["ignore"], err = json.Marshal(ignore); err != nil {
		return nil, err
	}
	if request["provider"], err = json.Marshal(provider, jsontext.PreserveRawStrings(true)); err != nil {
		return nil, err
	}
	return json.Marshal(request, jsontext.PreserveRawStrings(true))
}

var (
	ErrProxyConfig        = errors.New("invalid proxy configuration")
	ErrCodexNameCollision = errors.New("Codex account name or path already exists")
)

type ProxyConfig struct {
	TelegramChatID            int64             `toml:"telegram_chat_id,omitempty"`
	MirrorURL                 string            `toml:"mirror_url"`
	CodexHosts                map[string]string `toml:"codex_hosts"`
	Codex                     map[string]string `toml:"codex"`
	OpenRouterBannedProviders []string          `toml:"openrouter_banned_providers,omitempty"`
	OpenRouterHosts           map[string]string `toml:"openrouter_hosts"`
	GitHub                    GitHubConfig      `toml:"github"`
}

type GitHubConfig struct {
	PAT          string                         `toml:"pat"`
	Capabilities map[string]ACLCapabilityConfig `toml:"capabilities"`
}

type ACLCapabilityConfig struct {
	Repos     []string `toml:"repos"`
	Endpoints []string `toml:"endpoints"`
}

func DefaultProxyConfig() *ProxyConfig {
	return &ProxyConfig{
		CodexHosts:      make(map[string]string),
		Codex:           make(map[string]string),
		OpenRouterHosts: make(map[string]string),
	}
}

func (c *ProxyConfig) Validate() error {
	if c.MirrorURL != "" {
		if err := ValidateMirrorURL(c.MirrorURL); err != nil {
			return fmt.Errorf("%w: %w", ErrProxyConfig, err)
		}
	}
	paths := make(map[string]string)
	for name, relativePath := range c.Codex {
		if !codexNamePattern.MatchString(name) {
			return fmt.Errorf("%w: invalid Codex account name %q", ErrProxyConfig, name)
		}
		if err := ValidateCredentialPath(relativePath); err != nil {
			return fmt.Errorf("%w: Codex account %q: %v", ErrProxyConfig, name, err)
		}
		cleanPath := filepath.Clean(relativePath)
		if previous, ok := paths[cleanPath]; ok {
			return fmt.Errorf("%w: Codex accounts %q and %q use %q", ErrProxyConfig, previous, name, cleanPath)
		}
		paths[cleanPath] = name
	}
	if len(c.Codex) > 0 && c.Codex["primary"] == "" {
		return fmt.Errorf("%w: Codex primary account is required", ErrProxyConfig)
	}
	for hostname, account := range c.CodexHosts {
		if !hostnamePattern.MatchString(hostname) {
			return fmt.Errorf("%w: invalid Codex hostname %q", ErrProxyConfig, hostname)
		}
		if _, exists := c.Codex[account]; !exists {
			return fmt.Errorf("%w: Codex hostname %q references unknown account %q", ErrProxyConfig, hostname, account)
		}
	}
	for _, slug := range c.OpenRouterBannedProviders {
		if !providerSlugPattern.MatchString(slug) {
			return fmt.Errorf("%w: invalid OpenRouter provider slug %q", ErrProxyConfig, slug)
		}
	}
	for hostname, relativePath := range c.OpenRouterHosts {
		if !hostnamePattern.MatchString(hostname) {
			return fmt.Errorf("%w: invalid OpenRouter hostname %q", ErrProxyConfig, hostname)
		}
		if err := ValidateCredentialPath(relativePath); err != nil {
			return fmt.Errorf("%w: OpenRouter hostname %q: %v", ErrProxyConfig, hostname, err)
		}
	}
	if c.GitHub.PAT == "" && len(c.GitHub.Capabilities) == 0 {
		return nil
	}
	if c.GitHub.PAT == "" || len(c.GitHub.Capabilities) == 0 {
		return fmt.Errorf("%w: GitHub requires pat and capabilities", ErrProxyConfig)
	}
	if err := ValidateCredentialPath(c.GitHub.PAT); err != nil {
		return fmt.Errorf("%w: github.pat: %v", ErrProxyConfig, err)
	}
	cleanPath := filepath.Clean(c.GitHub.PAT)
	if previous, ok := paths[cleanPath]; ok {
		return fmt.Errorf("%w: credentials %q and %q use %q", ErrProxyConfig, previous, "github.pat", cleanPath)
	}
	if _, err := ParseACLConfig(c.GitHub.Capabilities); err != nil {
		return fmt.Errorf("%w: GitHub capabilities: %v", ErrProxyConfig, err)
	}
	return nil
}

func ValidateCredentialPath(relativePath string) error {
	if relativePath == "" || !filepath.IsLocal(relativePath) || filepath.Clean(relativePath) == "." {
		return fmt.Errorf("credential path %q must stay beneath the secrets directory", relativePath)
	}
	return nil
}

var (
	providerSlugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	codexNamePattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	hostnamePattern     = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

func (c *ProxyConfig) NextCodexEnrollment(supplied string) (string, error) {
	if len(c.Codex) == 0 {
		if supplied != "" {
			return "", fmt.Errorf("%w: first account does not accept a name", ErrProxyConfig)
		}
		return "primary", nil
	}
	if supplied == "" {
		return "", fmt.Errorf("%w: %q", ErrCodexNameCollision, "primary")
	}
	if !codexNamePattern.MatchString(supplied) {
		return "", fmt.Errorf("%w: account name must match %s", ErrProxyConfig, codexNamePattern)
	}
	if _, exists := c.Codex[supplied]; exists {
		return "", fmt.Errorf("%w: %q", ErrCodexNameCollision, supplied)
	}
	return supplied, nil
}

func CodexCredentialFilename(data []byte) string {
	digest := sha256.Sum256(data)
	return "codex-" + hex.EncodeToString(digest[:])[:11] + "-tokens.json"
}
