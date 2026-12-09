package security

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var ErrHomeDir = errors.New("home directory is unavailable")

const SpillRoot = "/tmp/yah/spill"

var (
	HomeDir      string
	Root         string
	DownloadsDir string
	SessionsDir  string
	HistoryFile  string

	SessionID       string
	SessionDir      string
	SessionOutDir   string
	SessionLogsDir  string
	SessionLocalLog string
)

// InitializePaths fixes the home-derived
// process paths before workers start.
func InitializePaths() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHomeDir, err)
	}
	if home == "" {
		return ErrHomeDir
	}
	HomeDir = filepath.Clean(home)
	Root = filepath.Join(HomeDir, ".yah")
	DownloadsDir = "/tmp/yah/dl"
	SessionsDir = filepath.Join(Root, "sessions")
	HistoryFile = filepath.Join(Root, "history.jsonl")
	return nil
}

// SetSession fixes the session-derived
// process paths before workers start.
func SetSession(id string) {
	if id == "" {
		panic("security: SetSession called with empty id")
	}
	if Root == "" {
		panic("security: SetSession called before InitializePaths")
	}
	SessionID = id
	SessionDir = filepath.Join(SessionsDir, id)
	SessionOutDir = filepath.Join(SessionDir, "out")
	SessionLogsDir = filepath.Join(SessionDir, "logs")
	SessionLocalLog = filepath.Join(SessionLogsDir, "local.txt")
}
