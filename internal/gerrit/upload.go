package gerrit

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

type gerritTarget struct {
	remote  string
	project string
	branch  string
	commit  string
}

func resolveTarget(ctx context.Context, repo Repo, base *url.URL) (gerritTarget, error) {
	name, remote, err := gerritRemote(ctx, repo, base)
	if err != nil {
		return gerritTarget{}, err
	}
	project, err := gerritProject(remote)
	if err != nil {
		return gerritTarget{}, err
	}
	branch, _, err := RemoteBranch(ctx, "", remote, project)
	if err != nil {
		return gerritTarget{}, err
	}
	commit, err := repo.fetchTip(ctx, name, branch)
	if err != nil {
		return gerritTarget{}, err
	}
	return gerritTarget{
		remote:  name,
		project: project,
		branch:  branch,
		commit:  commit,
	}, nil
}

func gerritRemote(ctx context.Context, repo Repo, base *url.URL) (string, string, error) {
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return "", "", err
	}
	var names, seen []string
	for _, name := range slices.Sorted(maps.Keys(remotes)) {
		seen = append(seen, name+"="+remotes[name])
		if pointsAt(ctx, remotes[name], base) {
			names = append(names, name)
		}
	}
	if len(names) != 1 {
		return "", "", fmt.Errorf("want exactly one remote at %s://%s/gerrit/, found %d (remotes: %s)", base.Scheme, base.Host, len(names), strings.Join(seen, ", "))
	}
	return names[0], remotes[names[0]], nil
}

func pointsAt(ctx context.Context, raw string, base *url.URL) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Port() != base.Port() || !strings.HasPrefix(u.Path, "/gerrit/") {
		return false
	}
	addrs, err := net.DefaultResolver.LookupHost(ctx, u.Hostname())
	return err == nil && slices.Contains(addrs, base.Hostname())
}

func gerritProject(remoteURL string) (string, error) {
	u, err := url.Parse(remoteURL)
	if err != nil {
		return "", err
	}
	project := strings.TrimPrefix(u.Path, "/gerrit/")
	project = strings.TrimPrefix(project, "a/")
	project = strings.TrimSuffix(project, "/")
	return strings.TrimSuffix(project, ".git"), nil
}

func (r Repo) fetchTip(ctx context.Context, remote, branch string) (string, error) {
	var (
		tip string
		err error
	)
	if r.jj {
		cmd := jjCommand(ctx, "git", "fetch", "--remote=exact:"+remote, "--branch=exact:"+branch)
		if _, err := commandOutput(cmd); err != nil {
			return "", err
		}
		bookmark := fmt.Sprintf(`remote_bookmarks(exact:%q, exact:%q)`, branch, remote)
		tip, err = commandOutput(jjCommand(ctx, "log", "--no-graph", "-r", bookmark, "-T", `commit_id ++ "\n"`))
	} else {
		cmd := exec.CommandContext(ctx, "git", "fetch", remote, "refs/heads/"+branch)
		if _, err := commandOutput(cmd); err != nil {
			return "", err
		}
		tip, err = gitLine(ctx, "", "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	}
	if err != nil {
		return "", err
	}
	if !validOID(tip) {
		return "", fmt.Errorf("fetch %s/%s: expected one commit, got %q", remote, branch, tip)
	}
	return tip, nil
}

type revision struct {
	commit   string
	changeID string
	subject  string
}

var errTargetCommitUnavailable = errors.New("live target commit is unavailable locally")

func (r Repo) uploadSet(ctx context.Context, target gerritTarget) ([]revision, string, error) {
	if r.jj {
		rev, err := commandOutput(jjCommand(ctx, "log", "--no-graph", "-r", "@", "-T", `if(description, "@", "@-")`))
		if err != nil {
			return nil, "", err
		}
		out, err := commandOutput(jjCommand(ctx, "log", "--no-graph", "-r", "(mutable()::("+rev+")) ~ ::"+target.commit,
			"-T", `commit_id ++ "\x1f" ++ description ++ "\x1e"`))
		if err != nil {
			return nil, "", err
		}
		return parseRevisions(out, "\x1e"), rev, nil
	}
	commit, err := gitLine(ctx, "", "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil {
		return nil, "", err
	}
	if _, err := runGit(ctx, "", "cat-file", "-e", target.commit+"^{commit}"); err != nil {
		return nil, "", fmt.Errorf("%w: %s/%s at %s: %v", errTargetCommitUnavailable, target.remote, target.branch, target.commit, err)
	}
	out, err := commandOutput(exec.CommandContext(ctx, "git", "log", "-z", "--format=%H%x1f%B", target.commit+".."+commit, "--"))
	if err != nil {
		return nil, "", err
	}
	return parseRevisions(out, "\x00"), commit, nil
}

var changeIDTrailer = regexp.MustCompile(`(?m)^Change-Id:[ \t]*(\S+)[ \t]*$`)

func parseRevisions(text, sep string) []revision {
	var revs []revision
	for entry := range strings.SplitSeq(text, sep) {
		commit, desc, ok := strings.Cut(entry, "\x1f")
		if !ok || commit == "" {
			continue
		}
		r := revision{
			commit:  commit,
			subject: strings.SplitN(strings.TrimSpace(desc), "\n", 2)[0],
		}
		if m := changeIDTrailer.FindAllStringSubmatch(desc, -1); len(m) > 0 {
			r.changeID = m[len(m)-1][1]
		}
		revs = append(revs, r)
	}
	return revs
}

const reviewer = "Human"

func (r Repo) pushCommand(ctx context.Context, rev string, target gerritTarget) *exec.Cmd {
	if !r.jj {
		return exec.CommandContext(ctx, "git", "push", target.remote, rev+":refs/for/"+target.branch+"%r="+reviewer)
	}
	return jjCommand(ctx, "gerrit", "upload",
		"-r", rev, "-b", target.branch, "--remote", target.remote, "--reviewer", reviewer)
}

func (c *Client) pushAndStamp(ctx context.Context, cmd *exec.Cmd, target gerritTarget, revs []revision, sessionTag string, stdout, stderr io.Writer) error {
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("push: %w", err)
	}
	return c.stamp(ctx, target, revs, sessionTag, stderr)
}

func (c *Client) stamp(ctx context.Context, target gerritTarget, revs []revision, sessionTag string, stderr io.Writer) error {
	if sessionTag == "" {
		fmt.Fprintln(stderr, "selected session ID not set; no provenance marker posted")
		return nil
	}
	seen := map[string]bool{}
	var problems []string
	for _, r := range revs {
		if seen[r.changeID] {
			continue
		}
		seen[r.changeID] = true
		change := target.project + "~" + target.branch + "~" + r.changeID
		if err := c.stampChange(ctx, change, sessionTag); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", r.changeID, err))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("push succeeded, but stamping failed: %s", strings.Join(problems, "; "))
	}
	return nil
}

const patchSetLevel = "/PATCHSET_LEVEL"

type stampComment struct {
	Message    string       `json:"message"`
	Unresolved bool         `json:"unresolved"`
	Author     *stampAuthor `json:"author,omitempty"`
}

type stampAuthor struct {
	Username string `json:"username"`
}

func (c *Client) stampChange(ctx context.Context, change, sessionTag string) error {
	path, err := resourcePath("changes", url.PathEscape(change))
	if err != nil {
		return err
	}
	var comments map[string][]stampComment
	if err := c.stampJSON(ctx, path+"/comments", &comments); err != nil {
		return err
	}
	for _, comment := range comments[patchSetLevel] {
		if comment.Message == sessionTag && !comment.Unresolved && comment.Author != nil && comment.Author.Username == "Agent" {
			return nil
		}
	}
	var detail struct {
		CurrentRevision string `json:"current_revision"`
	}
	if err := c.stampJSON(ctx, path+"/detail?o=ALL_REVISIONS&o=DETAILED_LABELS&o=MESSAGES&o=DETAILED_ACCOUNTS", &detail); err != nil {
		return err
	}
	if detail.CurrentRevision == "" {
		return errors.New("change has no current revision")
	}
	in := stampReview{Comments: map[string][]stampComment{patchSetLevel: {{Message: sessionTag}}}}
	_, err = c.request(ctx, http.MethodPost, path+"/revisions/"+url.PathEscape(detail.CurrentRevision)+"/review", in, http.StatusOK)
	return err
}

type stampReview struct {
	Comments map[string][]stampComment `json:"comments"`
}

func (c *Client) stampJSON(ctx context.Context, path string, dst any) error {
	data, err := c.request(ctx, http.MethodGet, path, nil, http.StatusOK)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte(")]}'\n")), dst); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}
