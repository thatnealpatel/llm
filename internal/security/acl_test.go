package security

import (
	"net/url"
	"path"
	"testing"
)

func testACLConfig() map[string]ACLCapabilityConfig {
	return map[string]ACLCapabilityConfig{
		"search":   {Repos: []string{"*"}, Endpoints: []string{"GET /search/issues", "GET /search/code"}},
		"readonly": {Repos: []string{"golang/go"}, Endpoints: []string{"GET /repos/{owner}/{repo}/issues", "GET /repos/{owner}/{repo}/issues/{number}", "GET /repos/{owner}/{repo}/issues/{number}/comments"}},
		"issues":   {Repos: []string{"thatnealpatel/yah", "thatnealpatel/goof", "notnealpatel/*"}, Endpoints: []string{"GET /repos/{owner}/{repo}/issues", "GET /repos/{owner}/{repo}/issues/{number}", "GET /repos/{owner}/{repo}/issues/{number}/comments", "POST /repos/{owner}/{repo}/issues", "POST /repos/{owner}/{repo}/issues/{number}/comments", "PATCH /repos/{owner}/{repo}/issues/{number}", "GET /repos/{owner}/{repo}/labels"}},
	}
}

func TestParseACLConfigErrors(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]ACLCapabilityConfig
	}{
		{"Empty", nil},
		{"NoRepos", map[string]ACLCapabilityConfig{"cap": {Endpoints: []string{"GET /foo"}}}},
		{"NoEndpoints", map[string]ACLCapabilityConfig{"cap": {Repos: []string{"*"}}}},
		{"EmptyRepoPattern", map[string]ACLCapabilityConfig{"cap": {Repos: []string{""}, Endpoints: []string{"GET /foo"}}}},
		{"BadRepoNoSlash", map[string]ACLCapabilityConfig{"cap": {Repos: []string{"noslash"}, Endpoints: []string{"GET /foo"}}}},
		{"BadRepoEmptyOwner", map[string]ACLCapabilityConfig{"cap": {Repos: []string{"/repo"}, Endpoints: []string{"GET /foo"}}}},
		{"BadRepoEmptyRepo", map[string]ACLCapabilityConfig{"cap": {Repos: []string{"owner/"}, Endpoints: []string{"GET /foo"}}}},
		{"BadEndpointNoMethod", map[string]ACLCapabilityConfig{"cap": {Repos: []string{"*"}, Endpoints: []string{"/foo"}}}},
		{"BadEndpointEmptyPath", map[string]ACLCapabilityConfig{"cap": {Repos: []string{"*"}, Endpoints: []string{"GET"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseACLConfig(tt.config); err == nil {
				t.Errorf("ParseACLConfig(%v) = nil error, want error", tt.config)
			}
		})
	}
}

func TestRepoPatternMatch(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		owner   string
		repo    string
		want    bool
	}{
		{"AnyMatchesAnything", "*", "foo", "bar", true},
		{"OwnerGlobMatch", "notnealpatel/*", "notnealpatel", "proofs", true},
		{"OwnerGlobNoMatchPrefix", "owner/*", "owner-evil", "x", false},
		{"OwnerGlobNoMatchDifferent", "alice/*", "bob", "repo", false},
		{"ExactMatch", "thatnealpatel/yah", "thatnealpatel", "yah", true},
		{"ExactNoMatchRepo", "thatnealpatel/yah", "thatnealpatel", "goof", false},
		{"ExactNoMatchOwner", "thatnealpatel/yah", "notnealpatel", "yah", false},
		{"OwnerGlobEmptyRepo", "notnealpatel/*", "notnealpatel", "", true},
		{"EmptyOwner", "*", "", "repo", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := parseRepoPattern(tt.pattern)
			if err != nil {
				t.Fatalf("parseRepoPattern(%q): %v", tt.pattern, err)
			}
			if got := p.matchRepo(tt.owner, tt.repo); got != tt.want {
				t.Errorf("matchRepo(%q, %q) = %v, want %v", tt.owner, tt.repo, got, tt.want)
			}
		})
	}
}

func TestEndpointMatch(t *testing.T) {
	tests := []struct {
		name     string
		template string
		method   string
		path     string
		want     bool
	}{
		{
			"ExactMatch",
			"POST /repos/{owner}/{repo}/issues",
			"POST", "/repos/alice/hello/issues",
			true,
		},
		{
			"WrongMethod",
			"POST /repos/{owner}/{repo}/issues",
			"GET", "/repos/alice/hello/issues",
			false,
		},
		{
			"ExtraSegment",
			"POST /repos/{owner}/{repo}/issues",
			"POST", "/repos/alice/hello/issues/extra",
			false,
		},
		{
			"TooFewSegments",
			"GET /repos/{owner}/{repo}/issues/{number}",
			"GET", "/repos/alice/hello/issues",
			false,
		},
		{
			"PlaceholderNumber",
			"GET /repos/{owner}/{repo}/issues/{number}",
			"GET", "/repos/alice/hello/issues/42",
			true,
		},
		{
			"SearchNoPlaceholder",
			"GET /search/issues",
			"GET", "/search/issues",
			true,
		},
		{
			"LabelName",
			"GET /repos/{owner}/{repo}/labels/{name}",
			"GET", "/repos/alice/hello/labels/bug",
			true,
		},
		{
			"LiteralMismatch",
			"GET /repos/{owner}/{repo}/issues",
			"GET", "/repos/alice/hello/labels",
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ep, err := parseEndpoint(tt.template)
			if err != nil {
				t.Fatalf("parseEndpoint(%q): %v", tt.template, err)
			}
			if got := ep.matchEndpoint(tt.method, tt.path); got != tt.want {
				t.Errorf("matchEndpoint(%q, %q) = %v, want %v", tt.method, tt.path, got, tt.want)
			}
		})
	}
}

func TestACLCheck(t *testing.T) {
	acl, err := ParseACLConfig(testACLConfig())
	if err != nil {
		t.Fatalf("parseACL: %v", err)
	}
	tests := []struct {
		name   string
		method string
		path   string
		owner  string
		repo   string
		want   ACLDecision
	}{
		// search: repos ["*"]
		{
			"SearchIssuesAllowed",
			"GET", "/search/issues",
			"golang", "go",
			ACLAllow,
		},
		{
			"SearchCodeAllowed",
			"GET", "/search/code",
			"golang", "go",
			ACLAllow,
		},
		// issues: repos [thatnealpatel/yah,
		// thatnealpatel/goof, notnealpatel/*]
		{
			"IssueViewAllowed",
			"GET", "/repos/thatnealpatel/yah/issues/186",
			"thatnealpatel", "yah",
			ACLAllow,
		},
		{
			"IssueViewCommentsAllowed",
			"GET", "/repos/thatnealpatel/yah/issues/186/comments",
			"thatnealpatel", "yah",
			ACLAllow,
		},
		{
			"IssueCreateAllowed",
			"POST", "/repos/notnealpatel/proofs/issues",
			"notnealpatel", "proofs",
			ACLAllow,
		},
		{
			"IssueCommentAllowed",
			"POST", "/repos/thatnealpatel/goof/issues/42/comments",
			"thatnealpatel", "goof",
			ACLAllow,
		},
		{
			"IssuePatchAllowed",
			"PATCH", "/repos/notnealpatel/proofs/issues/1",
			"notnealpatel", "proofs",
			ACLAllow,
		},
		{
			"LabelsAllowed",
			"GET", "/repos/thatnealpatel/yah/labels",
			"thatnealpatel", "yah",
			ACLAllow,
		},
		{
			"ReadonlyIssueViewAllowed",
			"GET", "/repos/golang/go/issues/652",
			"golang", "go",
			ACLAllow,
		},
		{
			"ReadonlyIssueListAllowed",
			"GET", "/repos/golang/go/issues",
			"golang", "go",
			ACLAllow,
		},
		{
			"ReadonlyIssueCommentsCollisionDenied",
			"GET", "/repos/golang/go/issues/comments",
			"golang", "go",
			ACLDenyUnmapped,
		},
		{
			"ReadonlyIssueEventsCollisionDenied",
			"GET", "/repos/golang/go/issues/events",
			"golang", "go",
			ACLDenyUnmapped,
		},
		{
			"ReadonlyIssueZeroDenied",
			"GET", "/repos/golang/go/issues/0",
			"golang", "go",
			ACLDenyUnmapped,
		},
		{
			"ReadonlyIssueNegativeDenied",
			"GET", "/repos/golang/go/issues/-1",
			"golang", "go",
			ACLDenyUnmapped,
		},
		{
			"ReadonlyIssueSignedDenied",
			"GET", "/repos/golang/go/issues/+1",
			"golang", "go",
			ACLDenyUnmapped,
		},
		{
			"ReadonlyIssueDecimalDenied",
			"GET", "/repos/golang/go/issues/1.5",
			"golang", "go",
			ACLDenyUnmapped,
		},
		{
			"ReadonlyIssueOverflowDenied",
			"GET", "/repos/golang/go/issues/999999999999999999999999999999999999",
			"golang", "go",
			ACLDenyUnmapped,
		},
		{
			"ReadonlyIssueCommentsAllowed",
			"GET", "/repos/golang/go/issues/652/comments",
			"golang", "go",
			ACLAllow,
		},
		{
			"ReadonlyIssueMutationDenied",
			"PATCH", "/repos/golang/go/issues/652",
			"golang", "go",
			ACLDenyUnmapped,
		},
		{
			"IssuesDeniedUnmappedRepo",
			"GET", "/repos/random/stranger/issues",
			"random", "stranger",
			ACLDenyUnmapped,
		},
		{
			"UnmappedEndpointKnownRepo",
			"DELETE", "/repos/golang/go/issues/1",
			"golang", "go",
			ACLDenyUnmapped,
		},
		// Endpoint that doesn't exist anywhere.
		{
			"UnmappedMethodKnownRepo",
			"PUT", "/repos/thatnealpatel/yah/releases",
			"thatnealpatel", "yah",
			ACLDenyUnmapped,
		},
		// Path traversal: cleaned path should
		// not bypass templates.
		{
			"TraversalCleaned",
			"GET", "/repos/thatnealpatel/yah/issues/../../../etc/passwd",
			"thatnealpatel", "yah",
			ACLDenyUnmapped,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := acl.match(tt.method, tt.path, tt.owner, tt.repo); got != tt.want {
				t.Errorf("check(%q, %q, %q/%q) = %v, want %v",
					tt.method, tt.path, tt.owner, tt.repo, got, tt.want)
			}
		})
	}
}

func TestACLCheckUnknownRepo(t *testing.T) {
	// Minimal config with no wildcard — only exact repos.
	acl, err := ParseACLConfig(map[string]ACLCapabilityConfig{"cap": {Repos: []string{"alice/hello"}, Endpoints: []string{"GET /repos/{owner}/{repo}/issues"}}})
	if err != nil {
		t.Fatalf("parseACL: %v", err)
	}

	tests := []struct {
		name   string
		method string
		path   string
		owner  string
		repo   string
		want   ACLDecision
	}{
		{
			"KnownRepoAllowed",
			"GET", "/repos/alice/hello/issues",
			"alice", "hello",
			ACLAllow,
		},
		{
			"KnownRepoUnmapped",
			"POST", "/repos/alice/hello/issues",
			"alice", "hello",
			ACLDenyUnmapped,
		},
		{
			"UnknownRepo",
			"GET", "/repos/bob/world/issues",
			"bob", "world",
			ACLDenyUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := acl.match(tt.method, tt.path, tt.owner, tt.repo); got != tt.want {
				t.Errorf("check(%q, %q, %q/%q) = %v, want %v",
					tt.method, tt.path, tt.owner, tt.repo, got, tt.want)
			}
		})
	}
}

func TestACLOwnerGlobSecurity(t *testing.T) {
	// owner/* must not match owner-evil/x (prefix attack).
	acl, err := ParseACLConfig(map[string]ACLCapabilityConfig{"cap": {Repos: []string{"owner/*"}, Endpoints: []string{"GET /repos/{owner}/{repo}/issues"}}})
	if err != nil {
		t.Fatalf("parseACL: %v", err)
	}

	tests := []struct {
		name  string
		owner string
		repo  string
		want  ACLDecision
	}{
		{"OwnerMatch", "owner", "repo", ACLAllow},
		{"OwnerEvilNoMatch", "owner-evil", "x", ACLDenyUnknown},
		{"OwnerPrefixNoMatch", "ownerx", "repo", ACLDenyUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := acl.match("GET", path.Join("/repos", tt.owner, tt.repo, "issues"), tt.owner, tt.repo); got != tt.want {
				t.Errorf("check for %s/%s = %v, want %v", tt.owner, tt.repo, got, tt.want)
			}
		})
	}
}

func TestACLCaseInsensitive(t *testing.T) {
	acl, err := ParseACLConfig(map[string]ACLCapabilityConfig{"cap": {Repos: []string{"Alice/Hello"}, Endpoints: []string{"GET /repos/{owner}/{repo}/issues"}}})
	if err != nil {
		t.Fatalf("parseACL: %v", err)
	}

	// Config patterns are lowercased at parse time to match GitHub's
	// case-insensitive repo semantics. Callers also lowercase.
	if got, want := acl.match("GET", "/repos/alice/hello/issues", "alice", "hello"), ACLAllow; got != want {
		t.Errorf("lowercase: got %v, want %v", got, want)
	}
}

func TestGHOwnerRepoExtraction(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		wantOwner string
		wantRepo  string
	}{
		{"ReposPath", "/repos/owner/repo/issues", "owner", "repo"},
		{"ReposPathNoTrailing", "/repos/owner/repo", "owner", "repo"},
		{"ReposPathDeep", "/repos/owner/repo/issues/1/comments", "owner", "repo"},
		{"NoRepo", "/users/me", "", ""},
		{"ReposNoSlash", "/repos/owner", "", ""},
		{"SearchPath", "/search/issues", "", ""},
		{"CaseNormalized", "/repos/Owner/Repo/issues", "owner", "repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotOwner, gotRepo := ghRepoPath(tt.path)
			if gotOwner != tt.wantOwner {
				t.Errorf("owner = %q, want %q", gotOwner, tt.wantOwner)
			}
			if gotRepo != tt.wantRepo {
				t.Errorf("repo = %q, want %q", gotRepo, tt.wantRepo)
			}
		})
	}
}

func TestGHQueryRepoExtraction(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"SingleRepo", "q=is:issue+repo:owner/repo", []string{"owner/repo"}},
		{"MultipleTokens", "q=is:open+repo:foo/bar+label:bug", []string{"foo/bar"}},
		{"TwoRepos", "q=repo:a/b+repo:c/d", []string{"a/b", "c/d"}},
		{"NoRepo", "q=is:issue", nil},
		{"EmptyQuery", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, _ := url.ParseQuery(tt.query)
			got := ghQueryRepos(q)
			if len(got) != len(tt.want) {
				t.Errorf("ghQueryRepos = %v, want %v", got, tt.want)
				return
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("ghQueryRepos[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestACLRequestRepo(t *testing.T) {
	acl, err := ParseACLConfig(map[string]ACLCapabilityConfig{"issues": {Repos: []string{"a/b"}, Endpoints: []string{"GET /search/issues", "GET /repos/{owner}/{repo}/issues"}}})
	if err != nil {
		t.Fatalf("ParseACLConfig: %v", err)
	}
	for _, tc := range []struct {
		path, query string
		want        ACLDecision
	}{
		{"/gh/repos/x/y/issues", "q=repo:a/b", ACLDenyUnknown},
		{"/gh/search/issues", "q=repo:A/B+repo:x/y", ACLAllow},
		{"/gh/search/issues", "q=repo:x/y+repo:a/b", aclDenyQuery},
		{"/gh/search/issues", "q=repo:/b+repo:a/b", ACLInvalidQualifier},
	} {
		_, got := acl.Check("GET", &url.URL{Path: tc.path, RawQuery: tc.query})
		if got != tc.want {
			t.Errorf("Check(%s?%s) = %v, want %v", tc.path, tc.query, got, tc.want)
		}
	}
}
