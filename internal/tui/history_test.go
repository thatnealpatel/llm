package tui

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"patel.codes/llm/internal/security"
)

func useTestHistory(t *testing.T) {
	t.Helper()
	previous := security.HistoryFile
	security.HistoryFile = filepath.Join(t.TempDir(), "history.jsonl")
	t.Cleanup(func() { security.HistoryFile = previous })
}

func TestAppendAndRecentHistory(t *testing.T) {
	useTestHistory(t)
	const sess = "test-session-aabb"
	msgs := []string{"hello\nworld", "foo", ""}
	for _, m := range msgs {
		if err := AppendHistory(sess, m); err != nil {
			t.Fatalf("AppendHistory(%q): %v", m, err)
		}
	}
	body, err := os.ReadFile(security.HistoryFile)
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if got, want := strings.Count(string(body), "\n"), len(msgs); got != want {
		t.Errorf("history delimiters = %d, want %d", got, want)
	}
	if !strings.HasSuffix(string(body), `,"message":""}`+"\n") {
		t.Errorf("history = %q, want final record with an empty message and newline", body)
	}
	got, err := RecentHistory(25)
	if err != nil {
		t.Fatalf("RecentHistory: %v", err)
	}
	if got, want := len(got), len(msgs); got != want {
		t.Fatalf("got %d entries, want %d", got, want)
	}
	for i, e := range got {
		if got, want := e.Message, msgs[i]; got != want {
			t.Errorf("[%d] got %q, want %q", i, got, want)
		}
		if got, want := e.Session, sess; got != want {
			t.Errorf("[%d] session = %q, want %q", i, got, want)
		}
		if e.Timestamp == 0 {
			t.Errorf("[%d] timestamp = 0, want nonzero", i)
		}
	}
}

func TestRecentHistoryMissingFile(t *testing.T) {
	useTestHistory(t)
	got, err := RecentHistory(10)
	if err != nil {
		t.Fatalf("got error %v, want nil", err)
	}
	if got != nil {
		t.Errorf("got %v, want nil", got)
	}
}

func TestRecentHistoryTornFinalLine(t *testing.T) {
	useTestHistory(t)
	path := security.HistoryFile
	content := `{"timestamp":1,"session":"s","message":"ok"}` + "\n" +
		`{"timestamp":2,"session":"s","message":"tr`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := RecentHistory(25)
	if err != nil {
		t.Fatalf("RecentHistory: %v", err)
	}
	if got, want := len(got), 1; got != want {
		t.Fatalf("got %d entries, want %d", got, want)
	}
	if got, want := got[0].Message, "ok"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRecentHistoryMalformedInteriorLine(t *testing.T) {
	useTestHistory(t)
	path := security.HistoryFile
	content := `{"timestamp":1,"session":"s","message":"first"}` + "\n" +
		`NOT JSON AT ALL` + "\n" +
		`{"timestamp":2,"session":"s","message":"duplicate","message":"also duplicate"}` + "\n" +
		`{"timestamp":9007199254740993,"session":"s","message":"last"}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := RecentHistory(25)
	if err != nil {
		t.Fatalf("RecentHistory: %v", err)
	}
	if got, want := len(got), 2; got != want {
		t.Fatalf("got %d entries, want %d", got, want)
	}
	if got, want := got[0].Message, "first"; got != want {
		t.Errorf("[0] got %q, want %q", got, want)
	}
	want := HistoryEntry{
		Timestamp: 9007199254740993,
		Session:   "s",
		Message:   "last",
	}
	if got := got[1]; got != want {
		t.Errorf("entry[1] = %+v, want %+v", got, want)
	}
}

func TestRecentHistoryTailWindow(t *testing.T) {
	useTestHistory(t)
	path := security.HistoryFile
	// Build a file larger than 256 KiB with numbered entries.
	var b strings.Builder
	entry := func(i int) string {
		line, _ := json.Marshal(HistoryEntry{
			Timestamp: int64(i),
			Session:   "s",
			Message:   fmt.Sprintf("msg-%04d", i),
		})
		return string(line)
	}
	i := 0
	for b.Len() < tailWindow+4096 {
		b.WriteString(entry(i))
		b.WriteByte('\n')
		i++
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := RecentHistory(5)
	if err != nil {
		t.Fatalf("RecentHistory: %v", err)
	}
	if got, want := len(got), 5; got != want {
		t.Fatalf("got %d entries, want %d", got, want)
	}
	if got, want := got[4].Message, fmt.Sprintf("msg-%04d", i-1); got != want {
		t.Errorf("last entry: got %q, want %q", got, want)
	}
}
