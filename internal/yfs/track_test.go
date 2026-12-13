package yfs

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"patel.codes/llm/internal/gerrit"
)

func TestTrackSource(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "d", "working")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create source: %v", err)
	}
	if _, _, err := trackSource(home, dir); !errors.Is(err, ErrNotEnrolled) {
		t.Errorf("unenrolled trackSource error = %v, want %v", err, ErrNotEnrolled)
	}
	d, err := openDisk(home)
	if err != nil {
		t.Fatalf("open disk: %v", err)
	}
	t.Cleanup(func() { d.close() })
	if err := d.save(&state{Policy: policy{Projects: map[string]string{"d/managed": "project"}}}); err != nil {
		t.Fatalf("save policy: %v", err)
	}
	for _, tc := range []struct {
		name, path string
		want       error
	}{
		{"Unmanaged", "d/working", nil},
		{"Root", "d", ErrConflict},
		{"Mapped", "d/managed", ErrConflict},
		{"ManagedDescendant", "d/managed/nested", ErrConflict},
		{"Unpublished", "scratch/working", ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := filepath.Join(home, tc.path)
			if err := os.MkdirAll(source, 0o755); err != nil {
				t.Fatalf("create source: %v", err)
			}
			name, fd, err := trackSource(home, source)
			if fd != nil {
				fd.Close()
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("trackSource error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && name != tc.path {
				t.Errorf("trackSource name = %q, want %q", name, tc.path)
			}
		})
	}
}

func TestTrackFirstCommit(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("create directory: %v", err)
		}
		if err := os.WriteFile(p, []byte(data), mode); err != nil {
			t.Fatalf("write source: %v", err)
		}
	}
	write(".gitignore", "ignored\n", 0o644)
	write("ignored", "bytes\x00", 0o644)
	write(`nested/run "me"`, "run\n", 0o755)
	write("nested/s/note", "nested file", 0o644)
	for _, name := range []string{".lake/cache", ".lake/.GIT/config", ".yfs-copy.swp", "bad\tname"} {
		write(name, "excluded", 0o644)
	}
	if err := os.Link(filepath.Join(dir, "ignored"), filepath.Join(dir, "hardlink")); err != nil {
		t.Fatalf("create hardlink: %v", err)
	}
	target := t.TempDir()
	if err := os.Mkdir(filepath.Join(target, ".git"), 0o755); err != nil {
		t.Fatalf("create marker outside source: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "symlink")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatalf("open source: %v", err)
	}
	defer f.Close()
	var stream strings.Builder
	if err := writeFirstCommit(t.Context(), &stream, "d/working", f, time.Unix(1, 0)); err != nil {
		t.Fatalf("write first commit: %v", err)
	}
	const prefix = "commit refs/heads/main\ncommitter Yah <bots@patel.codes> 1 +0000\ndata 15\nInitial commit\n\n"
	body, ok := strings.CutPrefix(stream.String(), prefix)
	if !ok {
		t.Fatalf("commit header missing in %q", stream.String())
	}
	for _, tc := range []struct {
		mode, path, data string
	}{
		{"100644", ".gitignore", "ignored\n"},
		{"100644", "ignored", "bytes\x00"},
		{"100644", "hardlink", "bytes\x00"},
		{"100755", `nested/run \"me\"`, "run\n"},
		{"100644", "nested/s/note", "nested file"},
	} {
		want := fmt.Sprintf("M %s inline \"%s\"\ndata %d\n%s\n", tc.mode, tc.path, len(tc.data), tc.data)
		if !strings.Contains(body, want) {
			t.Errorf("missing file command %q", want)
		}
		body = strings.Replace(body, want, "", 1)
	}
	if got, want := body, "\ndone\n"; got != want {
		t.Errorf("stream after removing file commands = %q, want %q", got, want)
	}
}

func TestTrackFirstCommitRejectsMarkers(t *testing.T) {
	for _, tc := range []struct {
		name, path string
	}{
		{"TopLevelGit", ".git"},
		{"ExcludedJJ", ".lake/build/.jj"},
		{"GitCaseVariant", "nested/.GIT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, tc.path), 0o755); err != nil {
				t.Fatal(err)
			}
			source, err := os.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			err = writeFirstCommit(t.Context(), io.Discard, "d/working", source, time.Unix(1, 0))
			if !errors.Is(err, gerrit.ErrRepository) || !strings.Contains(fmt.Sprint(err), fmt.Sprintf("%q", tc.path)) {
				t.Errorf("writeFirstCommit error = %v, want %v with path %q", err, gerrit.ErrRepository, tc.path)
			}
		})
	}
}

func TestTrackAgentNamespacedProject(t *testing.T) {
	home := t.TempDir()
	d, err := openDisk(home)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if err := d.save(&state{Node: "sandbox"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "d", "working")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Query().Get("project"), "agent/tools/demo"; got != want {
			t.Errorf("project = %q, want %q", got, want)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	status, err := (replicaTestPeers{}).Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	project, err := TrackAgent(t.Context(), server.Client(), status, home, dir, "tools/demo")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := project, "agent/tools/demo"; got != want {
		t.Errorf("project: got %q, want %q", got, want)
	}
}

func TestSendTrack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"Confirmed", http.StatusNoContent},
		{"Rejected", http.StatusConflict},
		{"NotConfirmed", http.StatusOK},
		{"LostResponse", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				project      = "agent/tools/demo"
				name, bundle = "d/space & quote", "bundle bytes"
			)
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got, want := r.Method+" "+r.URL.Path, "POST /yfs/v1/track"; got != want {
					t.Errorf("request = %q, want %q", got, want)
				}
				if got, want := r.URL.Query().Get("path"), name; got != want {
					t.Errorf("path = %q, want %q", got, want)
				}
				if got, want := r.URL.Query().Get("project"), project; got != want {
					t.Errorf("project = %q, want %q", got, want)
				}
				if data, err := io.ReadAll(r.Body); err != nil || string(data) != bundle {
					t.Errorf("body = %q, %v, want %q, nil", data, err, bundle)
				}
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(tc.status)
			}))
			err := sendTrack(t.Context(), server.Client(), server.URL+"/yfs/v1/", name, project, strings.NewReader(bundle), int64(len(bundle)))
			if got, want := err == nil, tc.status == http.StatusNoContent; got != want {
				t.Errorf("sendTrack error = %v, want confirmed: %t", err, want)
			}
		})
	}
}
