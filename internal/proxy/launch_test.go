package proxy

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yahd"
	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

func TestLaunchSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTestProxy(t)
		server := proxyListenerRoutes(t, p, nil)
		const ip = "100.64.0.3"
		tags := views.SliceOf([]string{security.TagSandbox, security.TagForge})
		trusted := views.SliceOf([]string{security.TagProxy})
		status := ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): {
				DNSName:      "station.tail.ts.net.",
				HostName:     "unverified",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr(ip), netip.MustParseAddr("fd7a:115c:a1e0::3")},
				Online:       true,
				Tags:         &tags,
			},
			key.NewNode().Public(): {
				DNSName:      "trusted.tail.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.4")},
				Tags:         &trusted,
				Online:       true,
			},
		}}
		localAPI := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.MarshalWrite(w, status); err != nil {
				t.Errorf("write status: %v", err)
			}
		}))
		p.localClient = &local.Client{Transport: localAPI.Client().Transport, OmitAuth: true}
		var launched yahd.SessionRequest
		daemon := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != ip+":9998" || r.Method != http.MethodPost || r.URL.RequestURI() != "/session" {
				t.Errorf("unexpected launch request: %s %s%s", r.Method, r.Host, r.URL)
			}
			if got, want := r.Header.Get("Content-Type"), "application/json"; got != want {
				t.Errorf("launch Content-Type = %q, want %q", got, want)
			}
			if err := json.UnmarshalRead(r.Body, &launched); err != nil {
				t.Errorf("decode launch: %v", err)
			}
			if err := store.ValidateSessionID(launched.UUID); err != nil {
				t.Errorf("launch UUID: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
		}))
		p.client = proxyTestClient(daemon.Client())
		get := httptest.NewRecorder()
		server.TrustedMux.ServeHTTP(get, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/cc/hosts", nil))
		if body := get.Body.String(); !strings.Contains(body, ">station</button>") || strings.Contains(body, "trusted") || strings.Contains(body, "unverified") {
			t.Fatalf("host picker: %s", body)
		}
		post := func(host, origin string) *httptest.ResponseRecorder {
			body := `{"host":"` + host + `","directory":"~/work tree"}`
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/cc/session", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", origin)
			w := httptest.NewRecorder()
			server.TrustedMux.ServeHTTP(w, r)
			return w
		}
		if got, want := post("trusted", "").Code, http.StatusNotFound; got != want {
			t.Errorf("unknown host status = %d, want %d", got, want)
		}
		if got, want := post("station", "http://other.example").Code, http.StatusForbidden; got != want {
			t.Errorf("cross-origin status = %d, want %d", got, want)
		}
		if launched.UUID != "" {
			t.Fatal("rejected launch reached yahd")
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- post("station", "") }()
		synctest.Wait()
		if launched.UUID == "" || launched.Directory != "~/work tree" {
			t.Fatalf("launch request = %+v", launched)
		}
		entry := sessionEntry{
			UUID:    launched.UUID,
			Machine: "other",
			Address: "fd7a:115c:a1e0::3",
			Port:    10012,
		}
		p.sessions.registry.upsert(entry)
		time.Sleep(time.Second)
		select {
		case <-done:
			t.Fatal("accepted registration from another host")
		default:
		}
		entry.Machine = "station"
		p.sessions.registry.upsert(entry)
		w := <-done
		if got, want := w.Code, http.StatusCreated; got != want {
			t.Fatalf("launch status = %d, want %d: %s", got, want, w.Body)
		}
		var result struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if got, want := result.URL, "http://[fd7a:115c:a1e0::3]:10012/yah/chat?session="+launched.UUID; got != want {
			t.Errorf("session link = %q, want %q", got, want)
		}
		if got, want := post("station", "").Code, http.StatusGatewayTimeout; got != want {
			t.Errorf("missing registration status = %d, want %d", got, want)
		}
	})
}
