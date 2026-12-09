package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var ErrReplace = errors.New("store: replace file")

// CreateFile durably creates a file without
// replacing an existing path.
func CreateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := makeDirs(dir, 0o700); err != nil {
		return fmt.Errorf("store: create parent: %w", err)
	}
	if err := createJournalFile(path, data); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("store: sync new parent: %w", err)
	}
	return nil
}

func AppendFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := makeDirs(dir, 0o700); err != nil {
		return fmt.Errorf("store: create parent: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("store: open append file: %w", err)
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("store: append file: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("store: sync append parent: %w", err)
	}
	return nil
}

func WriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := makeDirs(dir, 0o700); err != nil {
		return fmt.Errorf("store: create parent: %w", err)
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("store: create temporary file: %w", err)
	}
	tmp := f.Name()
	cleanup := func(cause error) error {
		removeErr := os.Remove(tmp)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		return errors.Join(cause, removeErr)
	}

	if chmodErr := f.Chmod(0o600); chmodErr != nil {
		return fmt.Errorf("store: chmod temporary file: %w", cleanup(errors.Join(chmodErr, f.Close())))
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("store: write temporary file: %w", cleanup(err))
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("%w: %w", ErrReplace, cleanup(err))
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("store: sync parent: %w", err)
	}
	return nil
}

func makeDirs(path string, perm os.FileMode) error {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return syncDir(filepath.Dir(path))
		}
		return fmt.Errorf("%q is not a directory", path)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	parent := filepath.Dir(path)
	if parent != path {
		if err := makeDirs(parent, perm); err != nil {
			return err
		}
	}
	if err := os.Mkdir(path, perm); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			return errors.Join(err, statErr)
		}
		if !info.IsDir() {
			return fmt.Errorf("%q is not a directory", path)
		}
	}
	return syncDir(parent)
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
