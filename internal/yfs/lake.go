package yfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"patel.codes/llm/internal/store"
)

func workspaceRoot(home, dir string) (string, error) {
	home, err := canonicalHome(home)
	if err != nil {
		return "", err
	}
	dir, err = canonicalHome(dir)
	if err != nil {
		return "", err
	}
	root := filepath.Join(home, ".yah", "jj")
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return "", err
	}
	parts := strings.SplitN(rel, string(filepath.Separator), 4)
	if len(parts) < 3 || parts[1] != "workspaces" || store.ValidateSessionID(parts[0]) != nil {
		return "", nil
	}
	return filepath.Join(root, parts[0], parts[1], parts[2]), nil
}

func openProjectionLakeLock(projection string) (*os.File, error) {
	for _, file := range []string{"lakefile.lean", "lakefile.toml"} {
		if _, err := os.Stat(filepath.Join(projection, file)); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		lake := filepath.Join(projection, ".lake")
		if err := os.MkdirAll(lake, 0o700); err != nil {
			return nil, err
		}
		return os.OpenFile(filepath.Join(lake, "lockfile"), os.O_CREATE|os.O_RDWR, 0o600)
	}
	return nil, nil
}

// CleanupWorkspaceLake removes the private cache of
// the managed workspace enclosing dir.
func CleanupWorkspaceLake(home, dir string) error {
	workspace, err := workspaceRoot(home, dir)
	if err != nil || workspace == "" {
		return err
	}
	if err := os.RemoveAll(filepath.Join(workspace, ".lake")); err != nil {
		return fmt.Errorf("remove workspace Lake cache: %w", err)
	}
	return nil
}
