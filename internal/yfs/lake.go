package yfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"patel.codes/llm/internal/store"
)

// PrepareWorkspaceLake seeds an absent workspace .lake from the
// projection.
func PrepareWorkspaceLake(ctx context.Context, home, dir string) error {
	workspace, err := workspaceRoot(home, dir)
	if err != nil || workspace == "" {
		return err
	}
	lake := filepath.Join(workspace, ".lake")
	if present, err := lakePresent(lake); err != nil || present {
		return err
	}
	location, err := policyProject(home, workspace)
	if err != nil || location.Directory == "" {
		return err
	}
	lock, err := openProjectionLakeLock(location.Directory)
	if err != nil || lock == nil {
		return err
	}
	defer lock.Close()
	if err := lockLake(ctx, lock); err != nil {
		return fmt.Errorf("lock projection Lake cache: %w", err)
	}
	if present, err := lakePresent(lake); err != nil || present {
		return err
	}
	return seedWorkspaceLake(ctx, workspace, filepath.Join(location.Directory, ".lake"), lake)
}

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

func lakePresent(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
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

func lockLake(ctx context.Context, lock *os.File) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func seedWorkspaceLake(ctx context.Context, workspace, source, destination string) (err error) {
	packages := filepath.Join(source, "packages")
	_, packagesErr := os.Stat(packages)
	if packagesErr != nil && !errors.Is(packagesErr, os.ErrNotExist) {
		return packagesErr
	}
	build := filepath.Join(source, "build")
	buildInfo, buildErr := os.Lstat(build)
	if buildErr != nil && !errors.Is(buildErr, os.ErrNotExist) {
		return buildErr
	}
	if packagesErr != nil && buildErr != nil {
		return nil
	}
	// Stage in jj metadata so another bash invocation cannot observe a
	// half-copied cache and snapshots do not pick up the staging files.
	tmp, err := os.MkdirTemp(filepath.Join(workspace, ".jj"), "lake-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	if packagesErr == nil {
		if err := os.Symlink(packages, filepath.Join(tmp, "packages")); err != nil {
			return err
		}
	}
	if buildErr == nil {
		if !buildInfo.IsDir() {
			return fmt.Errorf("projection Lake build %q is not a directory: %w", build, os.ErrInvalid)
		}
		cmd := exec.CommandContext(ctx, "cp", "--archive", "--reflink=never", "--", build, filepath.Join(tmp, "build"))
		if _, err := cmd.Output(); err != nil {
			return fmt.Errorf("copy projection Lake build: %w: %s", err, commandDiagnostic(err))
		}
	}
	return os.Rename(tmp, destination)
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
