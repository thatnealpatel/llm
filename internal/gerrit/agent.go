package gerrit

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strings"
)

const agentBranch = "refs/heads/main"

func readAgentBundle(ctx context.Context, repo string, bundle io.Reader) (string, error) {
	pack := bufio.NewReader(bundle)
	oid, err := agentBundleRef(pack)
	if err != nil {
		return "", err
	}
	if _, err := runGit(ctx, repo, "init", "--bare", "--object-format=sha1", "--template="); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", "index-pack", "--stdin", "--strict")
	cmd.Dir = repo
	cmd.Stdin = pack
	if _, err := commandOutput(cmd); err != nil {
		return "", fmt.Errorf("%w: %w", ErrAgentBundle, err)
	}
	parents, err := runGit(ctx, repo, "rev-list", "--parents", "-1", oid)
	if err != nil || string(parents) != oid+"\n" {
		return "", ErrAgentBundle
	}
	return oid, nil
}

func agentBundleRef(bundle *bufio.Reader) (string, error) {
	if line, err := bundle.ReadSlice('\n'); err != nil || string(line) != "# v2 git bundle\n" {
		return "", ErrAgentBundle
	}
	line, err := bundle.ReadSlice('\n')
	oid, ref, ok := strings.Cut(string(line), " ")
	if err != nil || !ok || len(oid) != 40 || !validOID(oid) || ref != agentBranch+"\n" {
		return "", ErrAgentBundle
	}
	if line, err := bundle.ReadSlice('\n'); err != nil || string(line) != "\n" {
		return "", ErrAgentBundle
	}
	return oid, nil
}

func (c *Client) createAgentProject(ctx context.Context, repo, project, oid string) error {
	remote, err := url.JoinPath(c.base, project)
	if err != nil {
		return err
	}
	if _, err := c.verifyHuman(ctx); err != nil {
		return err
	}
	if err := c.createProject(ctx, project, true); err != nil {
		return err
	}
	if err := c.SetLinearPolicy(ctx, project); err != nil {
		return err
	}
	if err := c.ensureImportAccess(ctx, project); err != nil {
		return err
	}
	if _, err := agentProjectGit(ctx, repo, remote, "Human", "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease="+agentBranch+":", remote, oid+":"+agentBranch); err != nil {
		return err
	}
	if err := c.SetHead(ctx, project, agentBranch); err != nil {
		return err
	}
	if err := c.enableNoHuman(ctx, project, agentBranch); err != nil {
		return err
	}
	out, err := agentProjectGit(ctx, repo, remote, "Agent", "ls-remote", "--refs", "--", remote, agentBranch, "refs/heads/master")
	if err != nil {
		return err
	}
	branch, commit, err := parseRemoteBranch(string(out), project)
	if err != nil {
		return err
	}
	if branch != "main" || commit != oid {
		return fmt.Errorf("project %q does not advertise the imported commit: %w", project, ErrRefsChanged)
	}
	return nil
}

func agentProjectGit(ctx context.Context, repo, remote, identity string, args ...string) ([]byte, error) {
	return runGit(ctx, repo, append([]string{
		"-c", "http.followRedirects=false",
		"-c", "http." + remote + ".extraHeader=X-Gerrit-User: " + identity,
	}, args...)...)
}
