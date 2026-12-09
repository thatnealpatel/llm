package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var (
	errTildeUnavailable = errors.New("home dir unavailable")
	errTildeUser        = errors.New("unsupported ~user path")
)

func resolvePathFrom(cwd, p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot expand leading ~ in %q: %w: %w", p, errTildeUnavailable, err)
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[len("~/"):])
		}
	} else if strings.HasPrefix(p, "~") {
		return "", fmt.Errorf("%w %q: only the current user's ~ is expanded", errTildeUser, p)
	}
	if cwd != "" && !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return filepath.Abs(p)
}
