package proxy

import (
	"fmt"
	"os"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

func loadConfig(path string) (*security.ProxyConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read proxy config: %w", err)
	}
	config := security.DefaultProxyConfig()
	if err := toml.Unmarshal(data, config); err != nil {
		return nil, fmt.Errorf("%w: %v", security.ErrProxyConfig, err)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	return config, nil
}

func saveConfig(config *security.ProxyConfig, path string) error {
	data, err := toml.Marshal(config)
	if err != nil {
		return fmt.Errorf("encode proxy config: %w", err)
	}
	if !strings.HasSuffix(string(data), "\n") {
		data = append(data, '\n')
	}
	if err := store.WriteFile(path, data); err != nil {
		return fmt.Errorf("save proxy config: %w", err)
	}
	return nil
}
