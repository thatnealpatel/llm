package yfs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"patel.codes/llm/internal/gerrit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yfspath"
)

func workspaceProject(home, project string, p policy) (string, string, error) {
	name, err := filepath.Rel(home, project)
	if err != nil {
		return "", "", err
	}
	mapped, remote := mappedProject(p, name)
	if mapped == "" {
		return "", "", fmt.Errorf("%w: %q", ErrUnmanaged, project)
	}
	return filepath.Join(home, mapped), remote, nil
}

func mappedProject(p policy, name string) (string, string) {
	if !yfspath.Valid(name) {
		return "", ""
	}
	var best string
	for mapped := range p.Projects {
		if (name == mapped || strings.HasPrefix(name, mapped+"/")) && len(mapped) > len(best) {
			best = mapped
		}
	}
	return best, p.Projects[best]
}

func workspaceStore(home, mapped string) string {
	key := filepath.Base(filepath.Dir(yfspath.PolicyFile(mapped)))
	return filepath.Join(home, ".yah", "vcs", key)
}

// HistoryStore returns the existing jj store keyed to this
// exact directory.
func HistoryStore(home, directory string) (string, error) {
	// Don't clean interior components: .. after a symlink need
	// not name its lexical parent.
	directory = cmp.Or(strings.TrimRight(directory, "/"), "/")
	repo := workspaceStore(home, directory)
	info, err := os.Stat(filepath.Join(repo, ".jj"))
	if err != nil {
		return "", fmt.Errorf("open jj history for %q: %w", directory, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("no jj history store for %q", directory)
	}
	return repo, nil
}

func initStore(ctx context.Context, repo string, peers yetwork.StatusClient, project string) (string, error) {
	backend, err := storeBackend(ctx, repo)
	if err != nil {
		return "", err
	}
	remotes, err := git(ctx, backend, "remote")
	if err != nil {
		return "", err
	}
	for _, remote := range strings.Fields(remotes) {
		if remote == "origin" {
			return backend, nil
		}
	}
	addr, err := yetwork.ResolveService(ctx, peers, security.TagSupermarket, security.UntrustedPort)
	if err != nil {
		return "", err
	}
	if _, err := jj(ctx, repo, "git", "remote", "add", "origin", "http://"+addr+"/gerrit/a/"+project); err != nil {
		return "", err
	}
	return backend, nil
}

func storeBackend(ctx context.Context, repo string) (string, error) {
	if _, err := os.Stat(filepath.Join(repo, ".jj")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(repo, 0o700); err != nil {
			return "", err
		}
		if _, err := jj(ctx, repo, "git", "init", "--no-colocate"); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	return jj(ctx, repo, "--ignore-working-copy", "git", "root")
}

func jj(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "jj", append([]string{"--no-pager"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("jj %s: %w: %s", strings.Join(args, " "), err, commandDiagnostic(err))
	}
	return strings.TrimSpace(string(out)), nil
}

func fetchTip(ctx context.Context, repo, backend, project string) (string, error) {
	branch, _, err := gerrit.RemoteBranch(ctx, backend, "origin", project)
	if err != nil {
		return "", err
	}
	ref := "refs/remotes/origin/" + branch
	if _, err := git(ctx, backend, "fetch", "origin", "+refs/heads/"+branch+":"+ref); err != nil {
		return "", err
	}
	tip, err := git(ctx, backend, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	if _, err := jj(ctx, repo, "--ignore-working-copy", "git", "import"); err != nil {
		return "", err
	}
	return tip, nil
}

func fetchChange(ctx context.Context, repo, backend, remote string, info gerrit.ChangeInfo) (string, error) {
	// FETCH_HEAD is not indexed by jj, and remote bookmarks
	// can make the patch set immutable. Import through a
	// temporary local bookmark instead.
	bookmark := "yah-checkout-" + security.NewLowEntropyID()
	ref := "refs/heads/" + bookmark
	if _, err := git(ctx, backend, "fetch", "--no-tags", remote, info.Ref+":"+ref); err != nil {
		return "", err
	}
	tip, err := git(ctx, backend, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	if tip != info.Revision {
		return "", fmt.Errorf("%w: patch set ref %s resolved to %s, want %s", ErrConflict, info.Ref, tip, info.Revision)
	}
	if _, err := jj(ctx, repo, "--ignore-working-copy", "git", "import"); err != nil {
		return "", err
	}
	if _, err := jj(ctx, repo, "--ignore-working-copy", "bookmark", "forget", "exact:"+bookmark); err != nil {
		return "", err
	}
	if _, err := jj(ctx, repo, "--ignore-working-copy", "git", "export"); err != nil {
		return "", err
	}
	return tip, nil
}

func git(ctx context.Context, backend string, args ...string) (string, error) {
	cmd := gitCommand(ctx, backend, args...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, commandDiagnostic(err))
	}
	return strings.TrimSpace(string(out)), nil
}

func gitCommand(ctx context.Context, backend string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "git", append([]string{"--git-dir", backend}, args...)...)
}

func commandDiagnostic(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return strings.TrimSpace(string(exit.Stderr))
	}
	return ""
}
