package yfs

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"patel.codes/llm/internal/store"
)

func (r *Replica) reconcileMappings(p policy, policies chan policy) error {
	old := r.state.Policy
	if len(old.Projects) != 0 && len(p.Projects) == 0 {
		err := errors.New("refusing empty YFS map after a nonempty map")
		r.logger.Error("YFS reconciliation", "err", err, "saved_projects", len(old.Projects))
		return err
	}
	var removed []string
	for name := range old.Projects {
		if _, ok := p.Projects[name]; !ok {
			removed = append(removed, name)
		}
	}
	if len(removed) > 0 {
		r.projectionMu.Lock()
		defer r.projectionMu.Unlock()
		for _, name := range removed {
			if err := r.removeMapping(name); err != nil {
				return fmt.Errorf("remove YFS mapping %q: %w", name, err)
			}
		}
	}
	if err := r.forgetManaged(p); err != nil {
		return err
	}
	if !maps.Equal(old.Projects, p.Projects) {
		next := r.state
		next.Policy = p
		if old.Epoch != p.Epoch {
			next.Cursor = ""
		}
		if err := r.disk.save(&next); err != nil {
			return err
		}
		r.state = next
	}
	if policies != nil {
		select {
		case <-policies:
		default:
		}
		policies <- p
	}
	return nil
}

func (r *Replica) removeMapping(name string) error {
	home := r.disk.home.Name()
	mapped := filepath.Join(home, name)
	repo := workspaceStore(home, mapped)
	root := filepath.Join(home, ".yah", "jj")
	sessions, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, s := range sessions {
		if !s.IsDir() || store.ValidateSessionID(s.Name()) != nil {
			continue
		}
		session := filepath.Join(root, s.Name())
		workspaces := filepath.Join(session, "workspaces")
		entries, err := os.ReadDir(workspaces)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				if err := r.removeWorkspace(session, entry.Name(), repo); err != nil {
					return err
				}
			}
		}
	}
	for _, target := range []string{mapped, repo, filepath.Join(home, ".yfs", "projections", filepath.Base(repo))} {
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		r.logger.Info("YFS removed path", "path", target)
	}
	return r.disk.prune(name)
}

func (r *Replica) removeWorkspace(session, name, repo string) error {
	workspace := filepath.Join(session, "workspaces", name)
	jj := filepath.Join(workspace, ".jj")
	body, err := os.ReadFile(filepath.Join(jj, "repo"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	backing := filepath.Clean(string(body))
	if !filepath.IsAbs(backing) {
		backing = filepath.Join(jj, backing)
	}
	if backing != repo && !strings.HasPrefix(backing, repo+string(filepath.Separator)) {
		return nil
	}
	if err := os.Remove(filepath.Join(session, ".reap", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(workspace); err != nil {
		return err
	}
	r.logger.Info("YFS removed workspace", "path", workspace)
	return nil
}
