package security

import (
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// ACLDecision is the result of an ACL check.
type ACLDecision int

const (
	ACLAllow        ACLDecision = iota // matched a capability
	ACLDenyUnknown                     // repo not in any capability → 403
	ACLDenyUnmapped                    // repo known but endpoint not listed → 403
	ACLMissingRepo
	ACLInvalidQualifier
	aclDenyQuery
)

// ACL matches GitHub API requests against
// configured capabilities.
type ACL struct {
	caps []aclCapability
}

type aclCapability struct {
	repos     []repoPattern
	endpoints []aclEndpoint
}

// repoPattern is a parsed repo glob: `*`,
// `owner/*`, or `owner/repo`.
type repoPattern struct {
	owner string // empty when kind is repoAny
	repo  string // empty when kind is repoAny or repoOwner
	kind  repoPatternKind
}

type repoPatternKind int

const (
	repoExact repoPatternKind = iota // owner/repo
	repoOwner                        // owner/*
	repoAny                          // *
)

// aclEndpoint is a parsed
// endpoint template like `GET
// /repos/{owner}/{repo}/issues`.
type aclEndpoint struct {
	method   string
	segments []endpointSegment
}

type endpointSegment struct {
	literal     string // non-empty for literal segments
	placeholder bool   // true for {param} segments
	number      bool
}

// matchRepo reports whether the pattern matches the
// given owner/repo.
func (p repoPattern) matchRepo(owner, repo string) bool {
	switch p.kind {
	case repoAny:
		return true
	case repoOwner:
		return p.owner == owner
	case repoExact:
		return p.owner == owner && p.repo == repo
	}
	return false
}

// matchEndpoint reports whether the endpoint template matches the
// given HTTP method and cleaned path.
func (e aclEndpoint) matchEndpoint(method, cleanPath string) bool {
	if e.method != method {
		return false
	}
	parts := splitPath(cleanPath)
	if len(parts) != len(e.segments) {
		return false
	}
	for i, seg := range e.segments {
		if seg.placeholder {
			if seg.number && !validEndpointNumber(parts[i]) {
				return false
			}
			continue
		}
		if parts[i] != seg.literal {
			return false
		}
	}
	return true
}

func validEndpointNumber(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(s)
	return err == nil && n > 0
}

// splitPath splits a cleaned path into
// segments, ignoring leading slash.
func splitPath(p string) []string {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func ParseACLConfig(raw map[string]ACLCapabilityConfig) (*ACL, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("ACL capabilities are empty")
	}

	var set ACL
	for name, cap := range raw {
		if len(cap.Repos) == 0 {
			return nil, fmt.Errorf("capability %q: no repos", name)
		}
		if len(cap.Endpoints) == 0 {
			return nil, fmt.Errorf("capability %q: no endpoints", name)
		}

		var c aclCapability
		for _, r := range cap.Repos {
			p, err := parseRepoPattern(r)
			if err != nil {
				return nil, fmt.Errorf("capability %q: %w", name, err)
			}
			c.repos = append(c.repos, p)
		}
		for _, e := range cap.Endpoints {
			ep, err := parseEndpoint(e)
			if err != nil {
				return nil, fmt.Errorf("capability %q: %w", name, err)
			}
			c.endpoints = append(c.endpoints, ep)
		}
		set.caps = append(set.caps, c)
	}

	return &set, nil
}

// parseRepoPattern parses a single repo pattern string.
func parseRepoPattern(s string) (repoPattern, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return repoPattern{}, fmt.Errorf("empty repo pattern")
	}
	if s == "*" {
		return repoPattern{kind: repoAny}, nil
	}
	before, after, ok := strings.Cut(s, "/")
	if !ok {
		return repoPattern{}, fmt.Errorf("repo pattern %q: missing owner/repo separator", s)
	}
	owner := strings.ToLower(before)
	repo := strings.ToLower(after)
	if owner == "" {
		return repoPattern{}, fmt.Errorf("repo pattern %q: empty owner", s)
	}
	if repo == "*" {
		return repoPattern{owner: owner, kind: repoOwner}, nil
	}
	if repo == "" {
		return repoPattern{}, fmt.Errorf("repo pattern %q: empty repo", s)
	}
	return repoPattern{
		owner: owner,
		repo:  repo,
		kind:  repoExact,
	}, nil
}

// parseEndpoint parses an endpoint template like
// `GET /repos/{owner}/{repo}/issues`.
func parseEndpoint(s string) (aclEndpoint, error) {
	s = strings.TrimSpace(s)
	method, tmpl, ok := strings.Cut(s, " ")
	if !ok || method == "" || tmpl == "" {
		return aclEndpoint{}, fmt.Errorf("endpoint %q: expected METHOD /path", s)
	}
	tmpl = path.Clean(tmpl)
	parts := splitPath(tmpl)
	if len(parts) == 0 {
		return aclEndpoint{}, fmt.Errorf("endpoint %q: empty path", s)
	}

	ep := aclEndpoint{method: method}
	for _, p := range parts {
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			ep.segments = append(ep.segments, endpointSegment{placeholder: true, number: p == "{number}"})
		} else {
			ep.segments = append(ep.segments, endpointSegment{literal: p})
		}
	}
	segments := ep.segments
	if len(segments) >= 4 && segments[0].canName("repos") {
		resource := segments[3]
		if (len(segments) == 4 && resource.canName("forks")) ||
			(method == "POST" && len(segments) == 4 && resource.canName("pulls")) ||
			(method == "GET" && resource.canName("tarball")) {
			return aclEndpoint{}, fmt.Errorf("unsupported GitHub endpoint %q", s)
		}
	}
	return ep, nil
}

func (s endpointSegment) canName(resource string) bool {
	return (s.placeholder && !s.number) || strings.EqualFold(s.literal, resource)
}

// GitHubRequest describes the path to
// forward and the repository references
// found in a /gh request. Owner and Repo
// come only from Path.
type GitHubRequest struct {
	Path       string
	Owner      string
	Repo       string
	QueryRepos []string
}

// Check authorizes the same cleaned API path the proxy will forward.
func (a *ACL) Check(method string, u *url.URL) (GitHubRequest, ACLDecision) {
	r := GitHubRequest{
		Path:       path.Clean(strings.TrimPrefix(u.Path, "/gh")),
		QueryRepos: ghQueryRepos(u.Query()),
	}
	r.Owner, r.Repo = ghRepoPath(r.Path)
	if r.Owner != "" {
		return r, a.match(method, r.Path, r.Owner, r.Repo)
	}
	// For search, use the first repo
	// qualifier to match the endpoint.
	// The PAT scope governs access to the
	// repositories in the query.
	if len(r.QueryRepos) == 0 {
		return r, ACLMissingRepo
	}
	owner, repo, _ := strings.Cut(r.QueryRepos[0], "/")
	if owner == "" || repo == "" {
		return r, ACLInvalidQualifier
	}
	if a.match(method, r.Path, strings.ToLower(owner), strings.ToLower(repo)) != ACLAllow {
		return r, aclDenyQuery
	}
	return r, ACLAllow
}

func ghRepoPath(apiPath string) (owner, repo string) {
	rest, ok := strings.CutPrefix(apiPath, "/repos/")
	if !ok {
		return "", ""
	}
	owner, rest, _ = strings.Cut(rest, "/")
	repo, _, _ = strings.Cut(rest, "/")
	if owner == "" || repo == "" {
		return "", ""
	}
	return strings.ToLower(owner), strings.ToLower(repo)
}

// ghQueryRepos extracts all repo:owner/repo
// references from the q query parameter.
func ghQueryRepos(query url.Values) []string {
	q := query.Get("q")
	var repos []string
	for token := range strings.FieldsSeq(q) {
		if strings.HasPrefix(token, "repo:") {
			candidate := token[len("repo:"):]
			if strings.Contains(candidate, "/") {
				repos = append(repos, candidate)
			}
		}
	}
	return repos
}

// match evaluates the ACL for the given method, cleaned path,
// and owner/repo. It returns [ACLAllow] if a matching capability
// exists, [ACLDenyUnknown] if the repo appears in no capability,
// or [ACLDenyUnmapped] if the repo is known but the method+path
// combination is not listed.
func (a *ACL) match(method, cleanPath, owner, repo string) ACLDecision {
	cleanPath = path.Clean(cleanPath)
	repoKnown := false
	for _, c := range a.caps {
		repoMatch := false
		for _, p := range c.repos {
			if p.matchRepo(owner, repo) {
				repoMatch = true
				break
			}
		}
		if !repoMatch {
			continue
		}
		repoKnown = true
		for _, e := range c.endpoints {
			if e.matchEndpoint(method, cleanPath) {
				return ACLAllow
			}
		}
	}
	if !repoKnown {
		return ACLDenyUnknown
	}
	return ACLDenyUnmapped
}

// StripGitHubScopeHeaders removes metadata
// exposing PAT scopes and client ID.
func StripGitHubScopeHeaders(h http.Header) {
	h.Del("X-OAuth-Scopes")
	h.Del("X-OAuth-Client-Id")
	h.Del("X-Accepted-OAuth-Scopes")
}
