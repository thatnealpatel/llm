package yahd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/pelletier/go-toml/v2"
	"patel.codes/llm/internal/security"
)

var ErrConfiguration = errors.New("invalid yahd configuration")

type Config struct {
	MirrorURL string   `toml:"mirror_url"`
	Roles     []string `toml:"roles"`
}

func ConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "yahd", "config.toml"), nil
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConfiguration, err)
	}
	var config Config
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&config); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConfiguration, err)
	}
	if err := security.ValidateMirrorURL(config.MirrorURL); err != nil {
		return nil, errors.Join(ErrConfiguration, err)
	}
	if len(config.Roles) == 0 {
		return nil, fmt.Errorf("%w: roles required", ErrConfiguration)
	}
	return &config, nil
}

func RecognizedRole(role string) bool {
	return slices.Contains([]string{"mirror", "supermarket", "proxy", "sandbox", "privileged"}, role)
}

func (c *Config) services() []string {
	var services []string
	for _, role := range []string{"mirror", "supermarket", "proxy"} {
		if slices.Contains(c.Roles, role) {
			services = append(services, role)
		}
	}
	return services
}
