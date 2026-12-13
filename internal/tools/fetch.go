package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"patel.codes/llm/internal/ratelimit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
)

var (
	errFetchExceedsCeiling    = errors.New("exceeds ceiling")
	errFetchEscapesYah        = errors.New("resolves inside ~/.yah")
	errRedirectNotInAllowlist = errors.New("host not in allowlist")
	errTooManyRedirects       = errors.New("too many redirects")
	errFetchNonPublicAddress  = errors.New("non-public address")
	errFetchUnsupportedScheme = errors.New("unsupported scheme")
)

const (
	FetchName        = "tool_fetch"
	fetchDescription = `Download one HTTP(S) URL to disk and return its saved path.`

	fetchSchemaURLDescription = "Absolute http:// or https:// URL to download."
)

var fetchSchema = Parameters{
	Properties: map[string]Property{
		"url": {Type: "string", Description: fetchSchemaURLDescription},
	},
	Required: []string{"url"},
}

const (
	fetchMaxBytes = 1 << 30

	fetchTimeout = 60 * time.Second
)

// NewFetchHTTPClient builds an SSRF-guarded HTTP client.
func NewFetchHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: fetchRedirectPolicy(nil).check,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, fmt.Errorf("fetch: invalid address %q: %w", addr, err)
				}
				ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, fmt.Errorf("fetch: resolve %q: %w", host, err)
				}
				for _, ip := range ips {
					if !isPublicIP(ip.IP) {
						return nil, fmt.Errorf("fetch: refusing to connect to %w %s (%s)", errFetchNonPublicAddress, ip.IP, host)
					}
				}
				var d net.Dialer
				return d.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
			},
		},
	}
}

type fetchRedirectPolicy []string

func (allowedHosts fetchRedirectPolicy) check(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("fetch: %w", errTooManyRedirects)
	}
	if len(allowedHosts) > 0 {
		host := strings.ToLower(req.URL.Hostname())
		if !redirectAllowed(host, allowedHosts) {
			return fmt.Errorf("fetch: redirect to %q blocked: %w", host, errRedirectNotInAllowlist)
		}
	}
	return nil
}

func redirectAllowed(host string, allowed []string) bool {
	for _, a := range allowed {
		if host == a || strings.HasSuffix(host, "."+a) {
			return true
		}
	}
	return false
}

// CGNAT is intentionally allowed: agents
// can also use shell HTTP clients,
// and sandbox tailnet ACLs enforce
// internal-network access.
func isPublicIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return false
	}
	return true
}

// FetchTool returns the download tool. It calls the target directly (no proxy)
// and writes under `/tmp/yah/dl/<sessionID>/`, deliberately outside `~/.yah`
// so the harness can read fetched files. Production callers must supply a
// client from NewFetchHTTPClient for SSRF protection, URL validation on
// redirects, and the redirect bound. The client is used unchanged; configure
// it before handing it off.
func FetchTool(sessionID string, lim *ratelimit.Limiter, httpClient *http.Client) *Function {
	return NewFunction(&Definition{
		Name:        FetchName,
		Description: fetchDescription,
		Schema:      fetchSchema,
		Verb:        "fetch",
		Formatter:   fetchFormatter{},
	}, func(ctx context.Context, input jsontext.Value) Result {
		return runFetch(ctx, input, sessionID, lim, httpClient)
	})
}

type fetchInput struct {
	URL string `json:"url"`
}

func runFetch(ctx context.Context, input jsontext.Value, sessionID string, lim *ratelimit.Limiter, client *http.Client) Result {
	in, err := Unmarshal[fetchInput](fetchSchema, input)
	if err != nil {
		return Result{Error: fmt.Errorf("invalid fetch input: %w", err)}
	}
	u, err := parseFetchURL(in.URL)
	if err != nil {
		return Result{Error: err}
	}
	if err := lim.Wait(ctx); err != nil {
		return Result{Error: fmt.Errorf("fetch: %w", err)}
	}

	// HEAD is best-effort: many servers reject it, so a
	// failed or non-2xx HEAD never aborts. We act only
	// on a present Content-Length; the GET read is the
	// authoritative ceiling.
	headType, headLen := headProbe(ctx, u.String(), client)
	if headLen > fetchMaxBytes {
		return Result{Error: fmt.Errorf("fetch: refusing %s: Content-Length %d %w (%d bytes)", u, headLen, errFetchExceedsCeiling, fetchMaxBytes)}
	}

	gctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(gctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Result{Error: fmt.Errorf("fetch: build request: %w", err)}
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Error: fmt.Errorf("fetch: %w", err)}
	}
	defer resp.Body.Close()

	if resp.ContentLength > fetchMaxBytes {
		return Result{Error: fmt.Errorf("fetch: refusing %s: Content-Length %d %w (%d bytes)", u, resp.ContentLength, errFetchExceedsCeiling, fetchMaxBytes)}
	}
	// The body of a non-2xx response is untrusted web
	// content (prompt-injection surface), so it is never
	// surfaced to the model; only the status and a fixed
	// course-correction tip are.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Result{Error: fmt.Errorf("fetch: %w — %s", &httpStatusError{resp.StatusCode}, statusTip(resp.StatusCode))}
	}

	// Read one byte past the ceiling so an oversized body without a
	// declared Content-Length is still caught.
	data, err := io.ReadAll(io.LimitReader(resp.Body, fetchMaxBytes+1))
	if err != nil {
		return Result{Error: fmt.Errorf("fetch: read body: %w", err)}
	}
	if int64(len(data)) > fetchMaxBytes {
		return Result{Error: fmt.Errorf("fetch: refusing %s: body %w (%d bytes)", u, errFetchExceedsCeiling, fetchMaxBytes)}
	}

	ctype := resp.Header.Get("Content-Type")
	if ctype == "" {
		ctype = headType
	}
	ext := deriveExt(ctype, u.Path)
	name := fetchFilename(time.Now(), urlNonce(u.String()), ext)

	dir := filepath.Join(security.DownloadsDir, sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Result{Error: fmt.Errorf("fetch: mkdir %q: %w", dir, err)}
	}
	// Containment check: refuse if the
	// resolved directory escapes via symlink
	// back into `~/.yah`. The download root
	// is outside the session namespace by
	// design, and a symlink must not be
	// allowed to undo that.
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Result{Error: fmt.Errorf("fetch: resolve %q: %w", dir, err)}
	}
	if insideYahDir(real) {
		return Result{Error: fmt.Errorf("fetch: refusing %q: %w (%q)", dir, errFetchEscapesYah, real)}
	}

	dest := filepath.Join(dir, name)
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		return Result{Error: fmt.Errorf("fetch: write %q: %w", dest, err)}
	}
	if err := appendFetchLog(u.String(), name); err != nil {
		return Result{Error: fmt.Errorf("fetch: %w", err)}
	}

	out := fmt.Sprintf("saved %d bytes to %s\nstatus %s; content-type %s", len(data), dest, resp.Status, cmp.Or(ctype, "unknown"))
	return Result{Output: out}
}

func parseFetchURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("fetch: url cannot be empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("fetch: invalid url %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("fetch: %w %q; only http and https are allowed", errFetchUnsupportedScheme, u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("fetch: url %q has no host", raw)
	}
	return u, nil
}

func headProbe(ctx context.Context, rawURL string, client *http.Client) (contentType string, contentLength int64) {
	hctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(hctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return "", -1
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", -1
	}
	defer resp.Body.Close()
	return resp.Header.Get("Content-Type"), resp.ContentLength
}

var fetchExtByType = map[string]string{
	"text/plain":       ".txt",
	"text/html":        ".html",
	"text/markdown":    ".md",
	"text/csv":         ".csv",
	"text/xml":         ".xml",
	"application/xml":  ".xml",
	"application/json": ".json",
	"application/pdf":  ".pdf",
	"application/zip":  ".zip",
	"application/gzip": ".gz",
	"image/png":        ".png",
	"image/jpeg":       ".jpg",
	"image/gif":        ".gif",
	"image/svg+xml":    ".svg",
	"image/webp":       ".webp",
}

func deriveExt(contentType, urlPath string) string {
	if contentType != "" {
		if mediaType, _, err := mime.ParseMediaType(contentType); err == nil {
			if ext, ok := fetchExtByType[mediaType]; ok {
				return ext
			}
		}
	}
	if ext := path.Ext(urlPath); extRE.MatchString(ext) {
		return ext
	}
	return ".unknown"
}

var extRE = regexp.MustCompile(`^\.[A-Za-z0-9]{1,12}$`)

func urlNonce(rawURL string) string {
	sum := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(sum[:])[:7]
}

func fetchFilename(now time.Time, nonce, ext string) string {
	return fmt.Sprintf("fetch-%d-%s%s", now.UnixMilli(), nonce, ext)
}

// httpStatusError records a non-2xx HTTP status code.
type httpStatusError struct {
	StatusCode int
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

func statusTip(code int) string {
	switch {
	case code >= 300 && code < 400:
		return "redirect not followed; verify the URL is canonical"
	case code >= 400 && code < 500:
		return "client error; check the URL, path, and that the resource exists"
	case code >= 500 && code < 600:
		return "server error; the target is failing, retry later or try another source"
	default:
		return "unexpected status"
	}
}

type fetchRecord struct {
	Hash string `json:"hash"`
	URI  string `json:"uri"`
	File string `json:"file"`
}

func appendFetchLog(uri, file string) error {
	path := filepath.Join(security.SessionOutDir, "fetch.jsonl")

	sum := sha256.Sum256([]byte(uri))
	rec := fetchRecord{
		Hash: hex.EncodeToString(sum[:]),
		URI:  uri,
		File: file,
	}
	line, _ := json.Marshal(rec)
	return store.AppendFile(path, append(line, '\n'))
}
