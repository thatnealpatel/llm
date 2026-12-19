package supermarket

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"patel.codes/llm/internal/gerrit"
	"patel.codes/llm/internal/security"
)

var errGoDiverged = errors.New("Gerrit head is not an ancestor of the upstream head")

type goRefresher struct {
	interval time.Duration
	timeout  time.Duration
	project  string
	dir      string
	upstream string
	target   string
	access   *gerrit.Client
	logger   *slog.Logger
}

func newGoRefresher(root, project string, interval, timeout time.Duration, logger *slog.Logger) *goRefresher {
	target := defaultGerritTarget()
	target.Path = "/gerrit/a"
	return &goRefresher{
		interval: interval,
		timeout:  timeout,
		project:  project,
		dir:      filepath.Join(root, "upstreams", project+".git"),
		upstream: "https://go.googlesource.com/" + project,
		target:   target.String() + "/" + project,
		access:   gerrit.NewClient(&http.Client{Transport: &gerritHumanTransport{base: http.DefaultTransport}}, target.String()),
		logger:   logger.With("project", project),
	}
}

func (r *goRefresher) run(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		cycleCtx, cancel := context.WithTimeout(ctx, r.timeout)
		err := r.refresh(cycleCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			r.logger.Warn("Go upstream refresh failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *goRefresher) refresh(ctx context.Context) error {
	if _, err := os.Stat(r.dir); errors.Is(err, os.ErrNotExist) {
		if _, err := r.git(ctx, "init", "--bare", r.dir); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	private, err := r.heads(ctx, r.target)
	if err != nil {
		return err
	}
	upstream, err := r.heads(ctx, r.upstream)
	if err != nil {
		return err
	}
	var failures []error
	for _, ref := range changedGoHeads(private, upstream) {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if err := r.syncHead(ctx, ref); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", ref, err))
		}
	}
	return errors.Join(failures...)
}

func (r *goRefresher) heads(ctx context.Context, remote string) (map[string]string, error) {
	output, err := r.git(ctx, "-C", r.dir, "ls-remote", "--heads", "--refs", remote)
	if err != nil {
		return nil, err
	}
	return parseGoHeads(output), nil
}

func parseGoHeads(output string) map[string]string {
	heads := map[string]string{}
	for line := range strings.SplitSeq(output, "\n") {
		oid, ref, ok := strings.Cut(line, "\t")
		if ok && oid != "" && strings.HasPrefix(ref, "refs/heads/") {
			heads[ref] = oid
		}
	}
	return heads
}

func changedGoHeads(private, upstream map[string]string) []string {
	var refs []string
	for ref, current := range private {
		if tip, ok := upstream[ref]; ok && tip != current {
			refs = append(refs, ref)
		}
	}
	slices.Sort(refs)
	return refs
}

func (r *goRefresher) syncHead(ctx context.Context, ref string) error {
	// Flat cache ref names avoid file/directory conflicts
	// when a branch is replaced upstream or in Gerrit by
	// a branch under the same prefix.
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(ref)))
	upstream, err := r.fetchHead(ctx, r.upstream, ref, "refs/upstream/"+key)
	if err != nil {
		return err
	}
	current, err := r.fetchHead(ctx, r.target, ref, "refs/gerrit/"+key)
	if err != nil {
		return err
	}
	if upstream == current {
		return nil
	}
	_, err = r.git(ctx, "--no-replace-objects", "-C", r.dir, "merge-base", "--is-ancestor", current, upstream)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return fmt.Errorf("%w: gerrit=%s upstream=%s", errGoDiverged, current, upstream)
		}
		return err
	}
	if err := r.access.EnsureGoImportAccess(ctx, r.project, ref); err != nil {
		return err
	}
	// Pin the old tip we proved is an ancestor. A plain push could recreate a
	// branch deleted after the fetch, or race a different private tip.
	if _, err := r.git(ctx, "-C", r.dir, "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease="+ref+":"+current, "-o", "skip-validation", r.target, upstream+":"+ref); err != nil {
		return fmt.Errorf("push gerrit=%s upstream=%s: %w", current, upstream, err)
	}
	r.logger.Info("Go upstream advanced", "ref", ref, "gerrit", current, "upstream", upstream)
	return nil
}

func (r *goRefresher) fetchHead(ctx context.Context, remote, ref, cacheRef string) (string, error) {
	if _, err := r.git(ctx, "-C", r.dir, "fetch", "--no-tags", "--no-recurse-submodules", remote, "+"+ref+":"+cacheRef); err != nil {
		return "", err
	}
	return r.git(ctx, "-C", r.dir, "rev-parse", "--verify", cacheRef)
}

func (r *goRefresher) git(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "http." + r.target + ".extraHeader=X-Gerrit-User: " + security.GerritHuman}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) != 0 {
			return "", fmt.Errorf("git %v: %w: %s", args, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("git %v: %w", args, err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}
