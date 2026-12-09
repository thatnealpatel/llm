package gerrit

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type pullHandler struct {
	t       *testing.T
	backend http.Handler
	change  map[string]any
}

func (h *pullHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, "/gerrit/a/org/yah"); ok {
		r.URL.Path = "/yah.git" + rest
		h.backend.ServeHTTP(w, r)
		return
	}
	if r.URL.Path != "/gerrit/a/changes/2" || r.URL.Query().Get("o") != "CURRENT_REVISION" {
		http.NotFound(w, r)
		return
	}
	writeJSON(h.t, w, h.change)
}

func newPull(t *testing.T) (*Controller, *pullHandler, string) {
	t.Helper()
	root := newGitRepository(t)
	remote := filepath.Join(t.TempDir(), "yah.git")
	gitTest(t, root, "init", "--bare", "-b", "main", remote)
	gitTest(t, remote, "config", "http.receivepack", "true")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git: %v", err)
	}
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + filepath.Dir(remote), "GIT_HTTP_EXPORT_ALL=1"},
	}
	handler := &pullHandler{t: t, backend: backend}
	server := httptest.NewTestServer(t, handler)
	server.Start()
	gitTest(t, root, "remote", "add", "gerrit", server.URL+"/gerrit/a/org/yah")
	gitTest(t, root, "push", "--quiet", "gerrit", "main")
	gitTest(t, root, "config", "user.name", "Neal Patel")
	gitTest(t, root, "config", "user.email", "neal@golang.org")
	for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}

	work := filepath.Join(t.TempDir(), "work")
	gitTest(t, root, "clone", "--quiet", remote, work)
	gitTest(t, work, "config", "user.name", "Not Neal Patel")
	gitTest(t, work, "config", "user.email", "bots@patel.codes")
	writeTestFile(t, filepath.Join(work, "first"), "first\n", 0600)
	gitTest(t, work, "add", "first")
	gitTest(t, work, "commit", "--quiet", "-m", "first: add\n\nChange-Id: I1111111111111111111111111111111111111111")
	writeTestFile(t, filepath.Join(work, "tracked"), "second\n", 0600)
	gitTest(t, work, "commit", "--quiet", "-am", "second: edit tracked\n\nChange-Id: I2222222222222222222222222222222222222222")
	gitTest(t, work, "push", "--quiet", "origin", "HEAD:refs/changes/02/2/1")
	top := gitTest(t, work, "rev-parse", "HEAD")
	handler.change = map[string]any{
		"project": "org/yah", "branch": "main", "status": "NEW", "current_revision": top,
		"revisions": map[string]any{top: map[string]any{"ref": "refs/changes/02/2/1"}},
	}
	return &Controller{
		Client:      NewClient(server.Client(), server.URL+"/gerrit/a"),
		AdminGitURL: server.URL + "/gerrit/a/org/yah",
		WorkDir:     root,
		Output:      io.Discard,
	}, handler, work
}

func TestPullReplacesLocalCommitsWithReauthoredStack(t *testing.T) {
	controller, _, _ := newPull(t)
	root := controller.WorkDir
	writeTestFile(t, filepath.Join(root, "stale"), "stale\n", 0600)
	gitTest(t, root, "add", "stale")
	gitTest(t, root, "commit", "--quiet", "-m", "stale local commit")
	var out bytes.Buffer
	controller.Output = &out
	if err := Pull(t.Context(), "2", controller); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if got, want := gitTest(t, root, "log", "--format=%an <%ae> %cn <%ce> %s", "gerrit/main..HEAD"), "Neal Patel <neal@golang.org> Neal Patel <neal@golang.org> second: edit tracked\nNeal Patel <neal@golang.org> Neal Patel <neal@golang.org> first: add"; got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
	if got := gitTest(t, root, "log", "-1", "--format=%b"); !strings.Contains(got, "Change-Id: I2222222222222222222222222222222222222222") {
		t.Errorf("body = %q, want Change-Id", got)
	}
	if got, want := gitTest(t, root, "symbolic-ref", "HEAD"), "refs/heads/main"; got != want {
		t.Errorf("HEAD = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(root, "stale")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale exists: %v", err)
	}
	if !strings.HasSuffix(out.String(), "Pulled 2 commit(s) of 2 onto main\n") {
		t.Errorf("output = %q", out.String())
	}
}

func TestPullAbortsOnConflict(t *testing.T) {
	controller, _, work := newPull(t)
	root := controller.WorkDir
	gitTest(t, work, "checkout", "--quiet", "-b", "moved", "origin/main")
	writeTestFile(t, filepath.Join(work, "tracked"), "moved\n", 0600)
	gitTest(t, work, "commit", "--quiet", "-am", "move main")
	gitTest(t, work, "push", "--quiet", "origin", "HEAD:main")
	gitTest(t, root, "pull", "--quiet", "--ff-only", "gerrit", "main")
	before := gitTest(t, root, "rev-parse", "HEAD")
	err := Pull(t.Context(), "2", controller)
	if !errors.Is(err, ErrPull) {
		t.Fatalf("Pull error = %v, want ErrPull", err)
	}
	if got, want := gitTest(t, root, "symbolic-ref", "HEAD"), "refs/heads/main"; got != want {
		t.Errorf("HEAD = %q, want %q", got, want)
	}
	if got := gitTest(t, root, "rev-parse", "HEAD"); got != before {
		t.Errorf("main = %s, want %s", got, before)
	}
	if got := gitTest(t, root, "status", "--porcelain"); got != "" {
		t.Errorf("status = %q, want clean", got)
	}
	if _, err := os.Stat(filepath.Join(root, ".git", "CHERRY_PICK_HEAD")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("CHERRY_PICK_HEAD exists: %v", err)
	}
}

func TestPullSkipsParentSubmittedWithRebase(t *testing.T) {
	controller, _, work := newPull(t)
	root := controller.WorkDir
	gitTest(t, work, "checkout", "--quiet", "-b", "submitted", "origin/main")
	writeTestFile(t, filepath.Join(work, "unrelated"), "unrelated\n", 0600)
	gitTest(t, work, "add", "unrelated")
	gitTest(t, work, "commit", "--quiet", "-m", "unrelated: land first")
	gitTest(t, work, "cherry-pick", "--quiet", "main~1")
	gitTest(t, work, "push", "--quiet", "origin", "HEAD:main")
	gitTest(t, root, "pull", "--quiet", "--ff-only", "gerrit", "main")
	var out bytes.Buffer
	controller.Output = &out
	if err := Pull(t.Context(), "2", controller); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if got, want := gitTest(t, root, "log", "--format=%s", "gerrit/main..HEAD"), "second: edit tracked"; got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
	if !strings.HasSuffix(out.String(), "Pulled 1 commit(s) of 2 onto main\n") {
		t.Errorf("output = %q", out.String())
	}
}
