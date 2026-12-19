package supermarket

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/websocket"
	"patel.codes/llm/internal/hermes"
	"patel.codes/llm/internal/security"
	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

func TestCLSession(t *testing.T) {
	const (
		uuid = "01a107e5-a7ee-71af-bdb7-3ed7ab186b9d"
		next = "01a107e5-a7ee-71af-bdb7-3ed7ab186b9e"
	)
	marker := func(id, user, date string, unresolved bool) clComment {
		c := clComment{
			Message:    "Yah-Session: " + id,
			Updated:    date + " 12:00:00.000000000",
			Unresolved: unresolved,
		}
		c.Author.Username = user
		return c
	}
	original := marker(uuid, "Agent", "2026-01-01", false)
	handoff := marker(next, "Agent", "2026-01-02", false)
	human := marker(uuid, "Human", "2026-01-03", false)
	unresolved := marker(uuid, "Agent", "2026-01-04", true)
	for _, tt := range []struct {
		name     string
		comments []clComment
		want     string
		err      error
	}{
		{"Valid", []clComment{original}, uuid, nil},
		{"Handoff", []clComment{handoff, human, unresolved, original}, next, nil},
		{"Missing", nil, "", errSessionMarker},
		{"Malformed", []clComment{marker("invalid", "Agent", "2026-01-03", false), original}, "", errSessionMarker},
		{"Unresolved", []clComment{unresolved}, "", errSessionMarker},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := clSession(map[string][]clComment{"/PATCHSET_LEVEL": tt.comments, "file.go": {handoff}})
			if !errors.Is(err, tt.err) {
				t.Errorf("error got %v, want %v", err, tt.err)
			}
			if got != tt.want {
				t.Errorf("session got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCLWatcherTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			uuid        = "01a107e5-a7ee-71af-bdb7-3ed7ab186b9d"
			changesPath = "/gerrit/a/changes/"
		)
		firstPage := []watchedCL{{
			Number: 1,
			Status: "MERGED",
			More:   true,
		}}
		page := func(status string) []watchedCL {
			var page []watchedCL
			for _, n := range []int{2, 3, 4, 6} {
				project := "demo"
				if n == 6 {
					project = "proofs"
				}
				page = append(page, watchedCL{
					Number:  n,
					Project: project,
					Status:  status,
				})
			}
			return page
		}
		pending, merged := page("NEW"), page("MERGED")
		marker := `{"/PATCHSET_LEVEL":[{"id":"session","author":{"username":"Agent"},"message":"Yah-Session: ` + uuid + `","unresolved":false}]`
		initial := marker + `,"notify.go":[{"id":"h0","author":{"username":"Human"},"message":"Existing feedback","unresolved":true}]}`
		batch := marker + `,"notify.go":[
			{"id":"h0","author":{"username":"Human"},"message":"Existing feedback","unresolved":true},
			{"id":"h1","author":{"username":"Human"},"message":"New feedback","unresolved":true},
			{"id":"h2","author":{"username":"Human"},"in_reply_to":"h0","message":"Resolved reply","unresolved":false},
			{"id":"a1","author":{"username":"Agent","name":"Human"},"message":"Agent reply"},
			{"id":"s1","author":{"name":"Human"},"message":"System entry"}]}`
		later := marker + `,"notify.go":[{"id":"h3","author":{"username":"Human"},"message":"More feedback","unresolved":false}]}`
		ignored := marker + `,"notify.go":[
			{"id":"h3","author":{"username":"Human"},"message":"More feedback","unresolved":false},
			{"id":"a2","author":{"username":"Agent","name":"Human"},"message":"Another Agent reply"},
			{"id":"s2","author":{"name":"Human"},"message":"Another system entry"}]}`
		open := func(updated string) []watchedCL {
			return []watchedCL{{
				Number:  5,
				Project: "demo",
				Status:  "NEW",
				Updated: updated,
			}}
		}
		submitted := []watchedCL{{
			Number:  5,
			Project: "demo",
			Status:  "MERGED",
			Updated: "6",
		}}
		closed := []watchedCL{{
			Number:  5,
			Project: "demo",
			Status:  "MERGED",
			Updated: "7",
		}}
		feedback := marker + `,"notify.go":[{"id":"h4","author":{"username":"Human"},"message":"Feedback after merge","unresolved":true}]}`
		script := []struct {
			path, offset string
			status       int
			response     any
		}{
			{changesPath, "0", 200, firstPage},
			{changesPath + "1/comments", "", 200, marker + `}`},
			{changesPath, "1", 200, pending},
			{changesPath + "2/comments", "", 200, initial},
			{changesPath + "3/comments", "", 200, marker + `}`},
			{changesPath + "4/comments", "", 503, nil},
			{changesPath + "6/comments", "", 200, initial},
			{changesPath, "0", 200, []watchedCL{}},
			{changesPath, "0", 503, nil},
			{changesPath, "0", 200, firstPage},
			{changesPath, "1", 200, merged},
			{changesPath + "2/comments", "", 200, initial},
			{"/gerrit/a/projects/demo/submit_requirements", "", 200, `[]`},
			{changesPath + "3/comments", "", 200, marker + `}`},
			{changesPath + "4/comments", "", 503, nil},
			{changesPath + "6/comments", "", 200, initial},
			{"/gerrit/a/projects/proofs/submit_requirements", "", 200, `[{"name":"Code-Review"}]`},
			{changesPath, "0", 200, firstPage},
			{changesPath, "1", 200, merged},
			{changesPath + "4/comments", "", 200, initial},
			{changesPath, "0", 200, firstPage},
			{changesPath, "1", 200, merged},
			{changesPath, "0", 200, open("1")},
			{changesPath + "5/comments", "", 503, nil},
			{changesPath, "0", 200, open("1")},
			{changesPath + "5/comments", "", 200, initial},
			{changesPath, "0", 200, open("2")},
			{changesPath + "5/comments", "", 503, nil},
			{changesPath, "0", 200, open("2")},
			{changesPath + "5/comments", "", 200, batch},
			{changesPath, "0", 200, open("2")},
			{changesPath, "0", 200, open("3")},
			{changesPath + "5/comments", "", 200, batch},
			{changesPath, "0", 200, open("4")},
			{changesPath + "5/comments", "", 200, later},
			{changesPath, "0", 200, open("5")},
			{changesPath + "5/comments", "", 200, ignored},
			{changesPath, "0", 200, submitted},
			{changesPath + "5/comments", "", 200, ignored},
			{changesPath, "0", 200, submitted},
			{changesPath, "0", 200, closed},
			{changesPath + "5/comments", "", 503, nil},
			{changesPath, "0", 200, closed},
			{changesPath + "5/comments", "", 200, feedback},
			{changesPath, "0", 200, closed},
		}
		var mu sync.Mutex
		next := 0
		var deliveries []string
		socket := websocket.Server{Handler: func(conn *websocket.Conn) {
			var message struct {
				Text string `json:"text"`
			}
			if err := hermes.Frame.Receive(conn, &message); err != nil {
				t.Errorf("receive chat: %v", err)
				return
			}
			if got, want := conn.Request().URL.Path, "/yetwork/sessions/"+uuid+"/chat"; got != want {
				t.Errorf("chat path got %q, want %q", got, want)
			}
			mu.Lock()
			deliveries = append(deliveries, message.Text)
			count := len(deliveries)
			mu.Unlock()
			if count == 1 {
				return
			}
			if err := hermes.Frame.Send(conn, map[string]string{"type": "submit", "result": "accepted"}); err != nil {
				t.Errorf("send acknowledgement: %v", err)
			}
		}}
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var result any
			switch r.Host {
			case "local-tailscaled.sock":
				if got, want := r.URL.Path, "/localapi/v0/status"; got != want {
					t.Errorf("local path got %q, want %q", got, want)
				}
				tags := views.SliceOf([]string{security.TagProxy})
				result = ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
					key.NewNode().Public(): {Tags: &tags, TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.7")}},
				}}
			case "100.64.0.7:9999":
				socket.ServeHTTP(w, r)
				return
			case "127.0.0.1:8081":
				if got, want := r.Header.Get("X-Gerrit-User"), "Agent"; got != want {
					t.Errorf("identity got %q, want %q", got, want)
				}
				if strings.HasSuffix(r.URL.Path, "/revisions/current/commit") {
					io.WriteString(w, `{"message":"For #1"}`)
					return
				}
				mu.Lock()
				if next == len(script) {
					mu.Unlock()
					t.Errorf("unexpected gerrit request %s", r.URL)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				step := script[next]
				next++
				mu.Unlock()
				if got, want := r.URL.Path, step.path; got != want {
					t.Errorf("path got %q, want %q", got, want)
				}
				if got, want := r.URL.Query().Get("S"), step.offset; got != want {
					t.Errorf("offset got %q, want %q", got, want)
				}
				if got := r.URL.Query()["o"]; len(got) != 0 {
					t.Errorf("query options got %v, want none", got)
				}
				w.WriteHeader(step.status)
				if step.status != http.StatusOK {
					return
				}
				io.WriteString(w, ")]}'\n")
				result = step.response
			default:
				t.Errorf("unexpected host %q", r.Host)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if raw, ok := result.(string); ok {
				if _, err := io.WriteString(w, raw); err != nil {
					t.Errorf("write comments: %v", err)
				}
				return
			}
			if err := json.MarshalWrite(w, result); err != nil {
				t.Errorf("encode response: %v", err)
			}
		}))
		transport := server.Client().Transport
		watcher := testCLWatcher(transport, slog.New(slog.NewTextHandler(io.Discard, nil)))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); watcher.run(ctx) }()
		synctest.Wait()
		for poll, want := range []int{0, 0, 0, 2, 2, 2, 2, 2, 2, 3, 3, 3, 4, 4, 5, 5, 5, 6, 6} {
			if poll != 0 {
				time.Sleep(clPollInterval)
				synctest.Wait()
			}
			mu.Lock()
			if got := len(deliveries); got != want {
				t.Errorf("poll %d deliveries got %d, want %d", poll, got, want)
			}
			mu.Unlock()
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatalf("watcher did not stop after cancellation")
		}
		mu.Lock()
		defer mu.Unlock()
		if got, want := next, len(script); got != want {
			t.Errorf("gerrit requests got %d, want %d", got, want)
		}
		if want := []string{
			"MAINTAINER merged CL 2; list any other outstanding work you have that may not be merged for MAINTAINER attention.",
			"MAINTAINER merged CL 3; list any other outstanding work you have that may not be merged for MAINTAINER attention.",
			"MAINTAINER left comments for you to address on CL 5",
			"MAINTAINER left comments for you to address on CL 5",
			"MAINTAINER merged CL 5; list any other outstanding work you have that may not be merged for MAINTAINER attention.",
			"MAINTAINER left comments for you to address on CL 5",
		}; !slices.Equal(deliveries, want) {
			t.Errorf("deliveries got %v, want %v", deliveries, want)
		}
	})
}

func TestCLWatcherMergeIssues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu                       sync.Mutex
			stage, comments, commits int
			closed                   []string
		)
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			status := http.StatusOK
			body := `{}`
			switch {
			case r.Host == "local-tailscaled.sock":
				body = `{"Self":{"TailscaleIPs":["100.64.0.7"],"Tags":["tag:yah-proxy"]}}`
			case r.URL.Path == "/gerrit/a/changes/":
				clStatus, updated := "ABANDONED", "1"
				if stage >= 3 {
					clStatus = "MERGED"
				}
				if stage == 5 {
					updated = "2"
				}
				body = `[
					{"_number":77,"project":"goof","status":"` + clStatus + `","updated":"` + updated + `"},
					{"_number":78,"project":"yah","status":"` + clStatus + `","updated":"` + updated + `"},
					{"_number":79,"project":"goof","status":"MERGED","updated":"1"},
					{"_number":80,"project":"goof","status":"` + clStatus + `","updated":"` + updated + `"},
					{"_number":81,"project":"other/repo","status":"` + clStatus + `","updated":"` + updated + `"}]`
				if stage == 1 {
					body = `[]`
				} else if stage == 2 {
					status = http.StatusServiceUnavailable
				}
			case strings.HasSuffix(r.URL.Path, "/comments"):
				comments++
			case strings.HasSuffix(r.URL.Path, "/commit"):
				commits++
				switch r.URL.Path {
				case "/gerrit/a/changes/77/revisions/current/commit":
					body = `{"message":"Fixes #1\nFor #9\nFixes #2\nFixes #01\nFixes #3"}`
				case "/gerrit/a/changes/78/revisions/current/commit", "/gerrit/a/changes/81/revisions/current/commit":
					body = `{"message":"Fixes #1"}`
				case "/gerrit/a/changes/80/revisions/current/commit":
					status = http.StatusServiceUnavailable
				default:
					t.Errorf("commit path got %q, want observed transition", r.URL.Path)
				}
			case r.Method == http.MethodPatch:
				closed = append(closed, r.URL.Path)
				if got, want := r.Header.Get("Content-Type"), "application/json"; got != want {
					t.Errorf("content type got %q, want %q", got, want)
				}
				if got, want := r.Header.Get("Accept"), "application/vnd.github+json"; got != want {
					t.Errorf("accept got %q, want %q", got, want)
				}
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read patch: %v", err)
				}
				if got, want := string(data), `{"state":"closed","state_reason":"completed"}`; got != want {
					t.Errorf("payload got %q, want %q", got, want)
				}
				switch r.URL.Path {
				case "/gh/repos/thatnealpatel/goof/issues/1":
					status = http.StatusBadGateway
				case "/gh/repos/thatnealpatel/goof/issues/3":
					status = http.StatusForbidden
				}
			default:
				t.Errorf("request got %s %s, want Gerrit or issue close", r.Method, r.URL)
			}
			w.WriteHeader(status)
			io.WriteString(w, body)
		}))
		transport := server.Client().Transport
		for instance := range 2 {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			watcher := testCLWatcher(transport, slog.New(slog.DiscardHandler))
			done := make(chan struct{})
			go func() {
				defer close(done)
				watcher.run(ctx)
			}()
			synctest.Wait()
			if instance == 0 {
				for next := 1; next <= 5; next++ {
					mu.Lock()
					stage = next
					mu.Unlock()
					time.Sleep(clPollInterval)
					synctest.Wait()
				}
			}
			cancel()
			<-done
			mu.Lock()
			if got, want := commits, 4; got != want {
				t.Errorf("commits after instance %d got %d, want %d", instance, got, want)
			}
			wantComments := 13
			if instance == 1 {
				wantComments += 5
			}
			if got := comments; got != wantComments {
				t.Errorf("comments got %d, want %d", got, wantComments)
			}
			want := []string{
				"/gh/repos/thatnealpatel/goof/issues/1",
				"/gh/repos/thatnealpatel/goof/issues/2",
				"/gh/repos/thatnealpatel/goof/issues/3",
				"/gh/repos/thatnealpatel/yah/issues/1",
			}
			if !slices.Equal(closed, want) {
				t.Errorf("closed after instance %d got %v, want %v", instance, closed, want)
			}
			mu.Unlock()
		}
	})
}

func TestCLWatcherContinuesDuringIssueClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		stage := 0
		patchStarted := make(chan struct{})
		patchStopped := make(chan struct{})
		commentsRead := make(chan struct{})
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Errorf("read PATCH: %v", err)
				}
				close(patchStarted)
				<-r.Context().Done()
				close(patchStopped)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			body := `{}`
			switch {
			case r.Host == "local-tailscaled.sock":
				body = `{"Self":{"TailscaleIPs":["100.64.0.7"],"Tags":["tag:yah-proxy"]}}`
			case r.URL.Path == "/gerrit/a/changes/":
				status := "NEW"
				if stage > 0 {
					status = "MERGED"
				}
				body = fmt.Sprintf(`[
					{"_number":1,"project":"goof","status":%q,"updated":"1"},
					{"_number":2,"project":"goof","status":"NEW","updated":"%d"}]`, status, stage)
			case strings.HasSuffix(r.URL.Path, "/commit"):
				body = `{"message":"Fixes #7"}`
			case r.URL.Path == "/gerrit/a/changes/2/comments" && stage == 2:
				close(commentsRead)
			case strings.HasSuffix(r.URL.Path, "/comments"):
			default:
				t.Errorf("request got %s %s, want Gerrit or issue close", r.Method, r.URL)
			}
			io.WriteString(w, body)
		}))
		transport := server.Client().Transport
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		watcher := testCLWatcher(transport, slog.New(slog.DiscardHandler))
		done := make(chan struct{})
		go func() {
			defer close(done)
			watcher.run(ctx)
		}()
		synctest.Wait()
		for next := 1; next <= 2; next++ {
			mu.Lock()
			stage = next
			mu.Unlock()
			time.Sleep(clPollInterval)
			synctest.Wait()
			select {
			case <-patchStarted:
			default:
				t.Error("patch not started, want outstanding closure")
			}
		}
		select {
		case <-commentsRead:
		default:
			t.Error("comments not read, want watcher to progress during closure")
		}
		select {
		case <-patchStopped:
			t.Error("patch stopped, want still outstanding before cancellation")
		default:
		}
		cancel()
		<-done
		synctest.Wait()
		select {
		case <-patchStopped:
		default:
			t.Error("outstanding PATCH did not observe cancellation")
		}
	})
}

func testCLWatcher(transport http.RoundTripper, logger *slog.Logger) *clWatcher {
	watcher := newCLWatcher(&local.Client{
		Transport: transport,
		OmitAuth:  true,
	}, logger, &Config{})
	watcher.client.Transport = transport
	return watcher
}
