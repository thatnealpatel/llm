package yetwork

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"

	"patel.codes/llm/internal/security"
	"tailscale.com/ipn/ipnstate"
)

type StatusClient interface {
	Status(context.Context) (*ipnstate.Status, error)
}

func ResolveService(ctx context.Context, client StatusClient, tag string, port int) (string, error) {
	status, err := client.Status(ctx)
	if err != nil {
		return "", fmt.Errorf("read visible Tailscale peers for %s: %w", tag, err)
	}
	return ServiceAddress(status, tag, port)
}

func ServiceAddress(status *ipnstate.Status, tag string, port int) (string, error) {
	type node struct {
		name string
		ips  []netip.Addr
	}
	var matches []node
	if status != nil && status.Self != nil && hasTag(status.Self, tag) {
		ips := status.Self.TailscaleIPs
		if len(status.TailscaleIPs) != 0 {
			ips = status.TailscaleIPs
		}
		matches = append(matches, node{status.Self.HostName, ips})
	}
	if status != nil {
		for _, peer := range status.Peer {
			if peer != nil && hasTag(peer, tag) {
				matches = append(matches, node{peer.HostName, peer.TailscaleIPs})
			}
		}
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("%w: %s has %d visible nodes", security.ErrServiceRole, tag, len(matches))
	}
	for _, ip := range matches[0].ips {
		if ip.IsValid() {
			return net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
		}
	}
	return "", fmt.Errorf("%w: %s node %q has no Tailscale address", security.ErrServiceRole, tag, matches[0].name)
}

func hasTag(peer *ipnstate.PeerStatus, tag string) bool {
	return peer.Tags != nil && peer.Tags.ContainsFunc(func(current string) bool { return current == tag })
}
