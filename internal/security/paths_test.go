package security

import (
	"errors"
	"path/filepath"
	"testing"
)

func preservePaths(t *testing.T) {
	t.Helper()
	paths := pathVariables()
	values := make([]string, len(paths))
	for i, path := range paths {
		values[i] = *path
	}
	t.Cleanup(func() {
		for i, path := range paths {
			*path = values[i]
		}
	})
}

func pathVariables() []*string {
	return []*string{
		&HomeDir,
		&Root,
		&DownloadsDir,
		&SessionsDir,
		&HistoryFile,
		&SessionID,
		&SessionDir,
		&SessionOutDir,
		&SessionLogsDir,
		&SessionLocalLog,
	}
}

func TestInitializePaths(t *testing.T) {
	preservePaths(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := InitializePaths(); err != nil {
		t.Fatalf("InitializePaths: %v", err)
	}
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"HomeDir", HomeDir, home},
		{"Root", Root, filepath.Join(home, ".yah")},
		{"DownloadsDir", DownloadsDir, "/tmp/yah/dl"},
		{"SessionsDir", SessionsDir, filepath.Join(home, ".yah", "sessions")},
		{"HistoryFile", HistoryFile, filepath.Join(home, ".yah", "history.jsonl")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.got != test.want {
				t.Errorf("got %q, want %q", test.got, test.want)
			}
		})
	}
}

func TestInitializePathsWithoutHome(t *testing.T) {
	preservePaths(t)
	t.Setenv("HOME", "")
	if err := InitializePaths(); !errors.Is(err, ErrHomeDir) {
		t.Errorf("error = %v, want %v", err, ErrHomeDir)
	}
}

func TestSetSessionPaths(t *testing.T) {
	preservePaths(t)
	t.Setenv("HOME", t.TempDir())
	if err := InitializePaths(); err != nil {
		t.Fatalf("InitializePaths: %v", err)
	}
	const id = "1e6b0c9a-4d2f-4a7e-8c31-000000000042"
	SetSession(id)
	base := filepath.Join(SessionsDir, id)
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"SessionID", SessionID, id},
		{"SessionDir", SessionDir, base},
		{"SessionOutDir", SessionOutDir, filepath.Join(base, "out")},
		{"SessionLogsDir", SessionLogsDir, filepath.Join(base, "logs")},
		{"SessionLocalLog", SessionLocalLog, filepath.Join(base, "logs", "local.txt")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.got != test.want {
				t.Errorf("got %q, want %q", test.got, test.want)
			}
		})
	}
}

func TestSetSessionRejectsEmpty(t *testing.T) {
	defer func() {
		if got := recover(); got == nil {
			t.Errorf("panic = %v, want non-nil", got)
		}
	}()
	SetSession("")
}

func TestSetSessionBeforePaths(t *testing.T) {
	preservePaths(t)
	Root = ""
	defer func() {
		if got := recover(); got == nil {
			t.Errorf("panic = %v, want non-nil", got)
		}
	}()
	SetSession("session")
}
