// Package gerrit manages Gerrit projects, enrollment, and change uploads.
package gerrit

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

var (
	ErrOperation     = errors.New("gerrit operation failed")
	ErrBranch        = errors.New("expected exactly one main or master branch and commit")
	ErrProjectExists = errors.New("Gerrit project already exists")
	ErrAgentBundle   = errors.New("expected a self-contained bundle of the first commit on main")
)

// RemoteBranch resolves the sole main or master branch and its exact tip.
func RemoteBranch(ctx context.Context, dir, remote, project string) (string, string, error) {
	out, err := runGit(ctx, dir, "ls-remote", "--refs", "--", remote, "refs/heads/main", "refs/heads/master")
	if err != nil {
		return "", "", fmt.Errorf("project %q: %w", project, err)
	}
	return parseRemoteBranch(string(out), project)
}

// ImportAgent creates a new agent project and establishes its first branch tip.
// The client must address the authority's local, authenticated Gerrit endpoint.
func (c *Client) ImportAgent(ctx context.Context, project string, bundle io.Reader) error {
	if err := security.ValidateAgentProject(project); err != nil {
		return err
	}
	repo, err := os.MkdirTemp("", "yah-track-*.git")
	if err != nil {
		return err
	}
	defer os.RemoveAll(repo)
	oid, err := readAgentBundle(ctx, repo, bundle)
	if err != nil {
		return err
	}
	return c.createAgentProject(ctx, repo, project, oid)
}

type Client struct {
	client *http.Client
	base   string
}

func NewClient(client *http.Client, base string) *Client {
	return &Client{client: client, base: strings.TrimRight(base, "/")}
}

// Upload proposes the selected changes for review, including saved jj workspace
// edits. The client must address the supermarket's agent Gerrit endpoint.
func (c *Client) Upload(ctx context.Context, sessionTag string, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	base, err := url.Parse(c.base)
	if err != nil {
		return err
	}
	repo, err := OpenRepo(ctx)
	if err != nil {
		return err
	}
	target, err := resolveTarget(ctx, repo, base)
	if err != nil {
		return err
	}
	revs, rev, err := repo.uploadSet(ctx, target)
	if err != nil {
		return err
	}
	if len(revs) == 0 {
		return fmt.Errorf("nothing to upload: %s is already on %s/%s", rev, target.remote, target.branch)
	}
	var missing []string
	for _, r := range revs {
		if r.changeID == "" {
			missing = append(missing, fmt.Sprintf("%s (%q)", r.commit[:min(len(r.commit), 12)], r.subject))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("revisions lack a Change-Id trailer: %s", strings.Join(missing, ", "))
	}
	return c.pushAndStamp(ctx, repo.pushCommand(ctx, rev, target), target, revs, sessionTag, stdout, stderr)
}

// CheckoutRoot returns the Git worktree root containing dir.
func CheckoutRoot(ctx context.Context, dir string) (string, error) {
	root, err := gitLine(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%w: resolve non-bare worktree: %w", ErrRepository, err)
	}
	return filepath.Clean(root), nil
}

// Repo is the Git or jj repository
// containing the current directory.
type Repo struct {
	jj bool
}

// OpenRepo detects the local repository, preferring
// jj for colocated worktrees.
func OpenRepo(ctx context.Context) (Repo, error) {
	jjRoot, jjErr := jjOutput(ctx, "root")
	gitRoot, gitErr := gitLine(ctx, "", "rev-parse", "--show-toplevel")
	switch {
	case jjErr != nil && gitErr != nil:
		return Repo{}, errors.Join(jjErr, gitErr)
	case gitErr != nil:
		return Repo{jj: true}, nil
	case jjErr != nil:
		return Repo{}, nil
	}
	if _, err := os.Stat(filepath.Join(gitRoot, ".jj")); !errors.Is(err, fs.ErrNotExist) {
		return Repo{jj: true}, nil
	}
	if rel, err := filepath.Rel(jjRoot, gitRoot); err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
		return Repo{}, nil
	}
	return Repo{jj: true}, nil
}

// Remotes reports configured remote URLs without contacting those
// remotes.
func (r Repo) Remotes(ctx context.Context) (map[string]string, error) {
	var (
		out string
		err error
	)
	if r.jj {
		out, err = jjOutput(ctx, "git", "remote", "list")
	} else {
		out, err = gitLine(ctx, "", "config", "--get-regexp", `^remote\..*\.url$`)
	}
	if err != nil {
		return nil, err
	}
	remotes := map[string]string{}
	for line := range strings.Lines(out) {
		name, rawURL, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		if !r.jj {
			name = strings.TrimSuffix(strings.TrimPrefix(name, "remote."), ".url")
		}
		remotes[name] = strings.TrimSpace(rawURL)
	}
	return remotes, nil
}

// Head is Git's HEAD, or jj's @ if described and @-
// otherwise.
func (r Repo) Head(ctx context.Context) (string, error) {
	if !r.jj {
		return gitLine(ctx, "", "rev-parse", "HEAD")
	}
	rev, err := jjOutput(ctx, "log", "--no-graph", "-r", "@", "-T", `if(description, "@", "@-")`)
	if err != nil {
		return "", err
	}
	return jjOutput(ctx, "log", "--no-graph", "-r", rev, "-T", "commit_id")
}

func (c *Client) verifyHuman(ctx context.Context) (map[string]any, error) {
	human, err := c.get(ctx, "/accounts/self")
	if err != nil {
		return nil, err
	}
	if human["username"] != "Human" {
		return nil, fmt.Errorf("%w: administrator identity is not Human", ErrOperation)
	}
	capabilities, err := c.get(ctx, "/accounts/self/capabilities")
	if err != nil {
		return nil, err
	}
	if capabilities["administrateServer"] != true {
		return nil, fmt.Errorf("%w: Human lacks administrateServer", ErrOperation)
	}
	return human, nil
}

func (c *Client) createProject(ctx context.Context, project string, createOnly bool) error {
	path, err := resourcePath("projects", url.PathEscape(project))
	if err != nil {
		return err
	}
	_, err = c.requestWithPrecondition(ctx, http.MethodPut, path, map[string]any{"create_empty_commit": false}, createOnly, http.StatusCreated)
	return err
}

func (c *Client) EnsureProject(ctx context.Context, project string) error {
	path, err := resourcePath("projects", url.PathEscape(project))
	if err != nil {
		return err
	}
	_, err = c.ensure(ctx, path, map[string]any{"create_empty_commit": false})
	return err
}

func (c *Client) SetHead(ctx context.Context, project, ref string) error {
	path, err := resourcePath("projects", url.PathEscape(project), "HEAD")
	if err != nil {
		return err
	}
	return c.put(ctx, path, map[string]any{"ref": ref})
}

func (c *Client) SetLinearPolicy(ctx context.Context, project string) error {
	projectPath, err := resourcePath("projects", url.PathEscape(project))
	if err != nil {
		return err
	}
	configPath, err := url.JoinPath(projectPath, "config")
	if err != nil {
		return fmt.Errorf("%w: build project config path: %w", ErrOperation, err)
	}
	accessPath, err := url.JoinPath(projectPath, "access")
	if err != nil {
		return fmt.Errorf("%w: build project access path: %w", ErrOperation, err)
	}
	policy := map[string]any{"submit_type": "REBASE_IF_NECESSARY", "use_content_merge": "TRUE", "reject_implicit_merges": "TRUE", "require_change_id": "TRUE", "create_new_change_for_all_not_in_target": "TRUE"}
	if err := c.put(ctx, configPath, policy); err != nil {
		return err
	}
	access, err := c.get(ctx, accessPath)
	if err != nil {
		return err
	}
	local, _ := access["local"].(map[string]any)
	for ref, value := range local {
		section, _ := value.(map[string]any)
		permissions, _ := section["permissions"].(map[string]any)
		if _, ok := permissions["pushMerge"]; !ok {
			continue
		}
		if err := c.removePushMerge(ctx, accessPath, ref); err != nil {
			return err
		}
	}
	config, err := c.get(ctx, configPath)
	if err != nil {
		return err
	}
	if config["submit_type"] != "REBASE_IF_NECESSARY" || !configBool(config["use_content_merge"]) || !configBool(config["reject_implicit_merges"]) || !configBool(config["require_change_id"]) || !configBool(config["create_new_change_for_all_not_in_target"]) {
		return fmt.Errorf("%w: %s linear policy verification failed", ErrOperation, project)
	}
	verified, err := c.get(ctx, accessPath)
	if err != nil {
		return err
	}
	encoded, _ := json.Marshal(verified["local"])
	if bytes.Contains(encoded, []byte(`"pushMerge"`)) {
		return fmt.Errorf("%w: %s retains pushMerge", ErrOperation, project)
	}
	return nil
}

func (c *Client) ensureImportAccess(ctx context.Context, project string) error {
	adminGroup, err := c.get(ctx, "/groups/Administrators")
	if err != nil {
		return err
	}
	adminID, ok := adminGroup["id"].(string)
	if !ok || adminID == "" {
		return fmt.Errorf("%w: Administrators group ID is absent", ErrOperation)
	}
	accessPath, err := resourcePath("projects", url.PathEscape(project), "access")
	if err != nil {
		return err
	}
	access, err := c.get(ctx, accessPath)
	if err != nil {
		return err
	}
	refs := []string{"refs/heads/*"}
	permissions := []struct {
		name  string
		force bool
	}{
		{name: "push", force: true},
		{name: "forgeAuthor"},
		{name: "forgeCommitter"},
		{name: "forgeServerAsCommitter"},
	}
	add := map[string]any{}
	for _, ref := range refs {
		missing := map[string]any{}
		for _, permission := range permissions {
			rule, exists := accessRule(access, ref, permission.name, adminID)
			if exists && rule["action"] != "ALLOW" {
				return fmt.Errorf("%w: Administrators has an explicit %v %s rule for %s on %s", ErrOperation, rule["action"], permission.name, ref, project)
			}
			if exists && (!permission.force || rule["force"] == true) {
				continue
			}
			allow := map[string]any{"action": "ALLOW"}
			if permission.force {
				allow["force"] = true
			}
			missing[permission.name] = map[string]any{"rules": map[string]any{adminID: allow}}
		}
		if len(missing) != 0 {
			add[ref] = map[string]any{"permissions": missing}
		}
	}
	if len(add) != 0 {
		if _, err := c.request(ctx, http.MethodPost, accessPath, map[string]any{"add": add}, http.StatusOK, http.StatusCreated); err != nil {
			return err
		}
	}
	verified, err := c.get(ctx, accessPath)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		for _, permission := range permissions {
			rule, exists := accessRule(verified, ref, permission.name, adminID)
			if !exists || rule["action"] != "ALLOW" || permission.force && rule["force"] != true {
				return fmt.Errorf("%w: Administrators %s verification failed for %s on %s", ErrOperation, permission.name, ref, project)
			}
		}
	}
	return nil
}

// EnsureGoImportAccess grants Human fast-forward import permissions for one
// exact branch ref.
func (c *Client) EnsureGoImportAccess(ctx context.Context, project, ref string) error {
	name, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || name == "" || strings.ContainsAny(name, "*?[:\\~^ \t\r\n") || strings.Contains(name, "${") {
		return fmt.Errorf("%w: expected an exact branch ref, got %q", ErrOperation, ref)
	}
	if _, err := c.verifyHuman(ctx); err != nil {
		return err
	}
	group, err := c.get(ctx, "/groups/Administrators")
	if err != nil {
		return err
	}
	id, ok := group["id"].(string)
	if !ok || id == "" {
		return fmt.Errorf("%w: Administrators group ID is absent", ErrOperation)
	}
	accessPath, err := resourcePath("projects", url.PathEscape(project), "access")
	if err != nil {
		return err
	}
	access, err := c.get(ctx, accessPath)
	if err != nil {
		return err
	}
	expected := []struct{ ref, permission string }{
		{ref, "push"},
		{ref, "forgeAuthor"},
		{ref, "forgeCommitter"},
		{ref, "forgeServerAsCommitter"},
		{"refs/for/" + ref, "pushMerge"},
	}
	add := map[string]any{}
	for _, entry := range expected {
		rule, exists := accessRule(access, entry.ref, entry.permission, id)
		if exists {
			if rule["action"] != "ALLOW" {
				return fmt.Errorf("%w: %s %s has conflicting %s rule", ErrOperation, project, entry.ref, entry.permission)
			}
			continue
		}
		section, ok := add[entry.ref].(map[string]any)
		if !ok {
			section = map[string]any{"permissions": map[string]any{}}
			add[entry.ref] = section
		}
		permissions := section["permissions"].(map[string]any)
		permissions[entry.permission] = map[string]any{"rules": map[string]any{id: map[string]any{"action": "ALLOW"}}}
	}
	if len(add) != 0 {
		if _, err := c.request(ctx, http.MethodPost, accessPath, map[string]any{"add": add}, http.StatusOK, http.StatusCreated); err != nil {
			return err
		}
	}
	verified, err := c.get(ctx, accessPath)
	if err != nil {
		return err
	}
	for _, entry := range expected {
		rule, exists := accessRule(verified, entry.ref, entry.permission, id)
		if !exists || rule["action"] != "ALLOW" {
			return fmt.Errorf("%w: %s %s %s verification failed", ErrOperation, project, entry.ref, entry.permission)
		}
	}
	return nil
}

func (c *Client) grantImportPushMerge(ctx context.Context, project string) error {
	adminGroup, err := c.get(ctx, "/groups/Administrators")
	if err != nil {
		return err
	}
	adminID, ok := adminGroup["id"].(string)
	if !ok || adminID == "" {
		return fmt.Errorf("%w: Administrators group ID is absent", ErrOperation)
	}
	accessPath, err := resourcePath("projects", url.PathEscape(project), "access")
	if err != nil {
		return err
	}
	add := map[string]any{"add": map[string]any{
		"refs/for/refs/heads/*": map[string]any{"permissions": map[string]any{
			"pushMerge": map[string]any{"rules": map[string]any{adminID: map[string]any{"action": "ALLOW"}}},
		}},
	}}
	if _, err := c.request(ctx, http.MethodPost, accessPath, add, http.StatusOK, http.StatusCreated); err != nil {
		return err
	}
	access, err := c.get(ctx, accessPath)
	if err != nil {
		return err
	}
	rule, exists := accessRule(access, "refs/for/refs/heads/*", "pushMerge", adminID)
	if !exists || rule["action"] != "ALLOW" {
		return fmt.Errorf("%w: Administrators pushMerge verification failed for refs/for/refs/heads/* on %s", ErrOperation, project)
	}
	return nil
}

func (c *Client) revokeImportPushMerge(ctx context.Context, project string) error {
	accessPath, err := resourcePath("projects", url.PathEscape(project), "access")
	if err != nil {
		return err
	}
	return c.removePushMerge(ctx, accessPath, "refs/for/refs/heads/*")
}

func (c *Client) removePushMerge(ctx context.Context, accessPath, ref string) error {
	remove := map[string]any{"remove": map[string]any{ref: map[string]any{"permissions": map[string]any{"pushMerge": map[string]any{"rules": map[string]any{}}}}}}
	_, err := c.request(ctx, http.MethodPost, accessPath, remove, http.StatusOK, http.StatusCreated)
	return err
}

func accessRule(access map[string]any, ref, permission, group string) (map[string]any, bool) {
	local, _ := access["local"].(map[string]any)
	section, _ := local[ref].(map[string]any)
	permissions, _ := section["permissions"].(map[string]any)
	permissionInfo, _ := permissions[permission].(map[string]any)
	rules, _ := permissionInfo["rules"].(map[string]any)
	rule, ok := rules[group].(map[string]any)
	return rule, ok
}

func resourcePath(segments ...string) (string, error) {
	resource, err := url.JoinPath("/", segments...)
	if err != nil {
		return "", fmt.Errorf("%w: build resource path: %w", ErrOperation, err)
	}
	return resource, nil
}

func configBool(value any) bool {
	entry, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if value, exists := entry["value"]; exists {
		result, ok := value.(bool)
		return ok && result
	}
	configured, ok := entry["configured_value"].(string)
	if !ok {
		return false
	}
	switch configured {
	case "TRUE":
		return true
	case "FALSE":
		return false
	case "INHERIT":
		result, _ := entry["inherited_value"].(bool)
		return result
	default:
		return false
	}
}

func (c *Client) ensure(ctx context.Context, path string, body any) (map[string]any, error) {
	data, err := c.request(ctx, http.MethodGet, path, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return nil, err
	}
	if data != nil {
		return decodeObject(data)
	}
	data, err = c.request(ctx, http.MethodPut, path, body, http.StatusOK, http.StatusCreated)
	if err != nil {
		return nil, err
	}
	return decodeObject(data)
}

func (c *Client) get(ctx context.Context, path string) (map[string]any, error) {
	data, err := c.request(ctx, http.MethodGet, path, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	return decodeObject(data)
}

func (c *Client) put(ctx context.Context, path string, body any) error {
	_, err := c.request(ctx, http.MethodPut, path, body, http.StatusOK, http.StatusCreated)
	return err
}

func (c *Client) request(ctx context.Context, method, path string, body any, statuses ...int) ([]byte, error) {
	return c.requestWithPrecondition(ctx, method, path, body, false, statuses...)
}

func (c *Client) requestWithPrecondition(ctx context.Context, method, path string, body any, createOnly bool, statuses ...int) ([]byte, error) {
	var encoded io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("%w: encode request: %w", ErrOperation, err)
		}
		encoded = bytes.NewReader(data)
	}
	path, query, _ := strings.Cut(path, "?")
	endpoint, err := url.JoinPath(c.base, path)
	if err != nil {
		return nil, fmt.Errorf("%w: build request URL: %w", ErrOperation, err)
	}
	if query != "" {
		endpoint += "?" + query
	}
	req, err := yetwork.NewRequest(ctx, method, endpoint, encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: build request: %w", ErrOperation, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if createOnly {
		req.Header.Set("If-None-Match", "*")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: request: %w", ErrOperation, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: read response: %w", ErrOperation, err)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: %s %s returned HTTP %d: refused at the trust boundary; do not retry, report to the USER", ErrOperation, method, path, resp.StatusCode)
	}
	if createOnly && (resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict) {
		return nil, fmt.Errorf("%w: %w: %s", ErrOperation, ErrProjectExists, path)
	}
	for _, status := range statuses {
		if resp.StatusCode == status {
			if status == http.StatusNotFound {
				return nil, nil
			}
			return data, nil
		}
	}
	return nil, fmt.Errorf("%w: %s %s returned HTTP %d", ErrOperation, method, path, resp.StatusCode)
}

func decodeObject(data []byte) (map[string]any, error) {
	data = bytes.TrimPrefix(data, []byte(")]}'\n"))
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, fmt.Errorf("%w: decode response: %w", ErrOperation, err)
	}
	return value, nil
}

type ChangeInfo struct {
	Project  string
	Branch   string
	Status   string
	Revision string
	Ref      string
}

func (c *Client) Change(ctx context.Context, change string) (ChangeInfo, error) {
	path, err := resourcePath("changes", url.PathEscape(change))
	if err != nil {
		return ChangeInfo{}, err
	}
	data, err := c.request(ctx, http.MethodGet, path+"?o=CURRENT_REVISION", nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return ChangeInfo{}, err
	}
	if data == nil {
		return ChangeInfo{}, fmt.Errorf("%w: change %s not found", ErrOperation, change)
	}
	var decoded struct {
		Project   string `json:"project"`
		Branch    string `json:"branch"`
		Status    string `json:"status"`
		Revision  string `json:"current_revision"`
		Revisions map[string]struct {
			Ref string `json:"ref"`
		} `json:"revisions"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte(")]}'\n")), &decoded); err != nil {
		return ChangeInfo{}, fmt.Errorf("%w: decode change: %w", ErrOperation, err)
	}
	info := ChangeInfo{
		Project:  decoded.Project,
		Branch:   decoded.Branch,
		Status:   decoded.Status,
		Revision: decoded.Revision,
		Ref:      decoded.Revisions[decoded.Revision].Ref,
	}
	if !validOID(info.Revision) || !strings.HasPrefix(info.Ref, "refs/changes/") || info.Project == "" || info.Branch == "" {
		return ChangeInfo{}, fmt.Errorf("%w: change %s has incomplete revision info", ErrOperation, change)
	}
	return info, nil
}
