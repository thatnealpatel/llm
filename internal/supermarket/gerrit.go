package supermarket

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

const (
	gerritHuman = "Human"
	gerritAgent = "Agent"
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
	req.Header.Set("X-Gerrit-User", gerritHuman)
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
	req.Out.URL.RawQuery = stripGerritAccessToken(req.In.URL.RawQuery)
	if rw.identity == gerritAgent {
		req.Out.Header = gerritAgentHeaders(req.Out.Header)
		req.Out.TransferEncoding = nil
	}
	stripGerritForwardingHeaders(req.Out.Header)
	req.Out.Header.Del("Authorization")
	req.Out.Header.Del("X-Gerrit-RunAs")
	req.Out.Header.Set("X-Gerrit-User", rw.identity)
	req.Out.Trailer = nil
}

// Agent ingress intentionally forwards only Git smart
// HTTP and Gerrit REST protocol headers. Browser
// sessions and arbitrary caller metadata are not part
// of the :9001 contract.
func gerritAgentHeaders(in http.Header) http.Header {
	out := make(http.Header, 7)
	for _, name := range [...]string{
		"Accept",
		"Accept-Encoding",
		"Content-Encoding",
		"Content-Type",
		"Git-Protocol",
		"If-None-Match",
		"User-Agent",
	} {
		if values := in.Values(name); len(values) > 0 {
			out[name] = append([]string(nil), values...)
		}
	}
	return out
}

func stripGerritForwardingHeaders(header http.Header) {
	for _, name := range [...]string{
		"Forwarded",
		"Proxy-auth-cert",
		"Proxy-ssl-id",
		"X-Forwarded-For",
		"X-Forwarded-Host",
		"X-Forwarded-Port",
		"X-Forwarded-Proto",
		"X-Forwarded-Server",
		"X-Proxied-Https",
	} {
		header.Del(name)
	}
}

func (*gerritRewriter) handleError(w http.ResponseWriter, _ *http.Request, _ error) {
	http.Error(w, "bad gateway", http.StatusBadGateway)
}

func stripGerritAccessToken(rawQuery string) string {
	parts := strings.Split(rawQuery, "&")
	kept := parts[:0]
	for _, part := range parts {
		key, _, _ := strings.Cut(part, "=")
		decoded, err := url.QueryUnescape(key)
		if err == nil && decoded == "access_token" {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, "&")
}
