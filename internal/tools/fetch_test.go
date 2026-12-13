package tools

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"patel.codes/llm/internal/ratelimit"
	"patel.codes/llm/internal/security"
)

func testArtifactSession(t *testing.T, base string) string {
	t.Helper()
	previous := security.SessionID
	name := strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	unique := filepath.Base(filepath.Dir(t.TempDir()))
	session := fmt.Sprintf("%s-%s-%s", base, name, unique)
	security.SetSession(session)
	t.Cleanup(func() {
		security.SetSession(previous)
		for _, dir := range []string{
			filepath.Join(security.SessionsDir, session),
			filepath.Join(security.DownloadsDir, session),
		} {
			if err := os.RemoveAll(dir); err != nil {
				t.Errorf("remove test artifact directory %q: %v", dir, err)
			}
		}
	})
	return session
}

func noLimit() *ratelimit.Limiter { return ratelimit.New(0) }

func fetchTestClient(transportClient *http.Client) *http.Client {
	client := NewFetchHTTPClient()
	client.Transport = transportClient.Transport
	return client
}

func runFetchTest(t *testing.T, session, rawURL string, client *http.Client) Result {
	t.Helper()
	return FetchTool(session, noLimit(), fetchTestClient(client)).Run(testContext(t), mustJSON(t, fetchInput{URL: rawURL}))
}

func TestIsPublicIP(t *testing.T) {
	cases := []struct {
		name string
		ip   string
		want bool
	}{
		{"LoopbackV4", "127.0.0.1", false},
		{"LoopbackV6", "::1", false},
		{"Private10", "10.0.0.1", false},
		{"Private172", "172.16.0.1", false},
		{"Private192", "192.168.1.1", false},
		{"LinkLocalV4", "169.254.1.1", false},
		{"LinkLocalV6", "fe80::1", false},
		{"LinkLocalMulticast", "ff02::1", false},
		{"UnspecifiedV4", "0.0.0.0", false},
		{"UnspecifiedV6", "::", false},
		{"PublicV4", "8.8.8.8", true},
		{"PublicV6", "2001:4860:4860::8888", true},
		{"PublicCloudflare", "1.1.1.1", true},
		{"PrivateV6", "fc00::1", false},
		{"TailnetV6", "fd7a:115c:a1e0::1", false},
		{"MappedLoopback", "::ffff:127.0.0.1", false},
		{"MappedPrivate", "::ffff:10.0.0.1", false},
		{"MappedLinkLocal", "::ffff:169.254.169.254", false},
		{"CGNAT", "100.64.0.1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			if ip == nil {
				t.Fatalf("invalid test IP %q", tc.ip)
			}
			if got := isPublicIP(ip); got != tc.want {
				t.Errorf("isPublicIP(%s) = %v, want %v", tc.ip, got, tc.want)
			}
		})
	}
}

func TestDeriveExt(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		urlPath     string
		want        string
	}{
		{"JSONType", "application/json", "/data", ".json"},
		{"HTMLWithParams", "text/html; charset=utf-8", "/", ".html"},
		{"PDFType", "application/pdf", "/doc", ".pdf"},
		{"PathFallback", "", "/archive.tar", ".tar"},
		{"TypeBeatsPath", "application/json", "/file.txt", ".json"},
		{"OctetFallsToPath", "application/octet-stream", "/blob.bin", ".bin"},
		{"UnknownBoth", "application/vnd.weird", "/no-ext", ".unknown"},
		{"JunkPathExt", "", "/weird.", ".unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deriveExt(tc.contentType, tc.urlPath); got != tc.want {
				t.Errorf("deriveExt(%q, %q) = %q, want %q", tc.contentType, tc.urlPath, got, tc.want)
			}
		})
	}
}

func TestStatusTip(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{301, "redirect not followed; verify the URL is canonical"},
		{404, "client error; check the URL, path, and that the resource exists"},
		{503, "server error; the target is failing, retry later or try another source"},
		{100, "unexpected status"},
	}
	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.code), func(t *testing.T) {
			if got := statusTip(tc.code); got != tc.want {
				t.Errorf("statusTip(%d) = %q, want %q", tc.code, got, tc.want)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) jsontext.Value {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	return b
}
