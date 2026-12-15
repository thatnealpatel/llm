package koa

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestIssueCreateUsesOnlyLocalProvenance(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	head := commitFile(t, dir, "file", "contents\n", "source")
	remote := "https://github.com/source-owner/source-repo.git"
	runCommand(t, dir, "git", "remote", "add", "origin", remote)
	t.Chdir(dir)

	var gotBody string
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/gh/repos/target-owner/target-repo/issues" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		var request struct {
			Body string `json:"body"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotBody = request.Body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":12,"html_url":"https://example.test/12","state":"open"}`))
	}))

	var stdout bytes.Buffer
	k := &koa{
		env: &Env{
			Client:     server.Client(),
			Stdout:     &stdout,
			Stderr:     &bytes.Buffer{},
			SessionTag: "Yah-Session: session-123",
		},
		bases: map[string]string{
			security.TagProxy: server.URL,
		},
	}
	if err := k.issueCreate(t.Context(), []string{"target-owner/target-repo", "-title", "Title", "-body", "Body"}); err != nil {
		t.Fatal(err)
	}
	want := "Body\n\n`Yah-Session: session-123`\nYah-Source: " + remote + "@" + head[:12]
	if gotBody != want {
		t.Errorf("issue body = %q; want %q", gotBody, want)
	}
}

func TestProvenanceStampsGerritSource(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	head := commitFile(t, dir, "file", "contents\n", "source")
	remote := "http://supermarket:9001/gerrit/a/yah"
	runCommand(t, dir, "git", "remote", "add", "origin", remote)
	t.Chdir(dir)

	k := &koa{env: &Env{SessionTag: "Yah-Session: session-123"}}
	got := k.provenance(t.Context(), "target-owner/target-repo")
	want := "\n\n`Yah-Session: session-123`\nYah-Source: " + remote + "@" + head[:12]
	if got != want {
		t.Errorf("provenance = %q; want %q", got, want)
	}
}

func TestProvenanceOmitsSameRepositorySource(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	commitFile(t, dir, "file", "contents\n", "source")
	runCommand(t, dir, "git", "remote", "add", "origin", "git@github.com:Target-Owner/Target-Repo.git")
	t.Chdir(dir)

	k := &koa{env: &Env{SessionTag: "Yah-Session: session-123"}}
	got := k.provenance(t.Context(), "target-owner/target-repo")
	want := "\n\n`Yah-Session: session-123`"
	if got != want {
		t.Errorf("provenance = %q; want %q", got, want)
	}
}

func TestProvenancePreservesSessionWhenHeadUnavailable(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	runCommand(t, dir, "git", "remote", "add", "origin", "https://github.com/source/repo.git")
	t.Chdir(dir)

	k := &koa{env: &Env{SessionTag: "Yah-Session: session-123"}}
	got := k.provenance(t.Context(), "target/repo")
	if got != "\n\n`Yah-Session: session-123`" {
		t.Errorf("provenance = %q; want session marker only", got)
	}
	if strings.Contains(got, "Yah-Source") {
		t.Errorf("provenance unexpectedly contains source: %q", got)
	}
}

func TestProvenanceOmitsClaudeSession(t *testing.T) {
	k := &koa{env: &Env{SessionTag: "Claude-Session: claude"}}
	if got, want := k.provenance(t.Context(), "owner/repo"), ""; got != want {
		t.Errorf("provenance = %q, want %q", got, want)
	}
}

func TestIssuePatchWire(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Method, http.MethodPatch; got != want {
			t.Errorf("method = %s, want %s", got, want)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if got, want := string(data), `{"body":""}`; got != want {
			t.Errorf("patch = %s, want %s", got, want)
		}
		_, _ = io.WriteString(w, `{"number":9007199254740993,"html_url":"https://example.test/issue","state":"open"}`)
	}))
	var out bytes.Buffer
	k := &koa{
		env: &Env{
			Client: server.Client(),
			Stdout: &out,
		},
		bases: map[string]string{security.TagProxy: server.URL},
	}
	empty := ""
	if err := k.patchIssue(t.Context(), "owner/repo", 1, issuePatch{Body: &empty}, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"number": 9007199254740993`) {
		t.Errorf("output = %s, want exact issue number", &out)
	}
}

func TestGitHubResponseIsSingleDocument(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
	}{
		{"Duplicate", `{"number":1,"number":2}`},
		{"SecondDocument", `{"number":1} {}`},
		{"TrailingJunk", `{"number":1} junk`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, test.body)
			}))
			k := &koa{env: &Env{Client: server.Client()}}
			var ref issueRef
			if _, err := k.githubURL(t.Context(), http.MethodGet, server.URL, nil, &ref); err == nil {
				t.Errorf("githubURL = %+v, want error", ref)
			}
		})
	}
}

func runCommand(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	cmd := &exec.Cmd{
		Path: path,
		Args: append([]string{name}, args...),
		Dir:  dir,
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %q: %v: %s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runCommand(t, dir, "git", "init", "-q", "-b", "main")
	runCommand(t, dir, "git", "config", "user.name", "Test")
	runCommand(t, dir, "git", "config", "user.email", "test@example.com")
}

func commitFile(t *testing.T, dir, name, contents, message string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	runCommand(t, dir, "git", "add", name)
	runCommand(t, dir, "git", "commit", "-q", "-m", message)
	return runCommand(t, dir, "git", "rev-parse", "HEAD")
}
