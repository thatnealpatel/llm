package tools

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestCheckPathGuardBlocksSessions(t *testing.T) {
	root := security.Root
	blocked := []string{
		security.SessionsDir,
		// Per-session log paths live under sessions/<uuid>/logs and must stay
		// pathguard-blocked like the rest of the session tree.
		filepath.Join(root, "sessions", "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", "logs", "local.txt"),
		// The tool-output tree is harness-owned session state, so model-driven writes
		// to `out/` or `frictions/` remain denied.
		filepath.Join(root, "sessions", "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", "out", "search.jsonl"),
		filepath.Join(root, "sessions", "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", "frictions", "abc1234.md"),
	}
	for _, p := range blocked {
		if err := checkPathGuard(p); !errors.Is(err, errPathBlocked) {
			t.Errorf("checkPathGuard(%q) = %v, want %v", p, err, errPathBlocked)
		}
	}
}

func TestCheckPathGuardAllows(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	allowed := []string{
		filepath.Join(home, "projects", "foo.go"),
		filepath.Join(home, ".config", "other"),
		"/tmp/scratch/test.go",
		security.Root,
		filepath.Join(security.Root, "logs", "local.txt"),
		filepath.Join(security.Root, "models", "qwen.json"),
		security.Root + "-sibling",
	}
	for _, p := range allowed {
		if err := checkPathGuard(p); err != nil {
			t.Errorf("checkPathGuard(%q) = %v, want nil", p, err)
		}
	}
}

func TestWriteToolBlocksYahSessionsDir(t *testing.T) {
	path := filepath.Join(security.SessionsDir, "test-write.txt")
	_, err := runWriteTest(t, path, "should not land")
	if !errors.Is(err, errPathBlocked) {
		t.Errorf("write error = %v, want %v", err, errPathBlocked)
	}
}

func TestEditToolBlocksYahSessionsDir(t *testing.T) {
	path := filepath.Join(security.SessionsDir, "test-edit.txt")
	res := editWith(t, path, []map[string]string{{"old": "x", "new": "y"}})
	if !errors.Is(res.Error, CodePathBlocked) {
		t.Errorf("edit error = %v, want %v", res.Error, CodePathBlocked)
	}
}
