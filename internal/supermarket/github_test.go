package supermarket

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/yetwork"
)

func TestMentionedIssueNumbers(t *testing.T) {
	for _, tt := range []struct {
		name    string
		message string
		want    []int
	}{
		{"Qualified", "golang/go #652, foo.bar #653, other-repo #654", nil},
		{"Punctuation", "(Fixes #7), [see #8]; track #07", []int{7, 8}},
		{"Adjacent", "Fixes #7,Closes #8 track #9", []int{7, 8, 9}},
		{"Mixed", "golang/go #652,Fixes #7", []int{7}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := mentionedIssueNumbers(tt.message); !slices.Equal(got, tt.want) {
				t.Errorf("mentioned issues got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCLWatcherIssueMentions(t *testing.T) {
	const (
		clPath     = "/gerrit/a/changes/77"
		commitPath = clPath + "/revisions/current/commit"
		oldIssue   = "/gh/repos/thatnealpatel/yah/issues/1588/comments"
		newIssue   = "/gh/repos/thatnealpatel/yah/issues/1600/comments"
		body       = "[CL 77](http://supermarket:9999/gerrit/c/yah/+/77) mentions this issue."
		postBody   = `{"body":"` + body + `"}`
		posted     = `[{"id":21,"body":"` + body + `","is_minimized":true,"minimized_reason":"outdated"}]`
		newMessage = `{"message":"See #1588, investigate #1600.\ntrack #01600"}`
	)
	changes := func(updated string) issueMentionStep {
		return newIssueMentionChanges(`[
		{"_number":77,"project":"yah","status":"NEW","updated":"` + updated + `","subject":"Ignore subject #9999"},
		{"_number":78,"project":"unrelated","status":"NEW","updated":"1"},
		{"_number":79,"project":"yah","status":"MERGED","updated":"1"},
		{"_number":80,"project":"yah","status":"ABANDONED","updated":"1"}]`)
	}
	baselines := []issueMentionStep{
		issueMentionGet(clPath+"/comments", 200, `{}`),
		issueMentionGet("/gerrit/a/changes/78/comments", 200, `{}`),
		issueMentionGet("/gerrit/a/changes/79/comments", 200, `{}`),
		issueMentionGet("/gerrit/a/changes/80/comments", 200, `{}`),
	}
	polls := []struct {
		after time.Duration
		steps []issueMentionStep
	}{
		{0, append(append([]issueMentionStep{changes("1")}, baselines...), issueMentionGet(commitPath, 503, ""))},
		{clPollInterval, []issueMentionStep{changes("1")}},
		{issueRetryCooldown - clPollInterval, []issueMentionStep{
			changes("1"),
			issueMentionGet(commitPath, 200, `{"message":"(Investigate #1588), cf. golang/go #652 and unrelated/repo#89.\ntrack #01588\n#912\nIssue #0"}`),
			issueMentionPage(oldIssue, 1, 200, `[]`),
			// The proxy failure doesn't tell us whether
			// GitHub created the comment.
			issueMentionPost(oldIssue, 502, postBody),
		}},
		{clPollInterval, []issueMentionStep{changes("1")}},
		{issueRetryCooldown - clPollInterval, []issueMentionStep{
			changes("1"),
			issueMentionGet(commitPath, 200, `{"message":"Investigate #1588"}`),
			issueMentionPage(oldIssue, 1, 200, `[{"id":12,"body":"[CL 88](http://supermarket:9999/gerrit/c/yah/+/88) mentions this issue."}]`),
			issueMentionPage(oldIssue, 2, 200, posted),
		}},
		{issueRetryCooldown, []issueMentionStep{changes("1")}},
		{0, []issueMentionStep{
			changes("2"),
			issueMentionGet(clPath+"/comments", 503, ""),
			issueMentionGet(commitPath, 200, newMessage),
			issueMentionPage(oldIssue, 1, 200, posted),
			issueMentionPage(newIssue, 1, 200, `[{"id":12,"body":"some other comment"}]`),
			issueMentionPage(newIssue, 2, http.StatusTooManyRequests, ""),
		}},
		{clPollInterval, []issueMentionStep{changes("2"), issueMentionGet(clPath+"/comments", 200, `{}`)}},
		// A new Updated value bypasses the previous cooldown.
		{0, []issueMentionStep{
			changes("3"),
			issueMentionGet(clPath+"/comments", 200, `{}`),
			issueMentionGet(commitPath, 200, newMessage),
			issueMentionPage(oldIssue, 1, 200, posted),
			issueMentionPage(newIssue, 1, 200, `[{"id":12,"body":"some other comment"}]`),
			issueMentionPage(newIssue, 2, 200, `[{"id":32,"body":"other later comment"}]`),
			issueMentionPage(newIssue, 3, 200, `[]`),
			issueMentionPost(newIssue, http.StatusNotFound, postBody),
		}},
		{issueRetryCooldown, []issueMentionStep{
			changes("3"),
			issueMentionGet(commitPath, 200, newMessage),
			issueMentionPage(oldIssue, 1, 200, posted),
			issueMentionPage(newIssue, 1, 200, `[{"id":12,"body":"some other comment"}]`),
			issueMentionPage(newIssue, 2, 200, `[{"id":32,"body":"other later comment"}]`),
			issueMentionPage(newIssue, 3, 200, `[]`),
			issueMentionPost(newIssue, 201, postBody),
		}},
		{0, append(append([]issueMentionStep{changes("3")}, baselines...),
			issueMentionGet(commitPath, 200, newMessage),
			issueMentionPage(oldIssue, 1, 200, posted),
			issueMentionPage(newIssue, 1, 200, posted))},
	}
	var script []issueMentionStep
	for _, poll := range polls {
		script = append(script, poll.steps...)
	}
	synctest.Test(t, func(t *testing.T) {
		newWatcher, check := issueMentionTestServer(t, script)
		watcher := newWatcher()
		want := 0
		for i, poll := range polls {
			if i == len(polls)-1 {
				watcher = newWatcher()
			}
			time.Sleep(poll.after)
			watcher.poll(t.Context())
			want += len(poll.steps)
			check(want)
		}
	})
}

func TestCLWatcherIssueMentionMissingIssue(t *testing.T) {
	const (
		clPath       = "/gerrit/a/changes/77"
		missingIssue = issueRepoPath + "/issues/1588/comments"
		otherIssue   = issueRepoPath + "/issues/1600/comments"
		postBody     = `{"body":"[CL 77](http://supermarket:9999/gerrit/c/yah/+/77) mentions this issue."}`
	)
	for _, tt := range []struct {
		name   string
		status int
	}{
		{"NotFound", http.StatusNotFound},
		{"Gone", http.StatusGone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changes := newIssueMentionChanges(`[{"_number":77,"project":"yah","status":"NEW","updated":"1"}]`)
			script := []issueMentionStep{
				changes,
				issueMentionGet(clPath+"/comments", 200, `{}`),
				issueMentionGet(clPath+"/revisions/current/commit", 200, `{"message":"Investigate #1588 and see #1600"}`),
				issueMentionPage(missingIssue, 1, tt.status, ""),
				issueMentionPage(otherIssue, 1, 200, `[]`),
				issueMentionPost(otherIssue, 201, postBody),
				changes,
			}
			newWatcher, check := issueMentionTestServer(t, script)
			watcher := newWatcher()
			watcher.poll(t.Context())
			check(len(script) - 1)
			watcher.poll(t.Context())
			check(len(script))
		})
	}
}

func TestCLWatcherIssueMentionIncompleteLookup(t *testing.T) {
	const (
		issue   = "/gh/repos/thatnealpatel/yah/issues/1588/comments"
		foreign = "http://foreign.test"
	)
	badRedirect := issueMentionPage(issue, 1, 307, "")
	badRedirect.headers.Set("Location", foreign+issue)
	for _, tt := range []struct {
		name string
		step issueMentionStep
	}{
		{"Redirect", badRedirect},
		{"Forbidden", issueMentionPage(issue, 1, 403, "not authorized")},
		{"BadJSON", issueMentionPage(issue, 1, 200, `[{"body":`)},
		{"NullPage", issueMentionPage(issue, 1, 200, `null`)},
		{"MissingBody", issueMentionPage(issue, 1, 200, `[{"id":94}]`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changes := newIssueMentionChanges(`[{"_number":77,"project":"yah","status":"NEW","updated":"1"}]`)
			script := []issueMentionStep{
				changes,
				issueMentionGet("/gerrit/a/changes/77/comments", 200, `{}`),
				issueMentionGet("/gerrit/a/changes/77/revisions/current/commit", 200, `{"message":"Investigate #1588"}`),
				tt.step,
				changes,
			}
			synctest.Test(t, func(t *testing.T) {
				newWatcher, check := issueMentionTestServer(t, script)
				watcher := newWatcher()
				watcher.poll(t.Context())
				check(len(script) - 1)
				time.Sleep(clPollInterval)
				watcher.poll(t.Context())
				check(len(script))
			})
		})
	}
}

type issueMentionStep struct {
	method, path, query string
	status              int
	response, payload   string
	headers             http.Header
}

func newIssueMentionChanges(response string) issueMentionStep {
	s := issueMentionGet("/gerrit/a/changes/", 200, response)
	s.query = "S=0&n=100&q=status%3Aopen+OR+status%3Amerged+OR+status%3Aabandoned"
	return s
}

func issueMentionGet(path string, status int, response string) issueMentionStep {
	return issueMentionStep{
		method:   http.MethodGet,
		path:     path,
		status:   status,
		response: response,
	}
}

func issueMentionPage(path string, page, status int, response string) issueMentionStep {
	s := issueMentionGet(path, status, response)
	s.query = fmt.Sprintf("page=%d&per_page=100", page)
	s.headers = make(http.Header)
	return s
}

func issueMentionPost(path string, status int, payload string) issueMentionStep {
	return issueMentionStep{
		method:  http.MethodPost,
		path:    path,
		status:  status,
		payload: payload,
	}
}

func issueMentionTestServer(t *testing.T, script []issueMentionStep) (func() *clWatcher, func(int)) {
	t.Helper()
	var mu sync.Mutex
	next := 0
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Host == "local-tailscaled.sock" {
			if got, want := r.URL.Path, "/localapi/v0/status"; got != want {
				t.Errorf("local path got %q, want %q", got, want)
			}
			io.WriteString(w, `{"Self":{"TailscaleIPs":["100.64.0.7"],"Tags":["tag:yah-proxy"]}}`)
			return
		}
		if next >= len(script) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		step := script[next]
		next++
		if got, want := r.Method, step.method; got != want {
			t.Errorf("method got %q, want %q", got, want)
		}
		if got, want := r.URL.Path, step.path; got != want {
			t.Errorf("path got %q, want %q", got, want)
		}
		if got, want := r.URL.RawQuery, step.query; got != want {
			t.Errorf("query got %q, want %q", got, want)
		}
		switch r.Host {
		case "127.0.0.1:8081":
			if got, want := r.Header.Get("X-Gerrit-User"), gerritAgent; got != want {
				t.Errorf("Gerrit identity got %q, want %q", got, want)
			}
		case "100.64.0.7:9001":
			if got, want := r.UserAgent(), yetwork.UserAgent; got != want {
				t.Errorf("proxy user agent got %q, want %q", got, want)
			}
			if got, want := r.Header.Get("Authorization"), ""; got != want {
				t.Errorf("proxy authorization got %q, want %q", got, want)
			}
			if got, want := r.Header.Get("Accept"), "application/vnd.github+json"; got != want {
				t.Errorf("proxy accept got %q, want %q", got, want)
			}
			if step.method == http.MethodPost {
				if got, want := r.Header.Get("Content-Type"), "application/json"; got != want {
					t.Errorf("payload content type got %q, want %q", got, want)
				}
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read payload: %v", err)
				}
				if got, want := string(data), step.payload; got != want {
					t.Errorf("payload got %q, want %q", got, want)
				}
			}
		default:
			t.Errorf("unexpected host: %s", r.Host)
		}
		for key, values := range step.headers {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(step.status)
		if r.Host == "127.0.0.1:8081" {
			io.WriteString(w, ")]}'\n")
		}
		io.WriteString(w, step.response)
	}))
	transport := server.Client().Transport
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return func() *clWatcher {
			return testCLWatcher(transport, logger)
		}, func(want int) {
			t.Helper()
			mu.Lock()
			defer mu.Unlock()
			if next != want {
				t.Errorf("HTTP requests got %d, want %d", next, want)
			}
		}
}

func TestFixedIssueNumbers(t *testing.T) {
	for _, tt := range []struct {
		name    string
		message string
		want    []int
	}{
		{"Several", "Subject\n\nFixes #7\nFixes\t#8\nFixes #007", []int{7, 8}},
		{"OnlyFixes", "For #1\nCloses #2\nResolves #3\nFixed #4\nfixes #5\n#6", nil},
		{"Boundaries", "PrefixFixes #1, other-Fixes #2, other/Fixes #3, other.Fixes #4; (Fixes #5),Fixes #6", []int{5, 6}},
		{"Qualified", "Fixes other/repo#7\nFixes other/repo #8\nFixes https://github.com/other/repo/issues/9", nil},
		{"Invalid", "Fixes #0\nFixes #-1\nFixes #12foo\nFixes #9999999999999999999999999999\nFixes\n#3", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := fixedIssueNumbers(tt.message); !slices.Equal(got, tt.want) {
				t.Errorf("issues got %v, want %v", got, tt.want)
			}
		})
	}
}
