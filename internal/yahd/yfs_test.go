package yahd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tailscale.com/ipn/ipnstate"
)

func TestRunYFSEnrolled(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".yfs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".yfs", "state.json"), []byte(`{"files":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	peers := new(canceledYFSPeers)
	RunYFS(ctx, home, peers)
	if peers.calls != 1 {
		t.Errorf("enrolled worker status calls = %d, want 1", peers.calls)
	}
}

type canceledYFSPeers struct {
	calls int
}

func (p *canceledYFSPeers) Status(ctx context.Context) (*ipnstate.Status, error) {
	p.calls++
	return nil, ctx.Err()
}

func TestRunYFSUnenrolled(t *testing.T) {
	home := t.TempDir()
	RunYFS(t.Context(), home, nil)
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("unenrolled home has %d entries, want 0", len(entries))
	}
}
