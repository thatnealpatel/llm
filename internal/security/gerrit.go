package security

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"tailscale.com/client/tailscale/apitype"
)

const (
	GerritHuman       = "Human"
	GerritAgent       = "Agent"
	PathGerritPublish = "/gerrit/publish"
)

var (
	ErrInvalidPublishTarget = errors.New("invalid GitHub publish target")
	publishTargetPattern    = regexp.MustCompile(`^github\.com/[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?/[A-Za-z0-9_.-]+$`)
)

// ApplyGerritIdentity sets the listener's identity on an outbound Gerrit
// request and strips alternate authentication. Only the Human listener
// carries browser sessions.
func ApplyGerritIdentity(out *http.Request, rawQuery, identity string) {
	out.URL.RawQuery = stripGerritAccessToken(rawQuery)
	if identity == GerritAgent {
		out.Header = gerritAgentHeaders(out.Header)
		out.TransferEncoding = nil
	}
	stripGerritForwardingHeaders(out.Header)
	out.Header.Del("Authorization")
	out.Header.Del("X-Gerrit-RunAs")
	out.Header.Set("X-Gerrit-User", identity)
	out.Trailer = nil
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

// PublishPeerAllowed reports whether the peer may request
// publication to GitHub.
func PublishPeerAllowed(peer *apitype.WhoIsResponse) bool {
	return peer != nil && peer.Node != nil && hasTrustedRole(peer.Node.Tags, TagSupermarket)
}

// PublishChange is the Gerrit detail used
// to authorize a push.
type PublishChange struct {
	Project    string `json:"project"`
	Status     string `json:"status"`
	FullBranch string `json:"full_branch"`
	Submitter  struct {
		Username string `json:"username"`
	} `json:"submitter"`
}

// PublishBranch returns the branch of a Human merge in project. Other
// submitters are skipped (empty branch, true). A false result indicates
// inconsistent details for a Human merge.
func (c *PublishChange) PublishBranch(project string) (branch string, consistent bool) {
	if c.Submitter.Username != GerritHuman {
		return "", true
	}
	branch, head := strings.CutPrefix(c.FullBranch, "refs/heads/")
	if c.Project != project || c.Status != "MERGED" || !head || branch == "" {
		return "", false
	}
	return branch, true
}

type PublishRequest struct {
	Project string `json:"project"`
	Target  string `json:"target"`
	Branch  string `json:"branch"`
}

func (r *PublishRequest) Validate() error {
	if err := ValidateEnrollmentProject(r.Project, true); err != nil {
		return err
	}
	return ValidatePublishTarget(r.Target)
}

// ValidatePublishTarget accepts a canonical
// github.com/owner/repo slug, not a URL or a
// clone path with a .git suffix.
func ValidatePublishTarget(target string) error {
	if !publishTargetPattern.MatchString(target) {
		return ErrInvalidPublishTarget
	}
	repo := target[strings.LastIndexByte(target, '/')+1:]
	if repo == "." || repo == ".." || strings.HasSuffix(strings.ToLower(repo), ".git") {
		return ErrInvalidPublishTarget
	}
	return nil
}
