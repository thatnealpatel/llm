package supermarket

import (
	"net/http"
	"net/http/httputil"
	"net/url"

	"patel.codes/llm/internal/security"
)

// Gerrit must set auth.type=HTTP,
// auth.httpHeader=X-Gerrit-User, and
// auth.trustContainerAuth=true. Both
// identities must exist before protected
// use, and Human must be the first Gerrit
// login before Agent access is enabled.
type gerritRewriter struct {
	target   *url.URL
	identity string
}

func defaultGerritTarget() *url.URL {
	return &url.URL{Scheme: "http", Host: "127.0.0.1:8081"}
}

type gerritHumanTransport struct{ base http.RoundTripper }

func (tr *gerritHumanTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("X-Gerrit-User", security.GerritHuman)
	return tr.base.RoundTrip(req)
}

func (h *handlers) gerritProxy(identity string) *httputil.ReverseProxy {
	rw := &gerritRewriter{target: h.gerritTarget, identity: identity}
	return &httputil.ReverseProxy{
		Rewrite:      rw.rewrite,
		Transport:    h.client.Transport,
		ErrorHandler: rw.handleError,
	}
}

func (rw *gerritRewriter) rewrite(req *httputil.ProxyRequest) {
	req.SetURL(rw.target)
	security.ApplyGerritIdentity(req.Out, req.In.URL.RawQuery, rw.identity)
}

func (*gerritRewriter) handleError(w http.ResponseWriter, _ *http.Request, _ error) {
	http.Error(w, "bad gateway", http.StatusBadGateway)
}
