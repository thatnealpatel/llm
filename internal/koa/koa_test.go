package koa

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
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
			if err := Run(t.Context(), env, []string{"search", "cls", "-n", "7", "status:open"}); err != nil {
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

func TestRunGoChangeView(t *testing.T) {
	tr := &koaHTTP{body: gerritMagic + `{}`}
	server := httptest.NewTestServer(t, tr)
	var out bytes.Buffer
	env := &Env{
		Client: server.Client(),
		Stdout: &out,
		Stderr: io.Discard,
		Gerrit: "go",
	}
	if err := Run(t.Context(), env, []string{"gerrit", "view", "tools~master~Iabc"}); err != nil {
		t.Fatalf("view: %v", err)
	}
	var paths []string
	for _, r := range tr.requests {
		paths = append(paths, r.URL.Path)
	}
	if want := []string{"/changes/tools~master~Iabc/detail", "/changes/tools~master~Iabc/comments"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("paths = %q, want %q", paths, want)
	}
	if got := out.String(); !strings.Contains(got, "comments\n") {
		t.Errorf("output = %q, want rendered comments", got)
	}
}

func TestRunGerritDispatchErrors(t *testing.T) {
	for _, target := range []string{"go", "invalid"} {
		for _, command := range [][]string{{"gerrit", "abandon", "123"}, {"gerrit", "submit", "123"}, {"gerrit", "comment", "123", "-F", "-"}, {"gerrit", "view", "123"}, {"gerrit", "patch", "123"}, {"search", "cls", "status:open"}} {
			if target == "go" && (command[1] == "view" || command[1] == "patch" || command[1] == "cls") {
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
			yah:    "yah",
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
			name: "MissingClaude",
			flag: "1",
			yah:  "yah",
		},
		{name: "MissingYah", claude: "claude"},
		{name: "Neither"},
		{
			name:   "IgnoreInvalidYah",
			flag:   "1",
			yah:    "two tokens",
			claude: "claude",
			want:   "Claude-Session: claude",
		},
		{
			name:   "IgnoreInvalidClaude",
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
	for _, tt := range []struct{ name, flag string }{
		{name: "YAH_SESSION"},
		{name: "CLAUDE_CODE_SESSION_ID", flag: "1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CLAUDECODE", tt.flag)
			for _, value := range []string{"session-123_abc", "session-世界", "two tokens", "token\nInjected: value", "token\t", "token\u00a0", "token\x01"} {
				t.Setenv(tt.name, value)
				got, err := SessionTag()
				if value == "session-123_abc" || value == "session-世界" {
					if err != nil {
						t.Errorf("SessionTag(%q) error = %v, want nil", value, err)
					}
					continue
				}
				if err == nil || !strings.Contains(err.Error(), tt.name) { //yah:exempt selected environment variable is required diagnostic content
					t.Errorf("SessionTag(%q) error = %v, want validation naming %s", value, err, tt.name)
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
