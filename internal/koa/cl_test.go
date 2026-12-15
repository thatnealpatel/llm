package koa

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestCLPatch(t *testing.T) {
	for _, host := range []struct{ name, target, base string }{
		{"Default", "", "http://100.64.0.1:9001/gerrit/a"},
		{"Go", "go", "https://go-review.googlesource.com"},
	} {
		for _, revision := range []struct {
			name, want string
			args       []string
		}{
			{name: "Current", want: "current"},
			{
				name: "Numeric",
				want: "12",
				args: []string{"12"},
			},
			{
				name: "LeadingZeros",
				want: "12",
				args: []string{"00012"},
			},
		} {
			t.Run(host.name+revision.name, func(t *testing.T) {
				const patch = ")]}'\nFrom abc\r\ndiff --git a/file b/file\n+\x00\xff"
				tr := &koaHTTP{body: patch}
				server := httptest.NewTestServer(t, tr)
				var out, stderr bytes.Buffer
				env := &Env{
					Tailscale: &koaStatus{},
					Client:    server.Client(),
					Stdout:    &out,
					Stderr:    &stderr,
					Gerrit:    host.target,
				}
				args := append([]string{"gerrit", "patch", "tools~master~Iabc"}, revision.args...)
				if err := Run(t.Context(), env, args); err != nil {
					t.Fatalf("patch: %v", err)
				}
				if got, want := len(tr.requests), 1; got != want {
					t.Fatalf("requests = %d, want %d", got, want)
				}
				r := tr.requests[0]
				if got, want := r.URL.String(), host.base+"/changes/tools~master~Iabc/revisions/"+revision.want+"/patch?raw="; got != want {
					t.Errorf("URL = %q, want %q", got, want)
				}
				if got, want := r.Method, http.MethodGet; got != want {
					t.Errorf("method = %q, want %q", got, want)
				}
				if got := r.Header.Get("Authorization"); got != "" {
					t.Errorf("Authorization = %q, want empty", got)
				}
				if got, want := out.String(), patch; got != want {
					t.Errorf("stdout = %q, want %q", got, want)
				}
				if got := stderr.String(); got != "" {
					t.Errorf("stderr = %q, want empty", got)
				}
			})
		}
	}
}

func TestCLPatchResponseLimit(t *testing.T) {
	for _, tt := range []struct {
		name   string
		size   int
		status int
	}{
		{
			name:   "ExactLimit",
			size:   maxResponse,
			status: http.StatusOK,
		},
		{
			name:   "OverLimit",
			size:   maxResponse + 1,
			status: http.StatusOK,
		},
		{
			name:   "Unauthorized",
			size:   maxResponse + 1,
			status: http.StatusUnauthorized,
		},
		{
			name:   "Forbidden",
			size:   maxResponse + 1,
			status: http.StatusForbidden,
		},
		{
			name:   "NotFound",
			size:   maxResponse + 1,
			status: http.StatusNotFound,
		},
		{
			name:   "ServerError",
			size:   maxResponse + 1,
			status: http.StatusInternalServerError,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			patch := strings.Repeat("x", tt.size)
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, patch)
			}))
			var out, stderr bytes.Buffer
			env := &Env{
				Gerrit: "go",
				Client: server.Client(),
				Stdout: &out,
				Stderr: &stderr,
			}
			err := Run(t.Context(), env, []string{"gerrit", "patch", "123"})
			if tt.status == http.StatusOK && tt.size == maxResponse {
				if err != nil {
					t.Fatalf("patch error = %v, want nil", err)
				}
				if !bytes.Equal(out.Bytes(), []byte(patch)) {
					t.Errorf("stdout differs from patch: got %d bytes, want %d", out.Len(), len(patch))
				}
			} else {
				if err == nil {
					t.Fatal("patch error = nil, want response error")
				}
				if got, want := errors.Is(err, ErrTrustBoundary), tt.status == http.StatusUnauthorized || tt.status == http.StatusForbidden; got != want {
					t.Errorf("trust boundary error = %t, want %t: %v", got, want, err)
				}
				if tt.status == http.StatusNotFound || tt.status == http.StatusInternalServerError {
					if want := statusError(tt.status); !errors.Is(err, want) {
						t.Errorf("patch error = %v, want %v", err, want)
					}
				}
				if got := out.Len(); got != 0 {
					t.Errorf("stdout length = %d, want 0", got)
				}
			}
			if got := stderr.String(); got != "" {
				t.Errorf("stderr = %q, want empty", got)
			}
		})
	}
}

func TestCLPatchInvalidArgs(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "MissingChange"},
		{name: "ExtraArgument", args: []string{"123", "1", "extra"}},
		{name: "EmptyPatchset", args: []string{"123", ""}},
		{name: "Zero", args: []string{"123", "0"}},
		{name: "Negative", args: []string{"123", "-1"}},
		{name: "Signed", args: []string{"123", "+1"}},
		{name: "Fraction", args: []string{"123", "1.5"}},
		{name: "Whitespace", args: []string{"123", " 1"}},
		{name: "CurrentLiteral", args: []string{"123", "current"}},
		{name: "RevisionHash", args: []string{"123", "deadbeef"}},
		{name: "Overflow", args: []string{"123", "18446744073709551616"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			env := &Env{
				Gerrit: "go",
				Stdout: &out,
				Stderr: &stderr,
			}
			if err := Run(t.Context(), env, append([]string{"gerrit", "patch"}, tt.args...)); err == nil {
				t.Error("patch error = nil, want argument validation error")
			}
			if out.Len() != 0 || stderr.Len() != 0 {
				t.Errorf("stdout = %q, stderr = %q, want empty", out.String(), stderr.String())
			}
		})
	}
}

type failingWriter struct {
	err error
}

func (w *failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestCLPatchStdoutError(t *testing.T) {
	tr := &koaHTTP{body: "diff"}
	server := httptest.NewTestServer(t, tr)
	var stderr bytes.Buffer
	env := &Env{
		Gerrit: "go",
		Client: server.Client(),
		Stdout: &failingWriter{err: io.ErrClosedPipe},
		Stderr: &stderr,
	}
	if err := Run(t.Context(), env, []string{"gerrit", "patch", "123"}); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("patch error = %v, want %v", err, io.ErrClosedPipe)
	}
	if got := stderr.String(); got != "" {
		t.Errorf("stderr = %q, want empty", got)
	}
}

func TestReviewForUsesUTF16WholeLineRangeEnd(t *testing.T) {
	contents := map[string]string{
		"single.go":   "only",
		"noeol.go":    "first\nlast 😀",
		"eol.go":      "first\nlast 😀\n",
		"interior.go": "first\nsecond\nthird",
	}
	contentRequests := map[string]int{}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/gerrit/a/changes/123/revisions/current/files/"
		switch {
		case r.URL.Path == "/gerrit/a/changes/123/revisions/current/files":
			_, _ = io.WriteString(w, ")]}'\n{\"file.go\":{},\"single.go\":{},\"noeol.go\":{},\"eol.go\":{},\"interior.go\":{}}")
		case strings.HasPrefix(r.URL.Path, prefix) && strings.HasSuffix(r.URL.Path, "/content"):
			path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), "/content")
			content, ok := contents[path]
			if !ok {
				t.Errorf("unexpected content request for %q", path)
				http.Error(w, "unexpected content request", http.StatusNotFound)
				return
			}
			contentRequests[path]++
			encoded, err := json.Marshal(content)
			if err != nil {
				t.Errorf("encode content: %v", err)
				return
			}
			_, _ = fmt.Fprintf(w, "%s%s", gerritMagic, encoded)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))

	k := &koa{
		env:   &Env{Client: server.Client()},
		bases: map[string]string{security.TagSupermarket: server.URL},
	}
	in, err := k.reviewFor(t.Context(), "123", "current", []batchEntry{
		{At: "file.go", Message: "file"},
		{At: "single.go:1", Message: "line"},
		{At: "noeol.go:1-2", Message: "no EOL"},
		{At: "eol.go:1-2", Message: "EOL"},
		{At: "interior.go:1-2", Message: "interior"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := in.Comments["file.go"]; len(got) != 1 || got[0].Line != 0 || got[0].Range != nil {
		t.Errorf("file comments = %#v; want one comment without a line or range", got)
	}
	if got := in.Comments["single.go"]; len(got) != 1 || got[0].Line != 1 || got[0].Range != nil {
		t.Errorf("single-line comments = %#v; want one comment on line 1 without a range", got)
	}
	wantRanges := map[string]commentRange{
		"noeol.go": {
			StartLine: 1,
			EndLine:   2,
			EndChar:   7,
		},
		"eol.go": {
			StartLine: 1,
			EndLine:   2,
			EndChar:   7,
		},
		"interior.go": {
			StartLine: 1,
			EndLine:   2,
			EndChar:   6,
		},
	}
	for path, want := range wantRanges {
		comments := in.Comments[path]
		if len(comments) != 1 || comments[0].Range == nil {
			t.Errorf("%s comments = %#v; want one ranged comment", path, comments)
			continue
		}
		if got := *comments[0].Range; got != want {
			t.Errorf("%s range = %#v; want %#v", path, got, want)
		}
	}
	if want := map[string]int{"single.go": 1, "noeol.go": 1, "eol.go": 1, "interior.go": 1}; !reflect.DeepEqual(contentRequests, want) {
		t.Errorf("content requests = %#v; want %#v (none for file-level comments)", contentRequests, want)
	}
}

func TestReviewForChecksSingleLineBounds(t *testing.T) {
	tests := []struct {
		name    string
		content string
		at      string
		wantErr bool
	}{
		{
			name:    "valid final newline",
			content: "only\n",
			at:      "file.go:1",
		},
		{
			name:    "past final newline",
			content: "only\n",
			at:      "file.go:2",
			wantErr: true,
		},
		{
			name:    "empty file",
			at:      "file.go:1",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contentRequests := 0
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/gerrit/a/changes/123/revisions/current/files":
					_, _ = io.WriteString(w, ")]}'\n{\"file.go\":{}}")
				case "/gerrit/a/changes/123/revisions/current/files/file.go/content":
					contentRequests++
					encoded, err := json.Marshal(tt.content)
					if err != nil {
						t.Errorf("encode content: %v", err)
						return
					}
					_, _ = fmt.Fprintf(w, "%s%s", gerritMagic, encoded)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusNotFound)
				}
			}))

			k := &koa{
				env:   &Env{Client: server.Client()},
				bases: map[string]string{security.TagSupermarket: server.URL},
			}
			in, err := k.reviewFor(t.Context(), "123", "current", []batchEntry{{At: tt.at, Message: "message"}}, true)
			if contentRequests != 1 {
				t.Errorf("content requests = %d; want 1", contentRequests)
			}
			if tt.wantErr {
				if err == nil {
					t.Error("error = nil; want line past end error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			comments := in.Comments["file.go"]
			if len(comments) != 1 || comments[0].Line != 1 || comments[0].Range != nil {
				t.Errorf("comments = %#v; want one comment on line 1 without a range", comments)
			}
		})
	}
}

func TestRenderChangeUsesOnlySuppliedUnresolvedCount(t *testing.T) {
	base := changeDetail{
		Number:          12,
		ID:              "Iabc",
		Status:          "NEW",
		Subject:         "subject",
		CurrentRevision: "deadbeef",
		Revisions:       map[string]revisionInfo{"deadbeef": {Number: 3}},
	}
	comments := map[string][]commentInfo{
		"file.go": {{ID: "comment", Unresolved: true}},
	}
	if got := renderChange(&base, nil, comments); strings.Contains(got, "unresolved-threads") {
		t.Errorf("render without supplied count contains unresolved count:\n%s", got)
	}
	zero := 0
	base.UnresolvedCommentCount = &zero
	if got := renderChange(&base, nil, comments); !strings.Contains(got, "unresolved-threads 0\n") {
		t.Errorf("render with supplied zero omits zero count:\n%s", got)
	}
}

func TestParseInterspersedDelimiterAndValues(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantReply string
		wantOpen  bool
		wantPos   []string
	}{
		{
			name:      "interspersed",
			args:      []string{"first", "-reply", "text", "second", "-open"},
			wantReply: "text",
			wantOpen:  true,
			wantPos:   []string{"first", "second"},
		},
		{
			name:    "delimiter",
			args:    []string{"first", "--", "-open", "second"},
			wantPos: []string{"first", "-open", "second"},
		},
		{
			name:      "delimiter as string value",
			args:      []string{"first", "-reply", "--", "second"},
			wantReply: "--",
			wantPos:   []string{"first", "second"},
		},
		{
			name:      "flag-looking string value",
			args:      []string{"-reply", "-open", "first"},
			wantReply: "-open",
			wantPos:   []string{"first"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			reply := fs.String("reply", "", "")
			open := fs.Bool("open", false, "")
			got, err := parseInterspersed(fs, tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if *reply != tt.wantReply || *open != tt.wantOpen || !reflect.DeepEqual(got, tt.wantPos) {
				t.Errorf("parseInterspersed(%s) = reply %q, open %t, args %q; want reply %q, open %t, args %q", fmt.Sprint(tt.args), *reply, *open, got, tt.wantReply, tt.wantOpen, tt.wantPos)
			}
		})
	}
}

func TestCLAbandon(t *testing.T) {
	for _, message := range []string{"", "superseded by CL 1612", "--help"} {
		args := []string{"gerrit", "abandon", "1610"}
		want := map[string]string{}
		if message != "" {
			args = append(args, message)
			want["message"] = message
		}
		calls := 0
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.Method != http.MethodPost || r.URL.Path != "/gerrit/a/changes/1610/abandon" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			var got map[string]string
			if err := json.UnmarshalRead(r.Body, &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("body = %v, %v; want %v", got, err, want)
			}
		}))
		err := Run(t.Context(), &Env{
			Tailscale: &koaStatus{},
			Client:    server.Client(),
			Stderr:    io.Discard,
		}, args)
		if message == "--help" {
			if err != flag.ErrHelp || calls != 0 {
				t.Fatalf("--help: error = %v, requests = %d; want flag.ErrHelp and no requests", err, calls)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Fatalf("requests = %d, want 1", calls)
		}
	}
}

func TestReadBatchWire(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want int
	}{
		{"NDJSON", "\n{\"at\":\"file.go:1\",\"message\":\"first\\nline\"}\n{\"at\":\"file.go:2\",\"message\":\"second\"}\n", 2},
		{"DuplicateName", `{"at":"file.go:1","at":"file.go:2","message":"text"}`, 0},
		{"WrongCase", `{"At":"file.go:1","message":"text"}`, 0},
		{"UnknownMember", `{"at":"file.go:1","extra":true}`, 0},
		{"TwoDocumentsOnOneLine", `{"at":"file.go:1"} {"at":"file.go:2"}`, 0},
		{"TrailingJunk", `{"at":"file.go:1"} junk`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "comments.jsonl")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := readBatch(path)
			if test.want == 0 {
				if err == nil {
					t.Errorf("readBatch = %+v, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != test.want {
				t.Errorf("batch length = %d, want %d", len(got), test.want)
				return
			}
			if got[0].Message != "first\nline" {
				t.Errorf("first message = %q, want embedded newline", got[0].Message)
			}
		})
	}
}

func TestCLSubmit(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		wantOut string
		wantErr error
	}{
		{"Accepted", http.StatusOK, gerritMagic + `{"_number":42,"status":"MERGED"}`, "change 42 MERGED\n", nil},
		{"Refused", http.StatusConflict, "unsatisfied submit requirement: Code-Review", "", statusError(http.StatusConflict)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodPost || r.URL.Path != "/gerrit/a/changes/lib~main~Iabc/submit" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", got)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "{}" {
					t.Errorf("body = %q, %v; want {}", body, err)
				}
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			var out bytes.Buffer
			err := Run(t.Context(), &Env{
				Tailscale: &koaStatus{},
				Client:    server.Client(),
				Stdout:    &out,
			}, []string{"gerrit", "submit", "lib~main~Iabc"})
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want %v", err, tt.wantErr)
			}
			if calls != 1 || out.String() != tt.wantOut {
				t.Errorf("requests = %d, output = %q; want 1, %q", calls, out.String(), tt.wantOut)
			}
		})
	}
}
