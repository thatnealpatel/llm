package yah

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"patel.codes/llm/internal/store"
)

var errWorkspacePath = errors.New("invalid managed workspace path")

const reapDirectory = ".reap"

// cleanMarkedWorkspaces reports cumulative regular file bytes after each
// removal.
func cleanMarkedWorkspaces(ctx context.Context, root string, progress func(int64)) error {
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect managed workspace root: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: managed workspace root %q is not a real directory", errWorkspacePath, root)
	}
	sessions, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read managed workspace root: %w", err)
	}

	var (
		removed int64
		errs    []error
	)
	for _, sessionEntry := range sessions {
		if store.ValidateSessionID(sessionEntry.Name()) != nil {
			continue
		}
		session := filepath.Join(root, sessionEntry.Name())
		if err := requireRealDirectory(session); err != nil {
			errs = append(errs, err)
			continue
		}
		workspaces := filepath.Join(session, "workspaces")
		if err := requireRealDirectory(workspaces); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			errs = append(errs, err)
			continue
		}
		reapRoot := filepath.Join(session, reapDirectory)
		if err := requireRealDirectory(reapRoot); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			errs = append(errs, err)
			continue
		}
		workspaceEntries, err := os.ReadDir(workspaces)
		if err != nil {
			errs = append(errs, fmt.Errorf("read workspaces %q: %w", workspaces, err))
			continue
		}
		for _, workspaceEntry := range workspaceEntries {
			workspace := filepath.Join(workspaces, workspaceEntry.Name())
			if !workspaceEntry.IsDir() {
				if workspaceEntry.Type()&os.ModeSymlink != 0 {
					errs = append(errs, fmt.Errorf("%w: owned path component %q is not a real directory", errWorkspacePath, workspace))
				}
				continue
			}
			if err := requireRealDirectory(workspace); err != nil {
				errs = append(errs, err)
				continue
			}
			externalMarker := filepath.Join(reapRoot, workspaceEntry.Name())
			marked, err := inspectReapMarker(externalMarker)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !marked {
				continue
			}
			if err := makeWorkspaceRemovable(workspace); err != nil {
				errs = append(errs, fmt.Errorf("prepare workspace %q for removal: %w", workspace, err))
				continue
			}
			workspaceBytes, err := workspaceFileBytes(workspace)
			if err != nil {
				errs = append(errs, fmt.Errorf("measure workspace %q: %w", workspace, err))
				continue
			}
			needsForget, err := workspaceNeedsForget(workspace)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if needsForget {
				if err := forgetWorkspace(ctx, workspace, workspaceEntry.Name()); err != nil {
					errs = append(errs, fmt.Errorf("forget workspace %q: %w", workspace, err))
					continue
				}
			}
			if err := os.RemoveAll(workspace); err != nil {
				errs = append(errs, fmt.Errorf("remove workspace %q: %w", workspace, err))
				continue
			}
			removed += workspaceBytes
			progress(removed)
			if err := os.Remove(externalMarker); err != nil {
				errs = append(errs, fmt.Errorf("remove reap marker %q: %w", externalMarker, err))
			}
		}
	}
	return errors.Join(errs...)
}

func requireRealDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: inspect owned path component %q: %w", errWorkspacePath, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: owned path component %q is not a real directory", errWorkspacePath, path)
	}
	return nil
}

func inspectReapMarker(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: inspect reap marker %q: %w", errWorkspacePath, path, err)
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return false, fmt.Errorf("%w: reap marker %q is not an empty regular file", errWorkspacePath, path)
	}
	return true, nil
}

func makeWorkspaceRemovable(workspace string) (err error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, root.Close())
	}()
	return fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) (err error) {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		directory, err := root.Open(path)
		if err != nil {
			return err
		}
		defer func() {
			err = errors.Join(err, directory.Close())
		}()
		info, err := directory.Stat()
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: workspace directory %q changed during cleanup", errWorkspacePath, path)
		}
		if info.Mode().Perm()&0o200 != 0 {
			return nil
		}
		return directory.Chmod(info.Mode() | 0o200)
	})
}

func workspaceFileBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func workspaceNeedsForget(workspace string) (bool, error) {
	metadata := filepath.Join(workspace, ".jj")
	info, err := os.Lstat(metadata)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect workspace metadata %q: %w", metadata, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return true, nil
	}
	repository := filepath.Join(metadata, "repo")
	info, err = os.Lstat(repository)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("inspect workspace repository %q: %w", repository, err)
	}
	if info.Mode().IsRegular() {
		body, err := os.ReadFile(repository)
		if err != nil {
			return false, fmt.Errorf("read workspace repository pointer %q: %w", repository, err)
		}
		target := string(body)
		if !filepath.IsAbs(target) {
			target = filepath.Join(metadata, target)
		}
		if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, fmt.Errorf("resolve workspace repository %q: %w", target, err)
		}
	}
	return true, nil
}

func forgetWorkspace(ctx context.Context, workspace, name string) error {
	cmd := exec.CommandContext(ctx, "jj", "--ignore-working-copy", "workspace", "forget", "--", name)
	cmd.Dir = workspace
	_, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if message := strings.TrimSpace(string(exit.Stderr)); message != "" {
			return fmt.Errorf("%w: %s", err, message)
		}
	}
	return err
}

// markSessionWorkspacesForReap writes only external markers;
// the checkouts and their jj registrations remain available
// until explicit cleanup.
func markSessionWorkspacesForReap(root, sessionID string) error {
	session := filepath.Join(root, sessionID)
	workspaceRoot := filepath.Join(session, "workspaces")
	for _, path := range []string{root, session, workspaceRoot} {
		if err := requireRealDirectory(path); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(workspaceRoot)
	if err != nil {
		return fmt.Errorf("read workspace root: %w", err)
	}
	reapRoot := filepath.Join(session, reapDirectory)
	if err := makeReapDirectory(reapRoot); err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		workspace := filepath.Join(workspaceRoot, entry.Name())
		if !entry.IsDir() {
			if entry.Type()&os.ModeSymlink != 0 {
				errs = append(errs, fmt.Errorf("%w: workspace %q is a symbolic link", errWorkspacePath, workspace))
			}
			continue
		}
		if err := writeReapMarker(filepath.Join(reapRoot, entry.Name())); err != nil {
			errs = append(errs, fmt.Errorf("mark workspace %q: %w", workspace, err))
		}
	}
	return errors.Join(errs...)
}

func makeReapDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create reap directory: %w", err)
	}
	if err := requireRealDirectory(path); err != nil {
		return err
	}
	return nil
}

func writeReapMarker(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		marked, inspectErr := inspectReapMarker(path)
		if inspectErr != nil {
			return inspectErr
		}
		if marked {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close reap marker: %w", err)
	}
	return nil
}
