package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCreateFileExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "sidecar.jsonl")
	if err := CreateFile(path, []byte("initial\n")); err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	if err := CreateFile(path, []byte("replacement\n")); !errors.Is(err, ErrExists) {
		t.Errorf("CreateFile existing error = %v, want %v", err, ErrExists)
	}
	if err := AppendFile(path, []byte("response\n")); err != nil {
		t.Fatalf("AppendFile: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got, want := string(data), "initial\nresponse\n"; got != want {
		t.Errorf("contents = %q, want %q", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
		t.Errorf("permissions = %o, want %o", got, want)
	}
}

func TestWriteFileReplacesNestedPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "state.json")
	if err := WriteFile(path, []byte("old")); err != nil {
		t.Fatalf("WriteFile old: %v", err)
	}
	if err := WriteFile(path, []byte("new")); err != nil {
		t.Fatalf("WriteFile new: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got, want := string(data), "new"; got != want {
		t.Errorf("contents = %q, want %q", got, want)
	}
}

func TestWriteFileRenameFailureCleansTemporary(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("Mkdir target: %v", err)
	}
	if err := WriteFile(target, []byte("data")); !errors.Is(err, ErrReplace) {
		t.Errorf("WriteFile error = %v, want %v", err, ErrReplace)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".tmp-*"))
	if err != nil {
		t.Fatalf("Glob temporary files: %v", err)
	}
	if got := len(matches); got != 0 {
		t.Errorf("temporary files = %d, want 0", got)
	}
}
