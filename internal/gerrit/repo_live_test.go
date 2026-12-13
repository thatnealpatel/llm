package gerrit

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"patel.codes/llm/internal/security"
)

func TestRepositoryRejectsUnsafeState(t *testing.T) {
	names := []string{"DetachedHead", "LinkedWorktree", "Worktree", "Untracked", "Index", "Bare", "ConflictingRemote", "ConflictingPushURL", "MultipleURLs", "InvalidProject", "ReservedProject", "MissingNoHuman"}
	markers := map[string]string{
		"MergeHead": "MERGE_HEAD", "CherryPickHead": "CHERRY_PICK_HEAD", "RevertHead": "REVERT_HEAD",
		"BisectLog": "BISECT_LOG", "RebaseApply": "rebase-apply", "RebaseMerge": "rebase-merge", "Sequencer": "sequencer",
	}
	for name := range markers {
		names = append(names, name)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			controller, state, remote := newEnrollment(t)
			root := controller.WorkDir
			want := ErrRepository
			project := "yah"
			switch name {
			case "DetachedHead":
				gitTest(t, root, "checkout", "--detach")
			case "LinkedWorktree":
				linked := filepath.Join(t.TempDir(), "linked")
				gitTest(t, root, "worktree", "add", "-b", "linked", linked, "HEAD")
				gitDir := gitTest(t, linked, "rev-parse", "--git-dir")
				if !filepath.IsAbs(gitDir) {
					t.Fatalf("linked git directory = %q, want absolute path", gitDir)
				}
				controller.WorkDir = linked
				if _, err := inspectRepository(t.Context(), controller); err != nil {
					t.Fatalf("inspect clean linked worktree: %v", err)
				}
				writeTestFile(t, filepath.Join(gitDir, markers["MergeHead"]), gitTest(t, linked, "rev-parse", "HEAD")+"\n", 0600)
			case "Worktree":
				writeTestFile(t, filepath.Join(root, "tracked"), "changed\n", 0600)
			case "Untracked":
				gitTest(t, root, "config", "status.showUntrackedFiles", "no")
				writeTestFile(t, filepath.Join(root, "scratch"), "keep\n", 0600)
				if got, want := gitTest(t, root, "status", "--porcelain=v1"), ""; got != want {
					t.Fatalf("configured status = %q, want %q", got, want)
				}
			case "Index":
				writeTestFile(t, filepath.Join(root, "tracked"), "changed\n", 0600)
				gitTest(t, root, "add", "tracked")
			case "Bare":
				controller.WorkDir = remote
			case "ConflictingRemote", "ConflictingPushURL", "MultipleURLs":
				want = ErrRemoteConflict
				url := controller.AdminGitURL
				if name == "ConflictingRemote" {
					url = controller.AgentGitURL
				}
				gitTest(t, root, "remote", "add", "gerrit", url)
				if name == "ConflictingPushURL" {
					gitTest(t, root, "config", "remote.gerrit.pushurl", controller.AgentGitURL)
				}
				if name == "MultipleURLs" {
					gitTest(t, root, "config", "--add", "remote.gerrit.url", controller.AgentGitURL)
				}
			case "InvalidProject":
				project = "go//tools"
				want = security.ErrInvalidProject
			case "MissingNoHuman":
				project = "agent/go-exp"
				want = security.ErrInvalidProject
			case "ReservedProject":
				project = "all-projects"
				want = security.ErrInvalidProject
			default:
				marker := markers[name]
				path := filepath.Join(root, ".git", marker)
				if marker == "rebase-apply" || marker == "rebase-merge" || marker == "sequencer" {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatalf("mkdir marker: %v", err)
					}
				} else {
					writeTestFile(t, path, gitTest(t, root, "rev-parse", "HEAD")+"\n", 0600)
				}
			}
			before := gitTest(t, root, "diff", "--cached")
			if err := Enroll(t.Context(), project, controller); !errors.Is(err, want) {
				t.Errorf("Enroll error = %v, want %v", err, want)
			}
			state.mu.Lock()
			defer state.mu.Unlock()
			if got, want := state.created, false; got != want {
				t.Errorf("project created = %t, want %t", got, want)
			}
			if got, want := state.configPuts, 0; got != want {
				t.Errorf("policy writes = %d, want %d", got, want)
			}
			if got, want := gitTest(t, remote, "for-each-ref"), ""; got != want {
				t.Errorf("imported refs = %q, want %q", got, want)
			}
			if got, want := gitTest(t, root, "diff", "--cached"), before; got != want {
				t.Errorf("staged changes = %q, want %q", got, want)
			}
		})
	}
}

func TestRepositoryVerifiesOnlySelectedBranchAndCountsCurrentTags(t *testing.T) {
	root := newGitRepository(t)
	gitTest(t, root, "branch", "release")
	gitTest(t, root, "tag", "v1")
	controller := &Controller{
		WorkDir:     root,
		AdminGitURL: "https://example.invalid/human/yah",
		AgentGitURL: "https://example.invalid/agent/yah",
	}
	repo, err := inspectRepository(t.Context(), controller)
	if err != nil {
		t.Fatalf("inspectRepository: %v", err)
	}
	gitTest(t, root, "update-ref", "-d", "refs/heads/release")
	gitTest(t, root, "tag", "v2")
	gitTest(t, root, "tag", "v3")
	if err := repo.verify(t.Context()); err != nil {
		t.Fatalf("verify unrelated ref changes: %v", err)
	}
	if got, want := repo.tagCount, 3; got != want {
		t.Errorf("current tag count = %d, want %d", got, want)
	}
	if got, want := len(repo.refs), 1; got != want {
		t.Errorf("selected ref count = %d, want %d", got, want)
	}
	gitTest(t, root, "commit", "--allow-empty", "-m", "changed")
	if err := repo.verify(t.Context()); !errors.Is(err, ErrRefsChanged) {
		t.Errorf("verify error = %v, want %v", err, ErrRefsChanged)
	}
}

func TestRepositoryRequiresAtomicPush(t *testing.T) {
	controller, state, remote := newEnrollment(t)
	gitTest(t, remote, "config", "receive.advertiseAtomic", "false")
	if err := Enroll(t.Context(), "yah", controller); !errors.Is(err, ErrEnrollment) {
		t.Errorf("Enroll error = %v, want %v", err, ErrEnrollment)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	assertImportRestored(t, state, false)
	if got, want := gitTest(t, remote, "for-each-ref"), ""; got != want {
		t.Errorf("imported refs = %q, want %q", got, want)
	}
}

func TestRepositoryForcePushesCheckedOutBranch(t *testing.T) {
	controller, state, remote := newEnrollment(t)
	root := controller.WorkDir
	initial := gitTest(t, root, "rev-parse", "HEAD")
	gitTest(t, root, "commit", "--allow-empty", "-m", "remote-only descendant")
	gitTest(t, remote, "fetch", root, "main")
	gitTest(t, remote, "update-ref", "refs/heads/main", "FETCH_HEAD")
	gitTest(t, root, "reset", "--hard", initial)
	if err := Enroll(t.Context(), "yah", controller); err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if got, want := gitTest(t, remote, "rev-parse", "HEAD"), initial; got != want {
		t.Errorf("imported commit = %q, want %q", got, want)
	}
	assertImportRestored(t, state, false)
}

func TestRepositoryStatusDoesNotRefreshIndex(t *testing.T) {
	root := newGitRepository(t)
	t.Setenv("GIT_OPTIONAL_LOCKS", "1")
	stale := time.Unix(1, 0)
	if err := os.Chtimes(filepath.Join(root, "tracked"), stale, stale); err != nil {
		t.Fatalf("change tracked stat metadata: %v", err)
	}
	index := filepath.Join(root, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("read index before inspection: %v", err)
	}
	beforeStat, err := os.Stat(index)
	if err != nil {
		t.Fatalf("stat index before inspection: %v", err)
	}
	controller := &Controller{
		WorkDir:     root,
		AdminGitURL: "https://example.invalid/human/yah",
		AgentGitURL: "https://example.invalid/agent/yah",
	}
	if _, err := inspectRepository(t.Context(), controller); err != nil {
		t.Fatalf("inspectRepository: %v", err)
	}
	after, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("read index after inspection: %v", err)
	}
	afterStat, err := os.Stat(index)
	if err != nil {
		t.Fatalf("stat index after inspection: %v", err)
	}
	if got, want := bytes.Equal(after, before), true; got != want {
		t.Errorf("index contents preserved = %t, want %t", got, want)
	}
	if got, want := afterStat.ModTime(), beforeStat.ModTime(); !got.Equal(want) {
		t.Errorf("index modification time = %v, want %v", got, want)
	}
	if got, want := gitTest(t, root, "status", "--porcelain=v1", "--untracked-files=normal"), ""; got != want {
		t.Fatalf("locking status = %q, want %q", got, want)
	}
	refreshed, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("read refreshed index: %v", err)
	}
	if got, want := bytes.Equal(refreshed, before), false; got != want {
		t.Errorf("locking status preserves stale index = %t, want %t", got, want)
	}
}

func TestJJHeadUsesDescribedWorkingCopy(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	commitFile(t, dir, "file", "base\n", "base")
	runCommand(t, "", "jj", "git", "init", "--colocate", dir)
	runCommand(t, dir, "jj", "describe", "-m", "working change")
	want := runCommand(t, dir, "jj", "--ignore-working-copy", "--no-pager", "log", "--no-graph", "-r", "@", "-T", "commit_id")
	t.Chdir(dir)

	got, err := (Repo{jj: true}).Head(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("head() = %s; want described @ %s", got, want)
	}
}
