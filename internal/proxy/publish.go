package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"patel.codes/llm/internal/security"
	"tailscale.com/client/tailscale/apitype"
)

const publishBodyLimit = 4 << 10

var errInvalidPublishBranch = errors.New("invalid publish branch")

func (p *proxy) servePublish(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	peer, err := p.localClient.WhoIs(ctx, r.RemoteAddr)
	if err != nil || !publishPeerAllowed(peer) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.URL.EscapedPath() != security.PathGerritPublish || r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.Error(w, "invalid publish URL", http.StatusBadRequest)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, publishBodyLimit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "publish request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req security.PublishRequest
	if err != nil || json.Unmarshal(data, &req, json.RejectUnknownMembers(true)) != nil || req.Validate() != nil {
		http.Error(w, "invalid publish request", http.StatusBadRequest)
		return
	}
	if p.github == nil || p.publishSource == "" {
		http.Error(w, "GitHub publishing unavailable", http.StatusServiceUnavailable)
		return
	}
	source := (&url.URL{
		Scheme: "http",
		Host:   p.publishSource,
		Path:   "/gerrit/a/" + req.Project,
	}).String()
	target := "https://" + req.Target + ".git"
	err = publishBranch(ctx, source, target, req.Branch, p.github.pat)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errInvalidPublishBranch):
		http.Error(w, errInvalidPublishBranch.Error(), http.StatusBadRequest)
	case ctx.Err() != nil:
		return
	default:
		p.logger.Warn("GitHub publishing failed", "err", err)
		http.Error(w, "GitHub publishing failed; remote outcome may be unknown", http.StatusBadGateway)
	}
}

func publishPeerAllowed(peer *apitype.WhoIsResponse) bool {
	if peer == nil || peer.Node == nil {
		return false
	}
	for _, tag := range peer.Node.Tags {
		switch tag {
		case security.TagSandbox, security.TagMote, security.TagInference, security.TagForge:
			return false
		}
	}
	return slices.Contains(peer.Node.Tags, security.TagSupermarket)
}

func publishBranch(ctx context.Context, source, target, branch, pat string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Git cannot validate a NUL that exec cannot pass.
	if strings.ContainsRune(branch, 0) {
		return errInvalidPublishBranch
	}
	dir, err := os.MkdirTemp("", "yah-gerrit-publish-")
	if err != nil {
		return fmt.Errorf("create publish repository: %w", err)
	}
	defer os.RemoveAll(dir)

	ref := "refs/heads/" + branch
	if err := runPublishGit(ctx, dir, nil, "check-ref-format", ref); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return errInvalidPublishBranch
		}
		return fmt.Errorf("check publish branch: %w", err)
	}
	if err := runPublishGit(ctx, dir, nil, "clone", "--bare", "--single-branch", "--branch="+branch, "--no-tags", "--template=", "--", source, "."); err != nil {
		return fmt.Errorf("fetch Gerrit branch: %w", err)
	}
	// Clone can fall back to a tag of the same name. Require the exact local
	// branch ref before pushing the tip recorded by the clone.
	if err := runPublishGit(ctx, dir, nil, "show-ref", "--verify", "--quiet", "--", ref); err != nil {
		return fmt.Errorf("find fetched Gerrit branch: %w", err)
	}

	// --config-env keeps the loaded PAT out of argv.
	const authEnv = "YAH_GITHUB_PUBLISH_AUTH"
	env := []string{authEnv + "=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+pat))}
	if err := runPublishGit(ctx, dir, env, "--config-env=http."+target+".extraHeader="+authEnv, "push", "--no-follow-tags", "--recurse-submodules=no", "--", target, ref+":"+ref); err != nil {
		return fmt.Errorf("push GitHub branch: %w", err)
	}
	return nil
}

func runPublishGit(ctx context.Context, dir string, env []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{
		"--no-replace-objects",
		"-c", "core.hooksPath=/dev/null",
		"-c", "credential.helper=",
		"-c", "http.followRedirects=false",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=http:https",
	}, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
