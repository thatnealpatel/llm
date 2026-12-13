package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/security"
)

func TestArxivPlainTex(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const baseName = "arxiv-plain"
		body := []byte(`\documentclass{article}`)
		base, session, client := arxivServer(t, baseName, body)

		res := runArxivTest(t, session, "2402.01011", client, testArxivMaxBytes)
		if res.Error != nil {
			t.Fatalf("unexpected error: %v", res.Error)
		}
		dir := filepath.Join(base, "arXiv-2402-01011")
		got, err := os.ReadFile(filepath.Join(dir, "paper.tex"))
		if err != nil {
			t.Fatalf("read paper.tex: %v", err)
		}
		if !bytes.Equal(got, body) {
			t.Errorf("paper.tex = %q, want %q", got, body)
		}
		if !strings.Contains(res.Output, dir) {
			t.Errorf("output %q, want it to mention %q", res.Output, dir)
		}
		logBytes, err := os.ReadFile(filepath.Join(security.SessionOutDir, "arxiv.jsonl"))
		if err != nil {
			t.Fatalf("read arxiv log: %v", err)
		}
		var rec arxivRecord
		if err := json.Unmarshal(bytes.TrimSpace(logBytes), &rec); err != nil {
			t.Fatalf("decode arxiv log: %v", err)
		}
		sum := sha256.Sum256([]byte("2402.01011"))
		if got, want := rec.Hash, hex.EncodeToString(sum[:]); got != want {
			t.Errorf("hash = %q, want %q", got, want)
		}
		if got, want := rec.ID, "2402.01011"; got != want {
			t.Errorf("id = %q, want %q", got, want)
		}
		if got, want := rec.Dir, dir; got != want {
			t.Errorf("dir = %q, want %q", got, want)
		}

	})
}

func TestArxivGzipSingleTex(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			baseName = "arxiv-gz"
			content  = `\section{Intro}`
		)
		base, session, client := arxivServer(t, baseName, makeGzipTex(content))

		res := runArxivTest(t, session, "2402.01011", client, testArxivMaxBytes)
		if res.Error != nil {
			t.Fatalf("unexpected error: %v", res.Error)
		}
		got, err := os.ReadFile(filepath.Join(base, "arXiv-2402-01011", "paper.tex"))
		if err != nil {
			t.Fatalf("read paper.tex: %v", err)
		}
		if got, want := string(got), content; got != want {
			t.Errorf("paper.tex = %q, want %q", got, want)
		}
	})
}

func TestArxivTarGzOnlyTexExtracted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const baseName = "arxiv-tar"
		base, session, client := arxivServer(t, baseName, makeTarGz(map[string]string{
			"main.tex":  `\documentclass{article}`,
			"intro.tex": `\section{Intro}`,
			"fig.png":   "not tex",
			"refs.bib":  "@article{x}",
		}))

		res := runArxivTest(t, session, "2402.01011", client, testArxivMaxBytes)
		if res.Error != nil {
			t.Fatalf("unexpected error: %v", res.Error)
		}
		dir := filepath.Join(base, "arXiv-2402-01011")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir: %v", err)
		}
		got := map[string]bool{}
		for _, e := range entries {
			got[e.Name()] = true
		}
		if len(got) != 2 || !got["main.tex"] || !got["intro.tex"] {
			t.Errorf("extracted %v, want only main.tex and intro.tex", got)
		}
	})
}

func TestArxivPDFOnlyHintNoFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const baseName = "arxiv-pdf"
		base, session, client := arxivServer(t, baseName, []byte("%PDF-1.7\nbinary"))

		res := runArxivTest(t, session, "2402.01011", client, testArxivMaxBytes)
		if res.Error != nil {
			t.Fatalf("unexpected error: %v", res.Error)
		}
		if !strings.Contains(res.Output, "pdftotext") {
			t.Errorf("output %q, want a pdftotext hint", res.Output)
		}
		if _, err := os.Stat(filepath.Join(base, "arXiv-2402-01011")); !os.IsNotExist(err) {
			t.Errorf("PDF-only fetch wrote a dir; stat err = %v, want not-exist", err)
		}
	})
}

func TestArxivTarTraversalBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const baseName = "arxiv-evil"
		base, session, client := arxivServer(t, baseName, makeTarGz(map[string]string{
			"../../escape.tex": `\evil`,
		}))

		res := runArxivTest(t, session, "2402.01011", client, testArxivMaxBytes)
		if res.Error == nil {
			t.Fatalf("got nil error, want a traversal refusal")
		}
		if !errors.Is(res.Error, errTarPathEscapes) {
			t.Errorf("got %v, want %v", res.Error, errTarPathEscapes)
		}
		if _, err := os.Stat(filepath.Join(base, "escape.tex")); !os.IsNotExist(err) {
			t.Errorf("traversal wrote a file outside the dir; stat err = %v, want not-exist", err)
		}
	})
}

func TestArxivTarNoTexHint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const baseName = "arxiv-notex"
		base, session, client := arxivServer(t, baseName, makeTarGz(map[string]string{
			"fig.png":  "binary",
			"refs.bib": "@article{x}",
		}))

		res := runArxivTest(t, session, "2402.01011", client, testArxivMaxBytes)
		if res.Error != nil {
			t.Fatalf("unexpected error: %v", res.Error)
		}
		if !strings.Contains(res.Output, "no .tex") {
			t.Errorf("output %q, want a no-.tex hint", res.Output)
		}
		entries, err := os.ReadDir(filepath.Join(base, "arXiv-2402-01011"))
		if err != nil {
			t.Fatalf("read dir: %v", err)
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tex") {
				t.Errorf("unexpected .tex file %q", e.Name())
			}
		}
	})
}

func TestArxivHTTP404(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := testArtifactSession(t, "arxiv-404")
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "no such paper", http.StatusNotFound)
		}))

		client := srv.Client()

		res := runArxivTest(t, session, "2402.01011", client, testArxivMaxBytes)
		if res.Error == nil {
			t.Fatalf("got nil error, want a 404 error")
		}
		var he *httpStatusError
		if !errors.As(res.Error, &he) {
			t.Fatalf("errors.As: want *httpStatusError, got %T", res.Error)
		}
		if got, want := he.StatusCode, http.StatusNotFound; got != want {
			t.Errorf("StatusCode = %d, want %d", got, want)
		}
	})
}

func TestArxivSizeCapEnforced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const baseName = "arxiv-cap"
		_, session, client := arxivServer(t, baseName, bytes.Repeat([]byte("x"), 4096))

		res := runArxivTest(t, session, "2402.01011", client, 1024)
		if res.Error == nil {
			t.Fatalf("got nil error, want a size-cap refusal")
		}
		if !errors.Is(res.Error, errFetchExceedsCeiling) {
			t.Errorf("got %v, want %v", res.Error, errFetchExceedsCeiling)
		}
	})
}

func TestArxivRejectsBadInput(t *testing.T) {
	session := testArtifactSession(t, "arxiv-bad")
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request to %s", r.URL) }))
	client := srv.Client()
	for _, test := range []struct {
		name string
		id   string
	}{
		{name: "Empty", id: ""},
		{name: "Malformed", id: "not-an-id"},
		{name: "ForeignURL", id: "https://example.com/x.pdf"},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := runArxivTest(t, session, test.id, client, testArxivMaxBytes)
			if res.Error == nil {
				t.Errorf("id %q: got nil error, want rejection", test.id)
			}
		})
	}
}

func TestArxivRedirectSubdomainAllowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Host {
			case "arxiv.org":
				http.Redirect(w, r, "https://EXPORT.ARXIV.ORG/source/2402.01011", http.StatusFound)
			case "EXPORT.ARXIV.ORG":
				if _, err := w.Write([]byte(`\documentclass{article}`)); err != nil {
					t.Errorf("write body: %v", err)
				}
			default:
				t.Errorf("got host %q, want arxiv host", r.Host)
			}
		}))
		res := runArxivTest(t, testArtifactSession(t, "arxiv-subdomain"), "2402.01011", srv.Client(), testArxivMaxBytes)
		if res.Error != nil {
			t.Fatalf("arxiv: %v", res.Error)
		}
	})
}

func TestArxivReadFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "10")
			if _, err := w.Write([]byte("short")); err != nil {
				t.Errorf("write body: %v", err)
			}
		}))
		res := runArxivTest(t, testArtifactSession(t, "arxiv-read-failure"), "2402.01011", srv.Client(), testArxivMaxBytes)
		if !errors.Is(res.Error, io.ErrUnexpectedEOF) {
			t.Errorf("got %v, want %v", res.Error, io.ErrUnexpectedEOF)
		}
	})
}

func TestArxivCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cancel(); <-r.Context().Done() }))
		res := ArxivTool(testArtifactSession(t, "arxiv-cancel"), noLimit(), srv.Client(), testArxivMaxBytes).Run(ctx, mustJSON(t, arxivInput{ID: "2402.01011"}))
		if !errors.Is(res.Error, context.Canceled) {
			t.Errorf("got %v, want %v", res.Error, context.Canceled)
		}
	})
}

func TestArxivGzipSizeCapEnforced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, session, client := arxivServer(t, "arxiv-gzip-cap", makeGzipTex(strings.Repeat("x", 4096)))
		res := runArxivTest(t, session, "2402.01011", client, 1024)
		if !errors.Is(res.Error, errFetchExceedsCeiling) {
			t.Errorf("got %v, want %v", res.Error, errFetchExceedsCeiling)
		}
	})
}

func TestArxivInvalidGzip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, session, client := arxivServer(t, "arxiv-invalid-gzip", []byte{0x1f, 0x8b})
		res := runArxivTest(t, session, "2402.01011", client, testArxivMaxBytes)
		if !errors.Is(res.Error, io.ErrUnexpectedEOF) {
			t.Errorf("got %v, want %v", res.Error, io.ErrUnexpectedEOF)
		}
	})
}
