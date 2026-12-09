package claude

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"golang.org/x/text/unicode/norm"
)

func transcriptPath(sessionID, workspace string) string {
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(workspace); err == nil {
		workspace = real
	}
	config, set := os.LookupEnv("CLAUDE_CONFIG_DIR")
	if !set {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		config = filepath.Join(home, ".claude")
	}
	config = norm.NFC.String(config)
	if !filepath.IsAbs(config) {
		config = filepath.Join(workspace, config)
	}
	projects := filepath.Join(config, "projects")
	key := transcriptProjectKey(workspace)
	if name := os.Getenv("CLAUDE_CODE_PROJECT_DIR_NAME"); os.Getenv("CLAUDE_CONFIG_DIR") != "" && validProjectName(name) {
		key = name
	}
	return filepath.Join(projects, key, sessionID+".jsonl")
}

func validProjectName(name string) bool {
	return regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`).MatchString(name) && !regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`).MatchString(name)
}

// Claude Code 2.1.301 encodes project paths over
// JavaScript UTF-16 code units.
func transcriptProjectKey(workspace string) string {
	units := utf16.Encode([]rune(workspace))
	var (
		key  strings.Builder
		hash int32
	)
	for _, unit := range units {
		hash = hash*31 + int32(unit)
		if unit >= 'a' && unit <= 'z' || unit >= 'A' && unit <= 'Z' || unit >= '0' && unit <= '9' {
			key.WriteByte(byte(unit))
		} else {
			key.WriteByte('-')
		}
	}
	encoded := key.String()
	if len(encoded) <= 200 {
		return encoded
	}
	absolute := int64(hash)
	if absolute < 0 {
		absolute = -absolute
	}
	return encoded[:200] + "-" + strconv.FormatInt(absolute, 36)
}

// Archive copies native session artifacts
// after Run has returned.
func Archive(in Input) error {
	return archiveSession(transcriptPath(in.SessionID, in.Workspace), in.ArchiveDirectory)
}

// ResumeArgument returns what --resume needs for a recorded
// session: its archived transcript, else its ID while the CLI
// cache still holds it, else "".
func ResumeArgument(sessionID, archive, workspace string) string {
	if transcript := filepath.Join(archive, sessionID+".jsonl"); fileExists(transcript) {
		return transcript
	}
	if fileExists(transcriptPath(sessionID, workspace)) {
		return sessionID
	}
	return ""
}

// RestoreSidecars copies a session's archived tool results back to
// the cache path its transcript cites, keeping any that survive.
func RestoreSidecars(sessionID, archive, workspace string) error {
	transcript := transcriptPath(sessionID, workspace)
	source := filepath.Join(archive, sessionID, "tool-results")
	if transcript == "" || !fileExists(source) {
		return nil
	}
	destination := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "tool-results")
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !entry.Type().IsRegular() || fileExists(target) {
			return nil
		}
		if err := copyFile(path, target); err != nil {
			os.Remove(target)
			return err
		}
		return nil
	})
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func archiveSession(transcript, destination string) error {
	if transcript == "" || !filepath.IsAbs(destination) {
		return fmt.Errorf("missing transcript or absolute archive destination")
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(parent, "."+filepath.Base(destination)+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	found := false
	for _, source := range []string{transcript, strings.TrimSuffix(transcript, ".jsonl")} {
		if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := copyArtifact(source, filepath.Join(temp, filepath.Base(source))); err != nil {
			return err
		}
		found = true
	}
	if !found {
		return fmt.Errorf("native session artifacts: %w", os.ErrNotExist)
	}
	return os.Rename(temp, destination)
}

func copyArtifact(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.Mkdir(target, 0o700)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported native session artifact: %s", path)
		}
		return copyFile(path, target)
	})
}

func copyFile(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	return errors.Join(err, output.Close())
}
