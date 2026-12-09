package yfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
	"patel.codes/llm/internal/yfspath"
)

// Every shared-tree component is opened relative to a pinned directory with
// O_NOFOLLOW. Neither same-tree aliases nor outside symlinks are traversed.
func (d *disk) parent(name string, create bool) (*os.File, string, error) {
	parts := strings.Split(name, "/")
	dir, err := openAt(d.home, ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, "", err
	}
	for _, part := range parts[:len(parts)-1] {
		next, err := openAt(dir, part, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if errors.Is(err, os.ErrNotExist) && create {
			if err := unix.Mkdirat(int(dir.Fd()), part, 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
				dir.Close()
				return nil, "", err
			}
			if err := dir.Sync(); err != nil {
				dir.Close()
				return nil, "", err
			}
			next, err = openAt(dir, part, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		}
		dir.Close()
		if err != nil {
			return nil, "", err
		}
		dir = next
	}
	return dir, parts[len(parts)-1], nil
}

func (d *disk) emptyRoot(name string) error {
	f, err := openAt(d.home, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fsConflict(name)
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(names) != 0 {
		return fsConflict(name)
	}
	return nil
}

type treeScan struct {
	files   map[string]fingerprint
	skipped map[string]bool
}

func (t treeScan) blocked(name string) bool {
	for name != "." {
		if t.skipped[name] {
			return true
		}
		name = path.Dir(name)
	}
	return false
}

func (r *Replica) scan(ctx context.Context, p policy) (treeScan, error) {
	tree := treeScan{
		files:   make(map[string]fingerprint),
		skipped: make(map[string]bool),
	}
	for root := range yfspath.Roots {
		if !p.unmanaged(root, false) {
			continue
		}
		removed, err := r.unlinkSymlink(r.disk.home, root, root)
		if errors.Is(err, os.ErrPermission) {
			r.skip(tree, root, err)
			continue
		}
		if err != nil {
			return tree, err
		}
		if removed {
			// A removed root link is an ordinary
			// local deletion, not an unexpectedly
			// missing published root.
			continue
		}
		dir, err := openAt(r.disk.home, root, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if errors.Is(err, os.ErrNotExist) {
			for name, rec := range r.state.Files {
				if rec.Fingerprint != (fingerprint{}) && strings.HasPrefix(name, root+"/") && p.unmanaged(name, false) {
					return tree, fmt.Errorf("%w: %s", ErrMissingRoot, root)
				}
			}
			continue
		}
		if shapeConflict(err) || errors.Is(err, os.ErrPermission) {
			r.skip(tree, root, err)
			continue
		}
		if err != nil {
			return tree, err
		}
		err = r.walk(ctx, p, dir, root, tree)
		dir.Close()
		if err != nil {
			return tree, err
		}
	}
	if err := r.scanPolicies(ctx, tree); err != nil {
		return tree, err
	}
	for name := range r.cache {
		if _, ok := tree.files[name]; !ok {
			delete(r.cache, name)
		}
	}
	return tree, nil
}

func (r *Replica) unlinkSymlink(dir *os.File, leaf, name string) (bool, error) {
	var stat unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), leaf, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFLNK {
		return false, nil
	}
	if err := unix.Unlinkat(int(dir.Fd()), leaf, 0); err != nil {
		return false, err
	}
	r.logger.Info("YFS removed symlink", "path", name)
	return true, dir.Sync()
}

func (r *Replica) skip(tree treeScan, name string, err error) {
	tree.skipped[name] = true
	if !r.reported[name] {
		r.reported[name] = true
		r.logger.Warn("YFS skipping path", "path", name, "err", err)
	}
}

func shapeConflict(err error) bool {
	return errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ELOOP)
}

func (r *Replica) walk(ctx context.Context, p policy, dir *os.File, name string, tree treeScan) error {
	entries, err := dir.ReadDir(-1)
	if errors.Is(err, os.ErrPermission) {
		r.skip(tree, name, err)
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		child := name + "/" + e.Name()
		if !p.unmanaged(child, false) {
			continue
		}
		if e.IsDir() {
			sub, err := openAt(dir, e.Name(), unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if shapeConflict(err) || errors.Is(err, os.ErrPermission) {
				r.skip(tree, child, err)
				continue
			}
			if err != nil {
				return err
			}
			err = r.walk(ctx, p, sub, child, tree)
			sub.Close()
			if err != nil {
				return err
			}
			continue
		}
		if err := r.scanFile(ctx, dir, e.Name(), child, tree); err != nil {
			return err
		}
	}
	return nil
}

func (r *Replica) scanFile(ctx context.Context, dir *os.File, leaf, name string, tree treeScan) error {
	removed, err := r.unlinkSymlink(dir, leaf, name)
	if err == nil && removed {
		return nil
	}
	var fp fingerprint
	if err == nil {
		fp, err = r.fingerprint(ctx, dir, leaf, name)
	}
	if errors.Is(err, os.ErrPermission) || shapeConflict(err) || errors.Is(err, errUnsupported) || errors.Is(err, errChanged) {
		r.skip(tree, name, err)
		return nil
	}
	if err != nil {
		return err
	}
	if fp != (fingerprint{}) {
		tree.files[name] = fp
	}
	return nil
}

func (r *Replica) scanPolicies(ctx context.Context, tree treeScan) error {
	for name := range yfspath.SharedFiles {
		dir, leaf, err := r.disk.parent(name, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if errors.Is(err, os.ErrPermission) || shapeConflict(err) {
			r.skip(tree, name, err)
			continue
		}
		if err != nil {
			return fmt.Errorf("open parent of %s: %w", name, err)
		}
		err = r.scanFile(ctx, dir, leaf, name, tree)
		dir.Close()
		if err != nil {
			return err
		}
	}
	const parent = ".config/yah"
	dir, leaf, err := r.disk.parent(path.Join(parent, "system.md"), false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if errors.Is(err, os.ErrPermission) || shapeConflict(err) {
		r.skip(tree, parent, err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open policy directory %s: %w", parent, err)
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if errors.Is(err, os.ErrPermission) {
		r.skip(tree, parent, err)
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := entry.Name()
		name := path.Join(parent, key)
		policyFile := path.Join(name, leaf)
		if !yfspath.AllowsPolicy(policyFile) {
			continue
		}
		removed, err := r.unlinkSymlink(dir, key, name)
		if errors.Is(err, os.ErrPermission) {
			r.skip(tree, name, err)
			continue
		}
		if err != nil {
			return err
		}
		if removed || !entry.IsDir() && key != "sys" {
			continue
		}
		sub, err := openAt(dir, key, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if errors.Is(err, os.ErrPermission) || shapeConflict(err) || errors.Is(err, os.ErrNotExist) {
			r.skip(tree, name, err)
			continue
		}
		if err != nil {
			return err
		}
		if key == "sys" {
			err = r.scanProfiles(ctx, sub, name, tree)
		} else {
			err = r.scanFile(ctx, sub, leaf, policyFile, tree)
		}
		sub.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *Replica) scanProfiles(ctx context.Context, dir *os.File, parent string, tree treeScan) error {
	names, err := dir.Readdirnames(-1)
	if errors.Is(err, os.ErrPermission) {
		r.skip(tree, parent, err)
		return nil
	}
	if err != nil {
		return err
	}
	for _, leaf := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := path.Join(parent, leaf)
		if yfspath.AllowsPolicy(name) {
			if err := r.scanFile(ctx, dir, leaf, name, tree); err != nil {
				return err
			}
		}
	}
	return nil
}

var (
	errUnsupported = errors.New("YFS unsupported entry")
	errChanged     = errors.New("YFS file changed while reading")
)

func (r *Replica) fingerprint(ctx context.Context, dir *os.File, leaf, name string) (fingerprint, error) {
	var stat unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), leaf, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, os.ErrNotExist) {
		return fingerprint{}, nil
	}
	if err != nil {
		return fingerprint{}, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return fingerprint{}, errUnsupported
	}
	before := fileStamp(stat)
	if old, ok := r.cache[name]; ok && old.stamp == before {
		return old.fingerprint, nil
	}
	f, err := openAt(dir, leaf, unix.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) || shapeConflict(err) {
		return fingerprint{}, errChanged
	}
	if err != nil {
		return fingerprint{}, err
	}
	defer f.Close()
	if err := unix.Fstat(int(f.Fd()), &stat); err != nil {
		return fingerprint{}, err
	}
	if before != fileStamp(stat) {
		return fingerprint{}, errChanged
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, readFunc(func(buf []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return f.Read(buf)
	})); err != nil {
		return fingerprint{}, err
	}
	err = unix.Fstatat(int(dir.Fd()), leaf, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, os.ErrNotExist) {
		return fingerprint{}, errChanged
	}
	if err != nil {
		return fingerprint{}, err
	}
	if before != fileStamp(stat) {
		return fingerprint{}, errChanged
	}
	mode := uint32(0o644)
	if stat.Mode&0o111 != 0 {
		mode = 0o755
	}
	fp := fingerprint{
		Hash: hex.EncodeToString(hash.Sum(nil)),
		Mode: mode,
	}
	r.cache[name] = cached{
		stamp:       before,
		fingerprint: fp,
	}
	return fp, nil
}

type stamp struct {
	dev      uint64
	ino      uint64
	size     int64
	mode     uint32
	modified unix.Timespec
	changed  unix.Timespec
}

func fileStamp(s unix.Stat_t) stamp {
	return stamp{
		dev:      s.Dev,
		ino:      s.Ino,
		size:     s.Size,
		mode:     s.Mode,
		modified: s.Mtim,
		changed:  s.Ctim,
	}
}

type cached struct {
	stamp       stamp
	fingerprint fingerprint
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(buf []byte) (int, error) { return f(buf) }

func (d *disk) prune(name string) error {
	for parent := path.Dir(name); strings.Contains(parent, "/"); parent = path.Dir(parent) {
		dir, leaf, err := d.parent(parent, false)
		if errors.Is(err, os.ErrNotExist) || shapeConflict(err) {
			return nil
		}
		if err != nil {
			return err
		}
		err = unix.Unlinkat(int(dir.Fd()), leaf, unix.AT_REMOVEDIR)
		if err == nil {
			err = dir.Sync()
		}
		dir.Close()
		if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) || errors.Is(err, os.ErrNotExist) || shapeConflict(err) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}
