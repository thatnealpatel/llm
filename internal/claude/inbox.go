package claude

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	InboxEnv    = "YAH_CLAUDE_INBOX"
	HookCommand = "claude-hook"
)

var ErrInboxClosed = errors.New("Claude worker has finished")

type inboxLine struct {
	Text string `json:"text"`
}

func OpenInbox(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// Send runs record and appends text under the inbox lock.
func Send(path, text string, record func() error) error {
	line, err := json.Marshal(inboxLine{Text: text})
	if err != nil {
		return err
	}
	f, err := lockInbox(path, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := record(); err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return err
}

// CloseInbox removes the inbox and counts
// undelivered messages.
func CloseInbox(path string) (int, error) {
	f, err := lockInbox(path, os.O_RDONLY)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return bytes.Count(data, []byte("\n")), errors.Join(err, os.Remove(path))
}

func lockInbox(path string, flag int) (*os.File, error) {
	f, err := os.OpenFile(path, flag, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrInboxClosed
	} else if err != nil {
		return nil, err
	}
	var stat syscall.Stat_t
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	if err == nil {
		err = syscall.Fstat(int(f.Fd()), &stat)
	}
	if err == nil && stat.Nlink == 0 {
		err = ErrInboxClosed
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func drainInbox(path string) ([]string, error) {
	f, err := lockInbox(path, os.O_RDWR)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var texts []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 64<<20)
	for scanner.Scan() {
		var line inboxLine
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			return nil, fmt.Errorf("claude inbox: %w", err)
		}
		texts = append(texts, line.Text)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return texts, f.Truncate(0)
}

// Hook handles session teardown or delivers queued messages to a worker.
func Hook(stdin io.Reader, stdout io.Writer, sessionEnd func(string) error) error {
	var event struct {
		Name      string `json:"hook_event_name"`
		SessionID string `json:"session_id"`
	}
	if err := json.UnmarshalRead(stdin, &event); err != nil {
		return err
	}
	if event.Name == "SessionEnd" {
		if sessionEnd == nil {
			return errors.New("claude hook: missing SessionEnd handler")
		}
		return sessionEnd(event.SessionID)
	}
	if event.Name != "PostToolUse" && event.Name != "Stop" {
		return fmt.Errorf("claude hook: unsupported event %q", event.Name)
	}
	path := os.Getenv(InboxEnv)
	if path == "" {
		return nil
	}
	texts, err := drainInbox(path)
	if errors.Is(err, ErrInboxClosed) || err == nil && len(texts) == 0 {
		return nil
	} else if err != nil {
		return err
	}
	text := strings.Join(texts, "\n\n")
	if event.Name == "Stop" {
		return json.MarshalWrite(stdout, map[string]string{"decision": "block", "reason": text})
	}
	return json.MarshalWrite(stdout, map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName":     event.Name,
		"additionalContext": text,
	}})
}
