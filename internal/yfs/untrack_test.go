package yfs

import (
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"patel.codes/llm/internal/yfspath"
)

const untrackSession = "01900000-0000-7000-8000-000000000001"

func untrackReplica(t *testing.T, projects map[string]string) *Replica {
	t.Helper()
	d, err := openDisk(t.TempDir())
	if err != nil {
		t.Fatalf("open disk: %v", err)
	}
	s := state{
		Node: "sandbox",
		Policy: policy{
			Epoch:    "epoch",
			Projects: projects,
		},
		Files: make(map[string]record),
	}
	if err := d.save(&s); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	t.Cleanup(func() { d.close() })
	return &Replica{
		disk:     d,
		peers:    replicaTestPeers{},
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		state:    s,
		cache:    make(map[string]cached),
		reported: make(map[string]bool),
	}
}

func untrackWrite(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatalf("make parent of %s: %v", name, err)
	}
	if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func untrackWantAbsent(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s inspection = %v, want absent", name, err)
	}
}

func untrackWantFile(t *testing.T, name, want string) {
	t.Helper()
	got, err := os.ReadFile(name)
	if err != nil || string(got) != want {
		t.Errorf("%s = %q, %v; want %q", name, got, err, want)
	}
}

func untrackWorkspace(t *testing.T, home, session, name, repo string, relative bool) string {
	t.Helper()
	workspace := filepath.Join(home, ".yah", "jj", session, "workspaces", name)
	marker := filepath.Join(workspace, ".jj", "repo")
	if relative {
		var err error
		repo, err = filepath.Rel(filepath.Dir(marker), repo)
		if err != nil {
			t.Fatalf("relative marker: %v", err)
		}
	}
	untrackWrite(t, marker, repo)
	untrackWrite(t, filepath.Join(workspace, "edit"), "unproposed")
	untrackWrite(t, filepath.Join(home, ".yah", "jj", session, ".reap", name), "")
	return workspace
}

func TestUntrackBeforeScan(t *testing.T) {
	const removed = "a/only/drop"
	r := untrackReplica(t, map[string]string{removed: "go", "b/keep": "go"})
	home := r.disk.home.Name()
	repo := workspaceStore(home, filepath.Join(home, removed))
	keepRepo := workspaceStore(home, filepath.Join(home, "b/keep"))
	index := filepath.Join(home, ".yfs", "projections", filepath.Base(repo))
	policyFile := filepath.Join(home, yfspath.PolicyFile(filepath.Join(home, removed)))
	for _, name := range []string{
		filepath.Join(home, removed, ".ignored", "file"),
		filepath.Join(repo, ".jj", "repo", "data"),
		filepath.Join(index, "index"),
		filepath.Join(keepRepo, ".jj", "repo", "data"),
		filepath.Join(home, "b/keep/file"),
		filepath.Join(home, "a/unrelated"),
		policyFile,
	} {
		untrackWrite(t, name, "preserved")
	}
	var removedWorkspaces []string
	for i, session := range []string{untrackSession, "01900000-0000-7000-8000-000000000002"} {
		removedWorkspaces = append(removedWorkspaces, untrackWorkspace(t, home, session, "doomed", filepath.Join(repo, ".jj", "repo"), i == 1))
	}
	other := untrackWorkspace(t, home, untrackSession, "other", filepath.Join(keepRepo, ".jj", "repo"), false)
	p := policy{Epoch: "epoch", Projects: map[string]string{"b/keep": "go"}}
	var uploads []string
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/yfs/v1/policy":
			_ = json.MarshalWrite(w, p)
		case "/yfs/v1/snapshot":
			untrackWantAbsent(t, filepath.Join(home, removed))
			untrackWantAbsent(t, repo)
			_ = json.MarshalWrite(w, page{Cursor: "epoch:0"})
		case "/yfs/v1/file":
			uploads = append(uploads, req.URL.Query().Get("path"))
			_, _ = io.Copy(io.Discard, req.Body)
			_, _ = io.WriteString(w, `{"seq":1}`)
		default:
			t.Errorf("unexpected request: %s", req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	r.client = server.Client()
	if err := r.Sync(t.Context()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	for _, name := range append(removedWorkspaces, filepath.Join(home, "a/only"), repo, index) {
		untrackWantAbsent(t, name)
	}
	for _, workspace := range removedWorkspaces {
		session := filepath.Base(filepath.Dir(filepath.Dir(workspace)))
		untrackWantAbsent(t, filepath.Join(home, ".yah", "jj", session, ".reap", "doomed"))
	}
	untrackWantFile(t, filepath.Join(other, "edit"), "unproposed")
	for _, name := range []string{policyFile, filepath.Join(keepRepo, ".jj/repo/data"), filepath.Join(home, "b/keep/file"), filepath.Join(home, "a/unrelated")} {
		untrackWantFile(t, name, "preserved")
	}
	for _, name := range uploads {
		if strings.HasPrefix(name, removed+"/") {
			t.Errorf("retired projection uploaded: %s", name)
		}
	}
	if got := len(uploads); got != 2 {
		t.Errorf("uploads = %v, want unrelated file and keyed policy", uploads)
	}
}

func TestUntrackRetriesFromSavedMap(t *testing.T) {
	old := map[string]string{"a/drop": "drop", "a/keep": "keep"}
	r := untrackReplica(t, old)
	home := r.disk.home.Name()
	workspaces := filepath.Join(home, ".yah/jj", untrackSession, "workspaces")
	untrackWrite(t, workspaces, "not a directory")
	file := filepath.Join(home, "a/drop/file")
	untrackWrite(t, file, "projection")
	p := policy{Epoch: "epoch", Projects: map[string]string{"a/keep": "keep"}}
	if err := r.reconcileMappings(p, nil); err == nil {
		t.Fatal("cleanup with unreadable workspaces succeeded")
	}
	var saved state
	if err := r.disk.load(&saved); err != nil || !maps.Equal(saved.Policy.Projects, old) {
		t.Fatalf("saved map after failure = %v, %v; want %v", saved.Policy.Projects, err, old)
	}
	if err := os.Remove(workspaces); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileMappings(p, nil); err != nil {
		t.Fatalf("retry cleanup: %v", err)
	}
	untrackWantAbsent(t, file)
}

func TestUntrackRefusesEmptyMap(t *testing.T) {
	r := untrackReplica(t, map[string]string{"a/project": "project"})
	file := filepath.Join(r.disk.home.Name(), "a/project/file")
	untrackWrite(t, file, "projection")
	var log strings.Builder
	r.logger = slog.New(slog.NewTextHandler(&log, nil))
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/yfs/v1/policy" {
			t.Errorf("request after empty map: %s", req.URL.Path)
		}
		_, _ = io.WriteString(w, `{"epoch":"epoch","projects":{}}`)
	}))
	r.client = server.Client()
	if err := r.Sync(t.Context()); err == nil || !strings.Contains(log.String(), "level=ERROR") {
		t.Errorf("sync with empty map = %v, log = %q; want logged error", err, log.String())
	}
	untrackWantFile(t, file, "projection")
}

func TestUntrackRequiresCompletePolicy(t *testing.T) {
	for _, body := range []string{`{"epoch":"epoch"}`, `{"projects":{}}`} {
		t.Run(body, func(t *testing.T) {
			r := untrackReplica(t, map[string]string{"a/drop": "go"})
			file := filepath.Join(r.disk.home.Name(), "a/drop/file")
			untrackWrite(t, file, "projection")
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/yfs/v1/policy" {
					t.Errorf("incomplete policy allowed request: %s", req.URL.Path)
				}
				_, _ = io.WriteString(w, body)
			}))
			r.client = server.Client()
			if err := r.Sync(t.Context()); !errors.Is(err, ErrProtocol) {
				t.Errorf("incomplete policy reconciliation = %v, want protocol error", err)
			}
			untrackWantFile(t, file, "projection")
		})
	}
}

func TestUnmapProjectClient(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/yfs/v1/gerrit" || r.URL.Query().Get("path") != "a/repo" {
			t.Errorf("request = %s %s, want exact trusted removal", r.Method, r.URL)
		}
		_, _ = io.WriteString(w, "team/project\n")
	}))
	got, err := UnmapProject(t.Context(), server.Client(), server.URL+"/yfs/v1/", "a/repo")
	if err != nil || got != "team/project" {
		t.Errorf("UnmapProject = %q, %v; want team/project", got, err)
	}
}
