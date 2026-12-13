package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"patel.codes/llm/internal/security"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

func TestPublishAdmission(t *testing.T) {
	const (
		market = "100.64.0.1:1234"
		mixed  = "100.64.0.2:1234"
	)
	p := newTestProxy(t)
	server := proxyListenerRoutes(t, p, map[string]*apitype.WhoIsResponse{
		market: {Node: &tailcfg.Node{Name: "market.tailnet.", Tags: []string{security.TagSupermarket}}},
		mixed:  {Node: &tailcfg.Node{Name: "forge.tailnet.", Tags: []string{security.TagSupermarket, security.TagForge}}},
	})
	check := func(name string, handler http.Handler, peer, body string, want int) {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, security.PathGerritPublish, strings.NewReader(body))
		r.RemoteAddr = peer
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if got := w.Code; got != want {
			t.Errorf("%s: status = %d, want %d", name, got, want)
		}
	}

	// The publisher is unconfigured, so an admitted request still cannot run Git.
	const valid = `{"project":"nested/project","target":"github.com/Owner/Repo","branch":"release/v1"}`
	check("trusted supermarket", server.TrustedMux, market, valid, http.StatusServiceUnavailable)
	check("untrusted listener", server.UntrustedHandler(), market, valid, http.StatusNotFound)
	check("forbidden mixed tags", server.TrustedMux, mixed, valid, http.StatusForbidden)
	check("invalid target", server.TrustedMux, market, strings.Replace(valid, "github.com/Owner/Repo", "https://github.com/Owner/Repo", 1), http.StatusBadRequest)
	check("unknown field", server.TrustedMux, market, `{"source":"http://elsewhere",`+valid[1:], http.StatusBadRequest)
	check("oversized body", server.TrustedMux, market, valid+strings.Repeat(" ", publishBodyLimit), http.StatusRequestEntityTooLarge)
}
