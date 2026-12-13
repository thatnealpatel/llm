package gerrit

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	output, err := runGit(t.Context(), dir, args...)
	if err != nil {
		t.Fatalf("git %q: %v", args, err)
	}
	return strings.TrimSuffix(string(output), "\n")
}

func newGitRepository(t *testing.T) string {
	t.Helper()
	for key, value := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull,
		"GIT_AUTHOR_NAME": "Test", "GIT_AUTHOR_EMAIL": "test@example.invalid",
		"GIT_COMMITTER_NAME": "Test", "GIT_COMMITTER_EMAIL": "test@example.invalid",
		"GIT_TEMPLATE_DIR": "",
	} {
		t.Setenv(key, value)
	}
	root := filepath.Join(t.TempDir(), "repo ")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatalf("mkdir repository: %v", err)
	}
	gitTest(t, root, "init", "-b", "main")
	writeTestFile(t, filepath.Join(root, "tracked"), "initial\n", 0600)
	gitTest(t, root, "add", "tracked")
	gitTest(t, root, "commit", "-m", "initial")
	return root
}

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
}

func newEnrollment(t *testing.T) (*Controller, *enrollmentHandler, string) {
	t.Helper()
	root := newGitRepository(t)
	remote := filepath.Join(t.TempDir(), "yah.git")
	gitTest(t, root, "init", "--bare", "-b", "main", remote)
	gitTest(t, remote, "config", "http.receivepack", "true")
	gitTest(t, remote, "config", "receive.advertisePushOptions", "true")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git: %v", err)
	}
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + filepath.Dir(remote), "GIT_HTTP_EXPORT_ALL=1"},
	}
	state := &enrollmentHandler{
		t:       t,
		access:  map[string]any{"local": map[string]any{}},
		backend: backend,
		remote:  remote,
		root:    root,
	}
	server := httptest.NewTestServer(t, state)
	server.Start()
	hook := fmt.Sprintf("#!/bin/sh\ncurl --fail --silent %q || exit 1\n[ \"$GIT_PUSH_OPTION_COUNT\" = 1 ] && [ \"$GIT_PUSH_OPTION_0\" = skip-validation ]\n", server.URL+"/admin/import-boundary")
	if err := os.Mkdir(filepath.Join(remote, "hooks"), 0o700); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	writeTestFile(t, filepath.Join(remote, "hooks", "pre-receive"), hook, 0700)
	return &Controller{
		Client:      NewClient(server.Client(), server.URL+"/admin"),
		AdminGitURL: server.URL + "/human/yah.git",
		AgentGitURL: server.URL + "/agent/yah.git",
		WorkDir:     root,
		Output:      io.Discard,
	}, state, remote
}

func assertImportRestored(t *testing.T, state *enrollmentHandler, policyFailed bool) {
	t.Helper()
	if _, exists := accessRule(state.access, "refs/for/refs/heads/*", "pushMerge", testAdministratorsID); exists {
		t.Errorf("pushMerge exists = %t, want false", exists)
	}
	if got, want := state.pushMergeGrants, 1; got != want {
		t.Errorf("grants = %d, want %d", got, want)
	}
	if got, want := state.pushMergeRevocations, 1; got != want {
		t.Errorf("revocations = %d, want %d", got, want)
	}
	if got, want := state.configPuts, 2; got != want {
		t.Errorf("config PUT count = %d, want %d", got, want)
	}
	if !policyFailed {
		if got, want := state.restorationAccessGets, 2; got != want {
			t.Errorf("restoration access GET count = %d, want %d", got, want)
		}
	}
}

func TestEnrollImportsSelectedRefsAndConfiguresRemote(t *testing.T) {
	for _, name := range []string{"NewRemote", "ExistingRemote", "StaleRebaseHead"} {
		t.Run(name, func(t *testing.T) {
			controller, state, remote := newEnrollment(t)
			root := controller.WorkDir
			gitTest(t, root, "branch", "release")
			gitTest(t, root, "tag", "v1")
			gitTest(t, root, "tag", "v2")
			origin := filepath.Join(t.TempDir(), "origin.git")
			gitTest(t, root, "init", "--bare", origin)
			gitTest(t, root, "remote", "add", "origin", origin)
			if name == "ExistingRemote" {
				gitTest(t, root, "remote", "add", "gerrit", controller.AdminGitURL)
			}
			if name == "StaleRebaseHead" {
				writeTestFile(t, filepath.Join(root, ".git", "REBASE_HEAD"), gitTest(t, root, "rev-parse", "HEAD")+"\n", 0600)
			}
			subdir := filepath.Join(root, "subdir")
			if err := os.Mkdir(subdir, 0700); err != nil {
				t.Fatalf("mkdir subdirectory: %v", err)
			}
			controller.WorkDir = subdir
			var output strings.Builder
			controller.Output = &output
			if err := Enroll(t.Context(), "yah", controller); err != nil {
				t.Fatalf("Enroll: %v", err)
			}
			state.mu.Lock()
			defer state.mu.Unlock()
			if got, want := state.created, true; got != want {
				t.Errorf("project created = %t, want %t", got, want)
			}
			if got, want := state.head, "refs/heads/main"; got != want {
				t.Errorf("project HEAD = %q, want %q", got, want)
			}
			if got, want := state.importChecks, 1; got != want {
				t.Errorf("authorized receive checks = %d, want %d", got, want)
			}
			if got, want := state.agentReads, 1; got != want {
				t.Errorf("agent reads = %d, want %d", got, want)
			}
			if got, want := gitTest(t, remote, "for-each-ref", "--format=%(refname)"), "refs/heads/main"; got != want {
				t.Errorf("imported refs = %q, want %q", got, want)
			}
			if got, want := gitTest(t, remote, "rev-parse", "HEAD"), gitTest(t, root, "rev-parse", "HEAD"); got != want {
				t.Errorf("imported commit = %q, want %q", got, want)
			}
			if got, want := gitTest(t, root, "remote", "get-url", "gerrit"), controller.AdminGitURL; got != want {
				t.Errorf("gerrit URL = %q, want %q", got, want)
			}
			if got, want := gitTest(t, root, "remote", "get-url", "origin"), origin; got != want {
				t.Errorf("origin URL = %q, want %q", got, want)
			}
			if got, want := gitTest(t, origin, "for-each-ref"), ""; got != want {
				t.Errorf("origin refs = %q, want %q", got, want)
			}
			if got, want := output.String(), "Warning: 2 local tags were not pushed\n"; got != want {
				t.Errorf("output = %q, want %q", got, want)
			}
			assertImportRestored(t, state, false)
		})
	}
}

func TestEnrollRestoresImportAccess(t *testing.T) {
	for _, name := range []string{"PushFailure", "GrantVerification", "PolicyRestoration", "Canceled", "CanceledDuringPush"} {
		t.Run(name, func(t *testing.T) {
			controller, state, remote := newEnrollment(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch name {
			case "PushFailure", "PolicyRestoration":
				state.rejectImport = true
				if name == "PolicyRestoration" {
					state.failConfigPut = 2
				}
			case "GrantVerification":
				state.failPushMergeVerification = true
			case "Canceled":
				state.cancelImport = cancel
			case "CanceledDuringPush":
				state.importStarted = make(chan struct{})
				state.importRelease = make(chan struct{})
				state.receiveDone = make(chan struct{})
			}
			var err error
			if name == "CanceledDuringPush" {
				release := sync.OnceFunc(func() { close(state.importRelease) })
				t.Cleanup(release)
				result := make(chan error, 1)
				go func() { result <- Enroll(ctx, "yah", controller) }()
				select {
				case <-state.importStarted:
				case err := <-result:
					t.Fatalf("Enroll returned before push hook: %v", err)
				case <-t.Context().Done():
					t.Fatalf("wait for push hook: %v", t.Context().Err())
				}
				cancel()
				release()
				err = <-result
				<-state.receiveDone
				if got, want := ctx.Err(), context.Canceled; !errors.Is(got, want) {
					t.Errorf("enrollment context error = %v, want %v", got, want)
				}
			} else {
				err = Enroll(ctx, "yah", controller)
			}
			if !errors.Is(err, ErrEnrollment) {
				t.Errorf("Enroll error = %v, want %v", err, ErrEnrollment)
			}
			if name == "GrantVerification" || name == "PolicyRestoration" {
				if !errors.Is(err, ErrOperation) {
					t.Errorf("Enroll error = %v, want %v", err, ErrOperation)
				}
			}
			if name == "PushFailure" || name == "PolicyRestoration" || name == "CanceledDuringPush" {
				var exitErr *exec.ExitError
				if got, want := errors.As(err, &exitErr), true; got != want {
					t.Errorf("push subprocess exit error retained = %t, want %t (error: %v)", got, want, err)
				}
			}
			if name == "Canceled" {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("Enroll error = %v, want %v", err, context.Canceled)
				}
			}
			state.mu.Lock()
			defer state.mu.Unlock()
			assertImportRestored(t, state, name == "PolicyRestoration")
			if got, want := gitTest(t, remote, "for-each-ref"), ""; got != want {
				t.Errorf("imported refs = %q, want %q", got, want)
			}
			if got, want := gitTest(t, controller.WorkDir, "remote"), ""; got != want {
				t.Errorf("local remotes = %q, want %q", got, want)
			}
			if got, want := state.head, ""; got != want {
				t.Errorf("project HEAD update = %q, want %q", got, want)
			}
			if name == "PushFailure" || name == "PolicyRestoration" || name == "CanceledDuringPush" {
				if got, want := state.importChecks, 1; got != want {
					t.Errorf("authorized receive checks = %d, want %d", got, want)
				}
			}
		})
	}
}

func TestEnrollRejectsChangedRefs(t *testing.T) {
	for _, phase := range []int{1, 2, 3} {
		name := "BeforePush"
		if phase == 2 {
			name = "AfterPush"
		} else if phase == 3 {
			name = "AfterVerification"
		}
		t.Run(name, func(t *testing.T) {
			controller, state, remote := newEnrollment(t)
			initial := gitTest(t, controller.WorkDir, "rev-parse", "HEAD")
			if phase == 3 {
				state.changeOnGrant = true
			} else {
				state.changeAtConfig = phase
			}
			var output strings.Builder
			controller.Output = &output
			if err := Enroll(t.Context(), "yah", controller); !errors.Is(err, ErrRefsChanged) {
				t.Errorf("Enroll error = %v, want %v", err, ErrRefsChanged)
			}
			state.mu.Lock()
			defer state.mu.Unlock()
			if state.changeErr != nil {
				t.Fatalf("change repository: %v", state.changeErr)
			}
			want := ""
			if phase >= 2 {
				want = initial
			}
			if got := gitTest(t, remote, "for-each-ref", "--format=%(objectname)"); got != want {
				t.Errorf("imported commit = %q, want %q", got, want)
			}
			if phase >= 2 {
				assertImportRestored(t, state, false)
			}
			if phase == 3 {
				if got, want := gitTest(t, controller.WorkDir, "rev-parse", "HEAD") != initial, true; got != want {
					t.Errorf("source branch advanced = %t, want %t", got, want)
				}
			}
			if got, want := output.String(), ""; got != want {
				t.Errorf("output = %q, want %q", got, want)
			}
		})
	}
}

func TestEnrollDoesNotFallBackFromAgent(t *testing.T) {
	controller, state, remote := newEnrollment(t)
	state.rejectAgent = true
	if err := Enroll(t.Context(), "yah", controller); !errors.Is(err, ErrEnrollment) {
		t.Errorf("Enroll error = %v, want %v", err, ErrEnrollment)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	assertImportRestored(t, state, false)
	if got, want := state.humanReads, 0; got != want {
		t.Errorf("fallback reads = %d, want %d", got, want)
	}
	if got, want := state.agentReads, 1; got != want {
		t.Errorf("agent reads = %d, want %d", got, want)
	}
	if got, want := gitTest(t, remote, "rev-parse", "HEAD"), gitTest(t, controller.WorkDir, "rev-parse", "HEAD"); got != want {
		t.Errorf("imported commit = %q, want %q", got, want)
	}
	if got, want := gitTest(t, controller.WorkDir, "remote"), ""; got != want {
		t.Errorf("local remotes = %q, want %q", got, want)
	}
}

func TestEnrollReportsLatestTagCount(t *testing.T) {
	controller, state, remote := newEnrollment(t)
	gitTest(t, controller.WorkDir, "tag", "v0")
	state.addTags = true
	var output strings.Builder
	controller.Output = &output
	if err := Enroll(t.Context(), "yah", controller); err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.changeErr != nil {
		t.Fatalf("add tags: %v", state.changeErr)
	}
	if got, want := output.String(), "Warning: 3 local tags were not pushed\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	if got, want := gitTest(t, remote, "tag"), ""; got != want {
		t.Errorf("remote tags = %q, want %q", got, want)
	}
	assertImportRestored(t, state, false)
}

type enrollmentHandler struct {
	mu                        sync.Mutex
	backend                   *cgi.Handler
	root                      string
	remote                    string
	importChecks              int
	importStarted             chan struct{}
	importRelease             chan struct{}
	receiveDone               chan struct{}
	agentReads                int
	humanReads                int
	addTags                   bool
	rejectImport              bool
	rejectAgent               bool
	cancelImport              context.CancelFunc
	changeAtConfig            int
	changeOnGrant             bool
	changeErr                 error
	t                         *testing.T
	created                   bool
	head                      string
	access                    map[string]any
	configPuts                int
	failConfigPut             int
	failPushMergeVerification bool
	pushMergeGrants           int
	pushMergeRevocations      int
	restorationAccessGets     int
}

func (h *enrollmentHandler) allowsImport() bool {
	ref := "refs/heads/*"
	for _, permission := range []string{"forgeAuthor", "forgeCommitter", "forgeServerAsCommitter"} {
		rule, exists := accessRule(h.access, ref, permission, testAdministratorsID)
		if !exists || rule["action"] != "ALLOW" {
			return false
		}
	}
	rule, exists := accessRule(h.access, ref, "push", testAdministratorsID)
	if !exists || rule["action"] != "ALLOW" || rule["force"] != true {
		return false
	}
	rule, exists = accessRule(h.access, "refs/for/refs/heads/*", "pushMerge", testAdministratorsID)
	return exists && rule["action"] == "ALLOW"
}

func (h *enrollmentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/human/") || strings.HasPrefix(r.URL.Path, "/agent/") {
		h.mu.Lock()
		agent := strings.HasPrefix(r.URL.Path, "/agent/")
		if agent && r.Method == http.MethodGet {
			h.agentReads++
		}
		if !agent && r.URL.Query().Get("service") == "git-upload-pack" {
			h.humanReads++
		}
		reject := agent && (h.rejectAgent || strings.Contains(r.URL.RawQuery, "git-receive-pack") || strings.HasSuffix(r.URL.Path, "/git-receive-pack"))
		h.mu.Unlock()
		if reject {
			http.Error(w, "Agent denied", http.StatusForbidden)
			return
		}
		r.URL.Path = "/yah.git" + strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/human/yah.git"), "/agent/yah.git")
		h.backend.ServeHTTP(w, r)
		if h.receiveDone != nil && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			close(h.receiveDone)
		}
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/admin")
	switch {
	case path == "/import-boundary":
		if !h.created || !h.allowsImport() {
			http.Error(w, "import denied", http.StatusForbidden)
			return
		}
		h.importChecks++
		if h.importStarted != nil {
			close(h.importStarted)
			h.mu.Unlock()
			<-h.importRelease
			h.mu.Lock()
			http.Error(w, "import canceled", http.StatusForbidden)
			return
		}
		if h.rejectImport {
			http.Error(w, "import rejected", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case path == "/accounts/self":
		writeJSON(h.t, w, map[string]any{"username": "Human", "_account_id": 1})
	case path == "/accounts/self/capabilities":
		writeJSON(h.t, w, map[string]any{"administrateServer": true})
	case path == "/groups/Administrators":
		writeJSON(h.t, w, map[string]any{"id": testAdministratorsID})
	case path == "/projects/yah" && r.Method == http.MethodGet && !h.created:
		http.NotFound(w, r)
	case path == "/projects/yah" && r.Method == http.MethodPut:
		h.created = true
		w.WriteHeader(http.StatusCreated)
		writeJSON(h.t, w, map[string]any{"id": "yah"})
	case path == "/projects/yah":
		writeJSON(h.t, w, map[string]any{"id": "yah"})
	case path == "/projects/yah/config" && r.Method == http.MethodPut:
		var input map[string]any
		if err := json.UnmarshalRead(r.Body, &input); err != nil {
			h.t.Errorf("decode config input: %v", err)
			http.Error(w, "invalid input", http.StatusBadRequest)
			return
		}
		if got, ok := input["use_content_merge"]; ok {
			h.t.Errorf("use_content_merge = %v, want omitted", got)
		}
		h.configPuts++
		if h.addTags {
			_, h.changeErr = runGit(r.Context(), h.root, "tag", fmt.Sprintf("v%d", h.configPuts))
		}
		if h.configPuts == h.changeAtConfig {
			_, h.changeErr = runGit(r.Context(), h.root, "commit", "--allow-empty", "-m", "changed during enrollment")
		}
		if h.configPuts == h.failConfigPut {
			http.Error(w, "config failed", http.StatusInternalServerError)
			return
		}
		writeJSON(h.t, w, linearPolicyResponse())
	case path == "/projects/yah/config":
		writeJSON(h.t, w, linearPolicyResponse())
	case path == "/projects/yah/access" && r.Method == http.MethodPost:
		var input map[string]any
		if err := json.UnmarshalRead(r.Body, &input); err != nil {
			h.t.Errorf("decode access input: %v", err)
			http.Error(w, "invalid input", http.StatusBadRequest)
			return
		}
		if addsPushMerge(input, "refs/for/refs/heads/*") {
			h.pushMergeGrants++
		}
		if removesPushMerge(input, "refs/for/refs/heads/*") {
			h.pushMergeRevocations++
		}
		mergeAccess(h.access, input)
		writeJSON(h.t, w, map[string]any{})
	case path == "/projects/yah/access":
		if h.changeOnGrant && h.allowsImport() {
			h.changeOnGrant = false
			_, h.changeErr = runGit(r.Context(), h.root, "commit", "--allow-empty", "-m", "branch advanced after verification")
		}
		if h.cancelImport != nil && h.allowsImport() {
			h.cancelImport()
			h.cancelImport = nil
		}
		if h.configPuts == 2 {
			h.restorationAccessGets++
		}
		if h.failPushMergeVerification {
			if _, exists := accessRule(h.access, "refs/for/refs/heads/*", "pushMerge", testAdministratorsID); exists {
				h.failPushMergeVerification = false
				writeJSON(h.t, w, map[string]any{"local": map[string]any{}})
				return
			}
		}
		writeJSON(h.t, w, h.access)
	case path == "/projects/yah/HEAD" && r.Method == http.MethodPut:
		var input struct {
			Ref string `json:"ref"`
		}
		if err := json.UnmarshalRead(r.Body, &input); err != nil {
			h.t.Errorf("decode HEAD input: %v", err)
		}
		h.head = input.Ref
		if h.remote != "" {
			if _, err := runGit(r.Context(), h.remote, "symbolic-ref", "HEAD", input.Ref); err != nil {
				h.t.Errorf("set repository HEAD: %v", err)
				http.Error(w, "HEAD failed", http.StatusInternalServerError)
				return
			}
		}
		writeJSON(h.t, w, input.Ref)
	default:
		http.Error(w, "unexpected "+r.Method+" "+path, http.StatusBadRequest)
	}
}

func addsPushMerge(input map[string]any, ref string) bool {
	add, _ := input["add"].(map[string]any)
	section, _ := add[ref].(map[string]any)
	permissions, _ := section["permissions"].(map[string]any)
	_, exists := permissions["pushMerge"]
	return exists
}

func removesPushMerge(input map[string]any, ref string) bool {
	remove, _ := input["remove"].(map[string]any)
	section, _ := remove[ref].(map[string]any)
	permissions, _ := section["permissions"].(map[string]any)
	_, exists := permissions["pushMerge"]
	return exists
}

func writeJSON(t *testing.T, w io.Writer, value any) {
	t.Helper()
	if _, err := io.WriteString(w, ")]}'\n"); err != nil {
		t.Errorf("write Gerrit prefix: %v", err)
		return
	}
	if err := json.MarshalWrite(w, value); err != nil {
		t.Errorf("encode Gerrit response: %v", err)
	}
}

func linearPolicyResponse() map[string]any {
	return map[string]any{"submit_type": "REBASE_IF_NECESSARY", "use_content_merge": map[string]any{"configured_value": "INHERIT", "inherited_value": false}, "reject_implicit_merges": map[string]any{"value": true}, "require_change_id": map[string]any{"value": true}, "create_new_change_for_all_not_in_target": map[string]any{"value": true}}
}
