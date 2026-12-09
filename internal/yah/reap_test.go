package yah

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCleanRequiresExactExternalMarker(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const sessionID = "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"
	session := filepath.Join(root, sessionID)
	workspaces := filepath.Join(session, "workspaces")
	marked := filepath.Join(workspaces, "abc2345")
	if err := os.MkdirAll(filepath.Join(marked, ".jj"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(marked, "data"), make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(marked, ".jj", "repo"), []byte("../../missing/.jj/repo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := markSessionWorkspacesForReap(root, sessionID); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(session, ".reap", "abc2345")
	if info, err := os.Lstat(marker); err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		t.Fatalf("marker = %v, %v; want an empty regular file", info, err)
	}
	if _, err := os.Stat(filepath.Join(marked, "data")); err != nil {
		t.Fatalf("marking removed workspace data: %v", err)
	}

	unmarked := filepath.Join(workspaces, "abc234")
	if err := os.Mkdir(unmarked, 0o700); err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(unmarked, ".reap")
	if err := os.WriteFile(decoy, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	if err := runClean(t.Context(), nil, root, &output); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "\rcleaned 0 KiB\rcleaned 1 KiB\n"; got != want {
		t.Errorf("progress = %q, want %q", got, want)
	}
	for _, path := range []string{marked, marker} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: want removal, got %v", path, err)
		}
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Errorf("unmarked workspace: %v", err)
	}
}

func TestWorkspaceNeedsForgetRepositoryPointer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	metadata := filepath.Join(root, ".jj")
	if err := os.Mkdir(metadata, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "parent")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pointer string
		forget  bool
		err     error
	}{
		{"../parent", true, nil},
		{target, true, nil},
		{"../missing", false, nil},
		{"repo/child", false, syscall.ENOTDIR},
	} {
		if err := os.WriteFile(filepath.Join(metadata, "repo"), []byte(tc.pointer), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := workspaceNeedsForget(root)
		if got != tc.forget || !errors.Is(err, tc.err) {
			t.Errorf("pointer %q: got (%v, %v), want (%v, %v)", tc.pointer, got, err, tc.forget, tc.err)
		}
	}
}
