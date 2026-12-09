package tools

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestCheckPathGuardResolvesSymlinks(t *testing.T) {
	sessionTarget := filepath.Join(security.SessionsDir, "guard-test")
	if err := os.MkdirAll(sessionTarget, 0o700); err != nil {
		t.Fatalf("MkdirAll %q: %v", sessionTarget, err)
	}
	outside := t.TempDir()
	if err := os.Symlink(sessionTarget, filepath.Join(outside, "session")); err != nil {
		t.Fatalf("Symlink session: %v", err)
	}
	if err := checkPathGuard(canonicalPath(filepath.Join(outside, "session"))); !errors.Is(err, errPathBlocked) {
		t.Errorf("checkPathGuard = %v, want %v", err, errPathBlocked)
	}
}
