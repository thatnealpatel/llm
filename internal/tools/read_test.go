package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

func runReadTest(t *testing.T, path string) Result {
	t.Helper()
	return runReadInputTest(t, map[string]any{"path": path, "line": nil, "d": nil})
}

func runReadRangeTest(t *testing.T, path string, line, d int) Result {
	t.Helper()
	return runReadInputTest(t, map[string]any{"path": path, "line": line, "d": d})
}

func runReadInputTest(t *testing.T, body map[string]any) Result {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return ReadTool().Run(testContext(t), raw)
}

func seedLines(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line%d\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("seed write: %v", err)
	}
	return path
}

func TestReadMalformedJSON(t *testing.T) {
	res := ReadTool().Run(testContext(t), jsontext.Value(`{"path": `))
	if !errors.Is(res.Error, errInvalidInput) {
		t.Errorf("got %v, want %v", res.Error, errInvalidInput)
	}
}

func TestReadEmptyPath(t *testing.T) {
	res := runReadTest(t, "")
	if !errors.Is(res.Error, errReadPathEmpty) {
		t.Errorf("got %v, want %v", res.Error, errReadPathEmpty)
	}
}

func TestPathLockSetLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := &pathLockSet{locks: make(map[string]*pathLock)}
		unlock, err := locks.lock(t.Context(), "same")
		if err != nil {
			t.Fatalf("lock holder: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		waiting := make(chan error, 1)
		go func() {
			_, err := locks.lock(ctx, "same")
			waiting <- err
		}()
		synctest.Wait()

		otherUnlock, err := locks.lock(t.Context(), "other")
		if err != nil {
			t.Fatalf("lock independent path: %v", err)
		}
		otherUnlock()
		cancel()
		if got, want := <-waiting, context.Canceled; !errors.Is(got, want) {
			t.Errorf("waiting lock error = %v, want %v", got, want)
		}
		unlock()

		locks.mu.Lock()
		got := len(locks.locks)
		locks.mu.Unlock()
		if got != 0 {
			t.Errorf("retained locks = %d, want 0", got)
		}
	})
}
