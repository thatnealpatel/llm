package koa

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/views"
)

type koaStatus struct{}

func (*koaStatus) Status(context.Context) (*ipnstate.Status, error) {
	tags := views.SliceOf([]string{"tag:yah-supermarket", "tag:yah-proxy"})
	return &ipnstate.Status{Self: &ipnstate.PeerStatus{
		Tags:         &tags,
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.1")},
	}}, nil
}

type koaHTTP struct {
	requests []*http.Request
	body     string
}

func (h *koaHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = r.Clone(r.Context())
	r.URL.Scheme = "http"
	if r.TLS != nil {
		r.URL.Scheme = "https"
	}
	r.URL.Host = r.Host
	h.requests = append(h.requests, r)
	_, _ = io.WriteString(w, h.body)
}

func TestRunGomote(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // Only running a workload needs mote.
	tr := &koaHTTP{body: "gotip-linux-arm64\n"}
	var out bytes.Buffer
	env := &Env{
		Tailscale: &koaStatus{},
		Client:    httptest.NewTestServer(t, tr).Client(),
		Stdout:    &out,
		Stderr:    io.Discard,
	}
	if err := Run(t.Context(), env, []string{"gomote", "list"}); err != nil {
		t.Fatal(err)
	}
	if len(tr.requests) != 1 || tr.requests[0].URL.Path != "/gomote/builders" || out.String() != tr.body {
		t.Fatalf("list: requests %v, output %q", tr.requests, out.String())
	}
	out.Reset()
	tr.body = "tailscaled://runner\n"
	if err := Run(t.Context(), env, []string{"gomote", "create", "gotip-linux-arm64"}); err != nil {
		t.Fatal(err)
	}
	if len(tr.requests) != 2 || tr.requests[1].URL.Path != "/gomote/create" || out.String() != tr.body {
		t.Errorf("create: requests %v, output %q", tr.requests, out.String())
	}
}

func TestRunGerritSearchRouting(t *testing.T) {
	for _, tt := range []struct{ name, target, base string }{
		{"Default", "", "http://100.64.0.1:9001/gerrit/a"},
		{"Supermarket", "supermarket", "http://100.64.0.1:9001/gerrit/a"},
		{"Go", "go", "https://go-review.googlesource.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr := &koaHTTP{body: gerritMagic + `[{"_number":12,"project":"tools","status":"NEW","subject":"Subject"}]`}
			server := httptest.NewTestServer(t, tr)
			var out bytes.Buffer
			env := &Env{
				Tailscale: &koaStatus{},
				Client:    server.Client(),
				Stdout:    &out,
				Stderr:    io.Discard,
				Gerrit:    tt.target,
			}
			if err := Run(t.Context(), env, []string{"gerrit", "search", "-n", "7", "status:open"}); err != nil {
				t.Fatalf("search: %v", err)
			}
			if got, want := len(tr.requests), 1; got != want {
				t.Fatalf("requests = %d, want %d", got, want)
			}
			r := tr.requests[0]
			if got, want := r.URL.String(), tt.base+"/changes?n=7&q=status%3Aopen"; got != want {
				t.Errorf("URL = %q, want %q", got, want)
			}
			if got, want := r.Method, http.MethodGet; got != want {
				t.Errorf("method = %q, want %q", got, want)
			}
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("Authorization = %q, want empty", got)
			}
			if got, want := out.String(), "12 new       tools Subject\n"; got != want {
				t.Errorf("output = %q, want %q", got, want)
			}
		})
	}
}

func TestRunChangeView(t *testing.T) {
	const revision = "1111111111111111111111111111111111111111"
	for _, tt := range []struct {
		name, response, want, wantErr string
		unresolved, vote              int
	}{
		{
			name:     "ConflictsDespiteApproval",
			response: `{"submit_type":"MERGE_IF_NECESSARY","mergeable":false}`,
			want:     "false",
			vote:     2,
		},
		{
			name:       "MergeableDespiteReview",
			response:   `{"submit_type":"MERGE_IF_NECESSARY","mergeable":true}`,
			want:       "true",
			unresolved: 3,
			vote:       -2,
		},
		{
			name:     "StaleRevisionPlaceholder",
			response: `{"mergeable":false,"commit_merged":false,"content_merged":false}`,
			want:     "unavailable",
		},
		{
			name:     "MissingResult",
			response: `{}`,
			wantErr:  "missing mergeable result",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/changes/123/detail":
					fmt.Fprintf(w, gerritMagic+`{"current_revision":%q,"revisions":{%q:{"_number":3}},"unresolved_comment_count":%d,"labels":{"Code-Review":{"value":%d}}}`, revision, revision, tt.unresolved, tt.vote)
				case "/changes/123/revisions/" + revision + "/mergeable":
					io.WriteString(w, gerritMagic+tt.response)
				case "/changes/123/comments":
					io.WriteString(w, gerritMagic+`{}`)
				default:
					t.Errorf("unexpected request (mergeability must use the displayed SHA): %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			var out bytes.Buffer
			err := Run(t.Context(), &Env{
				Client: server.Client(),
				Stdout: &out,
				Stderr: io.Discard,
				Gerrit: "go",
			}, []string{"gerrit", "view", "123"})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want %q", err, tt.wantErr)
				}
				if out.Len() != 0 {
					t.Errorf("output = %q, want no partial view", out.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("revision %s ps3\nmergeable %s\nunresolved-threads %d\nlabels\n  Code-Review %+d\nmessages\ncomments\n", revision, tt.want, tt.unresolved, tt.vote)
			if !strings.Contains(out.String(), want) {
				t.Errorf("output = %q, want %q", out.String(), want)
			}
		})
	}
}

func TestRunGerritDispatchErrors(t *testing.T) {
	for _, target := range []string{"go", "invalid"} {
		for _, command := range [][]string{{"gerrit", "abandon", "123"}, {"gerrit", "submit", "123"}, {"gerrit", "comment", "123", "-F", "-"}, {"gerrit", "view", "123"}, {"gerrit", "patch", "123"}, {"gerrit", "search", "status:open"}} {
			if target == "go" && (command[1] == "view" || command[1] == "patch" || command[1] == "search") {
				continue
			}
			t.Run(target+command[0]+command[1], func(t *testing.T) {
				var out, stderr bytes.Buffer
				env := &Env{
					Gerrit: target,
					Stdout: &out,
					Stderr: &stderr,
				}
				err := Run(t.Context(), env, command)
				want := errGerritTarget
				if target == "go" {
					want = errGerritUnavailable
				}
				if !errors.Is(err, want) {
					t.Fatalf("error = %v, want %v", err, want)
				}
				if out.Len() != 0 || stderr.Len() != 0 {
					t.Errorf("stdout = %q, stderr = %q, want empty", out.String(), stderr.String())
				}
			})
		}
	}
}

func TestRunNonGerritIgnoresTarget(t *testing.T) {
	for _, target := range []string{"go", "invalid"} {
		for _, command := range [][]string{{"label", "list", "owner/repo"}, {"wiki", "article", "Go"}, {"wiki", "search", "help"}} {
			t.Run(target+command[0], func(t *testing.T) {
				tr := &koaHTTP{body: "[]"}
				server := httptest.NewTestServer(t, tr)
				env := &Env{
					Gerrit:    target,
					Tailscale: &koaStatus{},
					Client:    server.Client(),
					Stdout:    io.Discard,
					Stderr:    io.Discard,
				}
				if err := Run(t.Context(), env, command); err != nil {
					t.Fatalf("run: %v", err)
				}
				if got, want := len(tr.requests), 1; got != want {
					t.Fatalf("requests = %d, want %d", got, want)
				}
				if got, want := tr.requests[0].URL.Host, "100.64.0.1:9001"; got != want {
					t.Errorf("host = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestSessionTag(t *testing.T) {
	for _, tt := range []struct {
		name, flag, yah, claude, want string
	}{
		{
			name:   "Yah",
			yah:    "yah",
			claude: "claude",
			want:   "Yah-Session: yah",
		},
		{
			name:   "Claude",
			flag:   "1",
			claude: "claude",
			want:   "Claude-Session: claude",
		},
		{
			name:   "OtherFlag",
			flag:   "true",
			yah:    "yah",
			claude: "claude",
			want:   "Yah-Session: yah",
		},
		{
			name:   "NestedClaude",
			flag:   "1",
			yah:    "yah",
			claude: "claude",
			want:   "Yah-Session: yah",
		},
		{
			name: "NestedClaudeMissingID",
			flag: "1",
			yah:  "yah",
			want: "Yah-Session: yah",
		},
		{name: "MissingClaude", flag: "1"},
		{name: "MissingYah", claude: "claude"},
		{name: "Neither"},
		{
			name:   "IgnoreInvalidClaude",
			flag:   "1",
			yah:    "yah",
			claude: "two tokens",
			want:   "Yah-Session: yah",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CLAUDECODE", tt.flag)
			t.Setenv("YAH_SESSION", tt.yah)
			t.Setenv("CLAUDE_CODE_SESSION_ID", tt.claude)
			got, err := SessionTag()
			if err != nil {
				t.Fatalf("SessionTag() error = %v, want nil", err)
			}
			if got != tt.want {
				t.Errorf("SessionTag() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSessionTagValidation(t *testing.T) {
	for _, tt := range []struct{ name, variable, flag, claude string }{
		{name: "Yah", variable: "YAH_SESSION"},
		{
			name:     "Claude",
			variable: "CLAUDE_CODE_SESSION_ID",
			flag:     "1",
		},
		{
			name:     "NestedClaude",
			variable: "YAH_SESSION",
			flag:     "1",
			claude:   "claude",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CLAUDECODE", tt.flag)
			t.Setenv("YAH_SESSION", "")
			t.Setenv("CLAUDE_CODE_SESSION_ID", tt.claude)
			for _, value := range []string{"session-123_abc", "session-世界", "two tokens", "token\nInjected: value", "token\t", "token\u00a0", "token\x01"} {
				t.Setenv(tt.variable, value)
				got, err := SessionTag()
				if value == "session-123_abc" || value == "session-世界" {
					if err != nil {
						t.Fatalf("SessionTag(%q) error = %v, want nil", value, err)
					}
					prefix := "Yah-Session: "
					if tt.variable == "CLAUDE_CODE_SESSION_ID" {
						prefix = "Claude-Session: "
					}
					if want := prefix + value; got != want {
						t.Errorf("SessionTag(%q) = %q, want %q", value, got, want)
					}
					continue
				}
				if err == nil || !strings.Contains(err.Error(), tt.variable) {
					t.Errorf("SessionTag(%q) error = %v, want validation naming %s", value, err, tt.variable)
				}
				if got != "" {
					t.Errorf("SessionTag(%q) = %q, want empty tag", value, got)
				}
			}
		})
	}
}

func TestWriteJSONWire(t *testing.T) {
	var out bytes.Buffer
	value := map[string]any{
		"z": int64(9007199254740993),
		"a": []string(nil),
	}
	if err := writeJSON(&out, value); err != nil {
		t.Fatal(err)
	}
	const want = "{\n  \"a\": [],\n  \"z\": 9007199254740993\n}\n"
	if got := out.String(); got != want {
		t.Errorf("JSON = %q, want %q", got, want)
	}
}
