package gerrit

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var ErrPull = errors.New("gerrit pull failed")

// Pull replaces the commits above the merge base of the checked-out
// branch with the current patchset stack of change, re-authored as the
// repository's user.
func Pull(ctx context.Context, change string, controller *Controller) error {
	if change == "" || strings.ContainsAny(change, "/?#") {
		return fmt.Errorf("%w: invalid change %q", ErrPull, change)
	}
	repo, err := inspectRepository(ctx, controller)
	if err != nil {
		return fmt.Errorf("%w: preflight: %w", ErrPull, err)
	}
	if !repo.hasRemote {
		return fmt.Errorf("%w: gerrit remote is absent", ErrPull)
	}
	for _, key := range []string{"user.name", "user.email"} {
		if value, err := gitLine(ctx, repo.root, "config", "--get", key); err != nil || value == "" {
			return fmt.Errorf("%w: %s is unset", ErrPull, key)
		}
	}
	info, err := controller.Client.Change(ctx, change)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPull, err)
	}
	project, err := gerritProject(controller.AdminGitURL)
	if err != nil {
		return fmt.Errorf("%w: parse gerrit remote: %w", ErrPull, err)
	}
	if info.Project != project {
		return fmt.Errorf("%w: change %s belongs to %s, not %s", ErrPull, change, info.Project, project)
	}
	if info.Status != "NEW" {
		return fmt.Errorf("%w: change %s is %s", ErrPull, change, info.Status)
	}
	tracking := "refs/remotes/gerrit/" + info.Branch
	if _, err := repo.git(ctx, "fetch", "--quiet", "gerrit", info.Ref, "+refs/heads/"+info.Branch+":"+tracking); err != nil {
		return fmt.Errorf("%w: %w", ErrPull, err)
	}
	base, err := gitLine(ctx, repo.root, "merge-base", "HEAD", tracking)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPull, err)
	}
	stackBase, err := gitLine(ctx, repo.root, "merge-base", tracking, info.Revision)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPull, err)
	}
	list, err := gitLine(ctx, repo.root, "rev-list", "--reverse", stackBase+".."+info.Revision)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPull, err)
	}
	stack := strings.Fields(list)
	if len(stack) == 0 {
		return fmt.Errorf("%w: change %s has no commits above %s", ErrPull, change, info.Branch)
	}
	branch := strings.TrimPrefix(repo.branchRef, "refs/heads/")
	if _, err := repo.git(ctx, "switch", "--quiet", "--detach", base); err != nil {
		return fmt.Errorf("%w: %w", ErrPull, err)
	}
	applied, err := repo.replay(ctx, stack)
	if err != nil {
		repo.git(ctx, "cherry-pick", "--abort")
		repo.git(ctx, "switch", "--quiet", "--force", branch)
		return fmt.Errorf("%w: %w", ErrPull, err)
	}
	if _, err := repo.git(ctx, "switch", "--quiet", "--force-create", branch); err != nil {
		return fmt.Errorf("%w: %w", ErrPull, err)
	}
	for _, oid := range applied {
		subject, err := gitLine(ctx, repo.root, "log", "-1", "--format=%s", oid)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrPull, err)
		}
		fmt.Fprintf(controller.Output, "  %s %s\n", oid[:7], subject)
	}
	fmt.Fprintf(controller.Output, "Pulled %d commit(s) of %s onto %s\n", len(applied), change, branch)
	return nil
}

// replay skips picks that are already in the base, such as a parent Gerrit
// rebased on submit.
func (r *repository) replay(ctx context.Context, stack []string) ([]string, error) {
	var applied []string
	for _, oid := range stack {
		if _, err := r.git(ctx, "cherry-pick", "--no-commit", oid); err != nil {
			return nil, err
		}
		if _, err := r.git(ctx, "diff", "--cached", "--quiet"); err == nil {
			continue
		}
		if _, err := r.git(ctx, "commit", "--quiet", "--reset-author", "-C", oid); err != nil {
			return nil, err
		}
		applied = append(applied, oid)
	}
	return applied, nil
}
