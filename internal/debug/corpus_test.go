package debug

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const testSessionID = "0196f83f-0f7b-7cc7-9d5f-8f860fc73a20"

func TestPostCorpusCurrentSessionDownloadsManifest(t *testing.T) {
	root := t.TempDir()
	sessions := filepath.Join(root, "sessions")
	downloads := filepath.Join(root, "downloads")
	files := map[string]string{
		filepath.Join(sessions, testSessionID, "main.jsonl"):         "session bytes",
		filepath.Join(sessions, testSessionID, "btw", "aside.jsonl"): "private",
		filepath.Join(downloads, testSessionID, "artifact<&>.txt"):   "download bytes",
		filepath.Join(sessions, "stale", "old.jsonl"):                "stale",
		filepath.Join(downloads, "stale", "old.txt"):                 "stale",
		filepath.Join(root, "config.json"):                           "config",
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %q: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %q: %v", path, err)
		}
	}

	entries := make(map[string][]byte)
	handler := &corpusCaptureHandler{t: t, entries: entries}
	srv := httptest.NewTestServer(t, handler)

	url, err := PostCorpus(t.Context(), srv.Client(), srv.URL+"/debug", testSessionID, CorpusPaths{Sessions: sessions, Downloads: downloads})
	if err != nil {
		t.Fatalf("PostCorpus: %v", err)
	}
	if got, want := url, srv.URL+"/debug/"+testSessionID+".tar.gz"; got != want {
		t.Errorf("url = %q, want %q", got, want)
	}
	if got, want := string(entries["session/main.jsonl"]), "session bytes"; got != want {
		t.Errorf("session = %q, want %q", got, want)
	}
	if got, want := string(entries["downloads/artifact<&>.txt"]), "download bytes"; got != want {
		t.Errorf("download = %q, want %q", got, want)
	}
	if got, want := string(entries["session/btw/aside.jsonl"]), "private"; got != want {
		t.Errorf("side question = %q, want %q", got, want)
	}
	if _, got := entries["session/stale/old.jsonl"]; got {
		t.Errorf("stale session present = %t, want %t", got, false)
	}
	if _, got := entries["downloads/stale/old.txt"]; got {
		t.Errorf("stale download present = %t, want %t", got, false)
	}
	if _, got := entries["config.json"]; got {
		t.Errorf("top-level config present = %t, want %t", got, false)
	}
	wantManifest := `{
  "format": "yanalyze-manifest",
  "version": 1,
  "files": [
    {
      "path": "downloads/artifact<&>.txt",
      "size": 14,
      "sha256": "938ddacda7bef74499ab2db1e009d235c61b88c598789d7deebb03b4c0a64d94"
    },
    {
      "path": "session/btw/aside.jsonl",
      "size": 7,
      "sha256": "715dc8493c36579a5b116995100f635e3572fdf8703e708ef1a08d943b36774e"
    },
    {
      "path": "session/main.jsonl",
      "size": 13,
      "sha256": "684fb75d2bbb222654f9136c1b27bbf307a59c79d31078084c37fa6d18e38e7d"
    }
  ]
}
`
	if got := string(entries["MANIFEST.json"]); got != wantManifest {
		t.Errorf("manifest = %q, want %q", got, wantManifest)
	}
}

type corpusCaptureHandler struct {
	t       *testing.T
	entries map[string][]byte
}

func (h *corpusCaptureHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if got, want := r.URL.Path, "/debug/"+testSessionID+".tar.gz"; got != want {
		h.t.Errorf("path = %q, want %q", got, want)
	}
	gr, err := gzip.NewReader(r.Body)
	if err != nil {
		h.t.Errorf("gzip reader: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	tr := tar.NewReader(gr)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			h.t.Errorf("tar next: %v", err)
			return
		}
		if header.Typeflag == tar.TypeReg {
			h.entries[header.Name], err = io.ReadAll(tr)
			if err != nil {
				h.t.Errorf("read %q: %v", header.Name, err)
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
func TestPostCorpusWaitsForArchiveWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		session := filepath.Join(root, "sessions", testSessionID)
		if err := os.MkdirAll(session, 0o700); err != nil {
			t.Fatalf("mkdir session: %v", err)
		}
		if err := os.WriteFile(filepath.Join(session, "main.jsonl"), []byte("session"), 0o600); err != nil {
			t.Fatalf("write session: %v", err)
		}
		transport := newEarlyResponseTransport()
		client := &http.Client{Transport: transport}
		done := make(chan error, 1)
		t.Setenv("TMPDIR", filepath.Join(root, "destination"))
		go func() {
			_, err := PostCorpus(t.Context(), client, "http://corpus.test", testSessionID, CorpusPaths{
				Sessions: filepath.Join(root, "sessions"),
			})
			done <- err
		}()
		<-transport.returned
		synctest.Wait()
		var postErr error
		completed := false
		select {
		case postErr = <-done:
			completed = true
		default:
		}
		if got, want := completed, true; got != want {
			t.Errorf("PostCorpus completed = %t, want %t", got, want)
		}
		close(transport.release)
		drain := <-transport.drained
		if got, want := drain.bytes, int64(0); got != want {
			t.Errorf("body bytes after PostCorpus returned = %d, want %d", got, want)
		}
		if !errors.Is(drain.err, io.ErrClosedPipe) {
			t.Errorf("body drain error = %v, want io.ErrClosedPipe", drain.err)
		}
		if !errors.Is(postErr, io.ErrClosedPipe) {
			t.Errorf("PostCorpus error = %v, want io.ErrClosedPipe", postErr)
		}
	})
}

type bodyDrainResult struct {
	bytes int64
	err   error
}

type earlyResponseTransport struct { //yah:exempt testtransport: returns before upload consumption to witness pipe cleanup and writer completion
	returned chan struct{}
	release  chan struct{}
	drained  chan bodyDrainResult
}

func newEarlyResponseTransport() *earlyResponseTransport {
	return &earlyResponseTransport{
		returned: make(chan struct{}),
		release:  make(chan struct{}),
		drained:  make(chan bodyDrainResult, 1),
	}
}

func (t *earlyResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	close(t.returned)
	go func() {
		<-t.release
		bytes, copyErr := io.Copy(io.Discard, req.Body)
		t.drained <- bodyDrainResult{bytes: bytes, err: errors.Join(copyErr, req.Body.Close())}
	}()
	return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func reportingCorpusPaths(t *testing.T) CorpusPaths {
	t.Helper()
	root := t.TempDir()
	sessions := filepath.Join(root, "sessions")
	session := filepath.Join(sessions, testSessionID)
	if err := os.MkdirAll(session, 0o700); err != nil {
		t.Fatalf("mkdir session: %v", err)
	}
	if err := os.WriteFile(filepath.Join(session, "main.jsonl"), []byte("session"), 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}
	t.Setenv("TMPDIR", filepath.Join(root, "staging"))
	return CorpusPaths{Sessions: sessions}
}

func TestPostCorpusRedirects(t *testing.T) {
	paths := reportingCorpusPaths(t)
	testReportingRedirects(t, func(ctx context.Context, client *http.Client, address string) error {
		_, err := PostCorpus(ctx, client, address, testSessionID, paths)
		return err
	})
}

func TestPostCorpusDeadlines(t *testing.T) {
	paths := reportingCorpusPaths(t)
	for _, phase := range []string{"Headers", "Drain"} {
		t.Run(phase, func(t *testing.T) {
			testReportingDeadline(t, phase, func(ctx context.Context, client *http.Client, address string) error {
				_, err := PostCorpus(ctx, client, address, testSessionID, paths)
				return err
			})
		})
	}
}

func TestPostCorpusUploadDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		paths := reportingCorpusPaths(t)
		client := NewReportingHTTPClient()
		client.Transport = &blockedCorpusUpload{}
		ctx, cancel := context.WithTimeout(t.Context(), 31*time.Second)
		defer cancel()
		start := time.Now()
		_, err := PostCorpus(ctx, client, "http://corpus.test", testSessionID, paths)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("upload error = %v, want %v", err, context.DeadlineExceeded)
		}
		if got, want := time.Since(start), 30*time.Second; got != want {
			t.Errorf("elapsed = %v, want %v", got, want)
		}
		entries, err := os.ReadDir(filepath.Join(os.TempDir(), "yanalyze"))
		if err != nil {
			t.Fatalf("read staging parent: %v", err)
		}
		if got, want := len(entries), 0; got != want {
			t.Errorf("staging directories = %d, want %d", got, want)
		}
	})
}

type blockedCorpusUpload struct{} //yah:exempt testtransport: stalls request-body consumption until the upload deadline to witness staging cleanup

func (*blockedCorpusUpload) RoundTrip(req *http.Request) (*http.Response, error) {
	var first [1]byte
	if _, err := io.ReadFull(req.Body, first[:]); err != nil {
		return nil, err
	}
	<-req.Context().Done()
	return nil, errors.Join(req.Context().Err(), req.Body.Close())
}
