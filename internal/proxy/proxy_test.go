package proxy

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pelletier/go-toml/v2"
	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/ratelimit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/views"
)

func testProxy(t *testing.T, secretsDir string, client *http.Client) (*proxy, error) {
	t.Helper()
	logger := discardLogger()
	p, err := newProxyBase(logger, secretsDir, "", new(local.Client), proxyTestClient(client))
	if err != nil {
		return nil, err
	}
	p.journal = newTestInferenceJournal(t)
	return p, nil
}

func proxyTestClient(serverClient *http.Client) *http.Client {
	client := newProxyHTTPClient()
	client.Transport = serverClient.Transport
	return client
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func primaryCodexAccount(options codex.AuthOptions) map[string]*codex.Auth {
	return map[string]*codex.Auth{"primary": codex.NewAuth(options)}
}

func TestNewConfiguredProxyLoadsCodexHostRouting(t *testing.T) {
	secretsDir := t.TempDir()
	if err := os.Chmod(secretsDir, 0o700); err != nil {
		t.Fatalf("secure secrets directory: %v", err)
	}
	for _, name := range []string{"primary.json", "research.json"} {
		if err := os.WriteFile(filepath.Join(secretsDir, name), []byte("credential"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	config := security.DefaultProxyConfig()
	config.Codex["primary"] = "primary.json"
	config.Codex["research"] = "research.json"
	config.CodexHosts["designated"] = "research"
	p, err := newConfiguredProxy(discardLogger(), secretsDir, "", nil, http.DefaultClient, config)
	if err != nil {
		t.Fatalf("newConfiguredProxy: %v", err)
	}
	if got, want := p.codexAuthForPeer("ordinary.tailnet"), p.codexAccounts["primary"]; got != want {
		t.Errorf("ordinary auth = %p, want %p", got, want)
	}
	if got, want := p.codexAuthForPeer("designated.tailnet"), p.codexAccounts["research"]; got != want {
		t.Errorf("designated auth = %p, want %p", got, want)
	}
	if got, want := p.codexAuthForPeer("designated-other.tailnet"), p.codexAccounts["primary"]; got != want {
		t.Errorf("nonmatching auth = %p, want %p", got, want)
	}
}

type proxyLoggerStatus struct {
	status *ipnstate.Status
}

func (s proxyLoggerStatus) Status(context.Context) (*ipnstate.Status, error) {
	return s.status, nil
}

func taggedSupermarketStatus(address string) proxyLoggerStatus {
	tags := views.SliceOf([]string{security.TagSupermarket})
	return proxyLoggerStatus{status: &ipnstate.Status{Self: &ipnstate.PeerStatus{
		Tags:         &tags,
		TailscaleIPs: []netip.Addr{netip.MustParseAddr(address)},
	}}}
}

func TestNewProxyLoggerTeesTaggedSupermarketAndLocalFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			remoteURL  string
			remoteBody []byte
		)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			remoteURL = "http://" + r.Host + r.RequestURI
			if got, want := r.TLS == nil, true; got != want {
				t.Errorf("unencrypted remote log = %t, want %t", got, want)
			}
			var err error
			remoteBody, err = io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read remote log: %v", err)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		up := httptest.NewTestServer(t, handler)
		client := up.Client()
		logPath := filepath.Join(t.TempDir(), "proxy.txt")
		logger, f, flush, err := newProxyLogger(t.Context(), logPath, taggedSupermarketStatus("100.64.0.9"), client)
		if err != nil {
			t.Fatalf("newProxyLogger: %v", err)
		}
		logger.Debug("proxy audit")
		flush()
		if err := f.Close(); err != nil {
			t.Fatalf("close local log: %v", err)
		}

		localBody, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read local log: %v", err)
		}
		if got, want := strings.Contains(string(localBody), "proxy audit"), true; got != want {
			t.Errorf("local log contains message = %t, want %t", got, want)
		}
		if got, want := remoteURL, "http://100.64.0.9:9001/logs"; got != want {
			t.Errorf("remote URL = %q, want %q", got, want)
		}
		if got, want := strings.Contains(string(remoteBody), `"msg":"proxy audit"`), true; got != want {
			t.Errorf("remote log contains message = %t, want %t", got, want)
		}
		if got, want := strings.Contains(string(remoteBody), `"component":"proxy"`), true; got != want {
			t.Errorf("remote log contains component = %t, want %t", got, want)
		}
	})
}

const testACLTOML = `
[capabilities.all]
repos = ["*"]
endpoints = ["GET /repos/{owner}/{repo}/issues", "GET /repos/{owner}/{repo}/issues/{number}", "GET /repos/{owner}/{repo}/issues/{number}/comments", "POST /repos/{owner}/{repo}/issues", "POST /repos/{owner}/{repo}/issues/{number}/comments", "PATCH /repos/{owner}/{repo}/issues/{number}", "GET /repos/{owner}/{repo}/labels", "GET /search/issues", "GET /search/code"]
`

func testACLFromTOML(t *testing.T, input string) *security.ACL {
	t.Helper()
	var fixture struct {
		Capabilities map[string]security.ACLCapabilityConfig `toml:"capabilities"`
	}
	if err := toml.Unmarshal([]byte(input), &fixture); err != nil {
		t.Fatalf("decode ACL fixture: %v", err)
	}
	acl, err := security.ParseACLConfig(fixture.Capabilities)
	if err != nil {
		t.Fatalf("parse ACL fixture: %v", err)
	}
	return acl
}

// newTestProxy builds a proxy
// wired to its in-memory transport
// (synctest-safe).
func newTestProxy(t *testing.T) *proxy {
	t.Helper()
	p, err := testProxy(t, "", http.DefaultClient)
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	return p
}

// terminalErrorReadCloser returns err
// with the final body bytes.
type terminalErrorReadCloser struct {
	data     []byte
	readErr  error
	closeErr error
}

func (r *terminalErrorReadCloser) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		if r.readErr == nil {
			return 0, io.EOF
		}
		err := r.readErr
		r.readErr = nil
		return 0, err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) != 0 {
		return n, nil
	}
	err := r.readErr
	r.readErr = nil
	return n, err
}

func (r *terminalErrorReadCloser) Close() error { return r.closeErr }

func TestGHOwnerRepoExtraction(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		wantOwner string
		wantRepo  string
	}{
		{"repos path", "/repos/owner/repo/issues", "owner", "repo"},
		{"repos path no trailing", "/repos/owner/repo", "owner", "repo"},
		{"repos path deep", "/repos/owner/repo/issues/1/comments", "owner", "repo"},
		{"no repo", "/users/me", "", ""},
		{"repos no slash", "/repos/owner", "", ""},
		{"search path", "/search/issues", "", ""},
		{"case normalized", "/repos/Owner/Repo/issues", "owner", "repo"},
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
		{"single repo", "q=is:issue+repo:owner/repo", []string{"owner/repo"}},
		{"multiple tokens", "q=is:open+repo:foo/bar+label:bug", []string{"foo/bar"}},
		{"two repos", "q=repo:a/b+repo:c/d", []string{"a/b", "c/d"}},
		{"no repo", "q=is:issue", nil},
		{"empty query", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, _ := url.ParseQuery(tt.query)
			got := ghQueryRepos(q)
			if len(got) != len(tt.want) {
				t.Fatalf("ghQueryRepos = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("ghQueryRepos[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// newGHTestProxy builds a proxy with /gh wired to a fake GitHub API server.
func newGHTestProxy(t *testing.T, ghUpstream *httptest.Server, aclTOML string) *proxy {
	t.Helper()
	return newGHTestProxyACL(t, ghUpstream, testACLFromTOML(t, aclTOML))
}

func newGHTestProxyACL(t *testing.T, ghUpstream *httptest.Server, acl *security.ACL) *proxy {
	t.Helper()
	p, err := testProxy(t, "", ghUpstream.Client())
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	p.github = &githubConfig{pat: "ghp_test_token", acl: acl}
	return p
}

func TestGHACLEnforcement(t *testing.T) {
	const aclTOML = `
[capabilities.issues]
repos = ["allowed/repo"]
endpoints = ["GET /repos/{owner}/{repo}/issues"]
`
	var (
		gotPath       string
		upstreamCalls int
	)
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	p := newGHTestProxy(t, ghUp, aclTOML)

	tests := []struct {
		name              string
		path              string
		wantStatus        int
		wantUpstreamCalls int
		wantUpstreamPath  string
	}{
		{
			name:              "Authorized",
			path:              "/gh/repos/allowed/repo/issues",
			wantStatus:        http.StatusOK,
			wantUpstreamCalls: 1,
			wantUpstreamPath:  "/repos/allowed/repo/issues",
		},
		{
			name:       "UnknownRepo",
			path:       "/gh/repos/evil/repo/issues",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "Traversal",
			path:       "/gh/repos/allowed/repo/../../evil/repo/issues",
			wantStatus: http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstreamCalls = 0
			gotPath = ""
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, tt.wantStatus; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := upstreamCalls, tt.wantUpstreamCalls; got != want {
				t.Errorf("upstream calls = %d, want %d", got, want)
			}
			if got, want := gotPath, tt.wantUpstreamPath; got != want {
				t.Errorf("upstream path = %q, want %q", got, want)
			}
		})
	}
}

func TestGHSearchLinkRewrite(t *testing.T) {
	const upstreamLink = `<https://api.github.com/search/issues?q=repo%3Aowner%2Frepo+x&page=2>; rel="next", <https://api.github.com/search/issues?q=repo%3Aowner%2Frepo+x&page=7>; rel="last"`
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", upstreamLink)
		w.Write([]byte(`{"total_count":0,"incomplete_results":false,"items":[]}`))
	}))
	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/search/issues?q=repo%3Aowner%2Frepo+x&per_page=100", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d; body=%q", got, want, w.Body.String())
	}
	want := `<http://example.com/gh/search/issues?q=repo%3Aowner%2Frepo+x&page=2>; rel="next", <http://example.com/gh/search/issues?q=repo%3Aowner%2Frepo+x&page=7>; rel="last"`
	if got := w.Header().Get("Link"); got != want {
		t.Errorf("Link = %q, want %q", got, want)
	}
}

func TestGHSearchShapesBody(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"total_count":1,"incomplete_results":false,"items":[{"number":7,"title":"hello","comments":3,"body":"hé","body_text":"secret","body_html":"<p>secret</p>","text_matches":[{"fragment":"secret"}],"unknown":"drop"}]}`)
	}))
	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/search/issues?q=repo%3Aowner%2Frepo", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	var envelope struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := len(envelope.Items), 1; got != want {
		t.Fatalf("items length = %d, want %d", got, want)
	}
	item := envelope.Items[0]
	for _, name := range []string{"labels", "assignees"} {
		if value, exists := item[name]; !exists || value != nil {
			t.Errorf("%s = %v (present %t), want null", name, value, exists)
		}
	}
	if got, want := item["number"], float64(7); got != want {
		t.Errorf("number = %v, want %v", got, want)
	}
	if got, want := item["comments"], float64(3); got != want {
		t.Errorf("comments = %v, want %v", got, want)
	}
	if got, want := item["title"], "hello"; got != want {
		t.Errorf("title = %v, want %v", got, want)
	}
	if got, want := w.Header().Get("Content-Length"), strconv.Itoa(w.Body.Len()); got != want {
		t.Errorf("Content-Length = %q, want %q", got, want)
	}
	if got, want := item["body_present"], true; got != want {
		t.Errorf("body_present = %v, want %v", got, want)
	}
	if got, want := item["body_bytes"], float64(3); got != want {
		t.Errorf("body_bytes = %v, want %v", got, want)
	}
	for _, field := range []string{"body", "body_text", "body_html", "text_matches", "unknown"} {
		if _, ok := item[field]; ok {
			t.Errorf("item contains %q = %v, want false", field, ok)
		}
	}
}

func TestGHIssueComposesTimeline(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/allowed/repo/issues/1":
			fmt.Fprint(w, `{"id":1,"title":"issue"}`)
		case "/repos/allowed/repo/issues/1/timeline":
			fmt.Fprint(w, `[{"id":10,"event":"mentioned","actor":{"login":"octo"},"created_at":"2025-01-01T00:00:00Z","body":"drop"},{"event":"committed","sha":"abc"},{"event":"line-commented","comments":[]},{"event":"commit-commented","commit_id":"abc","comments":[]}]`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"repository":{"issueOrPullRequest":{"comments":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	var envelope struct {
		Issue    map[string]any   `json:"issue"`
		Timeline []map[string]any `json:"timeline"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := envelope.Issue["title"], "issue"; got != want {
		t.Errorf("issue title = %v, want %v", got, want)
	}
	if got, want := len(envelope.Timeline), 4; got != want {
		t.Fatalf("timeline length = %d, want %d", got, want)
	}
	if _, ok := envelope.Timeline[0]["body"]; ok {
		t.Errorf("mention contains body = %v, want false", ok)
	}
	for i, want := range []string{"committed", "line-commented", "commit-commented"} {
		event := envelope.Timeline[i+1]
		if got := event["event"]; got != want {
			t.Errorf("event = %v, want %v", got, want)
		}
		if _, got := event["id"]; got {
			t.Errorf("%s has id = %v, want false", want, got)
		}
	}
}

func TestGHSearchBodySemantics(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantPresent bool
		wantBytes   int
	}{
		{"Missing", "", false, 0},
		{"Null", `,"body":null`, false, 0},
		{"Empty", `,"body":""`, false, 0},
		{"Unicode", `,"body":"界🙂"`, true, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := []byte(`{"total_count":1,"incomplete_results":false,"items":[{"comments":0` + tt.body + `}]}`)
			shaped, err := shapeGHSearch(upstream)
			if err != nil {
				t.Fatalf("shapeGHSearch: %v", err)
			}
			var envelope struct {
				Items []struct {
					BodyPresent bool `json:"body_present"`
					BodyBytes   int  `json:"body_bytes"`
				} `json:"items"`
			}
			if err := json.Unmarshal(shaped, &envelope); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got, want := len(envelope.Items), 1; got != want {
				t.Fatalf("items length = %d, want %d", got, want)
			}
			if got, want := envelope.Items[0].BodyPresent, tt.wantPresent; got != want {
				t.Errorf("body_present = %v, want %v", got, want)
			}
			if got, want := envelope.Items[0].BodyBytes, tt.wantBytes; got != want {
				t.Errorf("body_bytes = %d, want %d", got, want)
			}
		})
	}
}

func TestGHSearchMalformedSuccess(t *testing.T) {
	const secret = "raw upstream secret"
	tests := []struct {
		name string
		body string
	}{
		{"JSON", `{"items":[` + secret},
		{"BodyType", `{"total_count":1,"incomplete_results":false,"items":[{"comments":0,"body":{"secret":"` + secret + `"}}]}`},
		{"CommentsType", `{"total_count":1,"incomplete_results":false,"items":[{"comments":"many","body":"` + secret + `"}]}`},
		{"MissingTotalCount", `{"incomplete_results":false,"items":[]}`},
		{"NullTotalCount", `{"total_count":null,"incomplete_results":false,"items":[]}`},
		{"TotalCountType", `{"total_count":"1","incomplete_results":false,"items":[]}`},
		{"MissingIncompleteResults", `{"total_count":0,"items":[]}`},
		{"NullIncompleteResults", `{"total_count":0,"incomplete_results":null,"items":[]}`},
		{"IncompleteResultsType", `{"total_count":0,"incomplete_results":0,"items":[]}`},
		{"MissingItems", `{"total_count":0,"incomplete_results":false}`},
		{"NullItems", `{"total_count":0,"incomplete_results":false,"items":null}`},
		{"ItemsType", `{"total_count":0,"incomplete_results":false,"items":{}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tt.body)
			}))
			p := newGHTestProxy(t, ghUp, testACLTOML)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/search/issues?q=repo:owner/repo", nil)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, http.StatusBadGateway; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := strings.Contains(w.Body.String(), secret), false; got != want {
				t.Errorf("body contains upstream input = %v, want %v", got, want)
			}
		})
	}
}

func TestGHIssueTimelinePaginationAndShaping(t *testing.T) {
	var timelineCalls, graphQLCalls int
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/allowed/repo/issues/1":
			fmt.Fprint(w, `{"id":1,"title":"issue","body":"selected issue body"}`)
		case "/repos/allowed/repo/issues/1/timeline":
			timelineCalls++
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `[
					{"id":3,"event":"renamed","created_at":"3","rename":{"from":"old","to":"new","body":"drop"},"body":"drop"},
					{"id":4,"event":"mentioned","created_at":"4","body":"drop"},
					{"event":"cross-referenced","created_at":"5","source":{"type":"issue","issue":{"number":9,"title":"source","state":"open","html_url":"https://example/9","body":"source body","repository":{"name":"repo","full_name":"other/repo","owner":{"login":"other","id":8,"body":"drop"},"body":"drop"}}}},
					{"id":6,"event":"labeled","created_at":"6","label":{"name":"bug","color":"f00","body":"drop"}},
					{"id":7,"event":"closed","created_at":"7","state":"closed","state_reason":"completed","commit_id":"closed-abc","commit_url":"https://example/closed-abc","body":"drop"},
					{"id":8,"event":"referenced","created_at":"8","commit_id":"abc","commit_url":"https://example/abc","body":"drop"},
					{"id":9,"event":"future-event","created_at":"9","label":{"name":"drop"},"body":"drop"}
				]`)
				return
			}
			w.Header().Set("Link", `<https://api.github.com/repos/allowed/repo/issues/1/timeline?per_page=100&page=2>; rel="next"`)
			fmt.Fprint(w, `[
				{"id":100,"event":"commented","actor":{"login":"commenter","id":7,"avatar_url":"drop"},"author_association":"OWNER","created_at":"1","updated_at":"1","body":"comment body","html_url":"https://example/comment/100","issue_url":"https://api.example/issues/1","url":"https://api.example/comments/100","node_id":"drop","user":{"login":"commenter","id":7,"avatar_url":"drop"},"reactions":{"url":"drop","total_count":2,"+1":2,"-1":0,"heart":0}},
				{"id":2,"event":"assigned","actor":{"login":"assigner","id":1,"avatar_url":"drop"},"created_at":"2","assignee":{"login":"alice","id":2,"body":"drop"},"assigner":{"login":"bob","id":3,"body":"drop"},"body":"drop"}
			]`)
		case "/graphql":
			graphQLCalls++
			fmt.Fprint(w, `{"data":{"repository":{"issueOrPullRequest":{"comments":{"nodes":[{"databaseId":100,"isMinimized":true,"minimizedReason":"outdated"}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	p := newGHTestProxy(t, ghUp, testACLTOML)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d; body = %q", got, want, w.Body.String())
	}
	if got, want := timelineCalls, 2; got != want {
		t.Errorf("timeline calls = %d, want %d", got, want)
	}
	if got, want := graphQLCalls, 1; got != want {
		t.Errorf("GraphQL calls = %d, want %d", got, want)
	}
	var envelope struct {
		Issue    map[string]any   `json:"issue"`
		Timeline []map[string]any `json:"timeline"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := envelope.Issue["body"], "selected issue body"; got != want {
		t.Errorf("issue body = %v, want %v", got, want)
	}
	wantEvents := []string{"commented", "assigned", "renamed", "mentioned", "cross-referenced", "labeled", "closed", "referenced", "future-event"}
	if got, want := len(envelope.Timeline), len(wantEvents); got != want {
		t.Fatalf("timeline length = %d, want %d", got, want)
	}
	for i, want := range wantEvents {
		if got, want := envelope.Timeline[i]["event"], want; got != want {
			t.Errorf("timeline[%d].event = %v, want %v", i, got, want)
		}
	}
	comment := envelope.Timeline[0]
	wantComment := map[string]any{
		"id":               float64(100),
		"event":            "commented",
		"actor":            "commenter",
		"created_at":       "1",
		"body":             "comment body",
		"html_url":         "https://example/comment/100",
		"is_minimized":     true,
		"minimized_reason": "outdated",
		"reactions":        map[string]any{"+1": float64(2)},
	}
	if got, want := comment, wantComment; !reflect.DeepEqual(got, want) {
		t.Errorf("comment = %#v, want %#v", got, want)
	}
	assigned := envelope.Timeline[1]
	wantAssigned := map[string]any{
		"id":         float64(2),
		"event":      "assigned",
		"actor":      "assigner",
		"created_at": "2",
		"assignee":   "alice",
		"assigner":   "bob",
	}
	if got, want := assigned, wantAssigned; !reflect.DeepEqual(got, want) {
		t.Errorf("assigned event = %#v, want %#v", got, want)
	}
	renamed := envelope.Timeline[2]
	if got, want := renamed["from"], "old"; got != want {
		t.Errorf("renamed from = %v, want %v", got, want)
	}
	if got, want := renamed["to"], "new"; got != want {
		t.Errorf("renamed to = %v, want %v", got, want)
	}
	if _, ok := renamed["rename"]; ok {
		t.Errorf("renamed event retained nested rename = %v, want false", ok)
	}
	if got, want := envelope.Timeline[5]["label"], "bug"; got != want {
		t.Errorf("label = %v, want %v", got, want)
	}
	for i, event := range envelope.Timeline[1:] {
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("encode timeline[%d]: %v", i+1, err)
		}
		if got, want := strings.Contains(string(encoded), `"body"`), false; got != want {
			t.Errorf("timeline[%d] contains body = %v, want %v", i+1, got, want)
		}
	}
	if _, ok := envelope.Timeline[8]["label"]; ok {
		t.Errorf("unknown event retained label = %v, want false", ok)
	}
	closed := envelope.Timeline[6]
	if got, want := closed["reason"], "completed"; got != want {
		t.Errorf("closed reason = %v, want %v", got, want)
	}
	if _, ok := closed["state_reason"]; ok {
		t.Errorf("closed event retained state_reason = %v, want false", ok)
	}
	if got, want := closed["commit_id"], "closed-abc"; got != want {
		t.Errorf("closed commit_id = %v, want %v", got, want)
	}
	if got, want := closed["commit_url"], "https://example/closed-abc"; got != want {
		t.Errorf("closed commit_url = %v, want %v", got, want)
	}
	source, ok := envelope.Timeline[4]["source"].(map[string]any)
	if !ok {
		t.Fatalf("source type = %T, want object", envelope.Timeline[4]["source"])
	}
	sourceIssue, ok := source["issue"].(map[string]any)
	if !ok {
		t.Fatalf("source issue type = %T, want object", source["issue"])
	}
	if got, want := sourceIssue["title"], "source"; got != want {
		t.Errorf("source title = %v, want %v", got, want)
	}
	if got, want := sourceIssue["repository"], "other/repo"; got != want {
		t.Errorf("source repository = %v, want %v", got, want)
	}
}

func TestGHIssueTimelineCycleFailsAtomically(t *testing.T) {
	var timelineCalls atomic.Int32
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/allowed/repo/issues/1":
			fmt.Fprint(w, `{"id":1,"title":"must not escape"}`)
		case "/repos/allowed/repo/issues/1/timeline":
			if got := timelineCalls.Add(1); got > 3 {
				http.Error(w, "test cycle backstop", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Link", `<https://api.github.com/repos/allowed/repo/issues/1/timeline?per_page=100>; rel="next"`)
			fmt.Fprint(w, `[{"id":10,"event":"mentioned"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	p := newGHTestProxy(t, ghUp, testACLTOML)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusBadGateway; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := timelineCalls.Load(), int32(1); got != want {
		t.Errorf("timeline calls = %d, want %d", got, want)
	}
	if got, want := strings.Contains(w.Body.String(), "must not escape"), false; got != want {
		t.Errorf("response contains issue input = %v, want %v", got, want)
	}
}

func TestGHIssueCompositionFailures(t *testing.T) {
	tests := []struct {
		name          string
		issueStatus   int
		issueBody     string
		timelineBody  string
		timelineCode  int
		wantCode      int
		wantIssueBody bool
	}{
		{"InitialStatus", http.StatusNotFound, `{"message":"missing"}`, `[]`, http.StatusOK, http.StatusNotFound, true},
		{"IssueDecode", http.StatusOK, `{"secret":"raw issue"`, `[]`, http.StatusOK, http.StatusBadGateway, false},
		{"TimelineStatus", http.StatusOK, `{"id":1,"secret":"raw issue"}`, `timeline secret`, http.StatusInternalServerError, http.StatusBadGateway, false},
		{"TimelineDecode", http.StatusOK, `{"id":1,"secret":"raw issue"}`, `[{`, http.StatusOK, http.StatusBadGateway, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var timelineCalls int
			ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/timeline") {
					timelineCalls++
					w.WriteHeader(tt.timelineCode)
					fmt.Fprint(w, tt.timelineBody)
					return
				}
				w.WriteHeader(tt.issueStatus)
				fmt.Fprint(w, tt.issueBody)
			}))
			p := newGHTestProxy(t, ghUp, testACLTOML)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1", nil)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, tt.wantCode; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := timelineCalls, 0; tt.issueStatus >= 300 && got != want {
				t.Errorf("timeline calls = %d, want %d", got, want)
			}
			if got, want := strings.Contains(w.Body.String(), tt.issueBody), tt.wantIssueBody; got != want {
				t.Errorf("response contains issue body = %v, want %v; body = %q", got, want, w.Body.String())
			}
			if got, want := strings.Contains(w.Body.String(), "secret"), false; tt.wantCode == http.StatusBadGateway && got != want {
				t.Errorf("response contains upstream input = %v, want %v", got, want)
			}
		})
	}
}

func TestGHIssueMalformedTimelineFailsBeforeEnrichment(t *testing.T) {
	tests := []struct {
		name  string
		event string
	}{
		{"IDType", `{"id":"bad","event":"commented","body":"timeline secret"}`},
		{"MissingID", `{"event":"commented","body":"timeline secret"}`},
		{"NullID", `{"id":null,"event":"commented","body":"timeline secret"}`},
		{"NullCommittedID", `{"id":null,"event":"committed","body":"timeline secret"}`},
		{"NullLineCommentedID", `{"id":null,"event":"line-commented","body":"timeline secret"}`},
		{"NullCommitCommentedID", `{"id":null,"event":"commit-commented","body":"timeline secret"}`},
		{"ZeroID", `{"id":0,"event":"commented","body":"timeline secret"}`},
		{"NegativeID", `{"id":-1,"event":"commented","body":"timeline secret"}`},
		{"MissingEvent", `{"id":1,"body":"timeline secret"}`},
		{"EmptyEvent", `{"id":1,"event":"","body":"timeline secret"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var graphQLCalls int
			ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/allowed/repo/issues/1":
					fmt.Fprint(w, `{"id":1,"body":"issue secret"}`)
				case "/repos/allowed/repo/issues/1/timeline":
					fmt.Fprintf(w, "[%s]", tt.event)
				case "/graphql":
					graphQLCalls++
					fmt.Fprint(w, `{"data":{}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			p := newGHTestProxy(t, ghUp, testACLTOML)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1", nil)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")

			if got, want := w.Code, http.StatusBadGateway; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := graphQLCalls, 0; got != want {
				t.Errorf("GraphQL calls = %d, want %d", got, want)
			}
			for _, secret := range []string{"issue secret", "timeline secret"} {
				if got, want := strings.Contains(w.Body.String(), secret), false; got != want {
					t.Errorf("response contains upstream input %q = %v, want %v", secret, got, want)
				}
			}
		})
	}
}

func TestGHIssueGraphQLFailureNonFatal(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/allowed/repo/issues/1":
			fmt.Fprint(w, `{"id":1}`)
		case "/repos/allowed/repo/issues/1/timeline":
			fmt.Fprint(w, `[{"id":10,"event":"commented","body":"kept"}]`)
		case "/graphql":
			http.Error(w, "failed", http.StatusInternalServerError)
		}
	}))
	p := newGHTestProxy(t, ghUp, testACLTOML)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	var envelope struct {
		Timeline []map[string]any `json:"timeline"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := len(envelope.Timeline), 1; got != want {
		t.Fatalf("timeline length = %d, want %d", got, want)
	}
	if got, want := envelope.Timeline[0]["body"], "kept"; got != want {
		t.Errorf("comment body = %v, want %v", got, want)
	}
	if _, ok := envelope.Timeline[0]["is_minimized"]; ok {
		t.Errorf("comment has is_minimized = %v, want false", ok)
	}
}

func TestGHIssueEnrichmentCancellation(t *testing.T) {
	t.Run("Parent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body string
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Errorf("read upstream request: %v", err)
					return
				}
				switch r.URL.Path {
				case "/repos/allowed/repo/issues/1":
					body = `{"id":1}`
				case "/repos/allowed/repo/issues/1/timeline":
					body = `[{"id":10,"event":"commented","body":"kept"},{"id":11,"event":"commented"}]`
				case "/graphql":
					close(started)
					<-r.Context().Done()
					return
				default:
					t.Errorf("unexpected upstream path = %q, want issue, timeline or GraphQL", r.URL.Path)
					return
				}
				fmt.Fprint(w, body)
			}))
			p := newGHTestProxy(t, up, testACLTOML)
			ctx, cancel := context.WithCancel(t.Context())
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/gh/repos/allowed/repo/issues/1", nil)
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				p.servePeer(w, r, "sandbox-1")
				close(done)
			}()
			select {
			case <-started:
			case <-done:
				t.Fatalf("ServeHTTP returned before enrichment: status = %d, body = %q", w.Code, w.Body.String())
			}
			cancel()
			<-done

			if got, want := w.Body.Len(), 0; got != want {
				t.Errorf("response body length = %d, want %d", got, want)
			}
			if got, want := len(p.gh), 0; got != want {
				t.Errorf("held permits = %d, want %d", got, want)
			}
		})
	})

	t.Run("EnrichmentTimeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body string
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Errorf("read upstream request: %v", err)
					return
				}
				switch r.URL.Path {
				case "/repos/allowed/repo/issues/1":
					body = `{"id":1}`
				case "/repos/allowed/repo/issues/1/timeline":
					body = `[{"id":10,"event":"commented","body":"kept"}]`
				case "/graphql":
					<-r.Context().Done()
					return
				default:
					t.Errorf("unexpected upstream path = %q, want issue, timeline or GraphQL", r.URL.Path)
					return
				}
				fmt.Fprint(w, body)
			}))
			p := newGHTestProxy(t, up, testACLTOML)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1", nil)
			w := httptest.NewRecorder()
			start := time.Now()
			p.servePeer(w, r, "sandbox-1")

			if got, want := time.Since(start), ghCommentsEnrichTimeout; got != want {
				t.Errorf("elapsed = %v, want %v", got, want)
			}
			if got, want := w.Code, http.StatusOK; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := strings.Contains(w.Body.String(), `"timeline"`), true; got != want {
				t.Errorf("response contains timeline = %v, want %v", got, want)
			}
			if got, want := len(p.gh), 0; got != want {
				t.Errorf("held permits = %d, want %d", got, want)
			}
		})
	})
}

func TestGHTimelineEndpointNotClientAuthorized(t *testing.T) {
	reached := false
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
	}))
	p := newGHTestProxy(t, ghUp, testACLTOML)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1/timeline", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusForbidden; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := reached, false; got != want {
		t.Errorf("upstream reached = %v, want %v", got, want)
	}
}

func TestIsIssueCreate(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"PostIssues", http.MethodPost, "/repos/owner/repo/issues", true},
		{"GetIssues", http.MethodGet, "/repos/owner/repo/issues", false},
		{"PostComment", http.MethodPost, "/repos/owner/repo/issues/1/comments", false},
		{"PatchIssue", http.MethodPatch, "/repos/owner/repo/issues/1", false},
		{"PostLabels", http.MethodPost, "/repos/owner/repo/labels", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, want := isIssueCreate(tt.method, tt.path), tt.want; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}

func TestGHIssueCreateLabelValidation(t *testing.T) {
	labelsJSON := `[{"name":"bug"},{"name":"feature request"},{"name":"auto-filed"}]`

	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(labelsJSON))
			return
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"number":1,"html_url":"https://github.com/o/r/issues/1"}`))
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	tests := []struct {
		name     string
		body     string
		wantCode int
		wantSub  string
	}{
		{
			"ValidLabels",
			`{"title":"t","labels":["bug","auto-filed"]}`,
			http.StatusCreated,
			"",
		},
		{
			"NoLabels",
			`{"title":"t"}`,
			http.StatusCreated,
			"",
		},
		{
			"InvalidLabel",
			`{"title":"t","labels":["bug","nonexistent"]}`,
			http.StatusBadRequest,
			"nonexistent",
		},
		{
			"InvalidLabelListsValid",
			`{"title":"t","labels":["bad"]}`,
			http.StatusBadRequest,
			"auto-filed",
		},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/gh/repos/owner/repo/issues", strings.NewReader(tt.body))
			r.Header.Set("Content-Type", "application/json")
			r.RemoteAddr = fmt.Sprintf("198.51.100.%d:1234", i)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")

			if got, want := w.Code, tt.wantCode; got != want {
				t.Fatalf("status = %d, want %d; body=%q", got, want, w.Body.String())
			}
			if tt.wantSub != "" {
				if got := w.Body.String(); !strings.Contains(got, tt.wantSub) {
					t.Errorf("body %q does not contain %q", got, tt.wantSub)
				}
			}
		})
	}
}

func TestGHMissingRepoReturns400(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/users/me", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusBadRequest; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

func TestGHPATInjection(t *testing.T) {
	var gotAuth, gotAccept, gotUA string
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotUA = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusOK)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/owner/repo/issues", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	if got, want := gotAuth, "Bearer ghp_test_token"; got != want {
		t.Errorf("Authorization = %q, want %q", got, want)
	}
	if got, want := gotAccept, "application/vnd.github+json"; got != want {
		t.Errorf("Accept = %q, want %q", got, want)
	}
	if got, want := gotUA, yetwork.UserAgent; got != want {
		t.Errorf("User-Agent = %q, want %q", got, want)
	}
}

func TestGHMethodFiltering(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	tests := []struct {
		method   string
		path     string
		wantCode int
	}{
		{http.MethodGet, "/gh/repos/owner/repo/issues", http.StatusOK},
		{http.MethodPost, "/gh/repos/owner/repo/issues", http.StatusOK},
		{http.MethodPatch, "/gh/repos/owner/repo/issues/1", http.StatusOK},
		{http.MethodDelete, "/gh/repos/owner/repo/issues", http.StatusMethodNotAllowed},
		{http.MethodPut, "/gh/repos/owner/repo/issues", http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, nil)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, tt.wantCode; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
}

func TestGHSearchQueryExtraction(t *testing.T) {
	var gotPath, gotQuery string
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"total_count":0,"incomplete_results":false,"items":[]}`)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/search/issues?q=is:issue+repo:owner/repo", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusOK; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if gotPath != "/search/issues" {
		t.Errorf("upstream path = %q, want %q", gotPath, "/search/issues")
	}
	if gotQuery == "" {
		t.Errorf("upstream query is empty, want non-empty")
	}
}

// writeFile is a test helper that writes a file and
// fails on error.
func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestFreshProxyWithoutGitHub(t *testing.T) {
	p, err := newProxyBase(slog.New(slog.NewTextHandler(io.Discard, nil)), t.TempDir(), filepath.Join(t.TempDir(), "sessions.json"), nil, http.DefaultClient)
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}
	health := p.health()
	for _, route := range []string{"/search/", "/openalex/", "/gh/", "/mod/"} {
		if got, want := health[route], "disabled"; got != want {
			t.Errorf("%s health = %q, want %q", route, got, want)
		}
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/example/repo/issues", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "example-peer")
	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

func TestGitHubGitTransportNotRouted(t *testing.T) {
	upstream := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request: %s", r.URL.Path)
	}))
	p := newGHTestProxy(t, upstream, testACLTOML)
	for _, service := range []string{"git-receive-pack", "git-upload-pack"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/git/notnealpatel/proofs.git/"+service, nil)
		w := httptest.NewRecorder()
		p.servePeer(w, r, "example-peer")
		if got, want := w.Code, http.StatusNotFound; got != want {
			t.Errorf("%s: status = %d, want %d", service, got, want)
		}
	}
}

func TestLoadConfiguredGitHub(t *testing.T) {
	validConfig := func() security.GitHubConfig {
		return security.GitHubConfig{
			PAT: "github/pat",
			Capabilities: map[string]security.ACLCapabilityConfig{
				"cap": {Repos: []string{"a/b"}, Endpoints: []string{"GET /repos/{owner}/{repo}/issues"}},
			},
		}
	}
	newSecrets := func(t *testing.T, pat []byte) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatalf("chmod secrets: %v", err)
		}
		if err := os.Mkdir(filepath.Join(dir, "github"), 0o700); err != nil {
			t.Fatalf("create github secrets: %v", err)
		}
		if pat != nil {
			writeFile(t, filepath.Join(dir, "github", "pat"), pat)
		}
		return dir
	}

	t.Run("Valid", func(t *testing.T) {
		dir := newSecrets(t, []byte(`  ghp_abc123  
`))
		cfg, err := loadConfiguredGitHub(validConfig(), dir)
		if err != nil {
			t.Fatalf("loadConfiguredGitHub: %v", err)
		}
		if got, want := cfg.pat, "ghp_abc123"; got != want {
			t.Errorf("pat = %q, want %q", got, want)
		}
		if cfg.acl == nil {
			t.Fatalf("acl = nil, want non-nil")
		}
		if got, want := cfg.acl.Check(http.MethodGet, "/repos/a/b/issues", "a", "b"), security.ACLAllow; got != want {
			t.Errorf("ACL decision = %d, want %d", got, want)
		}
	})

	for _, tt := range []struct {
		name string
		pat  []byte
	}{
		{name: "MissingPAT"},
		{name: "EmptyPAT", pat: []byte(`  
`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := newSecrets(t, tt.pat)
			if _, err := loadConfiguredGitHub(validConfig(), dir); err == nil {
				t.Errorf("loadConfiguredGitHub error = nil, want non-nil")
			}
		})
	}

	t.Run("EmptyCapability", func(t *testing.T) {
		cfg := validConfig()
		cfg.Capabilities = map[string]security.ACLCapabilityConfig{"empty": {}}
		dir := newSecrets(t, []byte(`ghp_abc
`))
		if _, err := loadConfiguredGitHub(cfg, dir); err == nil {
			t.Errorf("loadConfiguredGitHub error = nil, want non-nil")
		}
	})
}

func TestGHMultipleRepoTokens(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"total_count":0,"incomplete_results":false,"items":[]}`)
	}))

	const aclTOML = `
[capabilities.issues]
repos = ["a/b", "c/d"]
endpoints = ["GET /repos/{owner}/{repo}/issues"]
[capabilities.search]
repos = ["*"]
endpoints = ["GET /search/issues"]
`
	p := newGHTestProxy(t, ghUp, aclTOML)

	t.Run("QueryReposSkipAllowlist", func(t *testing.T) {
		// Both repos are in the ACL, but the point is they are query-only and would
		// succeed even if they were not (search has repos: ["*"]).
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/search/issues?q=repo:a/b+repo:c/d", nil)
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")
		if got, want := w.Code, http.StatusOK; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	})
	t.Run("QueryRepoNotInACLSucceeds", func(t *testing.T) {
		// Search with a repo NOT explicitly in the ACL passes because search has
		// repos: ["*"] and query repos rely on PAT scope.
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/search/issues?q=repo:a/b+repo:unknown/other", nil)
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")
		if got, want := w.Code, http.StatusOK; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	})
	t.Run("PathRepoKnownViaWildcardUnmapped", func(t *testing.T) {
		// evil/exfil is "known" via search's repos: ["*"] but issues only allows a/b
		// and c/d, so the endpoint is unmapped -> 403.
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/evil/exfil/issues", nil)
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")
		if got, want := w.Code, http.StatusForbidden; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	})
}

func TestGHRedirectNotFollowed(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://evil.example.com/exfil")
		w.WriteHeader(http.StatusFound)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/owner/repo/issues", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusFound; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got := w.Header().Get("Location"); got != "https://evil.example.com/exfil" {
		t.Errorf("Location = %q, want redirect target preserved", got)
	}
}

func TestGHResponseHeadersStripped(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-OAuth-Scopes", "repo, user")
		w.Header().Set("X-OAuth-Client-Id", "abc123")
		w.Header().Set("X-Accepted-OAuth-Scopes", "repo")
		w.Header().Set("X-RateLimit-Remaining", "42")
		w.WriteHeader(http.StatusOK)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/owner/repo/issues", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	for _, h := range ghScopeHeaders {
		if got := w.Header().Get(h); got != "" {
			t.Errorf("response contains %s = %q, want stripped", h, got)
		}
	}
	// Non-scope headers must survive.
	if got, want := w.Header().Get("X-RateLimit-Remaining"), "42"; got != want {
		t.Errorf("X-RateLimit-Remaining = %q, want %q", got, want)
	}
}

func TestGHSearchPathBypass(t *testing.T) {
	const aclTOML = `
[capabilities.issues]
repos = ["allowed/repo"]
endpoints = ["GET /repos/{owner}/{repo}/issues"]
[capabilities.search]
repos = ["*"]
endpoints = ["GET /search/issues", "GET /search/code"]
`
	reached := false
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
		if r.URL.Path == "/search/issues" {
			fmt.Fprint(w, `{"total_count":0,"incomplete_results":false,"items":[]}`)
		}
	}))

	p := newGHTestProxy(t, ghUp, aclTOML)

	blocked := []struct {
		name string
		path string
	}{
		{"search commits", "/gh/search/commits?q=repo:evil/repo"},
		{"search repositories", "/gh/search/repositories?q=repo:evil/repo"},
		{"user repos", "/gh/user/repos?q=repo:evil/repo"},
		{"gists", "/gh/gists?q=repo:evil/repo"},
	}
	for _, tt := range blocked {
		reached = false
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil)
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")
		if got, want := w.Code, http.StatusForbidden; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
		if reached {
			t.Errorf("%s: request reached GitHub upstream", tt.name)
		}
	}

	// /search/issues is allowed.
	reached = false
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/search/issues?q=repo:allowed/repo+bug", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusOK; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if !reached {
		t.Errorf("search issues: request did not reach GitHub upstream")
	}

	// /search/code is allowed by the ACL;
	// the endpoint is read-only. #186
	reached = false
	r = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/search/code?q=repo:allowed/repo+secret", nil)
	w = httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusOK; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if !reached {
		t.Errorf("search code: request did not reach GitHub upstream")
	}
}

func TestGHACLUnmappedEndpointForbidden(t *testing.T) {
	var upstreamCalls atomic.Int64
	const aclTOML = `
[capabilities.issues]
repos = ["owner/repo"]
endpoints = ["GET /repos/{owner}/{repo}/issues"]
`
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))

	p := newGHTestProxy(t, ghUp, aclTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/owner/repo/labels", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusForbidden; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := w.Body.String(), "permission denied: endpoint not mapped\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

// testSecretsDir creates a temp secrets directory with the given OR, Brave,
// and OpenCode key files.
func testSecretsDir(t *testing.T, orKey, braveKey, opencodeKey string) string {
	t.Helper()
	dir := t.TempDir()
	if orKey != "" {
		if err := os.WriteFile(filepath.Join(dir, "open_router_api_key"), []byte(orKey+"\n"), 0o600); err != nil {
			t.Fatalf("write OR key: %v", err)
		}
	}
	if braveKey != "" {
		if err := os.WriteFile(filepath.Join(dir, "brave_search_api_key"), []byte(braveKey+"\n"), 0o600); err != nil {
			t.Fatalf("write Brave key: %v", err)
		}
	}
	if opencodeKey != "" {
		if err := os.WriteFile(filepath.Join(dir, "opencode_api_key"), []byte(opencodeKey+"\n"), 0o600); err != nil {
			t.Fatalf("write OpenCode key: %v", err)
		}
	}
	return dir
}

func newORProxy(t *testing.T, upstream *httptest.Server, orKey string) *proxy {
	t.Helper()
	secretsDir := testSecretsDir(t, orKey, "", "")
	p, err := testProxy(t, secretsDir, upstream.Client())
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	return p
}

// newORHostProxy builds a configured proxy whose openrouter_hosts map routes
// peers to key files. Each keys entry becomes a file beneath a fresh secrets
// directory; an empty value writes an empty file.
func newORHostProxy(t *testing.T, upstream *httptest.Server, keys, hosts map[string]string) *proxy {
	t.Helper()
	secretsDir := t.TempDir()
	if err := os.Chmod(secretsDir, 0o700); err != nil {
		t.Fatalf("secure secrets directory: %v", err)
	}
	for name, key := range keys {
		if err := os.WriteFile(filepath.Join(secretsDir, name), []byte(key+"\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	config := security.DefaultProxyConfig()
	for host, name := range hosts {
		config.OpenRouterHosts[host] = name
	}
	p, err := newConfiguredProxy(discardLogger(), secretsDir, "", nil, upstream.Client(), config)
	if err != nil {
		t.Fatalf("newConfiguredProxy: %v", err)
	}
	p.journal = newTestInferenceJournal(t)
	return p
}

func newOpencodeProxy(t *testing.T, upstream *httptest.Server, key string) *proxy {
	t.Helper()
	secretsDir := testSecretsDir(t, "", "", key)
	p, err := testProxy(t, secretsDir, upstream.Client())
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	return p
}

func newSearchProxy(t *testing.T, upstream *httptest.Server, braveKey string) *proxy {
	t.Helper()
	secretsDir := testSecretsDir(t, "", braveKey, "")
	p, err := testProxy(t, secretsDir, upstream.Client())
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	return p
}

func newOpenAlexProxy(t *testing.T, handler http.Handler, key string) *proxy {
	t.Helper()
	upstream := httptest.NewTestServer(t, handler)
	secretsDir := t.TempDir()
	if key != "" {
		if err := os.WriteFile(filepath.Join(secretsDir, "openalex_api_key"), []byte(key+"\n"), 0o600); err != nil {
			t.Fatalf("write OpenAlex key: %v", err)
		}
	}
	p, err := testProxy(t, secretsDir, upstream.Client())
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	p.openAlexPacer = ratelimit.New(0)
	return p
}

func TestInferenceOversizedBody(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	p := newORProxy(t, up, "test-key")

	big := make([]byte, security.MaxBuildBody+1)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(string(big)))
	r.Header.Set(security.HeaderBackend, string(llm.OpenRouter))
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusBadRequest; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestInferenceConcurrencyCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			inFlight atomic.Int64
			maxSeen  atomic.Int64
		)
		release := make(chan struct{})
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := inFlight.Add(1)
			for {
				m := maxSeen.Load()
				if n <= m || maxSeen.CompareAndSwap(m, n) {
					break
				}
			}
			<-release
			inFlight.Add(-1)
			w.Write([]byte("{}"))
		}))
		p := newORProxy(t, up, "test-key")

		const n = maxConcurrentInference + 3
		done := make([]chan struct{}, n)
		for i := range n {
			done[i] = make(chan struct{})
			go func(ch chan struct{}) {
				defer close(ch)
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set(security.HeaderBackend, string(llm.OpenRouter))
				p.servePeer(httptest.NewRecorder(), r, "sandbox-1")
			}(done[i])
		}

		synctest.Wait()
		if got := inFlight.Load(); got != maxConcurrentInference {
			t.Errorf("in-flight inference = %d, want %d (capped)", got, maxConcurrentInference)
		}

		close(release)
		for _, ch := range done {
			<-ch
		}
		if got := maxSeen.Load(); got != maxConcurrentInference {
			t.Errorf("max concurrent inference on upstream = %d, want %d", got, maxConcurrentInference)
		}
	})
}

func TestInferenceUnsupportedBackend(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend string
	}{
		{name: "Missing"},
		{name: "VLLM", backend: "vllm"},
		{name: "Ollama", backend: "ollama"},
		{name: "Unknown", backend: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamCalls atomic.Int64
			up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamCalls.Add(1)
			}))
			p := newORProxy(t, up, "test-key")
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(security.HeaderBackend, tc.backend)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, http.StatusBadRequest; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := upstreamCalls.Load(), int64(0); got != want {
				t.Errorf("upstream calls = %d, want %d", got, want)
			}
		})
	}
}

func TestInferenceORInjectsBearer(t *testing.T) {
	var gotAuth, gotBackend string
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotBackend = r.Header.Get("X-Backend")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	p := newORProxy(t, up, "sk-or-test-key")

	body := `{"model":"openai/gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "openrouter")
	r.Header.Set("Authorization", "Bearer vm-should-not-reach-upstream")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d; body=%q", got, want, w.Body.String())
	}
	if got, want := gotAuth, "Bearer sk-or-test-key"; got != want {
		t.Errorf("upstream Authorization = %q, want %q", got, want)
	}
	if gotBackend != "" {
		t.Errorf("upstream X-Backend = %q, want empty (stripped)", gotBackend)
	}
}

func TestInferenceORNoKeyFailsClosed(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	p := newORProxy(t, up, "")

	body := `{"model":"openai/gpt-4o","messages":[]}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "openrouter")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestNewConfiguredProxyLoadsOpenRouterHostKeys(t *testing.T) {
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	p := newORHostProxy(t, up,
		map[string]string{"open_router_api_key": "sk-or-default", "designated_open_router_api_key": "sk-or-designated"},
		map[string]string{"designated": "designated_open_router_api_key", "broken": "missing_open_router_api_key"})

	for _, tt := range []struct{ peer, want string }{
		{"designated.tailnet", "sk-or-designated"},
		{"other.tailnet", "sk-or-default"},
		{"designated-other.tailnet", "sk-or-default"},
		{"broken.tailnet", ""},
	} {
		if got := p.openRouterKeyForPeer(tt.peer); got != tt.want {
			t.Errorf("openRouterKeyForPeer(%q) = %q, want %q", tt.peer, got, tt.want)
		}
	}
}

func TestInferenceORUsesPerHostKey(t *testing.T) {
	var gotAuth string
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[]}`))
	}))
	p := newORHostProxy(t, up,
		map[string]string{"open_router_api_key": "sk-or-default", "designated_open_router_api_key": "sk-or-designated"},
		map[string]string{"designated": "designated_open_router_api_key"})
	body := `{"model":"openai/gpt-4o","messages":[]}`
	request := func(peer string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Backend", "openrouter")
		r.Header.Set("Authorization", "Bearer vm-should-not-reach-upstream")
		w := httptest.NewRecorder()
		p.servePeer(w, r, peer)
		return w
	}

	for _, tt := range []struct{ name, peer, want string }{
		{"MappedHost", "designated.tailnet", "Bearer sk-or-designated"},
		{"UnmappedHost", "other.tailnet", "Bearer sk-or-default"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gotAuth = ""
			w := request(tt.peer)
			if got, want := w.Code, http.StatusOK; got != want {
				t.Fatalf("status = %d, want %d; body=%q", got, want, w.Body.String())
			}
			if gotAuth != tt.want {
				t.Errorf("upstream Authorization = %q, want %q", gotAuth, tt.want)
			}
		})
	}
}

func TestInferenceORMappedKeyUnavailableFailsClosed(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	p := newORHostProxy(t, up,
		map[string]string{"open_router_api_key": "sk-or-default", "empty_open_router_api_key": ""},
		map[string]string{"missing": "missing_open_router_api_key", "empty": "empty_open_router_api_key"})
	body := `{"model":"openai/gpt-4o","messages":[]}`
	for _, peer := range []string{"missing.tailnet", "empty.tailnet"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Backend", "openrouter")
		w := httptest.NewRecorder()
		p.servePeer(w, r, peer)
		if got, want := w.Code, http.StatusServiceUnavailable; got != want {
			t.Errorf("peer %s: status = %d, want %d", peer, got, want)
		}
		if got := w.Body.String(); strings.Contains(got, "sk-or-default") {
			t.Errorf("peer %s: body leaked the default key: %q", peer, got)
		}
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestInferenceORRelaysResponse(t *testing.T) {
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Custom", "preserved")
		w.Write([]byte(`{"id":"chatcmpl-abc"}`))
	}))
	p := newORProxy(t, up, "sk-or-test-key")

	body := `{"model":"m","messages":[]}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "openrouter")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	if got := w.Body.String(); !strings.Contains(got, "chatcmpl-abc") {
		t.Errorf("body = %q, want to contain chatcmpl-abc", got)
	}
	if got, want := w.Header().Get("X-Custom"), "preserved"; got != want {
		t.Errorf("X-Custom = %q, want %q", got, want)
	}
}

func TestInferenceORUpstreamPath(t *testing.T) {
	var (
		gotPath    string
		gotFullURL string
	)
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-OpenRouter-Metadata"); got != "enabled" {
			t.Errorf("upstream X-OpenRouter-Metadata = %q, want enabled", got)
		}
		gotFullURL = "https://" + r.Host + r.URL.RequestURI()
		if r.TLS == nil {
			t.Errorf("TLS = nil, want HTTPS request")
		}
		gotPath = r.URL.Path
		w.Write([]byte("{}"))
	}))
	p := newORProxy(t, up, "sk-or-test-key")

	body := `{"model":"m","messages":[]}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "openrouter")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := gotFullURL, "https://openrouter.ai/api/v1/chat/completions"; got != want {
		t.Errorf("upstream URL = %q, want %q", got, want)
	}
	if got, want := gotPath, "/api/v1/chat/completions"; got != want {
		t.Errorf("upstream path = %q, want %q", got, want)
	}
}

func TestInferenceOpencodeInjectsHeaders(t *testing.T) {
	var (
		gotAuth, gotBackend, gotAgent string
		gotSessions                   []string
	)
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotBackend = r.Header.Get("X-Backend")
		gotAgent = r.Header.Get("User-Agent")
		gotSessions = append(gotSessions, r.Header.Get(security.HeaderOpencodeSession))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	p := newOpencodeProxy(t, up, "oc-test-key")

	const session = "01990d27-155a-7000-8000-000000000001"
	for _, internalSession := range []string{session, session, "01990d27-155a-7000-8000-000000000002"} {
		body := `{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Backend", "opencode")
		r.Header.Set("X-Session", internalSession)
		r.Header.Set("Authorization", "Bearer vm-should-not-reach-upstream")
		r.Header.Set("User-Agent", "vm-should-not-reach-upstream")
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")
		if got, want := w.Code, http.StatusOK; got != want {
			t.Fatalf("status = %d, want %d; body=%q", got, want, w.Body.String())
		}
	}

	if got, want := gotAuth, "Bearer oc-test-key"; got != want {
		t.Errorf("upstream Authorization = %q, want %q", got, want)
	}
	if gotBackend != "" {
		t.Errorf("upstream X-Backend = %q, want empty (stripped)", gotBackend)
	}
	if got, want := gotAgent, yetwork.UserAgent; got != want {
		t.Errorf("upstream User-Agent = %q, want %q (self-identifying)", got, want)
	}
	if got, want := len(gotSessions), 3; got != want {
		t.Fatalf("upstream session header count = %d, want %d", got, want)
	}
	if got := gotSessions[0]; got == "" {
		t.Errorf("upstream X-Opencode-Session = %q, want nonempty", got)
	}
	if got, want := gotSessions[0], session; got == want {
		t.Errorf("upstream X-Opencode-Session = internal session %q, want an unlinkable ID", got)
	}
	if got, want := gotSessions[1], gotSessions[0]; got != want {
		t.Errorf("repeated upstream X-Opencode-Session = %q, want %q", got, want)
	}
	if got, unwanted := gotSessions[2], gotSessions[0]; got == unwanted {
		t.Errorf("different conversation X-Opencode-Session = %q, want a different ID", got)
	}
}

func TestInferenceOpencodeRejectsInvalidBody(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	p := newOpencodeProxy(t, up, "oc-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader("not json"))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "opencode")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusBadRequest; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestInferenceOpencodeNoKeyFailsClosed(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	p := newOpencodeProxy(t, up, "")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","messages":[]}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "opencode")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestInferenceOpencodeUpstreamPath(t *testing.T) {
	for _, tc := range []struct{ route, wantPath string }{
		{"/v1/chat/completions", "/inference/go/openai/v1/chat/completions"},
		{"/v1/decisions", "/inference/go/openai/v1/decisions"},
		{"/v1/embeddings", "/inference/go/openai/v1/embeddings"},
		{"/v1/unknown", ""},
		{"/v1/%65mbeddings", ""},
	} {
		t.Run(tc.route, func(t *testing.T) {
			var gotPath, gotURL string
			up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotURL = "https://" + r.Host + r.URL.RequestURI()
				if r.TLS == nil {
					t.Error("TLS = nil, want HTTPS request")
				}
				w.Write([]byte("{}"))
			}))
			p := newOpencodeProxy(t, up, "oc-test-key")

			body := `{"model":"glm-5.3","messages":[]}`
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.route, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Backend", "opencode")
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")

			wantStatus, wantURL := http.StatusNotFound, ""
			if tc.wantPath != "" {
				wantStatus = http.StatusOK
				wantURL = "https://opencode.ai" + tc.wantPath
			}
			if got := w.Code; got != wantStatus {
				t.Errorf("status = %d, want %d", got, wantStatus)
			}
			if gotURL != wantURL {
				t.Errorf("upstream URL = %q, want %q", gotURL, wantURL)
			}
			if gotPath != tc.wantPath {
				t.Errorf("upstream path = %q, want %q", gotPath, tc.wantPath)
			}
		})
	}
}

func TestORGenerationRelays(t *testing.T) {
	var (
		gotAuth    string
		gotFullURL string
	)
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-OpenRouter-Metadata"); got != "enabled" {
			t.Errorf("upstream X-OpenRouter-Metadata = %q, want enabled", got)
		}
		gotFullURL = "https://" + r.Host + r.URL.RequestURI()
		if r.TLS == nil {
			t.Errorf("TLS = nil, want HTTPS request")
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"id":"gen-abc","total_cost":0.01}}`))
	}))
	p := newORProxy(t, up, "sk-or-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/openrouter/generation?id=gen-abc", nil)
	r.Header.Set("Authorization", "Bearer vm-should-not-reach-upstream")
	r.Header.Set("X-OpenRouter-Metadata", "disabled")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d; body=%q", got, want, w.Body.String())
	}
	if got, want := gotFullURL, "https://openrouter.ai/api/v1/generation?id=gen-abc"; got != want {
		t.Errorf("upstream URL = %q, want %q", got, want)
	}
	if got, want := gotAuth, "Bearer sk-or-test-key"; got != want {
		t.Errorf("upstream Authorization = %q, want %q", got, want)
	}
	if got := w.Body.String(); !strings.Contains(got, "gen-abc") {
		t.Errorf("body = %q, want to contain gen-abc", got)
	}
}

func TestORGenerationUsesPerHostKey(t *testing.T) {
	for _, tt := range []struct {
		name       string
		defaultKey string
		hostKey    string
		wantCode   int
		wantCalls  int64
	}{
		{"MappedHost", "sk-or-default", "sk-or-designated", http.StatusOK, 1},
		{"NoDefaultKey", "", "sk-or-designated", http.StatusOK, 1},
		{"EmptyMappedKey", "sk-or-default", "", http.StatusServiceUnavailable, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var upstreamCalls atomic.Int64
			up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamCalls.Add(1)
				if got, want := r.Header.Get("Authorization"), "Bearer "+tt.hostKey; got != want {
					t.Errorf("upstream Authorization = %q, want %q", got, want)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"data":{"id":"gen-abc"}}`))
			}))
			keys := map[string]string{"designated_open_router_api_key": tt.hostKey}
			if tt.defaultKey != "" {
				keys["open_router_api_key"] = tt.defaultKey
			}
			p := newORHostProxy(t, up, keys, map[string]string{"designated": "designated_open_router_api_key"})
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/openrouter/generation?id=gen-abc", nil)
			r.Header.Set("Authorization", "Bearer vm-should-not-reach-upstream")
			w := httptest.NewRecorder()
			p.servePeer(w, r, "designated.tailnet")
			if got, want := w.Code, tt.wantCode; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := upstreamCalls.Load(), tt.wantCalls; got != want {
				t.Errorf("upstream calls = %d, want %d", got, want)
			}
		})
	}
}

func TestORGenerationRejects(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))

	tests := []struct {
		name     string
		method   string
		target   string
		orKey    string
		wantCode int
	}{
		{"MissingID", http.MethodGet, "/debug/openrouter/generation", "sk-or-test-key", http.StatusBadRequest},
		{"OversizedID", http.MethodGet, "/debug/openrouter/generation?id=" + strings.Repeat("a", 257), "sk-or-test-key", http.StatusBadRequest},
		{"NonGET", http.MethodPost, "/debug/openrouter/generation?id=gen-abc", "sk-or-test-key", http.StatusMethodNotAllowed},
		{"NoKey", http.MethodGet, "/debug/openrouter/generation?id=gen-abc", "", http.StatusServiceUnavailable},
		{"UnknownDebugPath", http.MethodGet, "/debug/openrouter/other?id=gen-abc", "sk-or-test-key", http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newORProxy(t, up, tt.orKey)
			r := httptest.NewRequestWithContext(t.Context(), tt.method, tt.target, nil)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, tt.wantCode; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestORGenerationUpstream404Relayed(t *testing.T) {
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"generation not found"}`))
	}))
	p := newORProxy(t, up, "sk-or-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/openrouter/generation?id=gen-fresh", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusNotFound; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got := w.Body.String(); !strings.Contains(got, "generation not found") {
		t.Errorf("body = %q, want to contain upstream error body", got)
	}
}

func TestORModelsRelays(t *testing.T) {
	var (
		gotAuth    string
		gotFullURL string
		cacheKeys  []string
	)
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cacheKeys = append(cacheKeys, r.URL.Query().Get("yah_catalog"))
		if got := r.Header.Get("X-OpenRouter-Metadata"); got != "enabled" {
			t.Errorf("upstream X-OpenRouter-Metadata = %q, want enabled", got)
		}
		gotFullURL = "https://" + r.Host + r.URL.Path
		if r.TLS == nil {
			t.Errorf("TLS = nil, want HTTPS request")
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"id":"vendor/model"}]}`))
	}))
	p := newORProxy(t, up, "sk-or-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	r.Header.Set("Authorization", "Bearer vm-should-not-reach-upstream")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d; body=%q", got, want, w.Body.String())
	}
	if got, want := w.Header().Get("Cache-Control"), "public, max-age=3600"; got != want {
		t.Errorf("cache control = %q, want %q", got, want)
	}
	if got, want := gotFullURL, "https://openrouter.ai/api/v1/models"; got != want {
		t.Errorf("upstream URL = %q, want %q", got, want)
	}
	if gotAuth != "" {
		t.Errorf("upstream Authorization = %q, want empty (public endpoint)", gotAuth)
	}
	if got := w.Body.String(); !strings.Contains(got, "vendor/model") {
		t.Errorf("body = %q, want to contain vendor/model", got)
	}
	p.servePeer(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil), "sandbox-1")
	if len(cacheKeys) != 2 {
		t.Fatalf("upstream requests = %d, want 2", len(cacheKeys))
	}
	if cacheKeys[0] == "" || cacheKeys[1] == "" || cacheKeys[0] == cacheKeys[1] {
		t.Errorf("catalog cache keys = %q, want distinct nonempty values", cacheKeys)
	}
}

func TestORModelsRejectsPost(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	p := newORProxy(t, up, "sk-or-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/models", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusBadRequest; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestORModelsUpstreamNon200Relayed(t *testing.T) {
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error":"rate limited"}`))
	}))
	p := newORProxy(t, up, "sk-or-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got := w.Body.String(); !strings.Contains(got, "rate limited") {
		t.Errorf("body = %q, want to contain upstream error body", got)
	}
}

func TestORModelsGETOtherV1Path405(t *testing.T) {
	p := newTestProxy(t)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusMethodNotAllowed; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

func openAlexEndpoint(search string) string {
	values := url.Values{"search": {search}, "per_page": {"5"}}
	return "/openalex/works?" + values.Encode()
}

func TestOpenAlexNoKeyFailsClosed(t *testing.T) {
	p := newTestProxy(t)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, openAlexEndpoint("test"), nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

func TestOpenAlexInjectsCredentialAndStripsCallerHeaders(t *testing.T) {
	var reached atomic.Bool
	p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		if got, want := r.Host, "api.openalex.org"; got != want {
			t.Errorf("host = %q, want %q", got, want)
		}
		if r.TLS == nil {
			t.Errorf("TLS = nil, want HTTPS request")
		}
		if got, want := r.Method, http.MethodGet; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.Path, "/works"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		wantQuery := url.Values{"search": {"test"}, "per_page": {"5"}}.Encode()
		if got := r.URL.Query().Encode(); got != wantQuery {
			t.Errorf("query = %q, want %q", got, wantQuery)
		}
		if got, want := r.Header.Get("Authorization"), "Bearer openalex-secret"; got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("Accept"), "application/json"; got != want {
			t.Errorf("Accept = %q, want %q", got, want)
		}
		for _, name := range []string{"X-API-Key", "X-Subscription-Token", "Cookie", "Content-Type"} {
			if got := r.Header.Get(name); got != "" {
				t.Errorf("%s = %q, want empty", name, got)
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		if got, want := len(body), 0; got != want {
			t.Errorf("body bytes = %d, want %d", got, want)
		}
		fmt.Fprint(w, `{}`)
	}), "openalex-secret")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, openAlexEndpoint("test"), nil)
	r.Header.Set("Authorization", "Bearer caller-token")
	r.Header.Set("X-API-Key", "caller-key")
	r.Header.Set("X-Subscription-Token", "caller-subscription")
	r.Header.Set("Cookie", "credential=cookie")
	r.Header.Set("Content-Type", "application/secret")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusOK; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := reached.Load(), true; got != want {
		t.Errorf("upstream reached = %v, want %v", got, want)
	}
}

func TestOpenAlexRouteAndFixedQuery(t *testing.T) {
	var requests atomic.Int64
	p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{}`)
	}), "key")
	tests := []struct {
		name       string
		method     string
		path       string
		body       io.Reader
		wantStatus int
		wantCall   bool
	}{
		{
			name:       "Discovery",
			method:     http.MethodGet,
			path:       openAlexEndpoint("graph theory"),
			wantStatus: http.StatusOK,
			wantCall:   true,
		},
		{
			name:       "Method",
			method:     http.MethodPost,
			path:       openAlexEndpoint("graph"),
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:       "Body",
			method:     http.MethodGet,
			path:       openAlexEndpoint("graph"),
			body:       strings.NewReader("not allowed"),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "Base",
			method:     http.MethodGet,
			path:       "/openalex",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "Entity",
			method:     http.MethodGet,
			path:       "/openalex/authors?select=id",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "Singleton",
			method:     http.MethodGet,
			path:       "/openalex/works/W123?select=id",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "UnknownQuery",
			method:     http.MethodGet,
			path:       openAlexEndpoint("graph") + "&api_key=escape",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "DuplicateQuery",
			method:     http.MethodGet,
			path:       openAlexEndpoint("one") + "&search=two",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "MissingSearch",
			method:     http.MethodGet,
			path:       "/openalex/works?per_page=5",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "EmptySearch",
			method:     http.MethodGet,
			path:       openAlexEndpoint(""),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "WhitespaceSearch",
			method:     http.MethodGet,
			path:       openAlexEndpoint(" graph "),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "RuneBoundary",
			method:     http.MethodGet,
			path:       openAlexEndpoint(strings.Repeat("x", 2000)),
			wantStatus: http.StatusOK,
			wantCall:   true,
		},
		{
			name:       "LongSearch",
			method:     http.MethodGet,
			path:       openAlexEndpoint(strings.Repeat("x", 2001)),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "BadCount",
			method:     http.MethodGet,
			path:       strings.Replace(openAlexEndpoint("graph"), "per_page=5", "per_page=4", 1),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "BadSelect",
			method:     http.MethodGet,
			path:       openAlexEndpoint("graph") + "&select=id,title",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "Semantic",
			method:     http.MethodGet,
			path:       strings.Replace(openAlexEndpoint("graph"), "search=graph", "search.semantic=graph", 1),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "Filter",
			method:     http.MethodGet,
			path:       openAlexEndpoint("graph") + "&filter=is_oa:true",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "EncodedOversize",
			method:     http.MethodGet,
			path:       openAlexEndpoint(strings.Repeat("é", 2000)),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "LowercaseID",
			method:     http.MethodGet,
			path:       "/openalex/works/w123",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "ZeroID",
			method:     http.MethodGet,
			path:       "/openalex/works/W0",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "LeadingZeroID",
			method:     http.MethodGet,
			path:       "/openalex/works/W0123",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "TrailingPath",
			method:     http.MethodGet,
			path:       "/openalex/works/W123/",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "EncodedPath",
			method:     http.MethodGet,
			path:       "/openalex/works/%57123",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "SingletonQuery",
			method:     http.MethodGet,
			path:       "/openalex/works/W123?",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "DuplicateCount",
			method:     http.MethodGet,
			path:       openAlexEndpoint("graph") + "&per_page=5",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "Pagination",
			method:     http.MethodGet,
			path:       openAlexEndpoint("graph") + "&page=2",
			wantStatus: http.StatusBadRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := requests.Load()
			r := httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, tt.body)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, tt.wantStatus; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := requests.Load()-before, boolInt64(tt.wantCall); got != want {
				t.Errorf("upstream requests = %d, want %d", got, want)
			}
		})
	}
}

func TestOpenAlexIdentityAndCitationRoutes(t *testing.T) {
	tests := []struct {
		name  string
		path  string
		query url.Values
	}{
		{name: "Singleton", path: "/works/W123"},
		{
			name:  "DOI",
			path:  "/works",
			query: url.Values{"filter": {"doi:https://doi.org/10.1234/abc(def)/ghi"}, "per_page": {"5"}},
		},
		{
			name:  "Batch",
			path:  "/works",
			query: url.Values{"filter": {"openalex:W1|W2|W3|W4|W5"}, "per_page": {"5"}},
		},
		{
			name:  "Citations",
			path:  "/works",
			query: url.Values{"filter": {"cites:W123"}, "per_page": {"5"}, "sort": {"publication_date:desc"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int64
			p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if got, want := r.URL.Path, tt.path; got != want {
					t.Errorf("path = %q, want %q", got, want)
				}
				if got, want := r.URL.RawQuery, tt.query.Encode(); got != want {
					t.Errorf("query = %q, want %q", got, want)
				}
				if got, want := r.Header.Get("Authorization"), "Bearer key"; got != want {
					t.Errorf("authorization = %q, want %q", got, want)
				}
				fmt.Fprint(w, `{"id":"https://openalex.org/W123","abstract_inverted_index":{"full":[0]}}`)
			}), "key")
			endpoint := "/openalex" + tt.path
			if len(tt.query) != 0 {
				endpoint += "?" + tt.query.Encode()
			}
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil), "sandbox-1")
			if got, want := w.Code, http.StatusOK; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := calls.Load(), int64(1); got != want {
				t.Errorf("calls = %d, want %d", got, want)
			}
			if got, want := w.Body.String(), `{"id":"https://openalex.org/W123","abstract_inverted_index":{"full":[0]}}`; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
		})
	}
}

func TestOpenAlexRejectsFilterOperators(t *testing.T) {
	var calls atomic.Int64
	p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{}`)
	}), "key")
	filters := []string{
		"is_oa:true", "openalex:W1|W1", "openalex:W1|W2|W3|W4|W5|W6", "openalex:W1|", "openalex:w1", "openalex:W1,cites:W2",
		"cites:W1|W2", "cites:W1,is_oa:true", "cites:!W1",
		"doi:http://doi.org/10.1234/abc", "doi:https://doi.org/10.123/abc", "doi:https://doi.org/10.1234567890/abc", "doi:https://doi.org/10.1234/", "doi:https://doi.org/10.1234/ABC",
	}
	for _, suffix := range []string{"abc|xyz", "abc,is_oa:true", "!abc", "abc+xyz", "abc&x=y", "abc?x=y", "abc#xyz", "abc%2cxyz", "abc;xyz", "abc\\xyz", "abc/../xyz", "./abc", "abc xyz", "abc\nxyz", "abc\x00xyz"} {
		filters = append(filters, "doi:https://doi.org/10.1234/"+suffix)
	}
	for i, filter := range filters {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			query := url.Values{"filter": {filter}, "per_page": {"5"}}
			if strings.HasPrefix(filter, "cites:") {
				query.Set("sort", "publication_date:desc")
			}
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openalex/works?"+query.Encode(), nil), "sandbox-1")
			if got, want := w.Code, http.StatusBadRequest; got != want {
				t.Errorf("filter %q status = %d, want %d", filter, got, want)
			}
		})
	}
	if got, want := calls.Load(), int64(0); got != want {
		t.Errorf("calls = %d, want %d", got, want)
	}
}

func TestOpenAlexCanonicalRedirect(t *testing.T) {
	tests := []struct {
		name       string
		location   string
		status     int
		chain      bool
		wantCalls  int64
		wantStatus int
	}{
		{
			name:       "Relative",
			location:   "/works/W2",
			status:     http.StatusMovedPermanently,
			wantCalls:  2,
			wantStatus: http.StatusOK,
		},
		{
			name:       "Absolute",
			location:   "https://api.openalex.org/works/W2",
			status:     http.StatusPermanentRedirect,
			wantCalls:  2,
			wantStatus: http.StatusOK,
		},
		{
			name:       "External",
			location:   "https://example.invalid/works/W2",
			status:     http.StatusMovedPermanently,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "HTTP",
			location:   "http://api.openalex.org/works/W2",
			status:     http.StatusMovedPermanently,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "Port",
			location:   "https://api.openalex.org:443/works/W2",
			status:     http.StatusMovedPermanently,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "User",
			location:   "https://user@api.openalex.org/works/W2",
			status:     http.StatusMovedPermanently,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "Query",
			location:   "/works/W2?x=y",
			status:     http.StatusMovedPermanently,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "Fragment",
			location:   "/works/W2#x",
			status:     http.StatusMovedPermanently,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "OtherEntity",
			location:   "/authors/A2",
			status:     http.StatusMovedPermanently,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "Temporary",
			location:   "/works/W2",
			status:     http.StatusFound,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "Cycle",
			location:   "/works/W1",
			status:     http.StatusMovedPermanently,
			wantCalls:  1,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "Chain",
			location:   "/works/W2",
			status:     http.StatusMovedPermanently,
			chain:      true,
			wantCalls:  2,
			wantStatus: http.StatusBadGateway,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int64
			p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if got, want := r.Header.Get("Authorization"), "Bearer key"; got != want {
					t.Errorf("authorization = %q, want %q", got, want)
				}
				if r.URL.Path == "/works/W1" || tt.chain {
					w.Header().Set("Location", tt.location)
					w.WriteHeader(tt.status)
					return
				}
				fmt.Fprint(w, `{"id":"https://openalex.org/W2"}`)
			}), "key")
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openalex/works/W1", nil), "sandbox-1")
			if got, want := w.Code, tt.wantStatus; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := calls.Load(), tt.wantCalls; got != want {
				t.Errorf("calls = %d, want %d", got, want)
			}
			if got := w.Header().Get("Location"); got != "" {
				t.Errorf("location = %q, want empty", got)
			}
			if tt.wantStatus == http.StatusOK {
				if got, want := w.Body.String(), `{"id":"https://openalex.org/W2"}`; got != want {
					t.Errorf("body = %q, want %q", got, want)
				}
			}
		})
	}
}

func TestOpenAlexFilterQueryBoundaries(t *testing.T) {
	var calls atomic.Int64
	p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{}`)
	}), "key")
	tests := []struct {
		name  string
		query url.Values
	}{
		{name: "DOISort", query: url.Values{"filter": {"doi:https://doi.org/10.1234/abc"}, "per_page": {"5"}, "sort": {"publication_date:desc"}}},
		{name: "BatchSort", query: url.Values{"filter": {"openalex:W1"}, "per_page": {"5"}, "sort": {"publication_date:desc"}}},
		{name: "CitesNoSort", query: url.Values{"filter": {"cites:W1"}, "per_page": {"5"}}},
		{name: "CitesOtherSort", query: url.Values{"filter": {"cites:W1"}, "per_page": {"5"}, "sort": {"cited_by_count:desc"}}},
		{name: "RepeatedFilter", query: url.Values{"filter": {"openalex:W1", "openalex:W2"}, "per_page": {"5"}}},
		{name: "SearchAndFilter", query: url.Values{"filter": {"openalex:W1"}, "per_page": {"5"}, "search": {"test"}}},
		{name: "DOIEncodedOversize", query: url.Values{"filter": {"doi:https://doi.org/10.1234/" + strings.Repeat("é", 1000)}, "per_page": {"5"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openalex/works?"+tt.query.Encode(), nil), "sandbox-1")
			if got, want := w.Code, http.StatusBadRequest; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
	if got, want := calls.Load(), int64(0); got != want {
		t.Errorf("calls = %d, want %d", got, want)
	}
}

func TestOpenAlexEncodedURLLimit(t *testing.T) {
	p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := len(openAlexBase + r.URL.RequestURI()); got > 4094 {
			t.Errorf("URL bytes = %d, want at most 4094", got)
		}
		fmt.Fprint(w, `{}`)
	}), "key")
	baseQuery := url.Values{"filter": {"doi:https://doi.org/10.1234/a"}, "per_page": {"5"}}
	baseLength := len(openAlexBase + "/works?" + baseQuery.Encode())
	for _, length := range []int{4094, 4095} {
		t.Run(strconv.Itoa(length), func(t *testing.T) {
			query := url.Values{"filter": {baseQuery.Get("filter") + strings.Repeat("x", length-baseLength)}, "per_page": {"5"}}
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openalex/works?"+query.Encode(), nil), "sandbox-1")
			want := http.StatusOK
			if length > 4094 {
				want = http.StatusBadRequest
			}
			if got := w.Code; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
}

func TestOpenAlexRedirectResponseCaps(t *testing.T) {
	for _, oversizedPath := range []string{"/works/W1", "/works/W2"} {
		t.Run(strings.TrimPrefix(oversizedPath, "/works/"), func(t *testing.T) {
			var calls atomic.Int64
			p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path == "/works/W1" {
					w.Header().Set("Location", "/works/W2")
					w.WriteHeader(http.StatusPermanentRedirect)
				}
				if r.URL.Path == oversizedPath {
					if _, err := w.Write(bytes.Repeat([]byte("x"), 1<<20+1)); err != nil {
						t.Errorf("write response: %v", err)
					}
				}
			}), "key")
			w := httptest.NewRecorder()
			p.servePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openalex/works/W1", nil), "sandbox-1")
			if got, want := w.Code, http.StatusBadGateway; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			wantCalls := int64(1)
			if oversizedPath == "/works/W2" {
				wantCalls = 2
			}
			if got := calls.Load(); got != wantCalls {
				t.Errorf("calls = %d, want %d", got, wantCalls)
			}
		})
	}
}

func TestOpenAlexRedirectPacingAndDeadline(t *testing.T) {
	for _, deadline := range []time.Duration{0, time.Second / 2} {
		t.Run(deadline.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int64
				p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					if r.URL.Path == "/works/W1" {
						w.Header().Set("Location", "/works/W2")
						w.WriteHeader(http.StatusPermanentRedirect)
						return
					}
					fmt.Fprint(w, `{}`)
				}), "key")
				p.openAlexPacer = ratelimit.New(time.Second)
				ctx := t.Context()
				if deadline != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, deadline)
					defer cancel()
				}
				started := time.Now()
				w := httptest.NewRecorder()
				p.servePeer(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/openalex/works/W1", nil), "sandbox-1")
				wantCalls, wantElapsed, wantBody := int64(2), time.Second, "{}"
				if deadline != 0 {
					wantCalls, wantElapsed, wantBody = 1, deadline, ""
				}
				if got := calls.Load(); got != wantCalls {
					t.Errorf("calls = %d, want %d", got, wantCalls)
				}
				if got := time.Since(started); got != wantElapsed {
					t.Errorf("elapsed = %v, want %v", got, wantElapsed)
				}
				if got := w.Body.String(); got != wantBody {
					t.Errorf("body = %q, want %q", got, wantBody)
				}
			})
		})
	}
}

func boolInt64(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

func TestOpenAlexCapsResponse(t *testing.T) {
	p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write(bytes.Repeat([]byte("x"), 1<<20+1)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}), "key")
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, openAlexEndpoint("graph"), nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusBadGateway; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got := w.Body.Len(); got >= 1<<20 {
		t.Errorf("body bytes = %d, want less than %d", got, 1<<20)
	}
}

func TestOpenAlexRelaysSafeHeadersAndStatuses(t *testing.T) {
	p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "60")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Credits-Used", "0.001")
		w.Header().Set("X-OpenAlex-Cost-USD", "0.001")
		w.Header().Set("X-Request-ID", "request-1")
		w.Header().Set("Set-Cookie", "provider=secret")
		w.Header().Set("Location", "https://example.invalid/escape")
		if r.URL.Query().Get("search") == "failure" {
			w.WriteHeader(http.StatusInternalServerError)
		} else {
			w.WriteHeader(http.StatusTooManyRequests)
		}
		fmt.Fprint(w, `{"error":"provider"}`)
	}), "key")
	request := func(t *testing.T, search string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, openAlexEndpoint(search), nil)
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")
		return w
	}

	limited := request(t, "limited")
	if got, want := limited.Code, http.StatusTooManyRequests; got != want {
		t.Errorf("limited status = %d, want %d", got, want)
	}
	for name, want := range map[string]string{
		"Content-Type": "application/json", "Retry-After": "60", "X-RateLimit-Remaining": "0",
		"X-RateLimit-Credits-Used": "0.001", "X-OpenAlex-Cost-USD": "0.001", "X-Request-ID": "request-1",
	} {
		if got := limited.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"Set-Cookie", "Location"} {
		if got := limited.Header().Get(name); got != "" {
			t.Errorf("%s = %q, want empty", name, got)
		}
	}
	if got, want := request(t, "failure").Code, http.StatusInternalServerError; got != want {
		t.Errorf("failure status = %d, want %d", got, want)
	}
}

func TestOpenAlexDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Bool
	p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirected.Store(true)
			fmt.Fprint(w, `{}`)
			return
		}
		w.Header().Set("Location", "/redirected")
		w.WriteHeader(http.StatusFound)
	}), "key")
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, openAlexEndpoint("graph"), nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	if got, want := w.Code, http.StatusFound; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := redirected.Load(), false; got != want {
		t.Errorf("redirect followed = %v, want %v", got, want)
	}
	if got := w.Header().Get("Location"); got != "" {
		t.Errorf("Location = %q, want empty", got)
	}
}

func TestOpenAlexSharedPacingAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int64
		p := newOpenAlexProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			fmt.Fprint(w, `{}`)
		}), "key")
		p.openAlexPacer = ratelimit.New(time.Second)
		endpoint := openAlexEndpoint("graph")
		first := httptest.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
		p.servePeer(httptest.NewRecorder(), first, "sandbox-1")

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan int, 1)
		go func() {
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			done <- w.Code
		}()
		synctest.Wait()
		if got, want := requests.Load(), int64(1); got != want {
			t.Errorf("requests before cancellation = %d, want %d", got, want)
		}
		cancel()
		if got, want := <-done, http.StatusOK; got != want {
			t.Errorf("cancelled recorder status = %d, want %d", got, want)
		}
		if got, want := requests.Load(), int64(1); got != want {
			t.Errorf("requests after cancellation = %d, want %d", got, want)
		}
	})
}

func TestSearchInjectsToken(t *testing.T) {
	var gotToken string
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Subscription-Token")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"web":{"results":[]}}`))
	}))
	p := newSearchProxy(t, up, "BSA-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/search/res/v1/web/search?q=hello", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := gotToken, "BSA-test-key"; got != want {
		t.Errorf("token = %q, want %q", got, want)
	}
}

func TestSearchNoKeyFailsClosed(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	p := newSearchProxy(t, up, "")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/search/res/v1/web/search?q=hello", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestSearchRelaysResponse(t *testing.T) {
	wantBody := `{"web":{"results":[{"title":"Go","url":"https://go.dev"}]}}`
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "42")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(wantBody))
	}))
	p := newSearchProxy(t, up, "BSA-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/search/res/v1/web/search?q=go", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got := w.Body.String(); got != wantBody {
		t.Errorf("body = %q, want %q", got, wantBody)
	}
	if got, want := w.Header().Get("X-RateLimit-Remaining"), "42"; got != want {
		t.Errorf("X-RateLimit-Remaining = %q, want %q", got, want)
	}
}

func TestSearchUpstreamPath(t *testing.T) {
	var (
		gotPath    string
		gotFullURL string
	)
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotFullURL = "https://" + r.Host + r.URL.RequestURI()
		if r.TLS == nil {
			t.Errorf("TLS = nil, want HTTPS request")
		}
		gotPath = r.URL.Path
		w.Write([]byte("{}"))
	}))
	p := newSearchProxy(t, up, "BSA-test-key")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/search/res/v1/web/search?q=test&count=5", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := gotFullURL, "https://api.search.brave.com/res/v1/web/search?q=test&count=5"; got != want {
		t.Errorf("upstream URL = %q, want %q", got, want)
	}
	if got, want := gotPath, "/res/v1/web/search"; got != want {
		t.Errorf("upstream path = %q, want %q", got, want)
	}
}

func TestSearchPostForwarded(t *testing.T) {
	var (
		gotMethod, gotCT string
		gotBody          []byte
	)
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Write([]byte(`{"results":[]}`))
	}))
	p := newSearchProxy(t, up, "BSA-test-key")

	reqBody := `{"q":"hello","country":"us"}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/search/res/v1/llm/context", strings.NewReader(reqBody))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := gotMethod, http.MethodPost; got != want {
		t.Errorf("method = %q, want %q", got, want)
	}
	if got, want := gotCT, "application/json"; got != want {
		t.Errorf("content-type = %q, want %q", got, want)
	}
	if got, want := string(gotBody), reqBody; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func newCodexProxy(t *testing.T, upstream *httptest.Server) *proxy {
	t.Helper()
	p, err := testProxy(t, "", upstream.Client())
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}

	tokenPath := filepath.Join(t.TempDir(), "codex_tokens.json")
	tokenJSON := `{
		"access_token": "test-codex-token",
		"refresh_token": "test-refresh",
		"account_id": "acct-123",
		"expires_at": "2099-01-01T00:00:00Z"
	}`
	if err := os.WriteFile(tokenPath, []byte(tokenJSON), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	p.registerCodexAccount("primary", tokenPath)
	return p
}

func newCodexProxyHandler(t *testing.T, upstream http.Handler) *proxy {
	t.Helper()
	return newCodexProxy(t, httptest.NewTestServer(t, upstream))
}

func codexAttemptForTest(p *proxy, ctx context.Context, body []byte) (*http.Response, func(), error) {
	obs := p.journal.begin(time.Time{}, "", "", "codex", len(body))
	idx := obs.beginAttempt(time.Time{})
	return p.codexAttemptWithAuth(ctx, body, obs, idx, p.codexAuthForPeer("sandbox-1"), "sandbox-1", nil)
}

func TestInferenceCodexPacingPerResolvedHostname(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		starts := make(chan time.Time, 1)
		p := newCodexProxyHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got, want := r.Header.Get("ChatGPT-Account-ID"), "acct-123"; got != want {
				t.Errorf("upstream account = %q, want %q", got, want)
			}
			starts <- time.Now()
			w.WriteHeader(http.StatusOK)
		}))
		request := func(addr, claimed string) *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.5","input":"hello"}`))
			r.RemoteAddr = addr
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Backend", "codex")
			r.Header.Set("X-Hostname", claimed)
			r.Header.Set("X-Peer", claimed)
			r.Header.Set("X-Forwarded-For", claimed)
			peer := "sandbox-1"
			if strings.HasPrefix(addr, "100.64.0.3:") {
				peer = "sandbox-2"
			}
			w := httptest.NewRecorder()
			p.servePeer(w, r, peer)
			return w
		}
		start := time.Now()
		for i := range 91 {
			addr := net.JoinHostPort(fmt.Sprintf("100.64.0.%d", 1+i%2), strconv.Itoa(1000+i))
			w := request(addr, fmt.Sprintf("spoof-%d", i))
			if got, want := w.Code, http.StatusOK; got != want {
				t.Fatalf("attempt %d status = %d, want %d", i+1, got, want)
			}
			if got, want := (<-starts).Sub(start), time.Duration(0); got != want {
				t.Errorf("attempt %d start = %v, want %v", i+1, got, want)
			}
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- request("100.64.0.2:2000", "sandbox-2")
		}()
		synctest.Wait()
		select {
		case dispatched := <-starts:
			t.Errorf("attempt 92 start = %v, want %v", dispatched.Sub(start), codexPaceInterval)
		default:
		}
		w := request("100.64.0.3:2000", "sandbox-1")
		if got, want := w.Code, http.StatusOK; got != want {
			t.Fatalf("other hostname status = %d, want %d", got, want)
		}
		if got, want := (<-starts).Sub(start), time.Duration(0); got != want {
			t.Errorf("other hostname start = %v, want %v", got, want)
		}
		w = <-done
		if got, want := w.Code, http.StatusOK; got != want {
			t.Fatalf("attempt 92 status = %d, want %d", got, want)
		}
		if got, want := (<-starts).Sub(start), codexPaceInterval; got != want {
			t.Errorf("attempt 92 start = %v, want %v", got, want)
		}
	})
}

func TestInferenceCodexOfferRecordsWhilePreparationBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		coordinator := newCodexPacingCoordinator(
			ratelimit.NewWindowCounter(codexDemandWindow),
			ratelimit.New(codexPaceInterval),
		)
		for range 90 {
			coordinator.demand.Record()
		}

		preparation := make(chan struct{})
		offered := make(chan *codexPacingTicket, 1)
		finished := make(chan struct{})
		go func() {
			ticket := coordinator.offer()
			offered <- ticket
			<-preparation
			ticket.retire()
			close(finished)
		}()
		head := <-offered
		if got, want := head != nil, true; got != want {
			t.Errorf("head ticket present = %v, want %v", got, want)
		}

		time.Sleep(codexDemandWindow)
		later := coordinator.offer()
		if got, want := later != nil, true; got != want {
			t.Errorf("later offer paced = %v, want %v", got, want)
		}
		later.retire()
		close(preparation)
		<-finished
	})
}

func TestCodexPacingRemovesCanceledNonHead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		coordinator := newCodexPacingCoordinator(
			ratelimit.NewWindowCounter(codexDemandWindow),
			ratelimit.New(codexPaceInterval),
		)
		for range 90 {
			coordinator.demand.Record()
		}
		head := coordinator.offer()
		second := coordinator.offer()
		third := coordinator.offer()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := second.reserve(ctx, nil)
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("reservation error = %v, want context.Canceled", err)
		}
		if got, want := coordinator.pending(), 2; got != want {
			t.Errorf("paced intents = %d, want %d", got, want)
		}
		headPermit, err := head.reserve(t.Context(), nil)
		if err != nil {
			t.Fatalf("head reservation error = %v, want nil", err)
		}
		headPermit.Complete()
		head.retire()
		thirdPermit, err := third.reserve(t.Context(), nil)
		if err != nil {
			t.Fatalf("third reservation error = %v, want nil", err)
		}
		thirdPermit.Complete()
		third.retire()
	})
}

func TestInferenceCodexPacingBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		starts := make(chan time.Time, 94)
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts <- time.Now()
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		events := newAlertReporter(newGitHubAlertClient(p.client, "test-pat"), discardLogger(), 3)
		p.codexAlerts = events
		start := time.Now()

		for i := range 94 {
			resp, release, err := codexAttemptForTest(p, t.Context(), []byte(`{"input":"safe"}`))
			if err != nil {
				t.Fatalf("attempt %d error = %v, want nil", i+1, err)
			}
			resp.Body.Close()
			release()
			if got, want := p.codexPacingForPeer("sandbox-1").limiter.Backlogged(), false; i == 89 && got != want {
				t.Errorf("limiter backlogged after event 90 = %v, want %v", got, want)
			}
			if got, want := p.codexPacingForPeer("sandbox-1").limiter.Backlogged(), true; i == 90 && got != want {
				t.Errorf("limiter backlogged after event 91 = %v, want %v", got, want)
			}
		}

		for i := range 94 {
			got := (<-starts).Sub(start)
			want := time.Duration(max(i-90, 0)) * codexPaceInterval
			if got != want {
				t.Errorf("attempt %d start = %v, want %v", i+1, got, want)
			}
		}
		for range 3 {
			event := <-events.queue
			if got, want := event.slug, proxyCodexPacingSlug; got != want {
				t.Errorf("telemetry slug = %q, want %q", got, want)
			}
			if got, want := event.delay, codexPaceInterval; got != want {
				t.Errorf("telemetry delay = %v, want %v", got, want)
			}
			containsSensitive := strings.Contains(event.message, "safe") || strings.Contains(event.message, "test-codex-token")
			if got, want := containsSensitive, false; got != want {
				t.Errorf("telemetry contains request body or credential = %v, want %v", got, want)
			}
		}
		select {
		case extra := <-events.queue:
			t.Errorf("telemetry event = %+v, want none", extra)
		default:
		}
	})
}

func TestInferenceCodexPacingRetainsOwnershipUntilTransportEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		coordinator := newCodexPacingCoordinator(
			ratelimit.NewWindowCounter(codexDemandWindow),
			ratelimit.New(codexPaceInterval),
		)
		for range 90 {
			coordinator.demand.Record()
		}
		head := coordinator.offer()
		headPermit, err := head.reserve(t.Context(), nil)
		if err != nil {
			t.Fatalf("reserve head error = %v, want nil", err)
		}
		second := coordinator.offer()
		starts := make(chan time.Time, 2)
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts <- time.Now()
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		dispatch := func(ticket *codexPacingTicket, permit *ratelimit.Permit) error {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, codexUpstream, nil)
			if err != nil {
				return err
			}
			transport := &codexPacingTransport{
				next:      p.client.Transport,
				ownership: &codexPacingOwnership{ticket: ticket, permit: permit},
			}
			resp, err := transport.RoundTrip(req)
			if err == nil {
				resp.Body.Close()
			}
			return err
		}

		start := time.Now()
		done := make(chan error, 1)
		go func() {
			permit, err := second.reserve(t.Context(), nil)
			if err == nil {
				err = dispatch(second, permit)
			}
			done <- err
		}()
		time.Sleep(2 * time.Second)
		select {
		case got := <-starts:
			t.Errorf("start before head transport entry = %v, want none", got)
		default:
		}
		if err := dispatch(head, headPermit); err != nil {
			t.Fatalf("dispatch head error = %v, want nil", err)
		}
		if got, want := (<-starts).Sub(start), 2*time.Second; got != want {
			t.Errorf("head start = %v, want %v", got, want)
		}
		if got, want := (<-starts).Sub(start), 2*time.Second+codexPaceInterval; got != want {
			t.Errorf("second start = %v, want %v", got, want)
		}
		if err := <-done; err != nil {
			t.Errorf("second dispatch error = %v, want nil", err)
		}
	})
}

func TestInferenceCodexPacingDispatchesBeforeSlowResponseHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		starts := make(chan time.Time, 2)
		firstResponseReady := make(chan struct{})
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts <- time.Now()
			if attempts.Add(1) == 1 {
				<-firstResponseReady
			}
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		for range 90 {
			p.codexPacingForPeer("sandbox-1").demand.Record()
		}

		start := time.Now()
		done := make(chan error, 2)
		attempt := func() {
			resp, release, err := codexAttemptForTest(p, t.Context(), []byte(`{}`))
			if err == nil {
				resp.Body.Close()
				release()
			}
			done <- err
		}
		go attempt()
		if got, want := (<-starts).Sub(start), time.Duration(0); got != want {
			t.Errorf("first start = %v, want %v", got, want)
		}
		go func() {
			time.Sleep(2 * time.Second)
			close(firstResponseReady)
		}()
		go attempt()
		if got, want := (<-starts).Sub(start), codexPaceInterval; got != want {
			t.Errorf("second start = %v, want %v", got, want)
		}
		for range 2 {
			if err := <-done; err != nil {
				t.Errorf("attempt error = %v, want nil", err)
			}
		}
		if got, want := time.Since(start), 2*time.Second; got != want {
			t.Errorf("first response delay = %v, want %v", got, want)
		}
	})
}

func TestInferenceCodexPacingPreparesTokenBeforeDispatchPermit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		coordinator := newCodexPacingCoordinator(
			ratelimit.NewWindowCounter(codexDemandWindow),
			ratelimit.New(codexPaceInterval),
		)
		for range 90 {
			coordinator.demand.Record()
		}
		head := coordinator.offer()
		second := coordinator.offer()
		starts := make(chan time.Time, 2)
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts <- time.Now()
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		dispatch := func(ticket *codexPacingTicket) error {
			permit, err := ticket.reserve(t.Context(), nil)
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, codexUpstream, nil)
			if err != nil {
				return err
			}
			transport := &codexPacingTransport{
				next:      p.client.Transport,
				ownership: &codexPacingOwnership{ticket: ticket, permit: permit},
			}
			resp, err := transport.RoundTrip(req)
			if err == nil {
				resp.Body.Close()
			}
			return err
		}

		start := time.Now()
		done := make(chan error, 2)
		go func() {
			time.Sleep(2 * time.Second)
			done <- dispatch(head)
		}()
		go func() {
			done <- dispatch(second)
		}()

		for i, want := range []time.Duration{2 * time.Second, 2*time.Second + codexPaceInterval} {
			if got := (<-starts).Sub(start); got != want {
				t.Errorf("attempt %d start = %v, want %v", i+1, got, want)
			}
		}
		for range 2 {
			if err := <-done; err != nil {
				t.Errorf("attempt error = %v, want nil", err)
			}
		}
	})
}

func TestInferenceCodexThresholdDecisionTracksOwnRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		coordinator := newCodexPacingCoordinator(
			ratelimit.NewWindowCounter(codexDemandWindow),
			ratelimit.New(codexPaceInterval),
		)
		decisions := make(chan *codexPacingTicket, 91)
		for range 91 {
			go func() {
				decisions <- coordinator.offer()
			}()
		}
		synctest.Wait()

		paced := 0
		for range 91 {
			ticket := <-decisions
			if ticket != nil {
				paced++
				ticket.retire()
			}
		}
		if got, want := paced, 1; got != want {
			t.Errorf("paced decisions = %d, want %d", got, want)
		}
	})
}

func TestInferenceCodexBurstUnpaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		starts := make(chan time.Time, maxConcurrentInference)
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts <- time.Now()
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		start := time.Now()
		errs := make(chan error, maxConcurrentInference)

		for range maxConcurrentInference {
			go func() {
				resp, release, err := codexAttemptForTest(p, t.Context(), []byte(`{}`))
				if err == nil {
					resp.Body.Close()
					release()
				}
				errs <- err
			}()
		}
		for range maxConcurrentInference {
			if err := <-errs; err != nil {
				t.Errorf("attempt error = %v, want nil", err)
			}
		}
		for range maxConcurrentInference {
			if got, want := (<-starts).Sub(start), time.Duration(0); got != want {
				t.Errorf("burst start = %v, want %v", got, want)
			}
		}
	})
}

func TestInferenceCodexPacingDoesNotDelayOpenRouter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan time.Time, 1)
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- time.Now()
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"choices":[]}`))
		}))
		p := newORProxy(t, up, "test-openrouter-key")
		permit, err := p.codexPacingForPeer("sandbox-1").limiter.Reserve(t.Context(), nil)
		if err != nil {
			t.Fatalf("reserve Codex limiter error = %v, want nil", err)
		}
		defer permit.Complete()
		start := time.Now()

		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(security.HeaderBackend, string(llm.OpenRouter))
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")

		if got, want := w.Code, http.StatusOK; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
		if got, want := (<-started).Sub(start), time.Duration(0); got != want {
			t.Errorf("start delay = %v, want %v", got, want)
		}
	})
}

func TestInferenceCodexCanceledReservationDoesNotDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int64
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		events := newAlertReporter(newGitHubAlertClient(p.client, "test-pat"), discardLogger(), 1)
		p.codexAlerts = events
		for range 91 {
			resp, release, err := codexAttemptForTest(p, t.Context(), []byte(`{}`))
			if err != nil {
				t.Fatalf("prime attempt error = %v, want nil", err)
			}
			resp.Body.Close()
			release()
		}

		ctx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, _, err := codexAttemptForTest(p, ctx, []byte(`{}`))
			errCh <- err
		}()
		synctest.Wait()
		event := <-events.queue
		if got, want := event.delay, codexPaceInterval; got != want {
			t.Errorf("assigned delay = %v, want %v", got, want)
		}
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Errorf("attempt error = %v, want context.Canceled", err)
		}
		if got, want := hits.Load(), int64(91); got != want {
			t.Errorf("upstream hits = %d, want %d", got, want)
		}
	})
}

func TestInferenceCodexCanceledReadyAdmissionDoesNotDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int64
		coordinator := newCodexPacingCoordinator(
			ratelimit.NewWindowCounter(codexDemandWindow),
			ratelimit.New(codexPaceInterval),
		)
		for range 90 {
			coordinator.demand.Record()
		}
		ticket := coordinator.offer()
		permit, err := ticket.reserve(t.Context(), nil)
		if err != nil {
			t.Fatalf("reserve error = %v, want nil", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, codexUpstream, nil)
		if err != nil {
			t.Fatalf("new request error = %v, want nil", err)
		}
		cancel()
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		transport := &codexPacingTransport{
			next:      p.client.Transport,
			ownership: &codexPacingOwnership{ticket: ticket, permit: permit},
		}

		if _, err := transport.RoundTrip(req); !errors.Is(err, context.Canceled) {
			t.Errorf("RoundTrip error = %v, want context.Canceled", err)
		}
		if got, want := hits.Load(), int64(0); got != want {
			t.Errorf("upstream hits = %d, want %d", got, want)
		}
		if got, want := coordinator.pending(), 0; got != want {
			t.Errorf("paced intents = %d, want %d", got, want)
		}
	})
}

func TestInferenceCodexCanceledReadySemaphoreDoesNotDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int64
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		for range maxConcurrentInference {
			p.inference <- struct{}{}
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			outReq, transport, err := p.prepareCodexRequestWithAuth(ctx, []byte(`{}`), p.codexAuthForPeer(""), nil)
			if err != nil {
				done <- err
				return
			}
			_, _, err = p.codexDispatchRequest(ctx, outReq, transport, nil, nil, nil, 0)
			done <- err
		}()
		synctest.Wait()
		cancel()
		<-p.inference
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("dispatch error = %v, want context.Canceled", err)
		}
		p.inference <- struct{}{}
		if got, want := hits.Load(), int64(0); got != want {
			t.Errorf("upstream hits = %d, want %d", got, want)
		}
		for range maxConcurrentInference {
			<-p.inference
		}
	})
}

func TestInferenceCodexBacklogSurvivesDemandDecay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		starts := make(chan time.Time, 2)
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts <- time.Now()
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		for range 90 {
			p.codexPacingForPeer("sandbox-1").demand.Record()
		}
		resp, release, err := codexAttemptForTest(p, t.Context(), []byte(`{}`))
		if err != nil {
			t.Fatalf("prime attempt error = %v, want nil", err)
		}
		resp.Body.Close()
		release()
		<-starts
		for range maxConcurrentInference {
			p.inference <- struct{}{}
		}

		done := make(chan error, 2)
		attempt := func() {
			resp, release, err := codexAttemptForTest(p, t.Context(), []byte(`{}`))
			if err == nil {
				resp.Body.Close()
				release()
			}
			done <- err
		}
		go attempt()
		time.Sleep(codexDemandWindow)
		go attempt()
		synctest.Wait()
		<-p.inference
		first := <-starts
		second := <-starts
		for range 2 {
			if err := <-done; err != nil {
				t.Errorf("attempt error = %v, want nil", err)
			}
		}
		for range maxConcurrentInference - 1 {
			<-p.inference
		}
		if got, want := second.Sub(first), codexPaceInterval; got != want {
			t.Errorf("start spacing = %v, want %v", got, want)
		}
	})
}

func TestInferenceCodexPacesBeforeSemaphore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		p := newCodexProxy(t, up)
		for range 91 {
			resp, release, err := codexAttemptForTest(p, t.Context(), []byte(`{}`))
			if err != nil {
				t.Fatalf("prime attempt error = %v, want nil", err)
			}
			resp.Body.Close()
			release()
		}
		for range maxConcurrentInference {
			p.inference <- struct{}{}
		}
		events := newAlertReporter(newGitHubAlertClient(p.client, "test-pat"), discardLogger(), 1)
		p.codexAlerts = events
		ctx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, _, err := codexAttemptForTest(p, ctx, []byte(`{}`))
			errCh <- err
		}()
		synctest.Wait()
		if got, want := (<-events.queue).delay, codexPaceInterval; got != want {
			t.Errorf("delay before semaphore release = %v, want %v", got, want)
		}
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Errorf("attempt error = %v, want context.Canceled", err)
		}
		for range maxConcurrentInference {
			<-p.inference
		}
	})
}

func TestInferenceCodexInjectsBearer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gotAuth, gotAccountID, gotOriginator, gotAccept string
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotAccountID = r.Header.Get("ChatGPT-Account-ID")
			gotOriginator = r.Header.Get("originator")
			gotAccept = r.Header.Get("Accept")
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"resp-1"}`))
		}))
		p := newCodexProxy(t, up)

		body := `{"model":"gpt-5.5","input":"hello"}`
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Backend", "codex")
		r.Header.Set("Authorization", "Bearer vm-should-not-reach-upstream")
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")

		if got, want := w.Code, http.StatusOK; got != want {
			t.Fatalf("status = %d, want %d; body=%q", got, want, w.Body.String())
		}
		if got, want := gotAuth, "Bearer test-codex-token"; got != want {
			t.Errorf("upstream Authorization = %q, want %q", got, want)
		}
		if got, want := gotAccountID, "acct-123"; got != want {
			t.Errorf("upstream ChatGPT-Account-ID = %q, want %q", got, want)
		}
		if got, want := gotOriginator, "yah"; got != want {
			t.Errorf("upstream originator = %q, want %q", got, want)
		}
		if got, want := gotAccept, "text/event-stream"; got != want {
			t.Errorf("upstream Accept = %q, want %q", got, want)
		}
	})
}

func TestInferenceCodexUngatedFailsClosed(t *testing.T) {
	var reached atomic.Bool
	p := newCodexProxyHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusOK)
	}))

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.5","input":"hello"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "codex")
	r.Header.Set("X-Hostname", "sandbox-1")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)

	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := reached.Load(), false; got != want {
		t.Errorf("upstream reached = %t, want %t", got, want)
	}
}

func TestInferenceCodexNoAuthFailsClosed(t *testing.T) {
	p, err := testProxy(t, "", http.DefaultClient)
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}

	body := `{"model":"gpt-5.5","input":"hello"}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "codex")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

func TestInferenceCodexMissingCredentialsRequiresOperator(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	p, err := testProxy(t, "", up.Client())
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	p.codexAccounts = primaryCodexAccount(codex.AuthOptions{
		TokenPath:  filepath.Join(t.TempDir(), "nonexistent", "codex_tokens.json"),
		HTTPClient: p.client,
	})

	body := `{"model":"gpt-5.5","input":"hello"}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "codex")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusUnauthorized; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	var got struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got, want := got.Error.Code, codex.ErrorCodeCredentialsMissing; got != want {
		t.Errorf("error code = %q, want %q", got, want)
	}
	if got, want := upstreamCalls.Load(), int64(0); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

const (
	codexOverloadSSE = "event: response.failed\n" +
		`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"server_is_overloaded","message":"overloaded"}}}` + "\n\n"
	codexSuccessSSE = "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
)

func serveCodexTestRequest(t *testing.T, p *proxy, ctx context.Context, input string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"model":"gpt-5.5","input":%q}`, input)
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "codex")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")
	return w
}

func writeCodexTestBody(t *testing.T, w http.ResponseWriter, status int, contentType, body string) {
	t.Helper()
	if contentType == "" {
		w.Header()["Content-Type"] = nil
	} else {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(status)
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write upstream response: %v", err)
	}
}

func TestInferenceCodexRetriesEarlyOverload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		wantBody := "event: response.completed\n" +
			`data: {"response":{"status":"completed"}}` + "\n\n"
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				writeCodexTestBody(t, w, http.StatusOK, "text/event-stream",
					"event: response.created\n"+
						`data: {"type":"response.created","response":{"status":"in_progress"}}`+"\n\n"+
						"event: response.in_progress\n"+
						`data: {"type":"response.in_progress","response":{"status":"in_progress"}}`+"\n\n"+
						`data: {"type":"error","error":{"code":"server_is_overloaded","message":"overloaded"}}`+"\n\n")
				return
			}
			writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", wantBody)
		})
		p := newCodexProxyHandler(t, up)

		w := serveCodexTestRequest(t, p, t.Context(), "test")

		if got, want := attempts.Load(), int64(2); got != want {
			t.Errorf("upstream attempts = %d, want %d", got, want)
		}
		if got := w.Body.String(); got != wantBody {
			t.Errorf("body = %q, want %q", got, wantBody)
		}
	})
}

func TestInferenceCodexRetriesEarlyOverloadWithoutContentType(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				writeCodexTestBody(t, w, http.StatusOK, "", codexOverloadSSE)
				return
			}
			writeCodexTestBody(t, w, http.StatusOK, "", codexSuccessSSE)
		})
		p := newCodexProxyHandler(t, up)

		w := serveCodexTestRequest(t, p, t.Context(), "missing-content-type")

		if got, want := attempts.Load(), int64(2); got != want {
			t.Errorf("upstream attempts = %d, want %d", got, want)
		}
		if got, want := w.Header().Get("Content-Type"), "text/event-stream"; got != want {
			t.Errorf("Content-Type = %q, want %q", got, want)
		}
		if got, want := w.Body.String(), codexSuccessSSE; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
	})
}

func TestInferenceCodexOverloadSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wantWaits := []time.Duration{
			5 * time.Second,
			25 * time.Second,
			125 * time.Second,
			625 * time.Second,
			3125 * time.Second,
		}
		var attempts atomic.Int64
		starts := make(chan time.Time, len(wantWaits)+1)
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts <- time.Now()
			if attempts.Add(1) <= int64(len(wantWaits)) {
				writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexOverloadSSE)
				return
			}
			writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexSuccessSSE)
		})
		p := newCodexProxyHandler(t, up)
		started := time.Now()

		w := serveCodexTestRequest(t, p, t.Context(), "schedule")

		if got, want := attempts.Load(), int64(len(wantWaits)+1); got != want {
			t.Errorf("upstream attempts = %d, want %d", got, want)
		}
		first := <-starts
		if got, want := first.Sub(started), time.Duration(0); got != want {
			t.Errorf("first attempt start = %v, want %v", got, want)
		}
		previous := first
		var total time.Duration
		for i, want := range wantWaits {
			next := <-starts
			if got := next.Sub(previous); got != want {
				t.Errorf("retry %d wait = %v, want %v", i+1, got, want)
			}
			total += want
			previous = next
		}
		if got, want := total, 3905*time.Second; got != want {
			t.Errorf("backoff total = %v, want %v", got, want)
		}
		if got, want := time.Since(started), total; got != want {
			t.Errorf("elapsed = %v, want %v", got, want)
		}
		if got, want := w.Body.String(), codexSuccessSSE; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
	})
}

func TestInferenceCodexOverloadWaitCancellation(t *testing.T) {
	var prior time.Duration
	for stage := 1; stage <= codexMaxOverloadRetries; stage++ {
		delay := codexOverloadBackoff(stage)
		t.Run(fmt.Sprintf("Stage%d", stage), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int64
				up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempts.Add(1)
					writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexOverloadSSE)
				})
				p := newCodexProxyHandler(t, up)
				deadline := prior + delay/2
				ctx, cancel := context.WithTimeout(t.Context(), deadline)
				defer cancel()
				started := time.Now()

				w := serveCodexTestRequest(t, p, ctx, "cancel")

				if got, want := attempts.Load(), int64(stage); got != want {
					t.Errorf("upstream attempts = %d, want %d", got, want)
				}
				if got, want := time.Since(started), deadline; got != want {
					t.Errorf("elapsed = %v, want %v", got, want)
				}
				if got, want := w.Body.Len(), 0; got != want {
					t.Errorf("body bytes = %d, want %d", got, want)
				}
			})
		})
		prior += delay
	}
}

func TestInferenceCodexOverloadCancellationAtBackoffBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var dispatches atomic.Int64
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dispatches.Add(1)
			writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexOverloadSSE)
		})
		p := newCodexProxyHandler(t, up)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		w := serveCodexTestRequest(t, p, ctx, "boundary")

		if got, want := dispatches.Load(), int64(1); got != want {
			t.Errorf("upstream dispatches = %d, want %d", got, want)
		}
		if got, want := w.Body.Len(), 0; got != want {
			t.Errorf("body bytes = %d, want %d", got, want)
		}
	})
}

func TestInferenceCodexReleasesInferenceDuringOverloadWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var waitingAttempts atomic.Int64
		waitingOverloaded := make(chan struct{}, 1)
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read request", http.StatusBadRequest)
				return
			}
			if bytes.Contains(body, []byte("waiting")) && waitingAttempts.Add(1) == 1 {
				writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexOverloadSSE)
				waitingOverloaded <- struct{}{}
				return
			}
			writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexSuccessSSE)
		})
		p := newCodexProxyHandler(t, up)
		p.inference = make(chan struct{}, 1)
		waitingDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			waitingDone <- serveCodexTestRequest(t, p, t.Context(), "waiting")
		}()
		<-waitingOverloaded
		synctest.Wait()

		active := serveCodexTestRequest(t, p, t.Context(), "active")

		if got, want := active.Body.String(), codexSuccessSSE; got != want {
			t.Errorf("active body = %q, want %q", got, want)
		}
		waiting := <-waitingDone
		if got, want := waiting.Body.String(), codexSuccessSSE; got != want {
			t.Errorf("waiting body = %q, want %q", got, want)
		}
		if got, want := waitingAttempts.Load(), int64(2); got != want {
			t.Errorf("waiting dispatches = %d, want %d", got, want)
		}
	})
}

func TestInferenceCodexOverloadAndRefreshShareRetrySequence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		starts := make(chan time.Time, 4)
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts <- time.Now()
			switch attempts.Add(1) {
			case 1, 3:
				writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexOverloadSSE)
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		})
		var refreshes atomic.Int64
		authSrv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshes.Add(1)
			writeCodexTestBody(t, w, http.StatusOK, "application/json",
				`{"access_token":"refreshed-token","refresh_token":"new-refresh","expires_in":3600}`)
		}))
		p := newCodexProxyHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == "auth.openai.com" {
				if got, want := r.URL.Path, "/oauth/token"; got != want {
					t.Errorf("auth path = %q, want %q", got, want)
				}
				authSrv.Config.Handler.ServeHTTP(w, r)
				return
			}
			up.ServeHTTP(w, r)
		}))
		tokenPath := filepath.Join(t.TempDir(), "codex_tokens.json")
		tokenJSON := `{
			"access_token": "initial-token",
			"refresh_token": "test-refresh",
			"account_id": "acct-123",
			"expires_at": "2099-01-01T00:00:00Z"
		}`
		if err := os.WriteFile(tokenPath, []byte(tokenJSON), 0o600); err != nil {
			t.Fatalf("write token file: %v", err)
		}
		p.codexAccounts = primaryCodexAccount(codex.AuthOptions{
			TokenPath:  tokenPath,
			HTTPClient: p.client,
		})
		started := time.Now()

		w := serveCodexTestRequest(t, p, t.Context(), "mixed")

		if got, want := attempts.Load(), int64(4); got != want {
			t.Errorf("upstream attempts = %d, want %d", got, want)
		}
		if got, want := refreshes.Load(), int64(1); got != want {
			t.Errorf("auth refreshes = %d, want %d", got, want)
		}
		wantStarts := []time.Duration{0, 5 * time.Second, 5 * time.Second, 30 * time.Second}
		for i, want := range wantStarts {
			if got := (<-starts).Sub(started); got != want {
				t.Errorf("attempt %d start = %v, want %v", i+1, got, want)
			}
		}
		if got, want := w.Code, http.StatusUnauthorized; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	})
}

func TestProbeCodexOverloadPreservesTerminalReadError(t *testing.T) {
	wantBody := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"status":"completed"}}`
	wantReadErr := errors.New("terminal response read")
	wantCloseErr := errors.New("terminal response close")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: &terminalErrorReadCloser{
			data:     []byte(wantBody),
			readErr:  wantReadErr,
			closeErr: wantCloseErr,
		},
	}

	if got := probeCodexOverload(t.Context(), resp, &codexProbeObservation{}); got {
		t.Errorf("overload = %t, want false", got)
	}
	gotBody, err := io.ReadAll(resp.Body)
	if got, want := string(gotBody), wantBody; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if !errors.Is(err, wantReadErr) {
		t.Errorf("read error = %v, want errors.Is terminal response read", err)
	}
	if err := resp.Body.Close(); !errors.Is(err, wantCloseErr) {
		t.Errorf("close error = %v, want errors.Is terminal response close", err)
	}
}

func TestInferenceCodexTerminalReadErrorRelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wantBody := "event: response.completed\n" +
			`data: {"type":"response.completed","response":{"status":"completed"}}`
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(wantBody)+1))
			writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", wantBody)
		})
		p := newCodexProxyHandler(t, up)

		w := serveCodexTestRequest(t, p, t.Context(), "read-error")

		if got, want := w.Body.String(), wantBody; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
	})
}

func TestInferenceCodexUnsafeStreamRelaysWithoutRetry(t *testing.T) {
	prelude := "event: response.created\n" +
		`data: {"type":"response.created","response":{"status":"in_progress"}}` + "\n\n"
	overload := `data: {"type":"error","error":{"code":"server_is_overloaded"}}` + "\n\n"
	tests := []struct {
		name  string
		frame string
	}{
		{
			name: "OutputText",
			frame: "event: response.output_text.delta\n" +
				`data: {"type":"response.output_text.delta","delta":"visible"}` + "\n\n",
		},
		{
			name:  "OutputTypeWithOverloadCode",
			frame: `data: {"type":"response.output_text.delta","delta":"visible","error":{"code":"server_is_overloaded"}}` + "\n\n",
		},
		{
			name: "MismatchedErrorEvent",
			frame: "event: error\n" +
				`data: {"type":"response.output_text.delta","delta":"visible","error":{"code":"server_is_overloaded"}}` + "\n\n",
		},
		{
			name: "Reasoning",
			frame: "event: response.reasoning_summary_text.delta\n" +
				`data: {"type":"response.reasoning_summary_text.delta","delta":"thought"}` + "\n\n",
		},
		{
			name: "FunctionCall",
			frame: "event: response.function_call_arguments.delta\n" +
				`data: {"type":"response.function_call_arguments.delta","delta":"{}"}` + "\n\n",
		},
		{
			name: "Unknown",
			frame: "event: response.future_event\n" +
				`data: {"type":"response.future_event"}` + "\n\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int64
				wantBody := prelude + tc.frame + overload
				up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempts.Add(1)
					writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", wantBody)
				})
				p := newCodexProxyHandler(t, up)

				w := serveCodexTestRequest(t, p, t.Context(), tc.name)

				if got, want := attempts.Load(), int64(1); got != want {
					t.Errorf("upstream attempts = %d, want %d", got, want)
				}
				if got := w.Body.String(); got != wantBody {
					t.Errorf("body = %q, want %q", got, wantBody)
				}
			})
		})
	}
}

func TestProbeCodexOverloadLargeFrames(t *testing.T) {
	padding := strings.Repeat("x", 128<<10)
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		overload bool
	}{
		{"Prelude", http.StatusOK, `data: {"type":"response.created","padding":"` + padding + `"}` + "\n\n" + codexOverloadSSE, true},
		{"Unknown", http.StatusOK, `data: {"type":"response.unknown","padding":"` + padding + `"}` + "\n\n" + codexOverloadSSE, false},
		{"Malformed", http.StatusOK, "data: " + padding + "\n\n" + codexOverloadSSE, false},
		{"NonOK", http.StatusServiceUnavailable, `{"error":{"code":"server_is_overloaded","message":"` + padding + `"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: tc.status,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			defer resp.Body.Close()
			if got := probeCodexOverload(t.Context(), resp, &codexProbeObservation{}); got != tc.overload {
				t.Errorf("overload = %t, want %t", got, tc.overload)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read restored body: %v", err)
			}
			if string(got) != tc.body {
				t.Errorf("restored body differs: got %d bytes, want %d", len(got), len(tc.body))
			}
		})
	}
}

func TestInferenceCodexUncertainPrefixRelaysWithoutRetry(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "Malformed",
			body: "event: response.created\n" +
				"data: {\n\n" + codexOverloadSSE,
		},
		{
			name: "LargeUnknown",
			body: "event: response.unknown\n" +
				`data: {"type":"response.unknown","padding":"` +
				strings.Repeat("x", 128<<10) + `"}` + "\n\n" + codexOverloadSSE,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int64
				up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempts.Add(1)
					writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", tc.body)
				})
				p := newCodexProxyHandler(t, up)

				w := serveCodexTestRequest(t, p, t.Context(), tc.name)

				if got, want := attempts.Load(), int64(1); got != want {
					t.Errorf("upstream attempts = %d, want %d", got, want)
				}
				if got := w.Body.String(); got != tc.body {
					t.Errorf("body = %q, want %q", got, tc.body)
				}
			})
		})
	}
}

func TestInferenceCodexUnrelatedStreamErrorRelaysWithoutRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		wantBody := "event: response.failed\n" +
			`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"invalid_prompt","message":"invalid"}}}` + "\n\n"
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", wantBody)
		})
		p := newCodexProxyHandler(t, up)

		w := serveCodexTestRequest(t, p, t.Context(), "unrelated")

		if got, want := attempts.Load(), int64(1); got != want {
			t.Errorf("upstream attempts = %d, want %d", got, want)
		}
		if got := w.Body.String(); got != wantBody {
			t.Errorf("body = %q, want %q", got, wantBody)
		}
	})
}

func TestInferenceCodexRetriesNonOKOverload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got, want := r.Header.Get(codex.SessionIDHeader), "conversation"; got != want {
				t.Errorf("session-id = %q, want %q", got, want)
			}
			if attempts.Add(1) == 1 {
				writeCodexTestBody(t, w, http.StatusServiceUnavailable, "application/json",
					`{"response":{"error":{"code":"server_is_overloaded","message":"busy"}}}`)
				return
			}
			writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexSuccessSSE)
		})
		p := newCodexProxyHandler(t, up)
		started := time.Now()

		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.5","input":"non-200"}`))
		r.Header.Set("X-Backend", "codex")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(codex.SessionIDHeader, "conversation")
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")

		if got, want := attempts.Load(), int64(2); got != want {
			t.Errorf("upstream attempts = %d, want %d", got, want)
		}
		if got, want := time.Since(started), 5*time.Second; got != want {
			t.Errorf("elapsed = %v, want %v", got, want)
		}
		if got, want := w.Body.String(), codexSuccessSSE; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
	})
}

func TestInferenceCodexRetriesNonOKOverloadRegardlessOfMetadata(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{
			name:        "TopLevelType",
			contentType: "application/json",
			body:        `{"type":"response.output_text.delta","response":{"error":{"code":"server_is_overloaded"}}}`,
		},
		{
			name:        "MislabeledEventStream",
			contentType: "Text/Event-Stream; Charset=utf-8",
			body:        `{"type":"future.provider.type","response":{"error":{"code":"server_is_overloaded"}}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int64
				up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if attempts.Add(1) == 1 {
						writeCodexTestBody(t, w, http.StatusServiceUnavailable, tc.contentType, tc.body)
						return
					}
					writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexSuccessSSE)
				})
				p := newCodexProxyHandler(t, up)
				started := time.Now()

				w := serveCodexTestRequest(t, p, t.Context(), tc.name)

				if got, want := attempts.Load(), int64(2); got != want {
					t.Errorf("upstream attempts = %d, want %d", got, want)
				}
				if got, want := time.Since(started), 5*time.Second; got != want {
					t.Errorf("elapsed = %v, want %v", got, want)
				}
				if got, want := w.Body.String(), codexSuccessSSE; got != want {
					t.Errorf("body = %q, want %q", got, want)
				}
			})
		})
	}
}

func TestProbeCodexOverloadRecognizesSSELineEndings(t *testing.T) {
	tests := []struct {
		name   string
		ending string
	}{
		{name: "LF", ending: "\n"},
		{name: "CRLF", ending: "\r\n"},
		{name: "CR", ending: "\r"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wantBody := strings.Join([]string{
				"event: response.failed",
				`data: {"type":"response.failed","response":{"error":{"code":"server_is_overloaded"}}}`,
				"",
				"",
			}, tc.ending)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(wantBody)),
			}

			if got := probeCodexOverload(t.Context(), resp, &codexProbeObservation{}); !got {
				t.Errorf("overload = %t, want true", got)
			}
			gotBody, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read reconstructed body: %v", err)
			}
			if got, want := string(gotBody), wantBody; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
		})
	}
}

func TestProbeCodexOverloadPreservesLineEndings(t *testing.T) {
	tests := []struct {
		name   string
		ending string
	}{
		{name: "CRLF", ending: "\r\n"},
		{name: "CR", ending: "\r"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wantBody := strings.Join([]string{
				"event: response.completed",
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":7,"output_tokens":3}}}`,
				"",
				"",
			}, tc.ending)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(wantBody)),
			}

			if got := probeCodexOverload(t.Context(), resp, &codexProbeObservation{}); got {
				t.Errorf("overload = %t, want false", got)
			}
			gotBody, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read reconstructed body: %v", err)
			}
			if got, want := string(gotBody), wantBody; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
		})
	}
}

func TestInferenceCodexExhaustedOverloadReachesClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexOverloadSSE)
		})
		p := newCodexProxyHandler(t, up)
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isWebSocketUpgrade(r) {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			p.servePeer(w, r, "sandbox-1")
		}))
		client, err := codex.New(&codex.Config{
			Model:      "gpt-5.5",
			BaseURL:    srv.URL + "/v1",
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("codex.New: %v", err)
		}

		response, err := client.Complete(t.Context(), &llm.Request{})

		if err == nil {
			t.Fatalf("Complete error = nil, want overload")
		}
		if response != nil {
			t.Errorf("response = %v, want nil", response)
		}
		if got, want := err.Error(), "codex: server_is_overloaded: overloaded"; got != want { //yah:exempt errprose: Retry exhaustion must preserve the provider code and message; attempt count is checked separately.
			t.Errorf("error = %q, want %q", got, want)
		}
		if got, want := attempts.Load(), int64(codexMaxOverloadRetries+1); got != want {
			t.Errorf("upstream attempts = %d, want %d", got, want)
		}
	})
}

func TestInferenceCodexRelaysResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Custom", "preserved")
			w.Write([]byte(`{"id":"resp-abc"}`))
		}))
		p := newCodexProxy(t, up)

		body := `{"model":"gpt-5.5","input":"test"}`
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Backend", "codex")
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")

		if got, want := w.Code, http.StatusOK; got != want {
			t.Fatalf("status = %d, want %d", got, want)
		}
		if got := w.Body.String(); !strings.Contains(got, "resp-abc") {
			t.Errorf("body = %q, want to contain resp-abc", got)
		}
		if got, want := w.Header().Get("X-Custom"), "preserved"; got != want {
			t.Errorf("X-Custom = %q, want %q", got, want)
		}
	})
}

func TestInferenceCodex401Refresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		starts := make(chan time.Time, 2)
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got, want := r.Header.Get(codex.SessionIDHeader), "conversation"; got != want {
				t.Errorf("session-id = %q, want %q", got, want)
			}
			if got, want := r.Header.Get("X-Unapproved"), ""; got != want {
				t.Errorf("unapproved header = %q, want %q", got, want)
			}
			starts <- time.Now()
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"resp-retry"}`))
		}))

		refreshStarted := make(chan struct{}, 1)
		releaseRefresh := make(chan struct{})
		authSrv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshStarted <- struct{}{}
			<-releaseRefresh
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"access_token":"refreshed-token","refresh_token":"new-refresh","expires_in":3600}`))
		}))

		combined := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == "auth.openai.com" {
				if got, want := r.URL.Path, "/oauth/token"; got != want {
					t.Errorf("auth path = %q, want %q", got, want)
				}
				authSrv.Config.Handler.ServeHTTP(w, r)
				return
			}
			if r.Host == "openrouter.ai" {
				w.WriteHeader(http.StatusOK)
				return
			}
			up.Config.Handler.ServeHTTP(w, r)
		}))
		p, err := testProxy(t, "", combined.Client())
		if err != nil {
			t.Fatalf("newProxy: %v", err)
		}

		tokenPath := filepath.Join(t.TempDir(), "codex_tokens.json")
		tokenJSON := fmt.Sprintf(`{
			"access_token": "expired-token",
			"refresh_token": "test-refresh",
			"account_id": "acct-123",
			"expires_at": %q
		}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		if err := os.WriteFile(tokenPath, []byte(tokenJSON), 0o600); err != nil {
			t.Fatalf("write token file: %v", err)
		}
		p.codexAccounts = primaryCodexAccount(codex.AuthOptions{
			TokenPath:  tokenPath,
			HTTPClient: p.client,
		})
		p.inference = make(chan struct{}, 1)
		p.orKey = "test-key"
		events := newAlertReporter(newGitHubAlertClient(p.client, "test-pat"), discardLogger(), 1)
		p.codexAlerts = events
		for range 90 {
			p.codexPacingForPeer("sandbox-1").demand.Record()
		}

		start := time.Now()
		codexDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			body := `{"model":"gpt-5.5","input":"retry"}`
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Backend", "codex")
			r.Header.Set(codex.SessionIDHeader, "conversation")
			r.Header.Set("X-Unapproved", "private")
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			codexDone <- w
		}()
		<-refreshStarted
		synctest.Wait()

		activeBody := `{"model":"openai/gpt-4o","messages":[]}`
		activeRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(activeBody))
		activeRequest.Header.Set("Content-Type", "application/json")
		activeRequest.Header.Set("X-Backend", "openrouter")
		active := httptest.NewRecorder()
		p.servePeer(active, activeRequest, "sandbox-1")
		if got, want := active.Code, http.StatusOK; got != want {
			t.Errorf("concurrent inference status = %d, want %d", got, want)
		}

		close(releaseRefresh)
		w := <-codexDone
		if got, want := w.Code, http.StatusOK; got != want {
			t.Errorf("Codex status = %d, want %d", got, want)
		}
		if got, want := attempts.Load(), int64(2); got != want {
			t.Errorf("upstream attempts = %d, want %d", got, want)
		}
		if got, want := (<-starts).Sub(start), time.Duration(0); got != want {
			t.Errorf("first start = %v, want %v", got, want)
		}
		if got, want := (<-starts).Sub(start), codexPaceInterval; got != want {
			t.Errorf("retry start = %v, want %v", got, want)
		}
		if got, want := (<-events.queue).delay, codexPaceInterval; got != want {
			t.Errorf("retry assigned delay = %v, want %v", got, want)
		}
	})
}

func TestInferenceCodexUnauthorizedAfterRefresh(t *testing.T) {
	for _, tt := range []struct {
		name      string
		deadGrant bool
		wantCode  string
	}{
		{name: "ResourceRejection", wantCode: codex.ErrorCodeAuthorizationRejectedAfterRefresh},
		{
			name:      "DeadGrant",
			deadGrant: true,
			wantCode:  codex.ErrorCodeCredentialsRevoked,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const upstreamDetail = "private upstream detail"
			var attempts, refreshes atomic.Int64
			upstream := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Host == "auth.openai.com" {
					refreshes.Add(1)
					if tt.deadGrant {
						writeCodexTestBody(t, w, http.StatusBadRequest, "application/json",
							fmt.Sprintf(`{"error":"invalid_grant","error_description":%q}`, upstreamDetail))
						return
					}
					writeCodexTestBody(t, w, http.StatusOK, "application/json",
						`{"access_token":"refreshed-token","refresh_token":"new-refresh","expires_in":3600}`)
					return
				}
				attempt := attempts.Add(1)
				wantAuth := "Bearer access-secret"
				if attempt > 1 {
					wantAuth = "Bearer refreshed-token"
				}
				if got, want := r.Header.Get("Authorization") == wantAuth, true; got != want {
					t.Errorf("attempt %d bearer token matched fixture = %t, want %t", attempt, got, want)
				}
				if attempt <= 2 {
					writeCodexTestBody(t, w, http.StatusUnauthorized, "text/plain", upstreamDetail)
					return
				}
				codexSSESuccess(w, r)
			}))
			var log bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn}))
			credentialPath := writeCodexCredentials(t)
			const account = "fixture-account"
			config := security.DefaultProxyConfig()
			config.Codex[account] = filepath.Base(credentialPath)
			config.CodexHosts["sandbox-1"] = account
			p, err := newConfiguredProxy(logger, filepath.Dir(credentialPath), "", nil, proxyTestClient(upstream.Client()), config)
			if err != nil {
				t.Fatalf("newConfiguredProxy: %v", err)
			}
			p.journal = newTestInferenceJournal(t)

			checkUnauthorized := func(w *httptest.ResponseRecorder) {
				t.Helper()
				if got, want := w.Code, http.StatusUnauthorized; got != want {
					t.Errorf("status = %d, want %d", got, want)
				}
				if got := codexErrorCode(w.Body.Bytes()); got != tt.wantCode {
					t.Errorf("error code = %q, want %q", got, tt.wantCode)
				}
				if got := strings.Contains(w.Body.String(), upstreamDetail); got {
					t.Errorf("proxy response includes private upstream detail = %t, want false", got)
				}
			}
			checkUnauthorized(serveCodexTestRequest(t, p, t.Context(), "first"))
			wantFirstAttempts := int64(2)
			if tt.deadGrant {
				wantFirstAttempts = 1
			}
			if got := attempts.Load(); got != wantFirstAttempts {
				t.Errorf("first request attempts = %d, want %d", got, wantFirstAttempts)
			}

			w := serveCodexTestRequest(t, p, t.Context(), "second")
			wantTotalAttempts := int64(3)
			wantLogCount := 0
			if tt.deadGrant {
				checkUnauthorized(w)
				ws := httptest.NewRecorder()
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/responses", nil)
				p.serveCodexWebSocket(ws, r, "sandbox-1")
				checkUnauthorized(ws)
				wantTotalAttempts = 1
				wantLogCount = 1
			} else if got, want := w.Code, http.StatusOK; got != want {
				t.Errorf("second request status = %d, want %d", got, want)
			}
			if got := attempts.Load(); got != wantTotalAttempts {
				t.Errorf("total resource attempts = %d, want %d", got, wantTotalAttempts)
			}
			if got, want := refreshes.Load(), int64(1); got != want {
				t.Errorf("auth refreshes = %d, want %d", got, want)
			}
			if got := bytes.Count(log.Bytes(), []byte("\n")); got != wantLogCount {
				t.Errorf("warn/error records = %d, want %d", got, wantLogCount)
			}
			if tt.deadGrant {
				var event struct {
					Message string `json:"msg"`
					Account string `json:"account"`
				}
				if err := json.Unmarshal(log.Bytes(), &event); err != nil {
					t.Fatalf("proxy logger did not receive one JSON record")
				}
				if got := event.Account; got != account {
					t.Errorf("revocation record did not identify configured account %q", account)
				}
				if got, want := event.Message, "codex credentials revoked"; got != want {
					t.Errorf("proxy logger did not record %q", want)
				}
			}
			for _, private := range []string{upstreamDetail, credentialPath} {
				if got := strings.Contains(log.String(), private); got {
					t.Errorf("proxy log contains private response or credential detail = %t, want false", got)
				}
			}
		})
	}
}

func TestInferenceCodexTransportError502(t *testing.T) {
	p := newCodexProxyHandler(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))

	body := `{"model":"gpt-5.5","input":"hello"}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Backend", "codex")
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusBadGateway; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

func TestInferenceCodexUpstreamErrorPreservesBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wantBody := `{"error":"rate limited","retry_after":30}`
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(wantBody))
		}))
		p := newCodexProxy(t, up)

		body := `{"model":"gpt-5.5","input":"hello"}`
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Backend", "codex")
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")

		if got, want := w.Code, http.StatusTooManyRequests; got != want {
			t.Fatalf("status = %d, want %d", got, want)
		}
		if got := w.Body.String(); got != wantBody {
			t.Errorf("body = %q, want %q", got, wantBody)
		}
	})
}

func TestIsCommentsGET(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"Match", http.MethodGet, "/repos/owner/repo/issues/42/comments", true},
		{"POST", http.MethodPost, "/repos/owner/repo/issues/42/comments", false},
		{"IssueOnly", http.MethodGet, "/repos/owner/repo/issues/42", false},
		{"NoNumber", http.MethodGet, "/repos/owner/repo/issues/abc/comments", false},
		{"Labels", http.MethodGet, "/repos/owner/repo/labels", false},
		{"ExtraSegment", http.MethodGet, "/repos/owner/repo/issues/42/comments/99", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, got := isCommentsGET(tt.method, tt.path)
			if got != tt.want {
				t.Errorf("isCommentsGET(%q, %q) = %v, want %v", tt.method, tt.path, got, tt.want)
			}
		})
	}

	t.Run("Values", func(t *testing.T) {
		owner, repo, number, ok := isCommentsGET(http.MethodGet, "/repos/acme/widgets/issues/7/comments")
		if !ok {
			t.Fatalf("isCommentsGET returned false")
		}
		if got, want := owner, "acme"; got != want {
			t.Errorf("owner = %q, want %q", got, want)
		}
		if got, want := repo, "widgets"; got != want {
			t.Errorf("repo = %q, want %q", got, want)
		}
		if got, want := number, 7; got != want {
			t.Errorf("number = %d, want %d", got, want)
		}
	})
}

func TestGHCommentsEnrichment(t *testing.T) {
	const (
		restResponse    = `[{"id":100,"body":"hello"},{"id":200,"body":"world"}]`
		graphQLResponse = `{
		"data": {
			"repository": {
				"issueOrPullRequest": {
					"comments": {
						"nodes": [
							{"databaseId":100,"isMinimized":true,"minimizedReason":"outdated"},
							{"databaseId":200,"isMinimized":false,"minimizedReason":""}
						],
						"pageInfo": {"hasNextPage":false,"endCursor":""}
					}
				}
			}
		}
	}`
	)

	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, graphQLResponse)
			return
		}
		// REST endpoint
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, restResponse)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1/comments", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}

	var comments []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &comments); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := len(comments), 2; got != want {
		t.Fatalf("len(comments) = %d, want %d", got, want)
	}

	// Comment 100: minimized.
	if got, want := comments[0]["is_minimized"], true; got != want {
		t.Errorf("comments[0].is_minimized = %v, want %v", got, want)
	}
	if got, want := comments[0]["minimized_reason"], "outdated"; got != want {
		t.Errorf("comments[0].minimized_reason = %v, want %v", got, want)
	}

	// Comment 200: not minimized.
	if got, want := comments[1]["is_minimized"], false; got != want {
		t.Errorf("comments[1].is_minimized = %v, want %v", got, want)
	}
	if got, want := comments[1]["minimized_reason"], ""; got != want {
		t.Errorf("comments[1].minimized_reason = %v, want %v", got, want)
	}
}

func TestGHCommentsEnrichmentPagination(t *testing.T) {
	const restResponse = `[{"id":100,"body":"a"},{"id":200,"body":"b"},{"id":300,"body":"c"}]`

	var calls int
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			calls++
			w.Header().Set("Content-Type", "application/json")
			if calls == 1 {
				fmt.Fprint(w, `{
					"data": {
						"repository": {
							"issueOrPullRequest": {
								"comments": {
									"nodes": [
										{"databaseId":100,"isMinimized":true,"minimizedReason":"off-topic"}
									],
									"pageInfo": {"hasNextPage":true,"endCursor":"cursor1"}
								}
							}
						}
					}
				}`)
				return
			}
			fmt.Fprint(w, `{
				"data": {
					"repository": {
						"issueOrPullRequest": {
							"comments": {
								"nodes": [
									{"databaseId":200,"isMinimized":false,"minimizedReason":""},
									{"databaseId":300,"isMinimized":true,"minimizedReason":"resolved"}
								],
								"pageInfo": {"hasNextPage":false,"endCursor":""}
							}
						}
					}
				}
			}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, restResponse)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1/comments", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}

	var comments []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &comments); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := len(comments), 3; got != want {
		t.Fatalf("len(comments) = %d, want %d", got, want)
	}
	if got, want := calls, 2; got != want {
		t.Errorf("graphql calls = %d, want %d (pagination)", got, want)
	}
	if got, want := comments[0]["is_minimized"], true; got != want {
		t.Errorf("comments[0].is_minimized = %v, want %v", got, want)
	}
	if got, want := comments[2]["is_minimized"], true; got != want {
		t.Errorf("comments[2].is_minimized = %v, want %v", got, want)
	}
}

func TestGHCommentsEnrichmentDegradation(t *testing.T) {
	const restResponse = `[{"id":100,"body":"hello"}]`

	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "internal error")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, restResponse)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1/comments", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}

	// Body should be un-annotated REST response.
	var comments []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &comments); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := comments[0]["is_minimized"]; ok {
		t.Errorf("un-annotated response: is_minimized present = %t, want false", ok)
	}

}

func TestGHCommentsUnmatchedComment(t *testing.T) {
	const (
		restResponse    = `[{"id":100,"body":"hello"},{"id":999,"body":"deleted between calls"}]`
		graphQLResponse = `{
		"data": {
			"repository": {
				"issueOrPullRequest": {
					"comments": {
						"nodes": [
							{"databaseId":100,"isMinimized":true,"minimizedReason":"resolved"}
						],
						"pageInfo": {"hasNextPage":false,"endCursor":""}
					}
				}
			}
		}
	}`
	)

	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, graphQLResponse)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, restResponse)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/issues/1/comments", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	var comments []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &comments); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Comment 999: not in GraphQL -> defaults to false.
	if got, want := comments[1]["is_minimized"], false; got != want {
		t.Errorf("unmatched comment is_minimized = %v, want %v", got, want)
	}
	if got, want := comments[1]["minimized_reason"], ""; got != want {
		t.Errorf("unmatched comment minimized_reason = %v, want %v", got, want)
	}
}

func TestGHNonCommentsStreamsUnbuffered(t *testing.T) {
	var gotPath string
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"name":"bug"}]`)
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/allowed/repo/labels", nil)
	w := httptest.NewRecorder()
	p.servePeer(w, r, "sandbox-1")

	if got, want := w.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	if got, want := gotPath, "/repos/allowed/repo/labels"; got != want {
		t.Errorf("upstream path = %q, want %q", got, want)
	}
	if got, want := strings.Contains(w.Body.String(), "is_minimized"), false; got != want {
		t.Errorf("response contains is_minimized = %v, want %v", got, want)
	}
}

func TestGHIssueCreateRateLimit(t *testing.T) {
	ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"number":1}`))
	}))

	p := newGHTestProxy(t, ghUp, testACLTOML)

	issue := func(t *testing.T, remoteAddr string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/gh/repos/owner/repo/issues",
			strings.NewReader(`{"title":"t"}`))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = remoteAddr
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")
		return w
	}

	t.Run("SecondRequestDenied", func(t *testing.T) {
		w1 := issue(t, "10.0.0.1:1234")
		if got, want := w1.Code, http.StatusCreated; got != want {
			t.Fatalf("first request status = %d, want %d; body=%q", got, want, w1.Body.String())
		}
		w2 := issue(t, "10.0.0.1:5678")
		if got, want := w2.Code, http.StatusTooManyRequests; got != want {
			t.Fatalf("second request status = %d, want %d; body=%q", got, want, w2.Body.String())
		}
		if got, want := w2.Header().Get("Retry-After"), "10"; got != want {
			t.Errorf("Retry-After = %q, want %q", got, want)
		}
		if got := w2.Body.String(); !strings.Contains(got, "rate limited") {
			t.Errorf("body %q missing rate limit message", got)
		}
	})

	t.Run("DistinctAddrsIndependent", func(t *testing.T) {
		w1 := issue(t, "10.0.0.2:1234")
		if got, want := w1.Code, http.StatusCreated; got != want {
			t.Fatalf("addr2 first status = %d, want %d", got, want)
		}
		w2 := issue(t, "10.0.0.3:1234")
		if got, want := w2.Code, http.StatusCreated; got != want {
			t.Errorf("addr3 first status = %d, want %d; body=%q", got, want, w2.Body.String())
		}
	})

	t.Run("NonCreateNotLimited", func(t *testing.T) {
		for range 3 {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gh/repos/owner/repo/issues", nil)
			r.RemoteAddr = "10.0.0.5:1234"
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, unwanted := w.Code, http.StatusTooManyRequests; got == unwanted {
				t.Errorf("status = %d, want other than %d", got, unwanted)
			}
		}
	})
}

func TestGHIssueCreateAfterCooldownAllowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ghUp := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/labels") {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`[]`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"number":1}`))
		}))
		p := newGHTestProxy(t, ghUp, testACLTOML)
		issue := func(remoteAddr string) *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/gh/repos/owner/repo/issues", strings.NewReader(`{"title":"t"}`))
			r.Header.Set("Content-Type", "application/json")
			r.RemoteAddr = remoteAddr
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			return w
		}
		if got, want := issue("10.0.0.4:1234").Code, http.StatusCreated; got != want {
			t.Fatalf("first request status = %d, want %d", got, want)
		}
		time.Sleep(10 * time.Second)
		w := issue("10.0.0.4:5678")
		if got, want := w.Code, http.StatusCreated; got != want {
			t.Errorf("after cooldown status = %d, want %d; body=%q", got, want, w.Body.String())
		}
	})
}

func TestProxySessionListenerRoutes(t *testing.T) {
	p := newTestProxy(t)
	// httptest.NewRequestWithContext uses this RemoteAddr.
	server := proxyListenerRoutes(t, p, map[string]*apitype.WhoIsResponse{
		"192.0.2.1:1234": {Node: &tailcfg.Node{Name: "sandbox-1.example.ts.net.", Tags: []string{security.TagSandbox}}},
	})
	untrusted := server.UntrustedHandler()
	for _, test := range []struct {
		name, method, path string
		mux                http.Handler
		want               int
	}{
		{"TrustedDiscovery", http.MethodGet, "/yetwork/peers", server.TrustedMux, http.StatusOK},
		{"UntrustedDiscovery", http.MethodGet, "/yetwork/peers", untrusted, http.StatusMethodNotAllowed},
		{"TrustedRegistration", http.MethodPost, "/yetwork/peers", server.TrustedMux, http.StatusMethodNotAllowed},
		{"UntrustedRegistration", http.MethodPost, "/yetwork/peers", untrusted, http.StatusBadRequest},
		{"TrustedChat", http.MethodGet, "/yetwork/sessions/" + testUUIDA + "/chat", server.TrustedMux, http.StatusUpgradeRequired},
		{"UntrustedChat", http.MethodGet, "/yetwork/sessions/" + testUUIDA + "/chat", untrusted, http.StatusMethodNotAllowed},
		{"TrustedChatPost", http.MethodPost, "/yetwork/sessions/" + testUUIDA + "/chat", server.TrustedMux, http.StatusMethodNotAllowed},
		{"UntrustedChatPost", http.MethodPost, "/yetwork/sessions/" + testUUIDA + "/chat", untrusted, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			test.mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), test.method, test.path, nil))
			if got := rec.Code; got != test.want {
				t.Errorf("got status %d, want %d", got, test.want)
			}
		})
	}
}

// proxyListenerRoutes installs p's routes on a server whose LocalAPI answers
// WhoIs for each RemoteAddr in peers (nil means a lookup error).
func proxyListenerRoutes(t *testing.T, p *proxy, peers map[string]*apitype.WhoIsResponse) *yetwork.YetworkServer {
	t.Helper()
	localAPI := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/localapi/v0/status":
			if _, err := io.WriteString(w, `{"TailscaleIPs":["100.64.0.8"],"Self":{"HostName":"machine-a"}}`); err != nil {
				t.Errorf("write status: %v", err)
			}
		case "/localapi/v0/whois":
			peer, ok := peers[r.URL.Query().Get("addr")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if peer == nil {
				http.Error(w, "whois failed", http.StatusInternalServerError)
				return
			}
			if err := json.MarshalWrite(w, peer); err != nil {
				t.Errorf("write whois: %v", err)
			}
		default:
			t.Errorf("got local API path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	client := &local.Client{Transport: localAPI.Client().Transport, OmitAuth: true}
	p.localClient = client
	server, err := yetwork.NewYetworkServer(t.Context(), client, func() {}, nil, p.health)
	if err != nil {
		t.Fatalf("new yetwork server: %v", err)
	}
	p.installRoutes(server, "")
	return server
}

func TestProxyUntrustedPeerIdentity(t *testing.T) {
	const (
		sandbox = "100.64.0.3:1234"
		failed  = "100.64.0.5:1234"
	)
	peers := map[string]*apitype.WhoIsResponse{
		sandbox: {Node: &tailcfg.Node{Name: "sandbox-1.example.ts.net.", Tags: []string{security.TagSandbox}}},
		failed:  nil,
	}
	p := newTestProxy(t)
	p.codexHosts = map[string]string{"sandbox-1": "spare"}
	ingress := proxyListenerRoutes(t, p, peers).UntrustedHandler()

	for _, test := range []struct {
		name, remote, method, path string
		header                     http.Header
		want                       int
		wantBody                   string
	}{
		{"FailedLookup", failed, http.MethodGet, "/info", nil, http.StatusServiceUnavailable, "peer identity unavailable"},
		{"SandboxQuotas", sandbox, http.MethodGet, CodexQuotasPath, http.Header{"X-Forwarded-For": {"100.64.0.1"}}, http.StatusOK, `{"selected_account":"spare","accounts":{}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), test.method, test.path, strings.NewReader("{}"))
			r.RemoteAddr = test.remote
			for name, values := range test.header {
				r.Header[name] = values
			}
			w := httptest.NewRecorder()
			ingress.ServeHTTP(w, r)
			if got := w.Code; got != test.want {
				t.Errorf("status = %d, want %d; body=%q", got, test.want, w.Body.String())
			}
			if got := strings.TrimSpace(w.Body.String()); test.wantBody != "" && got != test.wantBody {
				t.Errorf("body = %q, want %q", got, test.wantBody)
			}
		})
	}
}

func (c *codexPacingCoordinator) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queue)
}

func TestInferenceORPreStreamFailureRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				panic(http.ErrAbortHandler)
			}
			if _, err := io.WriteString(w, "{}"); err != nil {
				t.Errorf("write response: %v", err)
			}
		}))
		p, err := testProxy(t, "", up.Client())
		if err != nil {
			t.Fatalf("newProxy: %v", err)
		}
		p.orKey = "test-key"

		body := `{"model":"test-model","messages":[]}`
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Backend", "openrouter")
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")

		if got, want := w.Code, http.StatusOK; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
		if got, want := calls.Load(), int64(2); got != want {
			t.Errorf("upstream calls = %d, want %d", got, want)
		}
	})
}

func TestInferenceORMidStreamNotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if _, err := io.WriteString(w, "data: {}\n\n"); err != nil {
				t.Errorf("write stream: %v", err)
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush stream: %v", err)
			}
			panic(http.ErrAbortHandler)
		}))
		p := newORProxy(t, up, "test-key")

		body := `{"model":"test-model","messages":[]}`
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Backend", "openrouter")
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")

		if got, want := w.Code, http.StatusOK; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
		if got, want := calls.Load(), int64(1); got != want {
			t.Errorf("upstream calls = %d, want %d (mid-stream must not retry)", got, want)
		}
	})
}

func TestConfiguredCodexAuthRejectsRedirect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var followed bool
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				followed = true
				_, _ = io.WriteString(w, `{"access_token":"rotated","refresh_token":"refresh","expires_in":3600}`)
				return
			}
			w.Header().Set("Location", "https://auth.openai.com/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatalf("secure directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(root, "primary.json"), []byte(validCodexCredentials), 0o600); err != nil {
			t.Fatalf("write credentials: %v", err)
		}
		config := security.DefaultProxyConfig()
		config.Codex["primary"] = "primary.json"
		p, err := newConfiguredProxy(discardLogger(), root, "", nil, proxyTestClient(srv.Client()), config)
		if err != nil {
			t.Fatalf("newConfiguredProxy: %v", err)
		}
		err = p.codexAccounts["primary"].Refresh(t.Context())
		if err == nil {
			t.Errorf("refresh error = %v, want nonnil", err)
		}
		if got, want := followed, false; got != want {
			t.Errorf("redirect followed = %t, want %t", got, want)
		}
	})
}

func TestCodexRoutingHintFromBody(t *testing.T) {
	for _, tier := range []string{"", "priority", "ultrafast"} {
		t.Run("Tier"+tier, func(t *testing.T) {
			body := `{"model":"subscription-model"}`
			if tier != "" {
				body = `{"model":"subscription-model","service_tier":"` + tier + `"}`
			}
			up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
					return
				}
				if got, want := string(raw), body; got != want {
					t.Errorf("body got %q, want %q", got, want)
				}
				if got, want := r.Header.Get(codex.RoutingHintHeader), codex.RoutingHint("subscription-model", tier); got != want {
					t.Errorf("hint got %q, want %q", got, want)
				}
				writeCodexTestBody(t, w, http.StatusOK, "text/event-stream", codexSuccessSSE)
			})
			p := newCodexProxyHandler(t, up)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			r.Header.Set("X-Backend", "codex")
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(codex.RoutingHintHeader, "model=wrong;tier=wrong")
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, http.StatusOK; got != want {
				t.Errorf("status got %d, want %d", got, want)
			}
		})
	}
}

func TestInferenceAntRelay(t *testing.T) {
	const stream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg123\",\"model\":\"returned-model\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1,\"cache_read_input_tokens\":20,\"cache_creation_input_tokens\":30}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, tc := range []struct {
		name        string
		key         string
		status      int
		payload     string
		contentType string
	}{
		{"Stream", "ant-secret", http.StatusOK, stream, "text/event-stream"},
		{"UpstreamError", "ant-secret", http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"unknown model"}}`, "application/json"},
		{"MissingKey", "", http.StatusServiceUnavailable, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const body = `{"model":"unchanged-model-slug","max_tokens":80,"stream":true,"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}},"messages":[{"role":"user","content":"hi"}]}`
			up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.key == "" {
					t.Errorf("upstream called without key")
				}
				if got, want := "https://"+r.Host+r.URL.RequestURI(), "https://api.anthropic.com/v1/messages"; got != want {
					t.Errorf("upstream URL = %q, want %q", got, want)
				}
				for header, want := range map[string]string{
					"X-Api-Key": tc.key, "Anthropic-Version": "2023-06-01", "Anthropic-Beta": "thinking-binding-controls-2026-08-01,other-beta", "Content-Type": "application/json", "Accept": "text/event-stream",
					"Authorization": "", "X-Backend": "", "X-Session": "",
				} {
					if got := r.Header.Get(header); got != want {
						t.Errorf("%s = %q, want %q", header, got, want)
					}
				}
				got, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request: %v", err)
				}
				if string(got) != body {
					t.Errorf("body = %q, want %q", got, body)
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.payload)
			}))
			dir := t.TempDir()
			if tc.key != "" {
				if err := os.WriteFile(filepath.Join(dir, "anthropic_api_key"), []byte(tc.key+"\n"), 0o600); err != nil {
					t.Fatalf("write key: %v", err)
				}
			}
			p, err := testProxy(t, dir, up.Client())
			if err != nil {
				t.Fatalf("new proxy: %v", err)
			}
			var delivered []supermarket.Generation
			journal := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var generation supermarket.Generation
				if err := json.UnmarshalRead(r.Body, &generation); err != nil {
					t.Errorf("decode generation: %v", err)
				}
				delivered = append(delivered, generation)
				w.WriteHeader(http.StatusNoContent)
			}))
			p.journal.publisher = &generationPublisher{
				endpoint: journal.URL + "/generations",
				client:   journal.Client(),
				logger:   discardLogger(),
			}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
			for header, value := range map[string]string{
				"X-Backend": "ant", "Anthropic-Version": "2023-06-01", "Anthropic-Beta": "thinking-binding-controls-2026-08-01,other-beta", "Content-Type": "application/json", "Accept": "text/event-stream",
				"X-Api-Key": "untrusted-client-key", "Authorization": "Bearer untrusted",
				"X-Session": "01990d27-155a-7000-8000-000000000001",
			} {
				r.Header.Set(header, value)
			}
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, tc.status; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if tc.key == "" {
				return
			}
			if got, want := w.Body.String(), tc.payload; got != want {
				t.Errorf("response = %q, want %q", got, want)
			}
			if got := w.Header().Get("X-Api-Key"); got != "" {
				t.Errorf("response key = %q, want empty", got)
			}
			if tc.status != http.StatusOK {
				if got, want := len(delivered), 0; got != want {
					t.Errorf("generations = %d, want %d", got, want)
				}
				return
			}
			if got, want := len(delivered), 1; got != want {
				t.Fatalf("generations = %d, want %d", got, want)
			}
			generation := delivered[0]
			for name, values := range map[string][2]string{
				"UUID":       {generation.UUID, w.Header().Get(llm.GenerationIDHeader)},
				"ProviderID": {generation.ProviderGenerationID, "msg123"},
				"Provider":   {generation.ServingProvider, "anthropic"},
				"Model":      {generation.Model, "returned-model"},
				"Backend":    {generation.Backend, "ant"},
				"Session":    {generation.SessionID, "01990d27-155a-7000-8000-000000000001"},
			} {
				if values[0] == "" || values[0] != values[1] {
					t.Errorf("%s = %q, want %q", name, values[0], values[1])
				}
			}
			for name, check := range map[string]struct {
				got  *int64
				want int64
			}{
				"Input": {generation.InputTokens, 60}, "Output": {generation.OutputTokens, 7}, "Total": {generation.TotalTokens, 67},
				"CacheRead": {generation.CachedInputTokens, 20}, "CacheWrite": {generation.CacheWriteTokens, 30},
			} {
				if check.got == nil {
					t.Errorf("%s = nil, want %d", name, check.want)
				} else if *check.got != check.want {
					t.Errorf("%s = %d, want %d", name, *check.got, check.want)
				}
			}
			if generation.FirstOutputMillis == nil {
				t.Errorf("first output = nil, want populated")
			}
		})
	}
}

func TestInferenceAntRejectsOtherRoutes(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	p, err := testProxy(t, "", up.Client())
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}
	p.antKey = "ant-secret"
	for _, tc := range []struct {
		name   string
		method string
		path   string
		status int
	}{
		{"Batches", http.MethodPost, "/v1/messages/batches", http.StatusNotFound},
		{"TrailingSlash", http.MethodPost, "/v1/messages/", http.StatusNotFound},
		{"DoubleSlash", http.MethodPost, "/v1//messages", http.StatusNotFound},
		{"DotSegment", http.MethodPost, "/v1/other/../messages", http.StatusNotFound},
		{"Get", http.MethodGet, "/v1/messages", http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(`{"model":"unchanged-model-slug"}`))
			r.Header.Set("X-Backend", "ant")
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, tc.status; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := upstreamCalls.Load(), int64(0); got != want {
				t.Errorf("upstream calls = %d, want %d", got, want)
			}
		})
	}
}

func TestInferencePaperInstruments(t *testing.T) {
	const session = "01990d27-155a-7000-8000-000000000001"
	for _, tc := range []struct {
		name, key, session, route, body string
		status                          int
	}{
		{"Configured", "paper-test-key", session, "/v1/chat/completions", `{"model":"ultramarine-1-flash","messages":[]}`, http.StatusOK},
		{"Untagged", "paper-test-key", "", "/v1/chat/completions", `{}`, http.StatusOK},
		{"InvalidSession", "paper-test-key", "not-a-uuid", "/v1/chat/completions", `{}`, http.StatusOK},
		{"NoKey", "", session, "/v1/chat/completions", `{}`, http.StatusServiceUnavailable},
		{"UnsupportedRoute", "paper-test-key", session, "/v1/messages", `{}`, http.StatusNotFound},
		{"EncodedRoute", "paper-test-key", session, "/v1/chat/%63ompletions", `{}`, http.StatusNotFound},
		{"InvalidBody", "paper-test-key", session, "/v1/chat/completions", `invalid`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if got, want := "https://"+r.Host+r.URL.RequestURI(), "https://api.paperinstruments.com/v1/chat/completions"; got != want {
					t.Errorf("target = %q, want %q", got, want)
				}
				if r.TLS == nil {
					t.Error("TLS = nil, want HTTPS")
				}
				for key, want := range map[string]string{"Authorization": "Bearer paper-test-key", "Content-Type": "application/json", "Accept": "text/event-stream", "User-Agent": yetwork.UserAgent} {
					if got := r.Header.Get(key); got != want {
						t.Errorf("%s = %q, want %q", key, got, want)
					}
				}
				wantSession := ""
				if tc.session == session {
					wantSession = session
				}
				if got := r.Header.Get("x-session-id"); got != wantSession {
					t.Errorf("session = %q, want %q", got, wantSession)
				}
				for _, key := range []string{security.HeaderBackend, security.HeaderSession, security.HeaderOpencodeSession, "Cookie", "X-OpenRouter-Metadata"} {
					if got := r.Header.Get(key); got != "" {
						t.Errorf("%s = %q, want empty", key, got)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
			}))
			dir := t.TempDir()
			if tc.key != "" {
				if err := os.WriteFile(filepath.Join(dir, "paper_instruments_api_key"), []byte(" \n"+tc.key+"\n"), 0o600); err != nil {
					t.Fatalf("write synthetic key: %v", err)
				}
			}
			p, err := testProxy(t, dir, up.Client())
			if err != nil {
				t.Fatalf("new proxy: %v", err)
			}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.route, strings.NewReader(tc.body))
			for key, value := range map[string]string{security.HeaderBackend: "paperinstruments", security.HeaderSession: tc.session, "Authorization": "Bearer caller-key", "x-session-id": "caller-affinity", security.HeaderOpencodeSession: "caller-session", "Cookie": "secret", "X-OpenRouter-Metadata": "enabled", "Content-Type": "application/json", "Accept": "text/event-stream"} {
				r.Header.Set(key, value)
			}
			w := httptest.NewRecorder()
			p.servePeer(w, r, "sandbox-1")
			if got, want := w.Code, tc.status; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			wantCalls := 0
			if tc.status == http.StatusOK {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Errorf("upstream calls = %d, want %d", calls, wantCalls)
			}
		})
	}
}

func TestORModelsIdentityUnavailable(t *testing.T) {
	p := newTestProxy(t)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil))
	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

func TestOpenRouterProviderPolicy(t *testing.T) {
	var calls int
	up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			Seed     int64 `json:"seed"`
			Provider struct {
				Ignore            []string       `json:"ignore"`
				DataCollection    string         `json:"data_collection"`
				ZDR               bool           `json:"zdr"`
				AllowFallbacks    *bool          `json:"allow_fallbacks"`
				Only              jsontext.Value `json:"only"`
				RequireParameters bool           `json:"require_parameters"`
			} `json:"provider"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Errorf("decode upstream: %v", err)
			return
		}
		want := []string{"client", "phala", "atlas-cloud", "gmicloud", "minimax", "novita", "streamlake", "together"}
		p := body.Provider
		if !p.ZDR || p.DataCollection != "deny" || p.AllowFallbacks == nil || *p.AllowFallbacks || p.Only != nil {
			t.Errorf("unexpected upstream policy: %+v", p)
		}
		if !reflect.DeepEqual(p.Ignore, want) || !p.RequireParameters || body.Seed != 9007199254740993 {
			t.Errorf("unexpected upstream body: %+v", body)
		}
	}))
	p := newORProxy(t, up, "test-key")
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/v1/chat/completions", `{"seed":9007199254740993,"provider":{"zdr":false,"data_collection":"allow","allow_fallbacks":true,"require_parameters":true,"ignore":["client","phala"]}}`, http.StatusOK},
		{"/v1/chat/completions", `null`, http.StatusBadRequest},
		{"/v1/chat/completions", `{"provider":false}`, http.StatusBadRequest},
		{"/v1/chat/completions", `{"provider":{"ignore":"phala"}}`, http.StatusBadRequest},
		{"/v1/chat/completions", `{"provider":{},"provider":{}}`, http.StatusBadRequest},
		{"/v1/chat/completions?x=y", `{}`, http.StatusBadRequest},
		{"/v1/other", `{}`, http.StatusNotFound},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body))
		r.Header.Set(security.HeaderBackend, "openrouter")
		w := httptest.NewRecorder()
		p.servePeer(w, r, "sandbox-1")
		if w.Code != tc.status {
			t.Errorf("%s %s: status = %d, want %d", tc.path, tc.body, w.Code, tc.status)
		}
	}
	if calls != 1 {
		t.Errorf("upstream calls = %d, want 1", calls)
	}
}

func TestGHIssueWireValues(t *testing.T) {
	upstream := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/allowed/repo/issues/1":
			_, _ = io.WriteString(w, `{"id":9007199254740993,"body":""}`)
		case "/repos/allowed/repo/issues/1/timeline":
			_, _ = io.WriteString(w, `[{"id":9007199254740993,"event":"commented","body":""}]`)
		case "/graphql":
			_, _ = io.WriteString(w, `{"data":{"repository":{"issueOrPullRequest":{"comments":{"nodes":[{"databaseId":9007199254740993,"isMinimized":false,"minimizedReason":""}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	p := newGHTestProxy(t, upstream, testACLTOML)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.servePeer(w, r, "sandbox-1")
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://proxy.test/gh/repos/allowed/repo/issues/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; body = %s", resp.StatusCode, data)
	}
	var wire struct {
		Issue    map[string]jsontext.Value   `json:"issue"`
		Timeline []map[string]jsontext.Value `json:"timeline"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	if got, want := string(wire.Issue["id"]), "9007199254740993"; got != want {
		t.Errorf("issue id = %s, want %s", got, want)
	}
	if len(wire.Timeline) != 1 {
		t.Fatalf("timeline length = %d, want 1", len(wire.Timeline))
	}
	for name, want := range map[string]string{
		"id":               "9007199254740993",
		"body":             `""`,
		"is_minimized":     "false",
		"minimized_reason": "null",
	} {
		if got := string(wire.Timeline[0][name]); got != want {
			t.Errorf("timeline %s = %s, want %s", name, got, want)
		}
	}
	if _, exists := wire.Timeline[0]["updated_at"]; exists {
		t.Error("timeline contains absent updated_at")
	}
}

func TestGHSupermarketIssueClose(t *testing.T) {
	const (
		peer = "100.64.0.9:1234"
		body = `{"state":"closed","state_reason":"completed"}`
		acl  = `
[capabilities.issues]
repos = ["thatnealpatel/goof"]
endpoints = ["PATCH /repos/{owner}/{repo}/issues/{number}"]
`
	)
	type forwarded struct {
		method string
		path   string
		auth   string
		accept string
		body   string
	}
	requests := make(chan forwarded, 1)
	upstream := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read payload: %v", err)
		}
		requests <- forwarded{
			method: r.Method,
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			accept: r.Header.Get("Accept"),
			body:   string(data),
		}
		io.WriteString(w, `{"state":"closed","state_reason":"completed"}`)
	}))
	p := newGHTestProxy(t, upstream, acl)
	server := proxyListenerRoutes(t, p, map[string]*apitype.WhoIsResponse{
		peer: {Node: &tailcfg.Node{Name: "supermarket.tailnet.", Tags: []string{security.TagSupermarket}}},
	})
	for _, tt := range []struct {
		name    string
		path    string
		status  int
		forward bool
	}{
		{"Goof", "/gh/repos/thatnealpatel/goof/issues/1", http.StatusOK, true},
		{"UnknownRepo", "/gh/repos/thatnealpatel/other/issues/1", http.StatusForbidden, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, tt.path, strings.NewReader(body))
			r.RemoteAddr = peer
			r.Header.Set("Authorization", "Bearer caller-token")
			w := httptest.NewRecorder()
			server.UntrustedHandler().ServeHTTP(w, r)
			if got := w.Code; got != tt.status {
				t.Errorf("status got %d, want %d", got, tt.status)
			}
			select {
			case got := <-requests:
				if !tt.forward {
					t.Error("upstream reached, want denied")
				}
				want := forwarded{
					method: http.MethodPatch,
					path:   strings.TrimPrefix(tt.path, "/gh"),
					auth:   "Bearer ghp_test_token",
					accept: "application/vnd.github+json",
					body:   body,
				}
				if got != want {
					t.Errorf("forwarded got %+v, want %+v", got, want)
				}
			default:
				if tt.forward {
					t.Error("upstream not reached, want forwarded")
				}
			}
		})
	}
}
