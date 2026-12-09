package proxy

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"patel.codes/llm/internal/security"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

func TestProxyGomote(t *testing.T) {
	p := newTestProxy(t)
	p.secretsDir = t.TempDir()
	tags := []string{security.TagMote}
	var whoisCalls atomic.Int32
	whois := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		whoisCalls.Add(1)
		json.MarshalWrite(w, apitype.WhoIsResponse{Node: &tailcfg.Node{Tags: tags}})
	}))
	p.localClient = &local.Client{Transport: whois.Client().Transport, OmitAuth: true}
	request := func(method, path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		p.servePeer(w, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(`{"builder":"gotip-linux-arm64"}`)), "sandbox-1")
		if w.Code != want {
			t.Errorf("%s %s: got %d, want %d", method, path, w.Code, want)
		}
	}
	request("GET", security.PathGomoteBuilders, 403)
	request("POST", security.PathGomoteCreate, 403)
	tags = append(tags, security.TagSandbox)
	request("POST", security.PathGomoteCreate, 403)
	tags = []string{security.TagSandbox}
	whoisCalls.Store(0)
	request("POST", security.PathGomoteCreate, 502)
	if got := whoisCalls.Load(); got != 1 {
		t.Errorf("provisioning authorization calls: got %d, want 1", got)
	}
	if got := len(p.gomotes); got != 0 {
		t.Errorf("quota permits held after missing key: got %d, want 0", got)
	}
	for len(p.gomotes) < cap(p.gomotes) {
		p.gomotes <- struct{}{}
	}
	request("POST", security.PathGomoteCreate, 429)
}
