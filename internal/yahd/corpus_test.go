package yahd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/store"
)

func TestSweepCorpora(t *testing.T) {
	// SHA-256 of the compact path-ordered file list for the fixture journal and
	// its empty yah.lock, calculated independently of debug packaging.
	const etag = `"663b4b93e4fe0126a19540d2997b8e3ef9ed236a8f8acc07f8214d44ae13d179"`
	for _, test := range []struct {
		name string
		head int
		etag string
		post int
		fail bool
	}{
		{
			name: "Absent",
			head: http.StatusNotFound,
			post: http.StatusNoContent,
		},
		{
			name: "Identical",
			head: http.StatusOK,
			etag: etag,
		},
		{
			name: "Changed",
			head: http.StatusOK,
			etag: `"0000000000000000000000000000000000000000000000000000000000000000"`,
			post: http.StatusNoContent,
		},
		{
			name: "PresenceFailed",
			head: http.StatusServiceUnavailable,
			fail: true,
		},
		{
			name: "UploadFailed",
			head: http.StatusNotFound,
			post: http.StatusConflict,
			fail: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			paths, id, dir := sweepFixture(t)
			busy := writeSweepSession(t, paths.Sessions, "0196f83f-0f7b-7cc7-9d5f-8f860fc73a19")
			lock, err := os.OpenFile(filepath.Join(busy, "yah.lock"), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("open busy session lock: %v", err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatalf("hold busy session: %v", err)
			}

			var (
				mu      sync.Mutex
				methods []string
			)
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got, want := r.URL.Path, "/debug/"+id+".tar.gz"; got != want {
					t.Errorf("requested path = %q, want %q", got, want)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if err := store.WithIdleSession(dir, func() error {
					t.Errorf("session lock available during %s", r.Method)
					return nil
				}); err != nil {
					t.Errorf("probe session lock during %s: %v", r.Method, err)
				}
				mu.Lock()
				methods = append(methods, r.Method)
				mu.Unlock()
				switch r.Method {
				case http.MethodHead:
					w.Header().Set("ETag", test.etag)
					w.WriteHeader(test.head)
				case http.MethodPost:
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Errorf("consume upload: %v", err)
					}
					if test.post != 0 {
						w.WriteHeader(test.post)
						return
					}
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			if err := sweepCorpora(t.Context(), server.Client(), server.URL+"/debug", paths); (err != nil) != test.fail {
				t.Errorf("sweep error = %v, want failure %t", err, test.fail)
			}
			server.Close()
			want := []string{http.MethodHead}
			if test.post != 0 {
				want = append(want, http.MethodPost)
			}
			if !slices.Equal(methods, want) {
				t.Errorf("methods = %v, want %v", methods, want)
			}
			checkSweepReleased(t, dir)
		})
	}
}

func TestSweepCorporaCanceledUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		paths, _, dir := sweepFixture(t)
		consumed := make(chan struct{})
		release := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Errorf("consume upload: %v", err)
				return
			}
			close(consumed)
			<-release
		}))
		var sweepErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			sweepErr = sweepCorpora(ctx, server.Client(), server.URL+"/debug", paths)
		}()
		defer func() {
			cancel()
			close(release)
			<-done
		}()
		select {
		case <-consumed:
		case <-done:
			t.Fatalf("sweep returned before upload consumption: %v", sweepErr)
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
			if !errors.Is(sweepErr, context.Canceled) {
				t.Errorf("sweep error = %v, want canceled", sweepErr)
			}
			checkSweepReleased(t, dir)
		default:
			t.Error("sweep still running after cancellation with remote handler blocked")
		}
	})
}

func sweepFixture(t *testing.T) (debug.CorpusPaths, string, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(root, "staging"))
	paths := debug.CorpusPaths{
		Sessions:  filepath.Join(root, "sessions"),
		Downloads: filepath.Join(root, "downloads"),
	}
	const id = "0196f83f-0f7b-7cc7-9d5f-8f860fc73a20"
	return paths, id, writeSweepSession(t, paths.Sessions, id)
}

func writeSweepSession(t *testing.T, root, id string) string {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.jsonl"), []byte("{\"seq\":1}\n"), 0o600); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	return dir
}

func checkSweepReleased(t *testing.T, dir string) {
	t.Helper()
	acquired := false
	if err := store.WithIdleSession(dir, func() error {
		acquired = true
		return nil
	}); err != nil {
		t.Errorf("probe session lock after sweep: %v", err)
	} else if !acquired {
		t.Error("session lock still held after sweep")
	}
}
