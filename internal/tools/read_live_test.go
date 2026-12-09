package tools

import (
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"golang.org/x/sys/unix"
)

func TestReadNullableSelectors(t *testing.T) {
	path := seedLines(t, 3)
	tests := []struct {
		name string
		body map[string]any
		want string
	}{
		{name: "Default", body: map[string]any{"path": path, "line": nil, "d": nil}, want: `line1
line2
line3
`},
		{name: "PathOnly", body: map[string]any{"path": path}, want: `line1
line2
line3
`},
		{
			name: "Range",
			body: map[string]any{"path": path, "line": 2, "d": 0},
			want: "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res := runReadInputTest(t, test.body)
			if res.Error != nil {
				t.Fatalf("read: %v", res.Error)
			}
			if got, want := res.Output, test.want; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestReadRange(t *testing.T) {
	path := seedLines(t, 10)
	tests := []struct {
		name    string
		line, d int
		want    string
	}{
		{"ClampPastEOF", 9, 100, "line9\nline10\n"},
		{"Count", 3, 3, "line3\nline4\nline5\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res := runReadRangeTest(t, path, test.line, test.d)
			if res.Error != nil {
				t.Fatalf("unexpected error: %v", res.Error)
			}
			if got, want := res.Output, test.want; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestReadLinePastEOF(t *testing.T) {
	res := runReadRangeTest(t, seedLines(t, 10), 11, 5)
	if !errors.Is(res.Error, errReadLineOutOfRange) {
		t.Errorf("got %v, want %v", res.Error, errReadLineOutOfRange)
	}
}

func TestReadNoTrailingNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	const body = "a\nb"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("seed write: %v", err)
	}
	t.Run("Default", func(t *testing.T) {
		res := runReadTest(t, path)
		if res.Error != nil {
			t.Fatalf("unexpected error: %v", res.Error)
		}
		if got := res.Output; got != body {
			t.Errorf("got %q, want %q", got, body)
		}
	})
	t.Run("Range", func(t *testing.T) {
		res := runReadRangeTest(t, path, 2, 1)
		if res.Error != nil {
			t.Fatalf("unexpected error: %v", res.Error)
		}
		if got, want := res.Output, "b"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

func TestReadEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("seed write: %v", err)
	}
	res := runReadTest(t, path)
	if res.Error != nil {
		t.Fatalf("unexpected error: %v", res.Error)
	}
	if res.Output != "" {
		t.Errorf("got %q, want empty output", res.Output)
	}
}

func TestReadMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nope.txt")
	res := runReadTest(t, path)
	if !errors.Is(res.Error, errFileNotExist) {
		t.Errorf("got %v, want %v", res.Error, errFileNotExist)
	}
}

func TestOversizedRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.txt")
	if err := os.WriteFile(path, []byte("seen\nhidden\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	input, err := json.Marshal(map[string]any{"path": path})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := ReadTool().RunWithOutputLimit(testContext(t), input, 1, 0, nil)
	if !errors.Is(result.Error, ErrReadOutputTooLarge) {
		t.Errorf("error = %v, want %v", result.Error, ErrReadOutputTooLarge)
	}
}

func TestReadLineValidationSentinels(t *testing.T) {
	path := seedLines(t, 2)
	tests := []struct {
		name string
		body map[string]any
		want error
	}{
		{
			name: "Line",
			body: map[string]any{"path": path, "line": 0, "d": 1},
			want: errReadLineInvalid,
		},
		{
			name: "NegativeD",
			body: map[string]any{"path": path, "line": 1, "d": -1},
			want: errReadDInvalid,
		},
		{
			name: "MissingD",
			body: map[string]any{"path": path, "line": 1},
			want: errReadLineRequiresD,
		},
		{
			name: "MissingLine",
			body: map[string]any{"path": path, "d": 1},
			want: errReadDRequiresLine,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(test.body)
			if err != nil {
				t.Fatalf("marshal read: %v", err)
			}
			res := ReadTool().Run(testContext(t), raw)
			if !errors.Is(res.Error, test.want) {
				t.Errorf("got %v, want %v", res.Error, test.want)
			}
		})
	}
}

func TestMutationsSerializeBeforeFilesystemRead(t *testing.T) {
	path := seedFile(t, "one\n")
	canonical := canonicalPath(path)
	input, err := json.Marshal(literalEditInput{Path: path, Edits: []literalEdit{{Old: "ONE", New: "two"}}})
	if err != nil {
		t.Fatalf("marshal edit: %v", err)
	}
	scope := NewScope(filepath.Dir(path))
	tool := EditTool()
	synctest.Test(t, func(t *testing.T) {
		ctx := WithScope(t.Context(), scope)
		unlock, err := harnessPathLocks.lock(t.Context(), canonical)
		if err != nil {
			t.Fatalf("lock path: %v", err)
		}
		defer func() {
			if unlock != nil {
				unlock()
			}
		}()
		result := make(chan Result, 1)
		go func() { result <- tool.Run(ctx, input) }()
		synctest.Wait()
		select {
		case res := <-result:
			t.Fatalf("edit completed while path locked: %v", res.Error)
		default:
		}
		if err := os.WriteFile(path, []byte("ONE\n"), 0o600); err != nil {
			t.Fatalf("rewrite: %v", err)
		}
		unlock()
		unlock = nil
		if res := <-result; res.Error != nil {
			t.Errorf("edit error = %v, want nil", res.Error)
		}
	})
	if got, want := readBack(t, path), "two\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestEditHoldsPathLockThroughWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file.txt")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("create FIFO: %v", err)
	}
	canonical := canonicalPath(path)
	ctx := WithScope(t.Context(), NewScope(filepath.Dir(path)))
	output := strings.Repeat("x", 1<<20)
	input := mustJSON(t, literalEditInput{Path: path, Edits: []literalEdit{{Old: "one\n", New: output}}})
	edited := make(chan Result, 1)
	go func() { edited <- EditTool().Run(ctx, input) }()

	seed, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open FIFO seed: %v", err)
	}
	if _, err := io.WriteString(seed, "one\n"); err != nil {
		seed.Close()
		t.Fatalf("seed FIFO: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close FIFO seed: %v", err)
	}

	reader, err := os.Open(path)
	if err != nil {
		t.Fatalf("open FIFO output: %v", err)
	}
	defer reader.Close()
	var written chan Result
	defer func() {
		if _, err := io.Copy(io.Discard, reader); err != nil {
			t.Errorf("drain FIFO: %v", err)
		}
		if res := <-edited; res.Error != nil {
			t.Errorf("edit error = %v, want nil", res.Error)
		}
		if written != nil {
			if res := <-written; res.Error != nil {
				t.Errorf("write error = %v, want nil", res.Error)
			}
		}
	}()
	capacity, err := unix.FcntlInt(reader.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		t.Fatalf("FIFO capacity: %v", err)
	}
	if len(output) <= capacity+1 {
		t.Fatalf("output bytes = %d, want more than FIFO capacity + 1 (%d)", len(output), capacity+1)
	}
	first := make([]byte, 1)
	if _, err := io.ReadFull(reader, first); err != nil {
		t.Fatalf("read FIFO output: %v", err)
	}
	if got, want := string(first), "x"; got != want {
		t.Fatalf("first output byte = %q, want %q", got, want)
	}

	// Reading output proves os.WriteFile has
	// started; the undrained FIFO prevents
	// completion.
	harnessPathLocks.mu.Lock()
	entry := harnessPathLocks.locks[canonical]
	refs, tokens := 0, 0
	if entry != nil {
		refs, tokens = entry.refs, len(entry.token)
	}
	harnessPathLocks.mu.Unlock()
	if refs != 1 || tokens != 0 {
		t.Errorf("live edit lease = %d references, %d tokens, want 1 reference, 0 tokens", refs, tokens)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove FIFO pathname: %v", err)
	}
	if err := os.WriteFile(path, []byte("replacement seed"), 0o600); err != nil {
		t.Fatalf("replace FIFO pathname: %v", err)
	}
	writeInput := mustJSON(t, writeInput{Path: path, Content: "competing write"})
	written = make(chan Result, 1)
	go func() { written <- WriteTool().Run(ctx, writeInput) }()
	if rest, err := io.ReadAll(reader); err != nil {
		t.Fatalf("read remaining output: %v", err)
	} else if got, want := string(first)+string(rest), output; got != want {
		t.Errorf("FIFO output bytes = %d, want %d matching bytes", len(got), len(want))
	}
	if res := <-written; res.Error != nil {
		t.Errorf("write error = %v, want nil", res.Error)
	}
	written = nil
	if got, want := readBack(t, path), "competing write"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestCanonicalAliasesSharePathLock(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	alias := filepath.Join(dir, "alias")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	realPath := canonicalPath(filepath.Join(real, "file.txt"))
	aliasPath := canonicalPath(filepath.Join(alias, "file.txt"))
	if realPath != aliasPath {
		t.Fatalf("canonical paths = %q and %q, want equal", realPath, aliasPath)
	}
	synctest.Test(t, func(t *testing.T) {
		locks := &pathLockSet{locks: make(map[string]*pathLock)}
		unlock, err := locks.lock(t.Context(), realPath)
		if err != nil {
			t.Fatalf("first lock: %v", err)
		}
		acquired := make(chan func(), 1)
		go func() {
			nextUnlock, lockErr := locks.lock(t.Context(), aliasPath)
			if lockErr == nil {
				acquired <- nextUnlock
			}
		}()
		synctest.Wait()
		locks.mu.Lock()
		refs := locks.locks[realPath].refs
		locks.mu.Unlock()
		if refs != 2 {
			unlock()
			t.Fatalf("lock references = %d, want 2", refs)
		}
		select {
		case nextUnlock := <-acquired:
			nextUnlock()
			unlock()
			t.Errorf("alias lock acquired while canonical path was locked")
		default:
		}
		unlock()
		nextUnlock := <-acquired
		nextUnlock()
	})
}
