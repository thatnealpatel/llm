package security

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
)

func TestSelfAddr(t *testing.T) {
	tests := []struct {
		name     string
		status   *ipnstate.Status
		wantIP   netip.Addr
		wantHost string
		wantErr  error
	}{
		{
			name: "Normal",
			status: &ipnstate.Status{
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.1")},
				Self:         &ipnstate.PeerStatus{HostName: "chonkjr"},
			},
			wantIP:   netip.MustParseAddr("100.64.0.1"),
			wantHost: "chonkjr",
		},
		{
			name: "SkipsInvalid",
			status: &ipnstate.Status{
				TailscaleIPs: []netip.Addr{{}, netip.MustParseAddr("100.64.0.2")},
				Self:         &ipnstate.PeerStatus{HostName: "gas-station"},
			},
			wantIP:   netip.MustParseAddr("100.64.0.2"),
			wantHost: "gas-station",
		},
		{
			name: "NoIP",
			status: &ipnstate.Status{
				Self: &ipnstate.PeerStatus{HostName: "x"},
			},
			wantErr: errNoTailscaleIP,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip, host, err := selfAddr(tt.status)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("selfAddr error = %v, want %v", err, tt.wantErr)
				return
			}
			if tt.wantErr != nil {
				return
			}
			if got, want := ip, tt.wantIP; got != want {
				t.Errorf("ip: got %v, want %v", got, want)
			}
			if got, want := host, tt.wantHost; got != want {
				t.Errorf("host: got %q, want %q", got, want)
			}
		})
	}
}

func TestWhoisPrefersTailnetName(t *testing.T) {
	// The self-declared hostname deliberately disagrees with the tailnet FQDN:
	// the tailnet's own name for the node must win, or a peer can select another
	// host's Codex account mapping by declaring its hostname. #1158
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, `{"Node":{"Name":"tailnet-node.tail.test.","Hostinfo":{"Hostname":"other-host"}}}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	client := &local.Client{Transport: server.Client().Transport}

	fqdn, err := WhoisFQDN(t.Context(), client, "100.64.0.1")
	if err != nil {
		t.Fatalf("WhoisFQDN: %v", err)
	}
	if want := "tailnet-node.tail.test"; fqdn != want {
		t.Errorf("WhoisFQDN = %q, want %q", fqdn, want)
	}

	got, err := Whois(t.Context(), client, "100.64.0.1")
	if err != nil {
		t.Fatalf("Whois: %v", err)
	}
	if want := "tailnet-node"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestWhoisFailsClosedWithoutTailnetName(t *testing.T) {
	// A node without a tailnet name must not resolve to its self-declared
	// hostname; the peer fails closed instead. #1158
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, `{"Node":{"Hostinfo":{"Hostname":"self-declared"}}}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	client := &local.Client{Transport: server.Client().Transport}

	if _, err := Whois(t.Context(), client, "100.64.0.1"); !errors.Is(err, errNoNodeIdentity) {
		t.Errorf("Whois error = %v, want %v", err, errNoNodeIdentity)
	}
}

func TestWaitSelf(t *testing.T) {
	type response struct {
		status int
		body   string
	}
	tests := []struct {
		name        string
		responses   []response
		wantElapsed time.Duration
		wantCalls   int
		wantIP      netip.Addr
		wantHost    string
	}{
		{
			name: "RetriesWithSameClient",
			responses: []response{
				{status: http.StatusServiceUnavailable, body: "unavailable"},
				{status: http.StatusOK, body: `{"TailscaleIPs":["100.64.0.8"],"Self":{"HostName":"machine-a"}}`},
			},
			wantElapsed: 5 * time.Second,
			wantCalls:   2,
			wantIP:      netip.MustParseAddr("100.64.0.8"),
			wantHost:    "machine-a",
		},
		{
			name: "ProbesImmediately",
			responses: []response{
				{status: http.StatusOK, body: `{"TailscaleIPs":["100.64.0.1"],"Self":{"HostName":"ready-node"}}`},
			},
			wantCalls: 1,
			wantIP:    netip.MustParseAddr("100.64.0.1"),
			wantHost:  "ready-node",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					response := tt.responses[calls]
					calls++
					w.WriteHeader(response.status)
					if _, err := io.WriteString(w, response.body); err != nil {
						t.Errorf("write response: %v", err)
					}
				}))
				client := &local.Client{Transport: server.Client().Transport}

				start := time.Now()
				ip, host, err := WaitSelf(t.Context(), client)
				if err != nil {
					t.Fatalf("WaitSelf: %v", err)
				}
				if got := time.Since(start); got != tt.wantElapsed {
					t.Errorf("wait duration = %v, want %v", got, tt.wantElapsed)
				}
				if ip != tt.wantIP {
					t.Errorf("IP = %v, want %v", ip, tt.wantIP)
				}
				if host != tt.wantHost {
					t.Errorf("host = %q, want %q", host, tt.wantHost)
				}
				if calls != tt.wantCalls {
					t.Errorf("LocalAPI calls = %d, want %d", calls, tt.wantCalls)
				}
			})
		})
	}
}
