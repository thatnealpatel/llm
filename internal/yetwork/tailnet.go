package yetwork

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
)

var (
	errNoNodeIdentity = errors.New("whois has no node identity")
	errNoTailscaleIP  = errors.New("no tailscale IP on local node")
)

// Whois resolves addr to the peer's bare host label as the tailnet names the
// node ([tailcfg.Node.Name], the MagicDNS FQDN), never the node's self-declared
// Hostinfo hostname, which the node can influence. [local.ErrPeerNotFound] is
// returned when the peer is unknown; [errNoNodeIdentity] when the node carries
// no tailnet name.
func Whois(ctx context.Context, client *local.Client, addr string) (string, error) {
	name, err := WhoisFQDN(ctx, client, addr)
	if err != nil {
		return "", err
	}
	label, _, _ := strings.Cut(name, ".")
	return label, nil
}

func WhoisFQDN(ctx context.Context, client *local.Client, addr string) (string, error) {
	resp, err := client.WhoIs(ctx, addr)
	if err != nil {
		return "", err
	}
	if resp == nil || resp.Node == nil {
		return "", errNoNodeIdentity
	}
	name := strings.TrimSuffix(resp.Node.Name, ".")
	if name == "" {
		return "", errNoNodeIdentity
	}
	return name, nil
}

// Self resolves the local node's tailnet IP and hostname. Callers must reuse
// one [local.Client] across calls; a client per call leaks its LocalAPI socket.
func Self(ctx context.Context, client *local.Client) (netip.Addr, string, error) {
	st, err := client.Status(ctx)
	if err != nil {
		return netip.Addr{}, "", fmt.Errorf("tailscale status: %w", err)
	}
	return selfAddr(st)
}

func WaitSelf(ctx context.Context, client *local.Client) (ip netip.Addr, hostname string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ip, hostname, err = Self(ctx, client)
	if err == nil {
		return ip, hostname, nil
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return netip.Addr{}, "", fmt.Errorf("tailscale not ready after 60s: %w", err)
		case <-tick.C:
			ip, hostname, err = Self(ctx, client)
			if err == nil {
				return ip, hostname, nil
			}
			slog.Debug("tailscale not ready, retrying", "err", err)
		}
	}
}

func selfAddr(st *ipnstate.Status) (netip.Addr, string, error) {
	var ip netip.Addr
	for _, a := range st.TailscaleIPs {
		if a.IsValid() {
			ip = a
			break
		}
	}
	if !ip.IsValid() {
		return netip.Addr{}, "", errNoTailscaleIP
	}
	hostname := st.Self.HostName
	if hostname == "" {
		if hn, err := os.Hostname(); err == nil {
			hostname = hn
		}
	}
	return ip, hostname, nil
}
