package tools

// Write-side guard for ~/.yah/sessions.
// Reads are open — the system prompt
// names `~/.yah/sessions` READ-ONLY
// instead of pattern-matching bash,
// which lost to quoting and heredocs
// exactly as predicted. See #804. Writes
// through structured tools stay blocked
// because enforcement there is cheap and
// reliable. NOT a security boundary.

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"patel.codes/llm/internal/security"
)

var errPathBlocked = errors.New("path is inside protected session state")

func insideYahDir(resolved string) bool {
	yahDir := security.Root + string(filepath.Separator)
	return resolved == strings.TrimSuffix(yahDir, string(filepath.Separator)) ||
		strings.HasPrefix(resolved, yahDir)
}

func insideYahSessionsDir(resolved string) bool {
	return resolved == security.SessionsDir ||
		strings.HasPrefix(resolved, security.SessionsDir+string(filepath.Separator))
}

func checkPathGuard(path string) error {
	if insideYahSessionsDir(path) {
		return fmt.Errorf("%w: %s is inside ~/.yah/sessions", errPathBlocked, path)
	}
	return nil
}
