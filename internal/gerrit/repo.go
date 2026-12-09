package gerrit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// jjOutput observes the repository without snapshotting the
// invoking workspace.
func jjOutput(ctx context.Context, args ...string) (string, error) {
	return commandOutput(jjCommand(ctx, append([]string{"--ignore-working-copy"}, args...)...))
}

func jjCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "jj", append([]string{"--no-pager"}, args...)...)
}

func commandOutput(cmd *exec.Cmd) (string, error) {
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("%s: %w", strings.Join(cmd.Args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

type repository struct {
	root      string
	gitDir    string
	branchRef string
	refs      []selectedRef
	tagCount  int
	hasRemote bool
	agentURL  string
	adminURL  string
}

type selectedRef struct {
	name string
	oid  string
}

func runGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err == nil {
		return output, nil
	}
	if diagnostic := strings.TrimSpace(string(output)); diagnostic != "" {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, diagnostic)
	}
	return nil, fmt.Errorf("git %s: %w", args[0], err)
}

func inspectRepository(ctx context.Context, controller *Controller) (*repository, error) {
	r := &repository{agentURL: controller.AgentGitURL, adminURL: controller.AdminGitURL}
	root, err := CheckoutRoot(ctx, controller.WorkDir)
	if err != nil {
		return nil, err
	}
	r.root = root
	bare, err := gitLine(ctx, r.root, "rev-parse", "--is-bare-repository")
	if err != nil {
		return nil, fmt.Errorf("%w: inspect bare state: %w", ErrRepository, err)
	}
	if bare != "false" {
		return nil, fmt.Errorf("%w: repository is bare", ErrRepository)
	}
	gitDir, err := gitLine(ctx, r.root, "rev-parse", "--git-dir")
	if err != nil {
		return nil, fmt.Errorf("%w: resolve worktree Git directory: %w", ErrRepository, err)
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(r.root, gitDir)
	}
	r.gitDir = filepath.Clean(gitDir)
	branchRef, err := gitLine(ctx, r.root, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || !strings.HasPrefix(branchRef, "refs/heads/") {
		if err == nil {
			err = errors.New("HEAD does not name a local branch")
		}
		return nil, fmt.Errorf("%w: require attached HEAD: %w", ErrRepository, err)
	}
	r.branchRef = branchRef
	if err := r.verifyState(ctx); err != nil {
		return nil, err
	}
	r.hasRemote, err = r.validateRemote(ctx)
	if err != nil {
		return nil, err
	}
	r.refs, r.tagCount, err = r.readRefs(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(r.refs, func(ref selectedRef) bool { return ref.name == branchRef }) {
		return nil, fmt.Errorf("%w: checked-out branch is absent from selected refs", ErrRepository)
	}
	return r, nil
}

func (r *repository) verify(ctx context.Context) error {
	if err := r.verifyState(ctx); err != nil {
		return err
	}
	refs, tagCount, err := r.readRefs(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(refs, r.refs) {
		return ErrRefsChanged
	}
	r.tagCount = tagCount
	return nil
}

func (r *repository) verifyState(ctx context.Context) error {
	branchRef, err := gitLine(ctx, r.root, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || branchRef != r.branchRef {
		if err == nil {
			err = errors.New("checked-out branch changed")
		}
		return fmt.Errorf("%w: attached HEAD: %w", ErrRepository, err)
	}
	status, err := r.git(ctx, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return fmt.Errorf("%w: inspect worktree and index: %w", ErrRepository, err)
	}
	if len(status) != 0 {
		return fmt.Errorf("%w: worktree or index is dirty", ErrRepository)
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG", "rebase-apply", "rebase-merge", "sequencer"} {
		_, err := os.Lstat(filepath.Join(r.gitDir, name))
		if err == nil {
			return fmt.Errorf("%w: Git operation marker %s exists", ErrRepository, name)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: inspect Git operation marker %s: %w", ErrRepository, name, err)
		}
	}
	return nil
}

func (r *repository) readRefs(ctx context.Context) ([]selectedRef, int, error) {
	output, err := r.git(ctx, "for-each-ref", "--format=%(refname)%00%(objectname)", "refs/heads/", "refs/tags/")
	if err != nil {
		return nil, 0, fmt.Errorf("%w: snapshot checked-out branch and count tags: %w", ErrRepository, err)
	}
	var refs []selectedRef
	tagCount := 0
	for line := range strings.SplitSeq(strings.TrimSuffix(string(output), "\n"), "\n") {
		name, oid, ok := strings.Cut(line, "\x00")
		if !ok {
			return nil, 0, fmt.Errorf("%w: malformed selected ref", ErrRepository)
		}
		if name == r.branchRef {
			refs = append(refs, selectedRef{name: name, oid: oid})
		}
		if strings.HasPrefix(name, "refs/tags/") {
			tagCount++
		}
	}
	return refs, tagCount, nil
}

func validOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for _, c := range oid {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (r *repository) push(ctx context.Context) error {
	args := []string{"push", "--atomic", "--force", "-o", "skip-validation", r.adminURL}
	for _, ref := range r.refs {
		args = append(args, ref.oid+":"+ref.name)
	}
	_, err := r.git(ctx, args...)
	return err
}

func (r *repository) verifySmartHTTP(ctx context.Context, project string) error {
	branch, commit, err := RemoteBranch(ctx, r.root, r.agentURL, project)
	if err != nil {
		return err
	}
	for _, ref := range r.refs {
		if ref.name == "refs/heads/"+branch && ref.oid == commit {
			return nil
		}
	}
	return fmt.Errorf("project %q: Agent branch %s at %s does not match imported %s: %w", project, branch, commit, r.branchRef, ErrRefsChanged)
}

func (r *repository) validateRemote(ctx context.Context) (bool, error) {
	remoteOutput, err := r.git(ctx, "remote")
	if err != nil {
		return false, fmt.Errorf("%w: list remotes: %w", ErrRepository, err)
	}
	if !slices.Contains(strings.Fields(string(remoteOutput)), "gerrit") {
		return false, nil
	}
	fetchURLs, err := r.git(ctx, "remote", "get-url", "--all", "gerrit")
	if err != nil {
		return true, fmt.Errorf("%w: read fetch URL: %w", ErrRemoteConflict, err)
	}
	pushURLs, err := r.git(ctx, "remote", "get-url", "--push", "--all", "gerrit")
	if err != nil {
		return true, fmt.Errorf("%w: read push URL: %w", ErrRemoteConflict, err)
	}
	if !singleURL(fetchURLs, r.adminURL) || !singleURL(pushURLs, r.adminURL) {
		return true, fmt.Errorf("%w: fetch and push URLs must both equal %s", ErrRemoteConflict, r.adminURL)
	}
	return true, nil
}

func (r *repository) git(ctx context.Context, args ...string) ([]byte, error) {
	return runGit(ctx, r.root, args...)
}

func gitLine(ctx context.Context, dir string, args ...string) (string, error) {
	output, err := runGit(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(output), "\n"), nil
}

func singleURL(output []byte, want string) bool {
	lines := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
	return len(lines) == 1 && lines[0] == want
}

func parseRemoteBranch(out, project string) (string, string, error) {
	var refs []selectedRef
	for line := range strings.Lines(out) {
		oid, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok {
			refs = append(refs, selectedRef{name: name, oid: oid})
		}
	}
	return selectBranch(refs, project)
}

func selectBranch(refs []selectedRef, project string) (string, string, error) {
	var branch, commit string
	for _, ref := range refs {
		if ref.name != "refs/heads/main" && ref.name != "refs/heads/master" {
			continue
		}
		if branch != "" || !validOID(ref.oid) {
			return "", "", fmt.Errorf("project %q: %w", project, ErrBranch)
		}
		branch = strings.TrimPrefix(ref.name, "refs/heads/")
		commit = ref.oid
	}
	if branch == "" {
		return "", "", fmt.Errorf("project %q: %w", project, ErrBranch)
	}
	return branch, commit, nil
}
