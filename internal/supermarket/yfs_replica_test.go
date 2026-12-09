package supermarket

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yfs"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

type replicaPeers struct {
	tags []string
	id   tailcfg.StableNodeID
}

func (p *replicaPeers) Status(context.Context) (*ipnstate.Status, error) {
	tags := views.SliceOf(p.tags)
	serverTags := views.SliceOf([]string{security.TagSupermarket})
	return &ipnstate.Status{
		Self: &ipnstate.PeerStatus{ID: p.id, Tags: &tags},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			{}: {ID: "authority", Tags: &serverTags, TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.1")}},
		},
	}, nil
}

func newReplica(t *testing.T, home string, peers *replicaPeers, client *http.Client) *yfs.Replica {
	t.Helper()
	r, err := yfs.Open(home, peers, client, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

func enrollReplica(t *testing.T, peers *replicaPeers, client *http.Client) string {
	t.Helper()
	home := t.TempDir()
	if err := yfs.Init(t.Context(), home, peers, client); err != nil {
		t.Fatal(err)
	}
	return home
}

func syncReplica(t *testing.T, r *yfs.Replica) {
	t.Helper()
	if err := r.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func replicaWrite(t *testing.T, home, name, content string, mode os.FileMode) {
	t.Helper()
	file := filepath.Join(home, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, mode); err != nil {
		t.Fatal(err)
	}
}

func replicaWant(t *testing.T, home, name, content string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, name))
	if err != nil {
		t.Error(err)
		return
	}
	if string(data) != content {
		t.Errorf("%s = %q, want %q", name, data, content)
	}
	info, err := os.Stat(filepath.Join(home, name))
	if err != nil {
		t.Error(err)
		return
	}
	if info.Mode().Perm() != mode {
		t.Errorf("%s mode = %o, want %o", name, info.Mode().Perm(), mode)
	}
}

func replicaAbsent(t *testing.T, home, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(home, name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s error = %v, want not exist", name, err)
	}
}

func TestYFSReplicasAcceptanceReconnectDelete(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	var (
		writes      atomic.Int64
		unavailable atomic.Bool
	)
	handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			writes.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	homeA, homeB := enrollReplica(t, peers, server.Client()), enrollReplica(t, peers, server.Client())
	ra, rb := newReplica(t, homeA, peers, server.Client()), newReplica(t, homeB, peers, server.Client())
	syncReplica(t, ra)
	syncReplica(t, rb)
	replicaWant(t, homeB, "a/note", "seed", 0o644)
	if got := writes.Load(); got != 0 {
		t.Errorf("bootstrap writes = %d, want 0", got)
	}
	replicaWrite(t, homeA, "a/note", "offline", 0o755)
	unavailable.Store(true)
	if err := ra.Sync(t.Context()); err == nil {
		t.Error("offline sync succeeded")
	}
	unavailable.Store(false)
	replicaWrite(t, homeB, "a/note", "accepted first", 0o644)
	syncReplica(t, rb)
	syncReplica(t, rb)
	syncReplica(t, ra)
	syncReplica(t, ra)
	syncReplica(t, rb)
	replicaWant(t, homeA, "a/note", "offline", 0o755)
	replicaWant(t, homeB, "a/note", "offline", 0o755)
	if got := writes.Load(); got != 2 {
		t.Errorf("overwrite writes = %d, want 2", got)
	}
	if err := os.Remove(filepath.Join(homeA, "a/note")); err != nil {
		t.Fatal(err)
	}
	syncReplica(t, ra)
	syncReplica(t, ra)
	syncReplica(t, rb)
	replicaAbsent(t, homeA, "a/note")
	replicaAbsent(t, homeB, "a/note")
	replicaWrite(t, homeA, "a/note", "resurrected", 0o644)
	syncReplica(t, ra)
	syncReplica(t, ra)
	syncReplica(t, rb)
	replicaWant(t, homeB, "a/note", "resurrected", 0o644)
	for range 2 {
		syncReplica(t, ra)
		syncReplica(t, rb)
	}
	if got := writes.Load(); got != 4 {
		t.Errorf("writes including no-op polls = %d, want 4 (no echo)", got)
	}
}

func TestYFSReplicaMissingRoot(t *testing.T) {
	server, gets, writes := replicaAuthority(t)
	client := server.Client()
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	homeA, homeB := enrollReplica(t, peers, client), enrollReplica(t, peers, client)
	ra, rb := newReplica(t, homeA, peers, client), newReplica(t, homeB, peers, client)
	syncReplica(t, ra)
	syncReplica(t, rb)
	cursor := replicaCursor(t, homeA)
	if cursor == "" {
		t.Fatal("bootstrap did not save a cursor")
	}
	replicaWrite(t, homeB, "a/incoming", "pending", 0o644)
	syncReplica(t, rb)

	root, aside := filepath.Join(homeA, "a"), filepath.Join(homeA, "a-aside")
	if err := os.Rename(root, aside); err != nil {
		t.Fatal(err)
	}
	beforeGets, beforeWrites := gets.Load(), writes.Load()
	for i := range 2 {
		if err := ra.Sync(t.Context()); !errors.Is(err, yfs.ErrMissingRoot) {
			t.Errorf("Sync %d = %v, want %v", i+1, err, yfs.ErrMissingRoot)
		}
		if got := replicaCursor(t, homeA); got != cursor {
			t.Errorf("cursor after Sync %d = %q, want %q", i+1, got, cursor)
		}
		replicaAbsent(t, homeA, "a")
	}
	if got := gets.Load() - beforeGets; got != 0 {
		t.Errorf("downloads with missing root = %d, want 0", got)
	}
	if got := writes.Load() - beforeWrites; got != 0 {
		t.Errorf("writes with missing root = %d, want 0", got)
	}
	syncReplica(t, rb)
	replicaWant(t, homeB, "a/bin", "program", 0o755)
	replicaWant(t, homeB, "a/note", "seed", 0o644)
	replicaWant(t, homeB, "a/incoming", "pending", 0o644)

	if err := os.Rename(aside, root); err != nil {
		t.Fatal(err)
	}
	syncReplica(t, ra)
	replicaWant(t, homeA, "a/incoming", "pending", 0o644)
}

func replicaCursor(t *testing.T, home string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".yfs", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		Cursor string `json:"cursor"`
	}
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	return index.Cursor
}

func TestYFSReplicaExclusions(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	var writes atomic.Int64
	handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	home := enrollReplica(t, peers, server.Client())
	r := newReplica(t, home, peers, server.Client())
	syncReplica(t, r)
	replicaWrite(t, home, "a/local/readme", "direct edit", 0o644)
	replicaWrite(t, home, "a/local/new", "new file", 0o755)
	replicaWrite(t, home, "a/local/.git/config", "private metadata", 0o600)
	replicaWrite(t, home, "a/.yah/local", "private", 0o600)
	syncReplica(t, r)
	syncReplica(t, r)
	replicaWant(t, home, "a/local/.git/config", "private metadata", 0o600)
	replicaWant(t, home, "a/.yah/local", "private", 0o600)
	other := enrollReplica(t, peers, server.Client())
	syncReplica(t, newReplica(t, other, peers, server.Client()))
	replicaWant(t, other, "a/local/readme", "direct edit", 0o644)
	replicaWant(t, other, "a/local/new", "new file", 0o755)
	replicaAbsent(t, other, "a/local/.git/config")
	replicaAbsent(t, other, "a/.yah/local")
	if got := writes.Load(); got != 2 {
		t.Errorf("writes = %d, want 2 (no metadata or echo)", got)
	}
}

func TestYFSReplicaRestartOfflineIntent(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	home := enrollReplica(t, peers, server.Client())
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	r, err := yfs.Open(home, peers, server.Client(), logger)
	if err != nil {
		t.Fatal(err)
	}
	syncReplica(t, r)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	replicaWrite(t, home, "a/note", "offline after shutdown", 0o755)
	replicaWrite(t, home, "a/new", "new offline file", 0o644)
	yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/note&mode=0644", "remote while down", 200)
	r = newReplica(t, home, peers, server.Client())
	syncReplica(t, r)
	syncReplica(t, r)
	replicaWant(t, home, "a/note", "offline after shutdown", 0o755)
	homeB := enrollReplica(t, peers, server.Client())
	rb := newReplica(t, homeB, peers, server.Client())
	syncReplica(t, rb)
	replicaWant(t, homeB, "a/note", "offline after shutdown", 0o755)
	replicaWant(t, homeB, "a/new", "new offline file", 0o644)
}

func TestYFSReplicaUncertainAcceptance(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	var puts atomic.Int64
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			n := puts.Add(1)
			if n == 1 {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				if rec.Code != 200 {
					t.Errorf("authority acceptance status = %d", rec.Code)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	home := enrollReplica(t, peers, server.Client())
	r := newReplica(t, home, peers, server.Client())
	syncReplica(t, r)
	replicaWrite(t, home, "a/note", "accepted despite error", 0o644)
	if err := r.Sync(t.Context()); err == nil {
		t.Error("lost acknowledgment succeeded")
	}
	syncReplica(t, r)
	syncReplica(t, r)
	if got := puts.Load(); got != 1 {
		t.Errorf("PUTs = %d, want 1 after discovery of uncertain acceptance", got)
	}
	replicaWant(t, home, "a/note", "accepted despite error", 0o644)
}

func TestYFSReplicaEnrollmentAndIdentity(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	var calls atomic.Int64
	handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); handler.ServeHTTP(w, r) }))
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	for _, name := range []string{"a/unrelated", "a/.git/config", "z/unselected"} {
		home := t.TempDir()
		replicaWrite(t, home, name, "keep", 0o600)
		if err := yfs.Init(t.Context(), home, peers, server.Client()); !errors.Is(err, yfs.ErrConflict) {
			t.Errorf("Init = %v, want conflict", err)
		}
		replicaWant(t, home, name, "keep", 0o600)
	}
	for _, tags := range [][]string{{security.TagSandbox, security.TagPrivileged}, {security.TagSandbox, security.TagMote}, {security.TagSupermarket}} {
		peers.tags = tags
		before := calls.Load()
		if err := yfs.Init(t.Context(), t.TempDir(), peers, server.Client()); !errors.Is(err, yfs.ErrIdentity) {
			t.Errorf("Init tags %v = %v, want identity denial", tags, err)
		}
		if got := calls.Load(); got != before {
			t.Errorf("denied Init made %d requests", got-before)
		}
	}
	peers.tags = []string{security.TagSandbox}
	home := t.TempDir()
	replicaWrite(t, home, "scratch/notes", "keep", 0o600)
	if err := os.Mkdir(filepath.Join(home, "q"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := yfs.Init(t.Context(), home, peers, server.Client()); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(home, "s")); err != nil || !info.IsDir() {
		t.Fatalf("scratch directory after Init: %v, %v", info, err)
	}
	r := newReplica(t, home, peers, server.Client())
	for _, tags := range [][]string{{security.TagSandbox, security.TagProxy}, {security.TagSupermarket}, {security.TagSupermarket, security.TagSandbox}} {
		peers.tags = tags
		before := calls.Load()
		if err := r.Sync(t.Context()); !errors.Is(err, yfs.ErrIdentity) {
			t.Errorf("Sync = %v, want identity denial", err)
		}
		replicaAbsent(t, home, "a/note")
		if got := calls.Load(); got != before {
			t.Errorf("denied Sync made %d requests", got-before)
		}
	}
	peers.tags = []string{security.TagSandbox}
	peers.id = "replacement"
	if err := r.Sync(t.Context()); !errors.Is(err, yfs.ErrIdentity) {
		t.Errorf("replaced identity Sync = %v", err)
	}
}

func TestYFSReplicaInterruptedReceive(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	var truncate atomic.Bool
	truncate.Store(true)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/yfs/v1/file" && r.URL.Query().Get("path") == "a/note" && truncate.Load() {
			w.Header().Set("Content-Length", "4")
			w.Header().Set("X-Yfs-Mode", "644")
			_, _ = io.WriteString(w, "se")
			return
		}
		handler.ServeHTTP(w, r)
	}))
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	home := enrollReplica(t, peers, server.Client())
	r := newReplica(t, home, peers, server.Client())
	if err := r.Sync(t.Context()); err == nil {
		t.Error("partial receive succeeded")
	}
	replicaAbsent(t, home, "a/note")
	truncate.Store(false)
	syncReplica(t, r)
	replicaWant(t, home, "a/note", "seed", 0o644)
}

func TestYFSReplicaPollingLatency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _ := yfsOpen(t, yfsPolicyHome(t, ""))
		handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
		polled := make(chan struct{}, 10)
		accepted := make(chan time.Time, 10)
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r)
			if r.URL.Path == "/yfs/v1/changes" {
				polled <- struct{}{}
			}
			if r.Method == http.MethodPut {
				accepted <- time.Now()
			}
		}))
		peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
		home := enrollReplica(t, peers, server.Client())
		r := newReplica(t, home, peers, server.Client())
		syncReplica(t, r)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); r.Run(ctx) }()
		defer func() { cancel(); <-done }()
		<-polled // Explicit HTTP completion, not a scheduling guess.
		synctest.Wait()
		started := time.Now()
		replicaWrite(t, home, "a/quick", "small file", 0o644)
		at := <-accepted
		if elapsed := at.Sub(started); elapsed > 2*time.Second {
			t.Errorf("local acceptance latency = %v, want <=2s", elapsed)
		}
	})
}

func TestYFSReplicaAcknowledgedOrder(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	var puts atomic.Int64
	handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	homeA, homeB := enrollReplica(t, peers, server.Client()), enrollReplica(t, peers, server.Client())
	ra, rb := newReplica(t, homeA, peers, server.Client()), newReplica(t, homeB, peers, server.Client())
	syncReplica(t, ra)
	syncReplica(t, rb)
	replicaWrite(t, homeA, "a/note", "accepted first", 0o644)
	syncReplica(t, ra)
	replicaWrite(t, homeB, "a/note", "accepted last", 0o644)
	syncReplica(t, rb)
	syncReplica(t, ra)
	syncReplica(t, rb)
	syncReplica(t, ra)
	replicaWant(t, homeA, "a/note", "accepted last", 0o644)
	replicaWant(t, homeB, "a/note", "accepted last", 0o644)
	if got := puts.Load(); got != 2 {
		t.Errorf("PUTs = %d, want 2 without acknowledged replay", got)
	}
}

func TestYFSReplicasSharedConfigRoundtrip(t *testing.T) {
	const (
		global  = ".config/yah/system.md"
		profile = ".config/yah/sys/code review.md"
	)
	shared := map[string]os.FileMode{
		global:                          0o644,
		profile:                         0o644,
		".config/yah/sys/system.md":     0o644,
		".claude/CLAUDE.md":             0o644,
		".claude/settings.json":         0o644,
		".claude/statusline-command.sh": 0o755,
	}
	private := []string{
		".config/yah/settings.json",
		".config/yah/sys/profile.json",
		".config/yah/sys/nested/profile.md",
		".claude/.credentials.json",
		".claude/projects/local/session.jsonl",
	}
	a, _ := yfsOpen(t, yfsPolicyHome(t, ""))
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	client := server.Client()
	peersA := &replicaPeers{tags: []string{security.TagSandbox}, id: "sender"}
	peersB := &replicaPeers{tags: []string{security.TagSandbox}, id: "receiver"}
	homeA, homeB := enrollReplica(t, peersA, client), enrollReplica(t, peersB, client)
	ra, rb := newReplica(t, homeA, peersA, client), newReplica(t, homeB, peersB, client)

	for name, mode := range shared {
		replicaWrite(t, homeA, name, name, mode)
	}
	for _, name := range private {
		replicaWrite(t, homeA, name, "private", 0o600)
		if a.policy.Load().allows(name, true) || a.policy.Load().allows(name, false) {
			t.Fatalf("private path admitted: %s", name)
		}
	}
	syncReplica(t, ra)
	syncReplica(t, rb)
	for name, mode := range shared {
		replicaWant(t, homeB, name, name, mode)
	}
	for _, name := range private {
		replicaAbsent(t, homeB, name)
	}
	replicaWrite(t, homeB, global, "edited policy", 0o644)
	replicaWrite(t, homeB, profile, "edited profile", 0o644)
	syncReplica(t, rb)
	syncReplica(t, ra)
	replicaWant(t, homeA, global, "edited policy", 0o644)
	replicaWant(t, homeA, profile, "edited profile", 0o644)
	if err := os.Remove(filepath.Join(homeB, profile)); err != nil {
		t.Fatal(err)
	}
	syncReplica(t, rb)
	syncReplica(t, ra)
	replicaAbsent(t, homeA, profile)
}

func TestYFSReplicaGlobalPolicyOnEnroll(t *testing.T) {
	const global = ".config/yah/system.md"
	a, _ := yfsOpen(t, yfsPolicyHome(t, ""))
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	client := server.Client()
	peersA := &replicaPeers{tags: []string{security.TagSandbox}, id: "existing"}
	homeA := enrollReplica(t, peersA, client)
	ra := newReplica(t, homeA, peersA, client)
	replicaWrite(t, homeA, global, "already shared", 0o644)
	syncReplica(t, ra)

	peersB := &replicaPeers{tags: []string{security.TagSandbox}, id: "joining"}
	homeB := t.TempDir()
	replicaWrite(t, homeB, global, "local before enrollment", 0o600)
	if err := yfs.Init(t.Context(), homeB, peersB, client); err != nil {
		t.Fatalf("enroll with a local global policy: %v", err)
	}
	syncReplica(t, newReplica(t, homeB, peersB, client))
	replicaWant(t, homeB, global, "local before enrollment", 0o600)
	syncReplica(t, ra)
	replicaWant(t, homeA, global, "local before enrollment", 0o644)
}

func TestYFSReplicasProjectPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project string
	}{
		{name: "Unmanaged", project: "a/local"},
		{name: "Root", project: "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := t.TempDir()
			policyFile := func(project string) string {
				key := strings.ReplaceAll(filepath.Join(sender, project), string(filepath.Separator), "-")
				return filepath.Join(".config", "yah", key, "system.md")
			}
			leaf, unmanaged := policyFile(tc.project), policyFile("b/local")
			source := tc.project + "/source"
			authorityHome := yfsPolicyHome(t, "")
			yfsSeed(t, authorityHome, source, "seed source", 0o755)
			a, _ := yfsOpen(t, authorityHome)
			var writes atomic.Int64
			handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut || r.Method == http.MethodDelete {
					writes.Add(1)
				}
				handler.ServeHTTP(w, r)
			}))
			peersA := &replicaPeers{tags: []string{security.TagSandbox}, id: "sender"}
			peersB := &replicaPeers{tags: []string{security.TagSandbox}, id: "receiver"}
			if err := yfs.Init(t.Context(), sender, peersA, server.Client()); err != nil {
				t.Fatal(err)
			}
			ra := newReplica(t, sender, peersA, server.Client())
			syncReplica(t, ra)
			replicaAbsent(t, sender, leaf)
			replicaWant(t, sender, source, "seed source", 0o755)
			ignored := []string{
				".config/other/system.md",
				filepath.Join(filepath.Dir(leaf), "extra.md"),
				tc.project + "/.yah/system.md",
			}
			for _, name := range ignored {
				replicaWrite(t, sender, name, "not replicated", 0o600)
			}
			replicaWrite(t, sender, "b/local/source", "unmanaged source", 0o644)
			replicaWrite(t, sender, source, "local source edit", 0o644)
			replicaWrite(t, sender, leaf, "first policy", 0o755)
			replicaWrite(t, sender, unmanaged, "unmanaged policy", 0o600)
			otherPolicies := []string{policyFile("b/unobserved"), policyFile("c/project")}
			for _, name := range otherPolicies {
				replicaWrite(t, sender, name, "policy without source directory", 0o600)
			}
			syncReplica(t, ra)
			if got := writes.Load(); got != 6 {
				t.Errorf("writes after one edit cycle = %d, want 4 policy PUTs and 2 source PUTs", got)
			}
			replicaWant(t, sender, source, "local source edit", 0o644)

			home := enrollReplica(t, peersB, server.Client())
			rb := newReplica(t, home, peersB, server.Client())
			syncReplica(t, rb)
			replicaWant(t, home, "b/local/source", "unmanaged source", 0o644)
			replicaWant(t, home, leaf, "first policy", 0o755)
			replicaWant(t, home, unmanaged, "unmanaged policy", 0o644)
			for _, name := range otherPolicies {
				replicaWant(t, home, name, "policy without source directory", 0o644)
			}
			for _, name := range ignored {
				replicaAbsent(t, home, name)
			}

			replicaWrite(t, home, leaf+".tmp", "replacement", 0o600)
			if err := os.Rename(filepath.Join(home, leaf+".tmp"), filepath.Join(home, leaf)); err != nil {
				t.Fatal(err)
			}
			syncReplica(t, rb)
			syncReplica(t, ra)
			replicaWant(t, sender, leaf, "replacement", 0o644)
			replicaWant(t, sender, unmanaged, "unmanaged policy", 0o600)

			for _, name := range []string{leaf, unmanaged} {
				if err := os.Remove(filepath.Join(sender, name)); err != nil {
					t.Fatal(err)
				}
			}
			syncReplica(t, ra)
			syncReplica(t, rb)
			for range 2 {
				syncReplica(t, rb)
				syncReplica(t, ra)
			}
			for _, dir := range []string{sender, home} {
				replicaAbsent(t, dir, leaf)
				replicaAbsent(t, dir, unmanaged)
			}
			replicaWant(t, sender, source, "local source edit", 0o644)
			replicaWant(t, home, source, "local source edit", 0o644)
			for _, name := range ignored {
				replicaWant(t, sender, name, "not replicated", 0o600)
			}
			if got := writes.Load(); got != 9 {
				t.Errorf("writes = %d, want 7 PUTs and 2 DELETEs without echo", got)
			}
		})
	}
}

func TestYFSReplicaFixedScope(t *testing.T) {
	market := yfsPolicyHome(t, "")
	a, _ := yfsOpen(t, market)
	var writes atomic.Int64
	handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			writes.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	homeA, homeB := enrollReplica(t, peers, server.Client()), enrollReplica(t, peers, server.Client())
	ra, rb := newReplica(t, homeA, peers, server.Client()), newReplica(t, homeB, peers, server.Client())
	if err := os.Mkdir(filepath.Join(homeA, "q"), 0o755); err != nil {
		t.Fatal(err)
	}
	syncReplica(t, ra)
	syncReplica(t, rb)
	replicaAbsent(t, homeB, "q")

	replicaWrite(t, homeA, "q/notes", "first use", 0o644)
	replicaWrite(t, homeA, "q/s/key", "nested file", 0o644)
	local := []string{"scratch/notes", "s/key", "q/.git/config", "Q/notes"}
	for _, name := range local {
		replicaWrite(t, homeA, name, "local only", 0o600)
	}
	syncReplica(t, ra)
	syncReplica(t, rb)
	replicaWant(t, homeB, "q/notes", "first use", 0o644)
	replicaWant(t, homeB, "q/s/key", "nested file", 0o644)
	for _, name := range local {
		replicaAbsent(t, homeB, name)
	}
	if got, want := writes.Load(), int64(2); got != want {
		t.Errorf("write requests = %d, want %d (q/notes and q/s/key)", got, want)
	}
}

func TestYFSReplicaNewEpochCapturesOffline(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	var active atomic.Pointer[yfsAuthority]
	active.Store(a)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(&yfsHandler{authority: active.Load(), peers: yfsWhoIsFunc(yfsSandbox)}).ServeHTTP(w, r)
	}))
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	home := enrollReplica(t, peers, server.Client())
	r := newReplica(t, home, peers, server.Client())
	syncReplica(t, r)
	replicaWrite(t, home, "a/note", "offline across epoch", 0o755)
	nextHome := yfsPolicyHome(t, "a/managed\tproject\n")
	yfsSeed(t, nextHome, "a/note", "fresh import", 0o644)
	yfsSeed(t, nextHome, "a/never-opened", "fresh", 0o755)
	next, _ := yfsOpen(t, nextHome)
	active.Store(next)
	syncReplica(t, r)
	syncReplica(t, r)
	replicaWant(t, home, "a/note", "offline across epoch", 0o755)
	replicaWant(t, home, "a/never-opened", "fresh", 0o755)
	replicaAbsent(t, home, "a/bin")
}

func TestYFSReplicaFIFO(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	home := enrollReplica(t, peers, server.Client())
	r := newReplica(t, home, peers, server.Client())
	syncReplica(t, r)
	file := filepath.Join(home, "a/note")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	replicaWrite(t, home, "a/new", "syncs", 0o644)
	syncReplica(t, r)
	other := enrollReplica(t, peers, server.Client())
	syncReplica(t, newReplica(t, other, peers, server.Client()))
	replicaWant(t, other, "a/note", "seed", 0o644)
	replicaWant(t, other, "a/new", "syncs", 0o644)
	info, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("local entry mode = %v, want FIFO", info.Mode())
	}
}

func TestYFSReplicaSymlinkDeletes(t *testing.T) {
	for _, tc := range []struct {
		name, link string
		leaves     []string
	}{
		{"File", "a/note", []string{"a/note"}},
		{"Dangling", "a/note", []string{"a/note"}},
		{"Directory", "a/tree", []string{"a/tree/note", "a/tree/nested/child"}},
		{"Root", "a", []string{"a/note", "a/nested/child"}},
		{"GlobalPolicy", ".config/yah/system.md", []string{".config/yah/system.md"}},
		{"ProfileDir", ".config/yah/sys", []string{".config/yah/sys/one.md", ".config/yah/sys/two.md"}},
		{"PolicyKey", ".config/yah/project-key", []string{".config/yah/project-key/system.md"}},
		{"PolicyLeaf", ".config/yah/project-key/system.md", []string{".config/yah/project-key/system.md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := yfsOpen(t, yfsPolicyHome(t, ""))
			server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
			peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
			homeA, homeB := enrollReplica(t, peers, server.Client()), enrollReplica(t, peers, server.Client())
			ra, rb := newReplica(t, homeA, peers, server.Client()), newReplica(t, homeB, peers, server.Client())
			for _, name := range tc.leaves {
				replicaWrite(t, homeA, name, "replicated", 0o644)
			}
			syncReplica(t, ra)
			syncReplica(t, rb)
			for _, name := range tc.leaves {
				replicaWant(t, homeB, name, "replicated", 0o644)
			}
			outside := t.TempDir()
			for _, name := range []string{"note", "nested/child", "system.md"} {
				replicaWrite(t, outside, name, "untouched target", 0o600)
			}
			target := outside
			if tc.name == "File" || tc.name == "PolicyLeaf" || tc.name == "GlobalPolicy" {
				target = filepath.Join(outside, "note")
			} else if tc.name == "Dangling" {
				target = filepath.Join(outside, "missing")
			}
			link := filepath.Join(homeA, tc.link)
			if err := os.RemoveAll(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			syncReplica(t, ra)
			replicaAbsent(t, homeA, tc.link)
			for range 2 {
				syncReplica(t, ra)
				syncReplica(t, rb)
			}
			fresh := enrollReplica(t, peers, server.Client())
			syncReplica(t, newReplica(t, fresh, peers, server.Client()))
			for _, home := range []string{homeA, homeB, fresh} {
				for _, name := range tc.leaves {
					replicaAbsent(t, home, name)
				}
			}
			for _, name := range []string{"note", "nested/child", "system.md"} {
				replicaWant(t, outside, name, "untouched target", 0o600)
			}
		})
	}
}

func TestYFSReplicaHardlinks(t *testing.T) {
	a, _ := yfsOpen(t, yfsPolicyHome(t, ""))
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	homeA, homeB := enrollReplica(t, peers, server.Client()), enrollReplica(t, peers, server.Client())
	ra, rb := newReplica(t, homeA, peers, server.Client()), newReplica(t, homeB, peers, server.Client())
	outside := t.TempDir()
	replicaWrite(t, outside, "note", "shared bytes", 0o755)
	if err := os.Mkdir(filepath.Join(homeA, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a/note", "a/alias"} {
		if err := os.Link(filepath.Join(outside, "note"), filepath.Join(homeA, name)); err != nil {
			t.Fatal(err)
		}
	}
	syncReplica(t, ra)
	syncReplica(t, rb)
	for _, name := range []string{"a/note", "a/alias"} {
		replicaWant(t, homeB, name, "shared bytes", 0o755)
	}
	replicaWrite(t, outside, "note", "edited through alias", 0o755)
	syncReplica(t, ra)
	syncReplica(t, rb)
	for _, name := range []string{"a/note", "a/alias"} {
		replicaWant(t, homeB, name, "edited through alias", 0o755)
		replicaWrite(t, homeB, name, "remote replacement", 0o644)
	}
	syncReplica(t, rb)
	syncReplica(t, ra)
	for _, name := range []string{"a/note", "a/alias"} {
		replicaWant(t, homeA, name, "remote replacement", 0o644)
	}
	replicaWant(t, outside, "note", "edited through alias", 0o755)
	if err := os.Remove(filepath.Join(homeB, "a/note")); err != nil {
		t.Fatal(err)
	}
	syncReplica(t, rb)
	syncReplica(t, ra)
	replicaAbsent(t, homeA, "a/note")
	replicaWant(t, homeA, "a/alias", "remote replacement", 0o644)
	replicaWant(t, outside, "note", "edited through alias", 0o755)
}

func TestYFSReplicaFileDirectoryTransitions(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	homeA, homeB := enrollReplica(t, peers, server.Client()), enrollReplica(t, peers, server.Client())
	ra, rb := newReplica(t, homeA, peers, server.Client()), newReplica(t, homeB, peers, server.Client())
	syncReplica(t, ra)
	syncReplica(t, rb)
	for _, shape := range []string{"EmptyFile", "Directory", "File"} {
		t.Run(shape, func(t *testing.T) {
			switch shape {
			case "EmptyFile":
				replicaWrite(t, homeA, "a/shape", "", 0o644)
			case "Directory":
				if _, err := a.accept(t.Context(), yfsEntry{Path: "a/shape/child", Deleted: true}, "", "sandbox"); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(homeA, "a/shape")); err != nil {
					t.Fatal(err)
				}
				replicaWrite(t, homeA, "a/shape/child", "child", 0o755)
			case "File":
				if err := os.Remove(filepath.Join(homeA, "a/shape/child")); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(homeA, "a/shape")); err != nil {
					t.Fatal(err)
				}
				replicaWrite(t, homeA, "a/shape", "file", 0o755)
			}
			syncReplica(t, ra)
			syncReplica(t, ra)
			syncReplica(t, rb)
			for _, home := range []string{homeA, homeB} {
				switch shape {
				case "EmptyFile":
					replicaWant(t, home, "a/shape", "", 0o644)
				case "Directory":
					replicaWant(t, home, "a/shape/child", "child", 0o755)
				case "File":
					replicaWant(t, home, "a/shape", "file", 0o755)
				}
			}
		})
	}
}

func replicaAuthority(t *testing.T) (*httptest.Server, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	a, _ := yfsOpen(t, yfsHome(t))
	handler := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	var gets, writes atomic.Int64
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/yfs/v1/file" {
			if r.Method == http.MethodGet {
				gets.Add(1)
			} else {
				writes.Add(1)
			}
		}
		handler.ServeHTTP(w, r)
	}))
	return server, &gets, &writes
}

func TestYFSReplicaOpenWriterAcrossOwnConfirmation(t *testing.T) {
	server, gets, writes := replicaAuthority(t)
	client := server.Client()
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	homeA, homeB := enrollReplica(t, peers, client), enrollReplica(t, peers, client)
	ra, rb := newReplica(t, homeA, peers, client), newReplica(t, homeB, peers, client)
	syncReplica(t, ra)
	syncReplica(t, rb)
	f, err := os.OpenFile(filepath.Join(homeA, "a/note"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	inode := replicaInode(t, homeA, "a/note")
	before := gets.Load()
	for _, chunk := range []string{" one", " two", " three"} {
		if _, err := f.WriteString(chunk); err != nil {
			t.Fatal(err)
		}
		// Each append lands after the previous
		// upload and before discovery of its
		// own confirmation.
		syncReplica(t, ra)
	}
	syncReplica(t, ra)
	if got := replicaInode(t, homeA, "a/note"); got != inode {
		t.Errorf("inode = %d, want %d (open writer detached)", got, inode)
	}
	if got := gets.Load() - before; got != 0 {
		t.Errorf("GETs for confirmed self-writes = %d, want 0", got)
	}
	if got := writes.Load(); got != 3 {
		t.Errorf("writes = %d, want 3", got)
	}
	replicaWant(t, homeA, "a/note", "seed one two three", 0o644)
	syncReplica(t, rb)
	replicaWant(t, homeB, "a/note", "seed one two three", 0o644)
}

func replicaInode(t *testing.T, home, name string) uint64 {
	t.Helper()
	var stat unix.Stat_t
	if err := unix.Lstat(filepath.Join(home, name), &stat); err != nil {
		t.Fatal(err)
	}
	return stat.Ino
}

func TestYFSReplicaForeignDeleteUnderLocalEdit(t *testing.T) {
	server, gets, writes := replicaAuthority(t)
	client := server.Client()
	peers := &replicaPeers{tags: []string{security.TagSandbox}, id: "sandbox"}
	homeA, homeB := enrollReplica(t, peers, client), enrollReplica(t, peers, client)
	ra, rb := newReplica(t, homeA, peers, client), newReplica(t, homeB, peers, client)
	syncReplica(t, ra)
	syncReplica(t, rb)
	inode := replicaInode(t, homeA, "a/note")
	replicaWrite(t, homeA, "a/note", "local edit", 0o755)
	if err := os.Remove(filepath.Join(homeB, "a/note")); err != nil {
		t.Fatal(err)
	}
	syncReplica(t, rb)
	syncReplica(t, ra)
	replicaWant(t, homeA, "a/note", "local edit", 0o755)
	if got := replicaInode(t, homeA, "a/note"); got != inode {
		t.Errorf("inode = %d, want %d", got, inode)
	}
	before := gets.Load()
	syncReplica(t, ra)
	if got := gets.Load() - before; got != 0 {
		t.Errorf("GETs for confirmed self-write = %d, want 0", got)
	}
	syncReplica(t, rb)
	replicaWant(t, homeB, "a/note", "local edit", 0o755)
	if got := writes.Load(); got != 2 {
		t.Errorf("writes = %d, want 2", got)
	}
}
