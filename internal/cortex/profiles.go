package cortex

import (
	"embed"
	"errors"
	"fmt"
	"strings"

	"patel.codes/llm/internal/library"
)

const (
	SystemProfileDefault = "default"
	SystemProfileDogfood = "dogfood"
)

var (
	ErrUnknownSystemProfile = errors.New("unknown system profile")

	//go:embed templates/profiles/*.md
	profileFS embed.FS
	profiles  = library.New("internal/cortex", "templates/profiles", profileFS, validateProfile)
)

func SystemProfiles() []string { return profiles.Names() }

func validateProfile(name, body string) error {
	for _, headless := range []bool{false, true} {
		if _, err := renderProfileBody(name, body, headless); err != nil {
			return err
		}
	}
	return nil
}

func renderSystemProfile(name string, headless bool) (string, error) {
	body, ok := profiles.Lookup(name)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownSystemProfile, name)
	}
	return renderProfileBody(name, body, headless)
}

func renderProfileBody(name, body string, headless bool) (string, error) {
	out, err := render(name, body, struct{ Headless bool }{headless})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("empty system profile %q", name)
	}
	return out, nil
}

func profileBehavior(name string, headless bool) (string, string, error) {
	if name == "" {
		name = SystemProfileDefault
	}
	body, err := renderSystemProfile(name, headless)
	if err != nil || name != SystemProfileDogfood {
		return body, "", err
	}
	base, err := renderSystemProfile(SystemProfileDefault, headless)
	return base, body, err
}
