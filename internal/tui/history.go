package tui

import (
	"bufio"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"patel.codes/llm/internal/security"
)

// HistoryEntry is one line of `~/.yah/history.jsonl`.
type HistoryEntry struct {
	Timestamp int64  `json:"timestamp"` // unix millis
	Session   string `json:"session"`
	Message   string `json:"message"`
}

// AppendHistory writes one JSON line to
// [HistoryFile]. It opens, appends, and closes
// per call — no held file descriptor.
func AppendHistory(session, message string) error {
	path := security.HistoryFile
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	line, err := json.Marshal(HistoryEntry{
		Timestamp: time.Now().UnixMilli(),
		Session:   session,
		Message:   message,
	})
	if err == nil {
		// Keep the record and its delimiter in
		// one O_APPEND write.
		_, err = f.Write(append(line, '\n'))
	}
	return errors.Join(err, f.Close())
}

const tailWindow = 256 << 10 // 256 KiB

// RecentHistory returns the last n valid entries
// from [HistoryFile]. Missing file yields (nil,
// nil). Malformed lines are silently skipped.
func RecentHistory(n int) ([]HistoryEntry, error) {
	f, err := os.Open(security.HistoryFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	off := max(info.Size()-int64(tailWindow), 0)
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}

	sc := bufio.NewScanner(f)
	// Drop the first partial line when we
	// seeked into the middle.
	if off > 0 {
		sc.Scan()
	}

	var entries []HistoryEntry
	for sc.Scan() {
		var e HistoryEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	if len(entries) > n {
		entries = entries[len(entries)-n:]
	}
	return entries, nil
}
