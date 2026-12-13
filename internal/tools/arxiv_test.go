package tools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

func TestParseArXivID(t *testing.T) {
	cases := []struct {
		in string
		id string
		ok bool
	}{
		{"2402.01011", "2402.01011", true},
		{"2402.01011v2", "2402.01011v2", true},
		{"arXiv:2402.01011", "2402.01011", true},
		{"arXiv:2402.01011v3", "2402.01011v3", true},
		{"https://arxiv.org/abs/2402.01011", "2402.01011", true},
		{"https://arxiv.org/abs/2402.01011v3", "2402.01011v3", true},
		{"https://arxiv.org/pdf/2402.01011.pdf", "2402.01011", true},
		{"https://arxiv.org/pdf/2402.01011v2.pdf", "2402.01011v2", true},
		{"http://arxiv.org/e-print/2402.01011", "2402.01011", true},
		{"hep-th/9905111", "hep-th/9905111", true},
		{"hep-th/9905111v2", "hep-th/9905111v2", true},
		{"cs/0703145v4", "cs/0703145v4", true},
		{"https://arxiv.org/abs/../../etc/passwd", "", false},
		{"https://arxiv.org/abs/not-a-paper", "", false},
		{"https://example.com/paper.pdf", "", false},
		{"not-an-id", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			id, ok := parseArXivID(tc.in)
			if id != tc.id || ok != tc.ok {
				t.Errorf("parseArXivID(%q) = (%q, %v), want (%q, %v)", tc.in, id, ok, tc.id, tc.ok)
			}
		})
	}
}

func TestArxivDir(t *testing.T) {
	cases := []struct {
		id   string
		want string
	}{
		{"2402.01011", "arXiv-2402-01011"},
		{"2402.01011v2", "arXiv-2402-01011-v2"},
		{"2402.01011v13", "arXiv-2402-01011-v13"},
		{"hep-th/9905111", "arXiv-hep-th-9905111"},
		{"hep-th/9905111v2", "arXiv-hep-th-9905111-v2"},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			if got := arxivDir(tc.id); got != tc.want {
				t.Errorf("arxivDir(%q) = %q, want %q", tc.id, got, tc.want)
			}
		})
	}
}

func makeGzipTex(content string) []byte {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write([]byte(content)); err != nil {
		panic(err)
	}
	if err := gw.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// makeTarGz builds a gzipped tar of files,
// arXiv's shape for a multi-file source archive.
func makeTarGz(files map[string]string) []byte {
	var tbuf bytes.Buffer
	tw := tar.NewWriter(&tbuf)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(content))}); err != nil {
			panic(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			panic(err)
		}
	}
	if err := tw.Close(); err != nil {
		panic(err)
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(tbuf.Bytes()); err != nil {
		panic(err)
	}
	if err := gw.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

const testArxivMaxBytes int64 = 100 << 20

func arxivServer(t *testing.T, baseName string, body []byte) (base, session string, client *http.Client) {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Host, "arxiv.org"; got != want {
			t.Errorf("host = %q, want %q", got, want)
		}
		if got, want := r.Method, http.MethodGet; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("User-Agent"), yetwork.UserAgent; got != want {
			t.Errorf("User-Agent = %q, want %q", got, want)
		}
		if !strings.HasPrefix(r.URL.Path, "/e-print/") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if _, err := w.Write(body); err != nil {
			t.Errorf("write body: %v", err)
		}
	}))

	client = srv.Client()
	session = testArtifactSession(t, baseName)
	return filepath.Join(security.DownloadsDir, session), session, client
}

func arxivTestClient(transportClient *http.Client) *http.Client {
	client := NewArxivHTTPClient()
	client.Transport = transportClient.Transport
	return client
}

func runArxivTest(t *testing.T, session, id string, client *http.Client, maxBytes int64) Result {
	t.Helper()
	return ArxivTool(session, noLimit(), arxivTestClient(client), maxBytes).Run(testContext(t), mustJSON(t, arxivInput{ID: id}))
}

func TestArxivFactoryBlocksRedirectTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var targetRequests atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == "arxiv.org" {
				http.Redirect(w, r, "https://notarxiv.org/source", http.StatusFound)
				return
			}
			targetRequests.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		res := runArxivTest(t, testArtifactSession(t, "arxiv-factory"), "2402.01011", srv.Client(), testArxivMaxBytes)
		if !errors.Is(res.Error, errRedirectNotInAllowlist) {
			t.Errorf("got %v, want %v", res.Error, errRedirectNotInAllowlist)
		}
		if got, want := targetRequests.Load(), int32(0); got != want {
			t.Errorf("target requests = %d, want %d", got, want)
		}
	})
}
