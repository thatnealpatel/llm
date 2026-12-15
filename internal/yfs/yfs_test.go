package yfs

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yfspath"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

func TestSyncPublishesPolicyWithoutWaitingForProjection(t *testing.T) {
	home := t.TempDir()
	d, err := openDisk(home)
	if err != nil {
		t.Fatalf("open disk: %v", err)
	}
	p := policy{Epoch: "epoch", Projects: map[string]string{"a/project": "remote"}}
	const profile = ".config/yah/sys/profile.md"
	old := record{
		Fingerprint: fingerprint{Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("local"))), Mode: 0o644},
		Epoch:       p.Epoch,
		Seq:         1,
	}
	missing := old
	missing.Seq = 2
	s := state{
		Node:   "sandbox",
		Policy: p,
		Files:  map[string]record{profile: old, ".config/yah/sys/system.md": missing},
	}
	if err := d.save(&s); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	if err := d.close(); err != nil {
		t.Fatalf("close enrollment: %v", err)
	}
	policyName := yfspath.PolicyFile(filepath.Join(home, "a", "project"))
	for _, name := range []string{"a/local", "a/project/edit", policyName, profile} {
		file := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatalf("create parent: %v", err)
		}
		if err := os.WriteFile(file, []byte("local"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}
	root := filepath.Join(home, "a", "project")
	if err := os.Symlink("edit", filepath.Join(root, "link")); err != nil {
		t.Fatalf("create projection symlink: %v", err)
	}
	var writes atomic.Int64
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/yfs/v1/policy":
			if err := json.MarshalWrite(w, p); err != nil {
				t.Errorf("write policy: %v", err)
			}
		case "/yfs/v1/snapshot":
			page := page{Cursor: "epoch:2", Entries: []entry{
				{
					Path:    "a/project/edit",
					Deleted: true,
				},
				{
					Path: "a/project/link",
					Mode: 0o644,
					Size: 1,
				},
				{
					Path: "a/project/absent",
					Mode: 0o644,
					Size: 1,
				},
			}}
			if err := json.MarshalWrite(w, page); err != nil {
				t.Errorf("write snapshot: %v", err)
			}
		case "/yfs/v1/file":
			name := req.URL.Query().Get("path")
			if req.Method != http.MethodPut || (name != "a/local" && name != policyName) {
				t.Errorf("unexpected file request: %s %s", req.Method, name)
				http.Error(w, "unexpected file request", http.StatusBadRequest)
				return
			}
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Errorf("read upload: %v", err)
				return
			}
			if string(body) != "local" {
				t.Errorf("upload body = %q, want local", body)
			}
			fmt.Fprintf(w, `{"seq":%d}`, writes.Add(1)+2)
		default:
			t.Errorf("unexpected request: %s", req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	r, err := Open(home, replicaTestPeers{}, server.Client(), nil)
	if err != nil {
		t.Fatalf("open replica: %v", err)
	}
	defer r.Close()
	policies := make(chan policy, 1)
	policies <- policy{Epoch: "old"}
	// No consumer: a slow projection must not hold up
	// unmanaged reconciliation.
	if err := r.sync(t.Context(), policies); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := (<-policies).Epoch; got != "epoch" {
		t.Errorf("published epoch = %q, want epoch", got)
	}
	if got := writes.Load(); got != 2 {
		t.Errorf("unmanaged writes = %d, want 2", got)
	}
	if data, err := os.ReadFile(filepath.Join(home, profile)); err != nil || string(data) != "local" {
		t.Errorf("local profile = %q, %v; want local, nil", data, err)
	}
	body, err := os.ReadFile(filepath.Join(root, "edit"))
	if err != nil {
		t.Fatalf("read projection file: %v", err)
	}
	if string(body) != "local" {
		t.Errorf("projection file = %q, want local", body)
	}
	target, err := os.Readlink(filepath.Join(root, "link"))
	if err != nil {
		t.Fatalf("read projection symlink: %v", err)
	}
	if target != "edit" {
		t.Errorf("symlink = %q, want edit", target)
	}
	if _, err := os.Lstat(filepath.Join(root, "absent")); !os.IsNotExist(err) {
		t.Errorf("projection absent path error = %v, want not exist", err)
	}
	for name := range r.state.Files {
		if strings.HasPrefix(name, "a/project/") {
			t.Errorf("projection entry %q in unmanaged state", name)
		}
	}
}

type replicaTestPeers struct{}

func (replicaTestPeers) Status(context.Context) (*ipnstate.Status, error) {
	tags := views.SliceOf([]string{security.TagSandbox})
	serverTags := views.SliceOf([]string{security.TagSupermarket})
	return &ipnstate.Status{
		Self: &ipnstate.PeerStatus{ID: "sandbox", Tags: &tags},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			{}: {ID: tailcfg.StableNodeID("authority"), Tags: &serverTags, TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.1")}},
		},
	}, nil
}

func TestCheckoutProjectMismatch(t *testing.T) {
	home := t.TempDir()
	d, err := openDisk(home)
	if err != nil {
		t.Fatalf("open disk: %v", err)
	}
	s := state{Node: "sandbox", Policy: policy{Projects: map[string]string{"g/yah": "tools/yah"}}}
	if err := d.save(&s); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	if err := d.close(); err != nil {
		t.Fatalf("close enrollment: %v", err)
	}
	project := filepath.Join(home, "g", "yah", "subdir")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatalf("create project: %v", err)
	}
	file := filepath.Join(project, "source")
	if err := os.WriteFile(file, []byte("published source"), 0o444); err != nil {
		t.Fatalf("write source: %v", err)
	}
	statePath := filepath.Join(home, ".yfs", "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read enrollment: %v", err)
	}
	var requests atomic.Int64
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got, want := r.Host, "100.64.0.1:9001"; got != want {
			t.Errorf("host = %q, want %q", got, want)
		}
		if got, want := r.Method+" "+r.URL.RequestURI(), "GET /gerrit/a/changes/123?o=CURRENT_REVISION"; got != want {
			t.Errorf("request = %q, want %q", got, want)
		}
		fmt.Fprint(w, `)]}'
{"project":"other/yah","branch":"main","current_revision":"1111111111111111111111111111111111111111","revisions":{"1111111111111111111111111111111111111111":{"ref":"refs/changes/23/123/2"}}}`)
	}))
	status, err := (replicaTestPeers{}).Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := Checkout(t.Context(), home, status, server.Client(), project, "123")
	if !errors.Is(err, ErrConflict) {
		t.Errorf("Checkout error = %v, want %v", err, ErrConflict)
	}
	if dir != "" {
		t.Errorf("workspace = %q, want empty", dir)
	}
	if got, want := requests.Load(), int64(1); got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
	if _, err := os.Stat(filepath.Join(home, ".yah")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("private store/workspaces error = %v, want %v", err, os.ErrNotExist)
	}
	if after, err := os.ReadFile(statePath); err != nil || string(after) != string(before) {
		t.Errorf("enrollment = %q, %v, want %q, nil", after, err, before)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "published source" {
		t.Errorf("source = %q, %v, want %q, nil", got, err, "published source")
	}
}

func TestOpenAbsentIsInert(t *testing.T) {
	home := t.TempDir()
	if _, err := Open(home, nil, nil, nil); !errors.Is(err, ErrNotEnrolled) {
		t.Errorf("Open = %v, want not enrolled", err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("unenrolled home has %d entries, want 0", len(entries))
	}
}
