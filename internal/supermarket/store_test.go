package supermarket

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := newStore(t.Context(), filepath.Join(t.TempDir(), "db"), filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatalf("newStore: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

func testRecord(i int) []byte {
	return fmt.Appendf(nil, `{"time":"2025-01-01T00:00:%02dZ","level":"INFO","msg":"record %d"}`, i%60, i)
}

func fillShard(t *testing.T, s *Store, host string) {
	t.Helper()
	for i := range shardRecords {
		if err := s.AppendLog(host, append(testRecord(i), '\n')); err != nil {
			t.Fatalf("AppendLog %d: %v", i, err)
		}
	}
}

func fillActiveShard(t *testing.T, s *Store) {
	t.Helper()
	h := s.active.Load()
	h.mu.Lock()
	remaining := shardRecords - h.count
	h.mu.Unlock()
	for i := range remaining {
		if err := s.AppendLog("filler", testRecord(i)); err != nil {
			t.Fatalf("AppendLog filler: %v", err)
		}
	}
}

func TestLogTextStaysOnOneLine(t *testing.T) {
	payload := []byte(`{"level":"INFO","msg":"first\nsecond","key\r\nname":"a\rb","plain":"value"}`)
	got := string(renderPayloadToText("node1", "123", payload))
	want := `host=node1 ts=123 level=INFO msg="first\nsecond" "key\r\nname"="a\rb" plain=value`
	if got != want {
		t.Errorf("rendered log = %q, want %q", got, want)
	}
}

func TestSourceTimestampAndCanonicalJSON(t *testing.T) {
	s := newTestStore(t)
	fillShard(t, s, "node1")
	lines, err := s.Query(t.Context(), &LogQuery{Host: "node1", Limit: 1}, nil, nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if got, want := string(lines[0]), "ts=1735689659000"; !strings.Contains(got, want) {
		t.Errorf("line = %q, want substring %q", got, want)
	}
	for _, payload := range [][]byte{
		[]byte("level=INFO msg=text\n"),
		[]byte(`{"time":"bad","level":"INFO","msg":"bad"}`),
		[]byte(`{ "time":"2025-01-01T00:00:00Z","level":"INFO"}`),
	} {
		if err := s.AppendLog("node1", payload); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("AppendLog(%q) error = %v, want ErrInvalidRecord", payload, err)
		}
	}
}

func TestStartupIngestsLeftoverShard(t *testing.T) {
	root := filepath.Join(t.TempDir(), "db")
	spool := filepath.Join(t.TempDir(), "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	path := filepath.Join(spool, "leftover.spool")
	line := append([]byte("node1\t"), testRecord(1)...)
	line = append(line, '\n')
	if err := os.WriteFile(path, line, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	s, err := newStore(t.Context(), root, spool)
	if err != nil {
		t.Fatalf("newStore: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	var count int
	if err := s.reader.QueryRowContext(t.Context(), "SELECT count(*) FROM logs").Scan(&count); err != nil {
		t.Fatalf("count logs: %v", err)
	}
	if got, want := count, 1; got != want {
		t.Errorf("count = %d, want %d", got, want)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("leftover stat error = %v, want os.ErrNotExist", err)
	}
}

func TestCommitFailureRetainsShard(t *testing.T) {
	s := newTestStore(t)
	sealed := s.active.Load().path
	if err := s.writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	var got error
	for i := range shardRecords {
		got = s.AppendLog("node1", testRecord(i))
	}
	if !errors.Is(got, ErrIngestShard) {
		t.Errorf("last AppendLog error = %v, want ErrIngestShard", got)
	}
	if _, err := os.Stat(sealed); err != nil {
		t.Errorf("retained shard stat: %v", err)
	}
	writer, err := openDB(s.root, 1)
	if err != nil {
		t.Fatalf("reopen writer: %v", err)
	}
	s.writer = writer
}

func TestRotationPanicsWhenCreatingShardFails(t *testing.T) {
	s := newTestStore(t)
	for i := range shardRecords - 1 {
		if err := s.AppendLog("node1", testRecord(i)); err != nil {
			t.Fatalf("AppendLog %d: %v", i, err)
		}
	}
	s.spoolDir = filepath.Join(t.TempDir(), "missing")
	defer func() {
		if got := recover(); got == nil {
			t.Errorf("AppendLog panic = nil, want non-nil")
		}
	}()
	if err := s.AppendLog("node1", testRecord(shardRecords-1)); err != nil {
		t.Errorf("AppendLog error = %v, want panic", err)
	}
}

func TestConcurrentAppendRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestStore(t)
		const (
			goroutines = 10
			each       = 100
		)
		for g := range goroutines {
			go func() {
				for i := range each {
					if err := s.AppendLog(fmt.Sprintf("node%d", g), testRecord(i)); err != nil {
						t.Errorf("AppendLog: %v", err)
						return
					}
				}
			}()
		}
		synctest.Wait()
		var count int
		if err := s.reader.QueryRowContext(t.Context(), "SELECT count(*) FROM logs").Scan(&count); err != nil {
			t.Fatalf("count logs: %v", err)
		}
		if got, want := count, goroutines*each; got != want {
			t.Errorf("count = %d, want %d", got, want)
		}
	})
}

func TestAppendDuringShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestStore(t)
		var accepted atomic.Int64
		started := make(chan struct{})
		go func() {
			for i := range 1000 {
				err := s.AppendLog("node1", testRecord(i))
				if errors.Is(err, ErrStoreClosed) {
					return
				}
				if err != nil {
					t.Errorf("AppendLog: %v", err)
					return
				}
				if accepted.Add(1) == 1 {
					close(started)
				}
			}
		}()
		<-started
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		synctest.Wait()

		db, err := openDB(s.root, 1)
		if err != nil {
			t.Fatalf("openDB: %v", err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Errorf("close db: %v", err)
			}
		})
		var count int64
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM logs").Scan(&count); err != nil {
			t.Fatalf("count logs: %v", err)
		}
		if got, want := count, accepted.Load(); got != want {
			t.Errorf("count = %d, want %d", got, want)
		}
	})
}

func TestAppendLogInvalidHost(t *testing.T) {
	s := newTestStore(t)
	if err := s.AppendLog("../../etc/evil", testRecord(1)); !errors.Is(err, ErrInvalidHost) {
		t.Errorf("AppendLog error = %v, want ErrInvalidHost", err)
	}
}

func TestPublishDebugRejectsOversize(t *testing.T) {
	s := newTestStore(t)
	err := s.PublishDebug(t.Context(), "0196f83f-0f7b-7cc7-9d5f-8f860fc73a20", strings.NewReader("too large"), 3)
	if !errors.Is(err, ErrDebugTooLarge) {
		t.Errorf("PublishDebug error = %v, want ErrDebugTooLarge", err)
	}
}

func TestPublishDebugAdvancement(t *testing.T) {
	s := newTestStore(t)
	publish := func(files map[string]string, want error) {
		t.Helper()
		archive := depositArchive(t, files)
		if err := s.PublishDebug(t.Context(), depositID, bytes.NewReader(archive), 1<<20); !errors.Is(err, want) {
			t.Errorf("PublishDebug error = %v, want %v", err, want)
		}
	}
	const main = "{\"seq\":5}\n{\"seq\":3}\n"
	publish(map[string]string{
		"session/main.jsonl":      main,
		"session/agents/one/data": "aaaa",
	}, nil)
	publish(map[string]string{
		"session/main.jsonl":      "{\"seq\":4}\n",
		"session/agents/one/data": "aaaaa",
	}, ErrDebugConflict)
	publish(map[string]string{
		"session/main.jsonl":            main,
		"session/agents/one/data":       "bbbb",
		"session/agents-other/one/data": "not agent bytes",
		"downloads/artifact":            "not agent bytes either",
	}, ErrDebugConflict)
	publish(map[string]string{
		"session/main.jsonl":      main,
		"session/agents/one/data": "a",
		"session/agents/two/data": "bbbb",
	}, nil)
	publish(map[string]string{
		"session/main.jsonl":      "{\"seq\":6}\n{\"seq\":2}\n",
		"session/agents/one/data": "a",
	}, nil)
}

func TestPublishDebugFailedUpload(t *testing.T) {
	s := newTestStore(t)
	original := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":1}\n"})
	if err := s.PublishDebug(t.Context(), depositID, bytes.NewReader(original), 1<<20); err != nil {
		t.Fatalf("first PublishDebug: %v", err)
	}
	incoming := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":2}\n"})
	r := io.MultiReader(bytes.NewReader(incoming), iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := s.PublishDebug(t.Context(), depositID, r, 1<<20); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("failed PublishDebug error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	stored, err := s.OpenDebug(depositID)
	if err != nil {
		t.Fatalf("OpenDebug: %v", err)
	}
	defer stored.Close()
	body, err := io.ReadAll(stored)
	if err != nil {
		t.Fatalf("read stored archive: %v", err)
	}
	if got, want := bytes.Equal(body, original), true; got != want {
		t.Errorf("stored archive equals original = %t, want %t", got, want)
	}
	entries, err := os.ReadDir(s.debugDir())
	if err != nil {
		t.Fatalf("read debug directory: %v", err)
	}
	if len(entries) != 2 || entries[0].Name() != depositID+".tar.gz" || entries[1].Name() != "deposits.jsonl" {
		t.Errorf("debug directory entries = %v, want only the current archive and log", entries)
	}
}

func TestPublishDebugConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestStore(t)
		var archives [][]byte
		for seq := 1; seq <= 8; seq++ {
			archives = append(archives, depositArchive(t, map[string]string{
				"session/main.jsonl": fmt.Sprintf("{\"seq\":%d}\n", seq),
			}))
		}
		results := make(chan error, len(archives))
		for _, archive := range archives {
			go func() {
				results <- s.PublishDebug(t.Context(), depositID, bytes.NewReader(archive), 1<<20)
			}()
		}
		for range archives {
			if err := <-results; err != nil && !errors.Is(err, ErrDebugConflict) {
				t.Errorf("concurrent PublishDebug error = %v, want nil or %v", err, ErrDebugConflict)
			}
		}
		file, err := s.OpenDebug(depositID)
		if err != nil {
			t.Fatalf("OpenDebug: %v", err)
		}
		defer file.Close()
		body, err := io.ReadAll(file)
		if err != nil {
			t.Fatalf("read archive: %v", err)
		}
		if got, want := bytes.Equal(body, archives[len(archives)-1]), true; got != want {
			t.Errorf("stored archive is highest sequence = %t, want %t", got, want)
		}
	})
}

func TestPublishDebugAssignsSequenceAtPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestStore(t)
		archive := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":5}\n"})
		r, w := io.Pipe()
		result := make(chan error, 1)
		go func() {
			result <- s.PublishDebug(t.Context(), depositID, r, 1<<20)
		}()
		defer w.Close()
		// The first request has transferred bytes
		// but has not completed validation.
		if _, err := w.Write(archive); err != nil {
			t.Fatal(err)
		}
		if err := s.PublishDebug(t.Context(), otherDepositID, bytes.NewReader(archive), 1<<20); err != nil {
			t.Fatalf("publish fast upload: %v", err)
		}
		page, err := s.listDebug(0, 100)
		if err != nil || len(page) != 1 || page[0].SessionID != otherDepositID || page[0].Seq != 1 {
			t.Errorf("during slow upload: %+v, %v; want only otherDepositID@1", page, err)
		}
		w.Close()
		if err := <-result; err != nil {
			t.Fatalf("publish slow upload: %v", err)
		}
		page, err = s.listDebug(1, 100)
		if err != nil || len(page) != 1 || page[0].SessionID != depositID || page[0].Seq != 2 {
			t.Errorf("after slow upload: %+v, %v; want only depositID@2", page, err)
		}
	})
}

func TestPublishDebugDuringClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestStore(t)
		archive := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":1}\n"})
		r, w := io.Pipe()
		defer w.Close()
		result := make(chan error, 1)
		go func() {
			result <- s.PublishDebug(t.Context(), depositID, r, 1<<20)
		}()
		if _, err := w.Write(archive); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		w.Close()
		if err := <-result; !errors.Is(err, ErrStoreClosed) {
			t.Errorf("upload finishing after Close = %v, want %v", err, ErrStoreClosed)
		}
		if entries, err := os.ReadDir(s.debugDir()); err != nil || len(entries) != 0 {
			t.Errorf("debug directory after Close = %v, %v; want empty", entries, err)
		}
	})
}

func TestDebugPublicationReopen(t *testing.T) {
	s := newTestStore(t)
	original := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":1}\n"})
	current := depositArchive(t, map[string]string{
		"session/main.jsonl":      "{\"seq\":2}\n",
		"session/agents/one/data": "abc",
	})
	if err := s.PublishDebug(t.Context(), depositID, bytes.NewReader(original), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishDebug(t.Context(), otherDepositID, bytes.NewReader(original), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishDebug(t.Context(), depositID, bytes.NewReader(current), 1<<20); err != nil {
		t.Fatal(err)
	}
	identical := bytes.Clone(current)
	identical[4] ^= 1 // gzip header mtime, not corpus contents
	if err := s.PublishDebug(t.Context(), depositID, bytes.NewReader(identical), 1<<20); err != nil {
		t.Fatalf("identical upload: %v", err)
	}
	before, err := s.listDebug(0, 100)
	if err != nil || len(before) != 2 || before[0].SessionID != otherDepositID || before[0].Seq != 2 || before[1].SessionID != depositID || before[1].Seq != 3 {
		t.Fatalf("before reopen = %+v, %v; want B@2 then A@3", before, err)
	}
	log, err := os.ReadFile(filepath.Join(s.debugDir(), "deposits.jsonl"))
	if err != nil || bytes.Count(log, []byte{'\n'}) != 3 {
		t.Fatalf("deposits.jsonl = %q, %v; want three records before closing", log, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := newStore(t.Context(), s.root, s.spoolDir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	page, err := reopened.listDebug(0, 100)
	if err != nil || !slices.Equal(before, page) {
		t.Errorf("after reopen = %+v, %v; want %+v", page, err, before)
	}
	file, _, err := reopened.openDebug(depositID, 3)
	if err != nil {
		t.Fatalf("open A@3 after reopen: %v", err)
	}
	defer file.Close()
	if got, err := io.ReadAll(file); err != nil || !bytes.Equal(got, current) {
		t.Errorf("archive after reopen: matches current = %t, err = %v", bytes.Equal(got, current), err)
	}
	stale := depositArchive(t, map[string]string{
		"session/main.jsonl":      "{\"seq\":2}\n",
		"session/agents/one/data": "ab",
	})
	if err := reopened.PublishDebug(t.Context(), depositID, bytes.NewReader(stale), 1<<20); !errors.Is(err, ErrDebugConflict) {
		t.Fatalf("non-advancing upload after reopen = %v, want %v", err, ErrDebugConflict)
	}
	if err := reopened.PublishDebug(t.Context(), otherDepositID, bytes.NewReader(current), 1<<20); err != nil {
		t.Fatalf("advance B after reopen: %v", err)
	}
	page, err = reopened.listDebug(3, 100)
	if err != nil || len(page) != 1 || page[0].SessionID != otherDepositID || page[0].Seq != 4 {
		t.Errorf("first publication after reopen = %+v, %v; want only B@4", page, err)
	}
}

func TestCanonicalRecordWire(t *testing.T) {
	const prefix = `{"time":"2025-01-01T00:00:00Z","level":"INFO","msg":"\u0061"`
	for _, test := range []struct {
		name  string
		body  string
		valid bool
	}{
		{"EscapedString", prefix + `}`, true},
		{"RepeatedSlogAttribute", prefix + `,"key":1,"key":2}`, true},
		{"LargeInteger", prefix + `,"id":9007199254740993}`, true},
		{"InternalWhitespace", prefix + `, "key":1}`, false},
		{"SecondDocument", prefix + `} {}`, false},
		{"InvalidUTF8", prefix + ",\"key\":\"\xff\"}", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseCanonicalRecord([]byte(test.body))
			if test.valid {
				if err != nil {
					t.Errorf("parseCanonicalRecord error = %v", err)
				}
			} else if !errors.Is(err, ErrInvalidRecord) {
				t.Errorf("parseCanonicalRecord error = %v, want %v", err, ErrInvalidRecord)
			}
		})
	}
}
