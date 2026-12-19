package security

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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
		if err := validateCredentialPath(relativePath); err != nil {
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
		if err := validateCredentialPath(relativePath); err != nil {
			return fmt.Errorf("%w: OpenRouter hostname %q: %v", ErrProxyConfig, hostname, err)
		}
	}
	if c.GitHub.PAT == "" && len(c.GitHub.Capabilities) == 0 {
		return nil
	}
	if c.GitHub.PAT == "" || len(c.GitHub.Capabilities) == 0 {
		return fmt.Errorf("%w: GitHub requires pat and capabilities", ErrProxyConfig)
	}
	if err := validateCredentialPath(c.GitHub.PAT); err != nil {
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

// ResolveCredentialPath checks that an existing credential path stays
// under root after resolving symlinks.
func ResolveCredentialPath(root, relativePath string) (string, error) {
	if err := validateCredentialPath(relativePath); err != nil {
		return "", err
	}
	rootPath, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve secrets directory: %w", err)
	}
	credentialPath, err := filepath.EvalSymlinks(filepath.Join(root, relativePath))
	if err != nil {
		return "", fmt.Errorf("resolve credential %q: %w", relativePath, err)
	}
	within, err := filepath.Rel(rootPath, credentialPath)
	if err != nil || !filepath.IsLocal(within) || within == "." {
		return "", fmt.Errorf("%w: credential %q escapes the secrets directory", ErrProxyConfig, relativePath)
	}
	return credentialPath, nil
}

// CodexAccountForPeer selects the account for the peer’s first DNS
// label.
func CodexAccountForPeer(peer string, hosts map[string]string) string {
	host, _, _ := strings.Cut(peer, ".")
	if account, exists := hosts[host]; exists {
		return account
	}
	return "primary"
}

// OpenRouterKeyForPeer returns the default key only for unmapped hosts. An
// empty key for a mapped host means its credential is unavailable.
func OpenRouterKeyForPeer(peer string, keys map[string]string, defaultKey string) string {
	host, _, _ := strings.Cut(peer, ".")
	if key, exists := keys[host]; exists {
		return key
	}
	return defaultKey
}

func validateCredentialPath(relativePath string) error {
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

const (
	BraveSearchBase     = "https://api.search.brave.com"
	OpenAlexBase        = "https://api.openalex.org"
	OpenAlexMaxResponse = 100 << 20
)

// ReadOpenAlexResponse rejects known oversize responses
// before buffering and enforces the same limit when the
// length is unknown.
func ReadOpenAlexResponse(resp *http.Response) ([]byte, error) {
	if resp.ContentLength > OpenAlexMaxResponse {
		return nil, fmt.Errorf("body exceeds %d bytes: %w", OpenAlexMaxResponse, ErrBodyExceedsLimit)
	}
	return ReadAllLimited(resp.Body, OpenAlexMaxResponse)
}

// OpenAlexCanonicalLocation returns a work URL that may receive the
// proxy's bearer token, or the empty string to reject the redirect.
func OpenAlexCanonicalLocation(origin *url.URL, location string) string {
	if location == "" || strings.Contains(location, "#") {
		return ""
	}
	target, err := url.Parse(location)
	if err != nil {
		return ""
	}
	target = origin.ResolveReference(target)
	if target.Scheme != "https" || target.Host != "api.openalex.org" || target.User != nil || target.RawQuery != "" || target.ForceQuery || target.Fragment != "" || target.RawPath != "" || !strings.HasPrefix(target.Path, "/works/") || !ValidOpenAlexID(strings.TrimPrefix(target.Path, "/works/")) {
		return ""
	}
	return target.String()
}

// ValidOpenAlexID reports whether id
// names a work within the URL length
// limit.
func ValidOpenAlexID(id string) bool {
	if len(id) < 2 || id[0] != 'W' || id[1] < '1' || id[1] > '9' {
		return false
	}
	for _, digit := range id[2:] {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return len(OpenAlexBase+"/works/"+id) <= 4094
}
