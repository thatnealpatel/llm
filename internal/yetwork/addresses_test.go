package yetwork

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"

	"patel.codes/llm/internal/security"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

type statusStub struct {
	status *ipnstate.Status
	err    error
	calls  int
}

func (s *statusStub) Status(context.Context) (*ipnstate.Status, error) {
	s.calls++
	return s.status, s.err
}

func taggedPeer(host, tag string, addresses ...string) *ipnstate.PeerStatus {
	tags := views.SliceOf([]string{tag})
	ips := make([]netip.Addr, len(addresses))
	for i, address := range addresses {
		ips[i] = netip.MustParseAddr(address)
	}
	return &ipnstate.PeerStatus{
		HostName:     host,
		Tags:         &tags,
		TailscaleIPs: ips,
	}
}

func TestServiceAddress(t *testing.T) {
	tags := views.SliceOf([]string{security.TagMirror})
	tests := []struct {
		name    string
		status  *ipnstate.Status
		tag     string
		port    int
		want    string
		wantErr error
	}{
		{
			name: "CanonicalTag",
			status: &ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
				key.NewNode().Public(): taggedPeer("arbitrary-renamed-host", security.TagProxy, "100.64.0.7"),
			}},
			tag:  security.TagProxy,
			port: 9001,
			want: "100.64.0.7:9001",
		},
		{
			name: "TaggedSelf",
			status: &ipnstate.Status{
				Self:         taggedPeer("self", security.TagSupermarket, "fd7a:115c:a1e0::7"),
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.8")},
			},
			tag:  security.TagSupermarket,
			port: 9999,
			want: "100.64.0.8:9999",
		},
		{
			name:    "Missing",
			status:  &ipnstate.Status{},
			tag:     security.TagProxy,
			port:    9001,
			wantErr: security.ErrServiceRole,
		},
		{
			name: "Ambiguous",
			status: &ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
				key.NewNode().Public(): taggedPeer("one", security.TagProxy, "100.64.0.7"),
				key.NewNode().Public(): taggedPeer("two", security.TagProxy, "100.64.0.8"),
			}},
			tag: security.TagProxy, port: 9001, wantErr: security.ErrServiceRole,
		},
		{
			name: "NoUsableAddress",
			status: &ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
				key.NewNode().Public(): {HostName: "mirror", Tags: &tags},
			}},
			tag: security.TagMirror, port: 9001, wantErr: security.ErrServiceRole,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ServiceAddress(tt.status, tt.tag, tt.port)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("address = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveServiceUsesOnlyRequestedRole(t *testing.T) {
	status := &ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
		key.NewNode().Public(): taggedPeer("market", security.TagSupermarket, "fd7a:115c:a1e0::7"),
	}}
	client := &statusStub{status: status}
	got, err := ResolveService(t.Context(), client, security.TagSupermarket, 9001)
	if err != nil {
		t.Fatalf("resolve supermarket: %v", err)
	}
	if want := net.JoinHostPort("fd7a:115c:a1e0::7", "9001"); got != want {
		t.Errorf("address = %q, want %q", got, want)
	}
	if got, want := client.calls, 1; got != want {
		t.Errorf("status calls = %d, want %d", got, want)
	}
}

func TestResolveServiceStatusFailure(t *testing.T) {
	want := errors.New("status unavailable")
	client := &statusStub{err: want}
	_, err := ResolveService(t.Context(), client, security.TagProxy, 9001)
	if !errors.Is(err, want) {
		t.Errorf("error = %v, want %v", err, want)
	}
}
