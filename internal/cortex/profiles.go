package cortex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

const (
	SystemProfileDefault  = "default"
	SystemProfileSocratic = "socratic"
	SystemProfileDogfood  = "dogfood"
)

var builtInSystemProfiles = []string{SystemProfileDefault, SystemProfileSocratic, SystemProfileDogfood}

// IsBuiltInSystemProfile treats an unset profile
// as the built-in default.
func IsBuiltInSystemProfile(name string) bool {
	return name == "" || slices.Contains(builtInSystemProfiles, name)
}

func systemProfileDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "yah", "sys"), nil
}

func SystemProfiles() ([]string, error) {
	names := slices.Clone(builtInSystemProfiles)
	dir, err := systemProfileDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return names, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if filepath.Ext(name) != ".md" {
			continue
		}
		mode := entry.Type()
		if mode&os.ModeSymlink != 0 {
			info, err := os.Stat(filepath.Join(dir, name))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			mode = info.Mode()
		}
		if mode.IsRegular() {
			names = append(names, name)
		}
	}
	return names, nil
}

func readSystemProfile(name string, headless bool) (string, error) {
	if filepath.Base(name) != name || filepath.Ext(name) != ".md" {
		return "", fmt.Errorf("invalid system profile %q", name)
	}
	dir, err := systemProfileDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return RenderUserSystemFile(path, string(data), headless)
}
