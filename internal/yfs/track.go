package yfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"patel.codes/llm/internal/gerrit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yfspath"
)

const trackBranch = "refs/heads/main"

func trackSource(home, dir string) (string, *os.File, error) {
	dir, err := canonicalHome(dir)
	if err != nil {
		return "", nil, err
	}
	name, err := filepath.Rel(home, dir)
	if err != nil {
		return "", nil, err
	}
	s, err := localState(home)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, ErrNotEnrolled
	}
	if err != nil {
		return "", nil, err
	}
	if !yfspath.Allows(s.Policy.Projects, name, true) {
		return "", nil, fsConflict(fmt.Sprintf("%q must be an unmanaged directory under a published YFS root", name))
	}
	root, err := os.Open(home)
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	d := disk{home: root}
	parent, leaf, err := d.parent(name, false)
	if err != nil {
		return "", nil, err
	}
	defer parent.Close()
	source, err := openAt(parent, leaf, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return "", nil, err
	}
	return name, source, nil
}

func trackBundle(ctx context.Context, repo, name string, source *os.File) (_ *os.File, _ int64, retErr error) {
	if err := os.MkdirAll(filepath.Dir(repo), 0o700); err != nil {
		return nil, 0, err
	}
	if err := os.Mkdir(repo, 0o700); err != nil {
		return nil, 0, fmt.Errorf("create local YFS store: %w", err)
	}
	defer func() {
		if retErr != nil {
			retErr = fmt.Errorf("%w; delete the local YFS store %q before retrying", retErr, repo)
		}
	}()
	// Set origin only when the normal store
	// setup sees a published mapping:
	// another sandbox might win the
	// conversion with a different project.
	backend, err := storeBackend(ctx, repo)
	if err != nil {
		return nil, 0, err
	}
	if err := trackCommit(ctx, backend, name, source); err != nil {
		return nil, 0, err
	}
	bundle, err := os.CreateTemp("", "yah-track-*.bundle")
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if retErr != nil {
			bundle.Close()
			os.Remove(bundle.Name())
		}
	}()
	cmd := gitCommand(ctx, backend, "bundle", "create", "--version=2", "-", trackBranch)
	cmd.Stdout = bundle
	if err := cmd.Run(); err != nil {
		return nil, 0, fmt.Errorf("bundle first commit: %w", err)
	}
	if err := gitCommand(ctx, backend, "update-ref", "-d", trackBranch).Run(); err != nil {
		return nil, 0, fmt.Errorf("delete temporary track ref: %w", err)
	}
	if _, err := bundle.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	info, err := bundle.Stat()
	if err != nil {
		return nil, 0, err
	}
	return bundle, info.Size(), nil
}

func trackCommit(ctx context.Context, backend, name string, source *os.File) error {
	cmd := gitCommand(ctx, backend, "fast-import", "--quiet", "--done")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	// Inline blobs bypass Git ignore rules and worktree filters.
	writeErr := writeFirstCommit(ctx, stdin, name, source, time.Now())
	stdin.Close()
	waitErr := cmd.Wait()
	if writeErr != nil && !errors.Is(writeErr, unix.EPIPE) {
		return writeErr
	}
	if waitErr != nil {
		return fmt.Errorf("create first commit: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return writeErr
}

func writeFirstCommit(ctx context.Context, w io.Writer, name string, source *os.File, now time.Time) error {
	const message = "Initial commit\n"
	if _, err := fmt.Fprintf(w, "commit %s\ncommitter Yah <bots@patel.codes> %d +0000\ndata %d\n%s\n", trackBranch, now.Unix(), len(message), message); err != nil {
		return err
	}
	if err := trackFiles(ctx, w, name+"/", "", source); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\ndone\n")
	return err
}

func trackFiles(ctx context.Context, w io.Writer, prefix, dir string, source *os.File) error {
	entries, err := source.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		leaf := entry.Name()
		name := dir + leaf
		if leaf == ".git" || leaf == ".jj" {
			return fmt.Errorf("%w: source contains %q", gerrit.ErrRepository, name)
		}
		eligible := yfspath.Valid(prefix + name)
		if eligible && (entry.IsDir() || entry.Type().IsRegular()) && strings.EqualFold(leaf, ".git") {
			return fmt.Errorf("%w: Git disallows the path %q (a .git component, ignoring case)", gerrit.ErrRepository, name)
		}
		// Exclusions apply to snapshot bytes,
		// not the marker check beneath them.
		if entry.IsDir() {
			sub, err := openAt(source, leaf, unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if err != nil {
				return fmt.Errorf("read %q: %w", name, err)
			}
			err = trackFiles(ctx, w, prefix, name+"/", sub)
			sub.Close()
			if err != nil {
				return err
			}
		} else if eligible && entry.Type().IsRegular() {
			if err := trackFile(w, source, leaf, name); err != nil {
				return fmt.Errorf("read %q: %w", name, err)
			}
		}
	}
	return nil
}

func trackFile(w io.Writer, source *os.File, leaf, name string) error {
	f, err := openAt(source, leaf, unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	var before, after unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &before); err != nil {
		return err
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG {
		return errChanged
	}
	if before.Size > maxFileBytes {
		return fmt.Errorf("file exceeds the YFS limit of %d bytes", maxFileBytes)
	}
	mode := 0o100644
	if before.Mode&0o111 != 0 {
		mode = 0o100755
	}
	// YFS paths exclude backslashes and control characters. Only the quote needs
	// escaping in fast-import's quoted path syntax.
	if _, err := fmt.Fprintf(w, "M %o inline \"%s\"\ndata %d\n", mode, strings.ReplaceAll(name, `"`, `\"`), before.Size); err != nil {
		return err
	}
	if _, err := io.CopyN(w, f, before.Size); err != nil {
		return err
	}
	if err := unix.Fstatat(int(source.Fd()), leaf, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if fileStamp(before) != fileStamp(after) {
		return errChanged
	}
	_, err = io.WriteString(w, "\n")
	return err
}

func sendTrack(ctx context.Context, client *http.Client, base, name, project string, bundle io.Reader, size int64) error {
	ctx, cancel := context.WithTimeout(ctx, transferLimit(size))
	defer cancel()
	query := url.Values{"path": {name}, "project": {project}}
	req, err := yetwork.NewRequest(ctx, http.MethodPost, base+"track?"+query.Encode(), bundle)
	if err != nil {
		return err
	}
	req.ContentLength = size
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("tracking %q unconfirmed: %w", project, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		body, _ := security.ReadAllLimited(resp.Body, 1024)
		return fmt.Errorf("tracking %q unconfirmed: HTTP %d: %s", project, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}
