package yfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"patel.codes/llm/internal/yfspath"
)

func (r *Replica) runProjections(ctx context.Context, policies <-chan policy) {
	var p policy
	select {
	case <-ctx.Done():
		return
	case p = <-policies:
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		r.projectionMu.Lock()
		select {
		case p = <-policies:
		default:
		}
		r.project(ctx, p)
		r.projectionMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Replica) project(ctx context.Context, p policy) {
	names := make([]string, 0, len(p.Projects))
	for name := range p.Projects {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		if err := r.projectOne(ctx, name, p.Projects[name]); err != nil && ctx.Err() == nil {
			r.logger.Warn("YFS projection", "path", name, "outcome", "error", "err", err)
		}
	}
}

func (r *Replica) projectOne(ctx context.Context, name, project string) error {
	if !yfspath.Allows(nil, name, false) || !yfspath.Project(project) {
		return ErrProtocol
	}
	home := r.disk.home.Name()
	mapped := filepath.Join(home, name)
	repo := workspaceStore(home, mapped)
	backend, err := initStore(ctx, repo, r.peers, project)
	if err != nil {
		return err
	}
	tip, err := fetchTip(ctx, repo, backend, project)
	if err != nil {
		return err
	}
	index, err := r.disk.projectionIndex(filepath.Base(repo))
	if err != nil {
		return err
	}
	if err := r.disk.projectionRoot(name); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(mapped, ".git")); err != nil {
		return err
	}
	if err := projectionGit(ctx, backend, mapped, index, "read-tree", "--reset", "-u", tip); err != nil {
		return err
	}
	// -u refreshes the private index's stat cache. Matching entries are left
	// untouched, including on the next cycle; -f restores damaged entries.
	if err := projectionGit(ctx, backend, mapped, index, "checkout-index", "-a", "-f", "-u"); err != nil {
		return err
	}
	clean := []string{"clean", "-ffdq"}
	lock, err := openProjectionLakeLock(mapped)
	if err != nil {
		return err
	}
	if lock != nil {
		if err := lock.Close(); err != nil {
			return err
		}
		// Keep the lock inode even if the repository
		// doesn't ignore .lake.
		clean = append(clean, "-e", "/.lake/lockfile")
	}
	return projectionGit(ctx, backend, mapped, index, clean...)
}

// A mapping may replace an unmanaged regular file
// at its exact path.
func (d *disk) projectionRoot(name string) error {
	dir, leaf, err := d.parent(name, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	var st unix.Stat_t
	switch err := unix.Fstatat(fd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case st.Mode&unix.S_IFMT == unix.S_IFDIR:
		return nil
	case st.Mode&unix.S_IFMT == unix.S_IFREG:
		if err := unix.Unlinkat(fd, leaf, 0); err != nil {
			return err
		}
	default:
		return fmt.Errorf("projection root %q: %w", name, unix.ENOTDIR)
	}
	if err := unix.Mkdirat(fd, leaf, 0o755); err != nil {
		return err
	}
	return dir.Sync()
}

func (d *disk) projectionIndex(key string) (string, error) {
	projections, err := privateDir(d.private, "projections")
	if err != nil {
		return "", err
	}
	defer projections.Close()
	dir, err := privateDir(projections, key)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	return filepath.Join(d.home.Name(), ".yfs", "projections", key, "index"), nil
}

func projectionGit(ctx context.Context, backend, tree, index string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", backend, "--work-tree", tree}, args...)...)
	cmd.Dir = tree
	cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index)
	if _, err := cmd.Output(); err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, commandDiagnostic(err))
	}
	return nil
}
