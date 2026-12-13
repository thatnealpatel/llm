package proxy

import (
	"io"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/mod/module"
	"patel.codes/llm/internal/yetwork"
)

const (
	moduleRelayPrefix = "/mod/"
	yahModulePath     = "patel.codes/llm"
)

type moduleRelay struct {
	mirror *url.URL
}

func loadModuleRelay(mirrorURL string) (*moduleRelay, error) {
	if mirrorURL == "" {
		return nil, nil
	}
	mirror, err := url.Parse(mirrorURL)
	if err != nil {
		return nil, err
	}
	return &moduleRelay{mirror: mirror}, nil
}

func moduleProxyPath(requestPath string) (string, bool) {
	const prefix = moduleRelayPrefix + yahModulePath + "/"
	if !strings.HasPrefix(requestPath, prefix) {
		return "", false
	}
	relative := strings.TrimPrefix(requestPath, prefix)
	if relative == "@latest" || relative == "@v/list" {
		return "/" + yahModulePath + "/" + relative, true
	}
	if !strings.HasPrefix(relative, "@v/") {
		return "", false
	}
	filename := strings.TrimPrefix(relative, "@v/")
	var escapedVersion string
	for _, extension := range []string{".info", ".mod", ".zip"} {
		if strings.HasSuffix(filename, extension) {
			escapedVersion = strings.TrimSuffix(filename, extension)
			break
		}
	}
	if escapedVersion == "" {
		return "", false
	}
	version, err := module.UnescapeVersion(escapedVersion)
	if err != nil || module.Check(yahModulePath, version) != nil {
		return "", false
	}
	return "/" + yahModulePath + "/" + relative, true
}

func (p *proxy) serveModule(w http.ResponseWriter, r *http.Request) {
	upstreamPath, ok := moduleProxyPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.Error(w, "query not allowed", http.StatusBadRequest)
		return
	}
	if p.module == nil {
		http.Error(w, "module relay not configured", http.StatusServiceUnavailable)
		return
	}

	target := *p.module.mirror
	target.Path = strings.TrimSuffix(target.Path, "/") + upstreamPath
	target.RawPath = ""
	outReq, err := yetwork.NewRequest(r.Context(), r.Method, target.String(), nil)
	if err != nil {
		http.Error(w, "failed to build upstream request", http.StatusInternalServerError)
		return
	}
	outReq.Header.Set("Accept-Encoding", "identity")

	resp, err := p.client.Transport.RoundTrip(outReq)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		p.logger.Error("module mirror upstream error", "err", err)
		http.Error(w, "module mirror upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	copySafeModuleResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		p.logger.Warn("module relay response write failed", "err", err)
	}
}

func copySafeModuleResponseHeaders(dst, src http.Header) {
	for _, name := range []string{
		"Cache-Control",
		"Content-Encoding",
		"Content-Length",
		"Content-Type",
		"Expires",
		"Last-Modified",
		"Retry-After",
	} {
		for _, value := range src.Values(name) {
			dst.Add(name, value)
		}
	}
}
