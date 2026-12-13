package supermarket

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/security"
)

func TestPublishObservedHumanMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const target = "github.com/mirror-owner/config-backup"
		var mu sync.Mutex
		merged := false
		var published []security.PublishRequest
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Host == "local-tailscaled.sock":
				io.WriteString(w, `{"Self":{"TailscaleIPs":["100.64.0.7"],"Tags":["tag:yah-proxy"]}}`)
			case r.URL.Path == "/gerrit/a/changes/":
				status := "NEW"
				if merged {
					status = "MERGED"
				}
				fmt.Fprintf(w, `[{"_number":1,"project":"dotfiles2","status":"%[1]s"},{"_number":2,"project":"dotfiles2","status":"%[1]s"},{"_number":3,"project":"other","status":"%[1]s"},{"_number":4,"project":"dotfiles2","status":"MERGED"}]`, status)
			case strings.HasSuffix(r.URL.Path, "/comments"):
				io.WriteString(w, `{}`)
			case strings.HasSuffix(r.URL.Path, "/commit"):
				io.WriteString(w, `{"message":"No issue references"}`)
			case r.URL.Path == "/gerrit/a/changes/1" || r.URL.Path == "/gerrit/a/changes/2":
				if !merged || r.Host != "127.0.0.1:8081" || r.Header.Get("X-Gerrit-User") != "Agent" || !slices.Equal(r.URL.Query()["o"], []string{"DETAILED_ACCOUNTS"}) {
					t.Errorf("unexpected detail request %s %v", r.URL, r.Header)
				}
				user, ref := "Human", "refs/heads/release/test"
				if strings.HasSuffix(r.URL.Path, "/2") {
					user, ref = "Agent", "refs/heads/agent-work"
				}
				fmt.Fprintf(w, `{"project":"dotfiles2","status":"MERGED","full_branch":%q,"submitter":{"username":%q,"name":"Human"},"owner":{"username":"Agent"}}`, ref, user)
			case r.Host == "100.64.0.7:9999" && r.URL.Path == "/gerrit/publish" && r.Method == http.MethodPost:
				var req security.PublishRequest
				if err := json.UnmarshalRead(r.Body, &req); err != nil {
					t.Error(err)
				}
				published = append(published, req)
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
				http.NotFound(w, r)
			}
		}))
		watcher := testCLWatcher(server.Client().Transport, slog.New(slog.DiscardHandler))
		var err error
		watcher.config, err = readTestConfig(t, testConfig+`[publish]
timeout = "20s"
[projects.dotfiles2]
push_on_human_merge = "github.com/mirror-owner/config-backup"`)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); watcher.run(ctx) }()
		synctest.Wait()
		mu.Lock()
		merged = true
		mu.Unlock()
		for range 2 {
			time.Sleep(clPollInterval)
			synctest.Wait()
		}
		cancel()
		<-done
		mu.Lock()
		defer mu.Unlock()
		want := []security.PublishRequest{{
			Project: "dotfiles2",
			Target:  target,
			Branch:  "release/test",
		}}
		if !slices.Equal(published, want) {
			t.Errorf("published %v, want %v", published, want)
		}
	})
}
