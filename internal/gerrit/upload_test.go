package gerrit

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGitUploadSetUsesLiveRemoteBranch(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitTest(t, "", "init", "-q", "--bare", "--initial-branch=main", remote)
	work := t.TempDir()
	initGitRepo(t, work)
	base := commitFile(t, work, "file", "base\n", "base")
	gitTest(t, work, "remote", "add", "origin", remote)
	gitTest(t, work, "push", "-q", "-u", "origin", "main")
	live := commitFile(t, work, "file", "live\n", "live")
	gitTest(t, work, "push", "-q", "origin", "main")
	gitTest(t, work, "update-ref", "refs/remotes/origin/main", base)
	selected := commitFile(t, work, "file", "selected\n", "selected")

	branch, _, err := RemoteBranch(t.Context(), "", remote, "test")
	if err != nil {
		t.Fatal(err)
	}
	if branch != "main" {
		t.Errorf("RemoteBranch() branch = %q; want main", branch)
	}

	t.Chdir(work)
	repo := Repo{}
	tip, err := repo.fetchTip(t.Context(), "origin", branch)
	if err != nil {
		t.Fatal(err)
	}
	if tip != live {
		t.Errorf("fetched tip = %s, want %s", tip, live)
	}
	revs, gotSelected, err := repo.uploadSet(t.Context(), gerritTarget{
		remote: "origin",
		branch: branch,
		commit: tip,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotSelected != selected {
		t.Errorf("selected commit = %s; want %s", gotSelected, selected)
	}
	if len(revs) != 1 || revs[0].commit != selected {
		t.Errorf("upload set = %#v; want only %s", revs, selected)
	}
}

func TestGitUploadSetRequiresLiveTargetObject(t *testing.T) {
	work := t.TempDir()
	initGitRepo(t, work)
	commitFile(t, work, "file", "contents\n", "selected")
	t.Chdir(work)

	_, _, err := (Repo{}).uploadSet(t.Context(), gerritTarget{
		remote: "origin",
		branch: "main",
		commit: strings.Repeat("1", 40),
	})
	if !errors.Is(err, errTargetCommitUnavailable) {
		t.Errorf("uploadSet() error = %v; want errTargetCommitUnavailable", err)
	}
}

func TestPushReturnsCommandFailureWithoutGerritRecovery(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))

	var stderr bytes.Buffer
	c := NewClient(server.Client(), server.URL+"/gerrit/a")
	cmd := &exec.Cmd{Path: "/bin/sh", Args: []string{"sh", "-c", "printf 'push failed\\n' >&2; exit 7"}}
	err := c.pushAndStamp(t.Context(), cmd, gerritTarget{project: "foo", branch: "main"}, []revision{{changeID: "Iabc"}}, "Yah-Session: yah", io.Discard, &stderr)
	if err == nil {
		t.Error("pushAndStamp() succeeded; want command failure")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Errorf("pushAndStamp() error = %v; want exit status 7", err)
	}
	if got := stderr.String(); got != "push failed\n" {
		t.Errorf("stderr = %q; want command stderr", got)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("Gerrit requests = %d; want 0", got)
	}
}

func TestJJUploadSetUsesLiveRemoteBranch(t *testing.T) {
	t.Setenv("JJ_CONFIG", t.TempDir())
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("Changes%d", count), func(t *testing.T) {
			origin := filepath.Join(t.TempDir(), "origin.git")
			destination := filepath.Join(t.TempDir(), "gerrit.git")
			for _, remote := range []string{origin, destination} {
				gitTest(t, "", "init", "-q", "--bare", "--initial-branch=main", remote)
			}
			work := t.TempDir()
			initGitRepo(t, work)
			commitFile(t, work, "file", "base\n", "base")
			gitTest(t, work, "remote", "add", "origin", origin)
			gitTest(t, work, "push", "-q", "-u", "origin", "main")
			gitTest(t, work, "remote", "add", "gerrit", destination)
			live := commitFile(t, work, "file", "live\n", "live\n\nChange-Id: Iupstream")
			gitTest(t, work, "push", "-q", "gerrit", "main")
			gitTest(t, work, "update-ref", "-d", "refs/remotes/gerrit/main")
			var want []revision
			for i := range count {
				subject := fmt.Sprintf("change%d", i)
				id := fmt.Sprintf("Ichange%d", i)
				commit := commitFile(t, work, "file", subject+"\n", subject+"\n\nChange-Id: "+id)
				want = append(want, revision{
					commit:   commit,
					changeID: id,
					subject:  subject,
				})
			}
			slices.Reverse(want)
			runCommand(t, "", "jj", "git", "init", "--colocate", work)
			if got := runCommand(t, work, "jj", "--ignore-working-copy", "log", "--no-graph", "-r", "mutable() & "+live, "-T", "commit_id"); got != live {
				t.Fatalf("mutable live target = %q, want %s", got, live)
			}
			branch, _, err := RemoteBranch(t.Context(), "", destination, "test")
			if err != nil {
				t.Fatal(err)
			}
			if branch != "main" {
				t.Errorf("RemoteBranch() branch = %q; want main", branch)
			}
			t.Chdir(work)
			repo := Repo{jj: true}
			tip, err := repo.fetchTip(t.Context(), "gerrit", branch)
			if err != nil {
				t.Fatal(err)
			}
			if tip != live {
				t.Errorf("fetched tip = %s, want %s", tip, live)
			}
			revs, selected, err := repo.uploadSet(t.Context(), gerritTarget{
				remote: "gerrit",
				branch: branch,
				commit: tip,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := selected, "@-"; got != want {
				t.Errorf("selected revision = %q, want %q", got, want)
			}
			if !slices.Equal(revs, want) {
				t.Errorf("upload set = %#v, want %#v", revs, want)
			}
		})
	}
}

func TestJJUploadSetRequiresLiveTargetObject(t *testing.T) {
	t.Setenv("JJ_CONFIG", t.TempDir())
	work := t.TempDir()
	initGitRepo(t, work)
	commitFile(t, work, "file", "contents\n", "selected")
	runCommand(t, "", "jj", "git", "init", "--colocate", work)
	t.Chdir(work)
	revs, _, err := (Repo{jj: true}).uploadSet(t.Context(), gerritTarget{
		remote: "gerrit",
		branch: "main",
		commit: strings.Repeat("1", 40),
	})
	if err == nil {
		t.Fatal("uploadSet() error = nil, want unresolvable live target error")
	}
	if len(revs) != 0 {
		t.Errorf("upload set = %#v, want no revisions", revs)
	}
}

func TestGerritProject(t *testing.T) {
	for _, tt := range []struct {
		name string
		url  string
		want string
	}{
		{"Authenticated", "https://example.test/gerrit/a/foo", "foo"},
		{"Unauthenticated", "https://example.test/gerrit/foo", "foo"},
		{"AuthenticatedNestedClone", "https://example.test/gerrit/a/foo/bar.git", "foo/bar"},
		{"UnauthenticatedNestedClone", "https://example.test/gerrit/foo/bar.git", "foo/bar"},
		{"NestedCloneWithTrailingSlash", "https://example.test/gerrit/foo/bar.git/", "foo/bar"},
		{"EscapedProject", "https://example.test/gerrit/a/foo%2Fbar.git", "foo/bar"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := gerritProject(tt.url)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("gerritProject(%q) = %q; want %q", tt.url, got, tt.want)
			}
		})
	}
}

func TestStampUsesResolvedDestination(t *testing.T) {
	const (
		sessionTag  = "Yah-Session: yah"
		destination = "/gerrit/a/changes/foo%2Fbar~master~Iabc"
		comments    = "GET " + destination + "/comments"
		detail      = "GET " + destination + "/detail?o=ALL_REVISIONS&o=DETAILED_LABELS&o=MESSAGES&o=DETAILED_ACCOUNTS"
		review      = "POST " + destination + "/revisions/currentCommit/review"
	)
	var (
		requests []string
		posted   stampReview
	)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := r.Method + " " + r.RequestURI
		requests = append(requests, request)
		switch request {
		case comments:
			fmt.Fprint(w, `{}`)
		case "GET /gerrit/a/changes/foo%2Fbar~release~Iabc/comments":
			fmt.Fprint(w, `{"/PATCHSET_LEVEL":[{"message":"Yah-Session: yah","author":{"username":"Agent"}}]}`)
		case detail:
			fmt.Fprint(w, `{"current_revision":"currentCommit"}`)
		case review:
			if err := json.UnmarshalRead(r.Body, &posted); err != nil {
				t.Errorf("decode review: %v", err)
				http.Error(w, "bad review", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	c := NewClient(server.Client(), server.URL+"/gerrit/a")
	target := gerritTarget{project: "foo/bar", branch: "master"}
	err := c.stamp(t.Context(), target, []revision{{changeID: "Iabc"}, {changeID: "Iabc"}}, sessionTag, io.Discard)
	server.Close()
	if err != nil {
		t.Errorf("stamp() error = %v; want nil", err)
	}
	if want := []string{comments, detail, review}; !slices.Equal(requests, want) {
		t.Errorf("Gerrit requests = %q; want %q", requests, want)
	}
	if got, want := len(posted.Comments), 1; got != want {
		t.Errorf("review comment locations = %d; want %d", got, want)
	}
	if got, want := posted.Comments[patchSetLevel], []stampComment{{Message: sessionTag}}; !slices.Equal(got, want) {
		t.Errorf("posted patch-set comments = %+v; want %+v", got, want)
	}
}

func TestStampSessions(t *testing.T) {
	tests := []struct {
		name       string
		sessionTag string
		existing   []string
		want       []string
	}{
		{name: "NoSession"},
		{
			name:       "Yah",
			sessionTag: "Yah-Session: yah",
			want:       []string{"Yah-Session: yah", "Yah-Session: yahLater"},
		},
		{
			name:       "Claude",
			sessionTag: "Claude-Session: claude",
			want:       []string{"Claude-Session: claude", "Claude-Session: claudeLater"},
		},
		{
			name:       "ExistingYah",
			sessionTag: "Yah-Session: new",
			existing:   []string{"Yah-Session: original"},
			want:       []string{"Yah-Session: new", "Yah-Session: newLater"},
		},
		{
			name:       "ExistingClaude",
			sessionTag: "Claude-Session: new",
			existing:   []string{"Claude-Session: original"},
			want:       []string{"Claude-Session: new", "Claude-Session: newLater"},
		},
		{
			name:       "SameYah",
			sessionTag: "Yah-Session: yah",
			existing:   []string{"Yah-Session: yah"},
			want:       []string{"Yah-Session: yahLater"},
		},
		{
			name:       "SameClaude",
			sessionTag: "Claude-Session: claude",
			existing:   []string{"Claude-Session: claude"},
			want:       []string{"Claude-Session: claudeLater"},
		},
		{
			name:       "OtherAgentYah",
			sessionTag: "Yah-Session: yah",
			existing:   []string{"Claude-Session: original"},
			want:       []string{"Yah-Session: yah", "Yah-Session: yahLater"},
		},
		{
			name:       "OtherAgentClaude",
			sessionTag: "Claude-Session: claude",
			existing:   []string{"Yah-Session: original"},
			want:       []string{"Claude-Session: claude", "Claude-Session: claudeLater"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &stampAuthor{Username: "Agent"}
			comments := map[string][]stampComment{
				"file.go": {{Author: agent, Message: tt.sessionTag}},
				patchSetLevel: {
					{Author: &stampAuthor{Username: "Human"}, Message: tt.sessionTag},
					{
						Author:     agent,
						Message:    tt.sessionTag,
						Unresolved: true,
					},
				},
			}
			for _, message := range tt.existing {
				comments[patchSetLevel] = append(comments[patchSetLevel], stampComment{Author: agent, Message: message})
			}
			var posted []string
			reviews, requests := 0, 0
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				switch r.Method + " " + r.URL.Path {
				case "GET /gerrit/a/changes/foo~main~Iabc/comments":
					if err := json.MarshalWrite(w, comments); err != nil {
						t.Errorf("encode comments: %v", err)
					}
				case "GET /gerrit/a/changes/foo~main~Iabc/detail":
					fmt.Fprint(w, `{"current_revision":"currentCommit"}`)
				case "POST /gerrit/a/changes/foo~main~Iabc/revisions/currentCommit/review":
					reviews++
					var in stampReview
					if err := json.UnmarshalRead(r.Body, &in); err != nil {
						t.Errorf("decode review: %v", err)
						http.Error(w, "bad review", http.StatusBadRequest)
						return
					}
					for _, c := range in.Comments[patchSetLevel] {
						posted = append(posted, c.Message)
						comments[patchSetLevel] = append(comments[patchSetLevel], stampComment{
							Author:     agent,
							Message:    c.Message,
							Unresolved: c.Unresolved,
						})
					}
					fmt.Fprint(w, `{}`)
				default:
					t.Errorf("request = %s %s, want comments, detail, or review", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			c := NewClient(server.Client(), server.URL+"/gerrit/a")
			sessionTag := tt.sessionTag
			target := gerritTarget{project: "foo", branch: "main"}
			for i := range 4 {
				if err := c.stamp(t.Context(), target, []revision{{changeID: "Iabc"}, {changeID: "Iabc"}}, sessionTag, io.Discard); err != nil {
					t.Fatalf("stamp: %v", err)
				}
				if i == 1 && tt.sessionTag != "" {
					sessionTag = tt.sessionTag + "Later"
				}
			}
			server.Close()
			if got, want := posted, tt.want; !slices.Equal(got, want) {
				t.Errorf("posted = %q, want %q", got, want)
			}
			wantReviews := len(tt.want)
			if got, want := reviews, wantReviews; got != want {
				t.Errorf("reviews = %d, want %d", got, want)
			}
			wantRequests := 4 + 2*wantReviews
			if tt.sessionTag == "" {
				wantRequests = 0
			}
			if got, want := requests, wantRequests; got != want {
				t.Errorf("requests = %d, want %d", got, want)
			}
		})
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	gitTest(t, dir, "init", "-q", "-b", "main")
	gitTest(t, dir, "config", "user.name", "Test")
	gitTest(t, dir, "config", "user.email", "test@example.com")
}

func commitFile(t *testing.T, dir, name, contents, message string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, dir, "add", name)
	gitTest(t, dir, "commit", "-q", "-m", message)
	return gitTest(t, dir, "rev-parse", "HEAD")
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
