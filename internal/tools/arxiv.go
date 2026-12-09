package tools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"patel.codes/llm/internal/ratelimit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
)

var errTarPathEscapes = errors.New("tar entry escapes output directory")

const (
	ArxivName        = "tool_arxiv"
	arxivDescription = `Fetch and extract LaTeX source from arXiv.`
)

var arxivSchema = Parameters{
	Properties: map[string]Property{
		"id": {Type: "string", Description: "arXiv identifier: a bare id (2301.12345, hep-th/9905111), an arXiv: prefixed id, or an arxiv.org abs/pdf/e-print URL. Version suffixes (v2) are honored."},
	},
	Required: []string{"id"},
}

// NewArxivHTTPClient builds an
// SSRF-guarded client restricted to
// arxiv.org redirects.
func NewArxivHTTPClient() *http.Client {
	client := NewFetchHTTPClient()
	client.CheckRedirect = fetchRedirectPolicy{"arxiv.org"}.check
	return client
}

// ArxivTool returns the arXiv LaTeX fetcher. It calls arxiv.org directly (no
// proxy) and writes under `/tmp/yah/dl/<sessionID>/arXiv-<id>/`, outside
// `~/.yah` so the harness can read the extracted `.tex`. Production callers
// must supply a client from NewArxivHTTPClient for SSRF protection and the
// redirect allowlist. The client is used unchanged; configure it before
// handing it off.
func ArxivTool(sessionID string, lim *ratelimit.Limiter, httpClient *http.Client, maxBytes int64) *Function {
	return NewFunction(&Definition{
		Name:        ArxivName,
		Description: arxivDescription,
		Schema:      arxivSchema,
		Background:  true,
		Verb:        "arxiv",
		Formatter:   arxivFormatter{},
	}, func(ctx context.Context, input jsontext.Value) Result {
		return runArxiv(ctx, input, sessionID, lim, httpClient, maxBytes)
	})
}

type arxivInput struct {
	ID string `json:"id"`
}

const arxivEprintURL = "https://arxiv.org/e-print/"

func runArxiv(ctx context.Context, input jsontext.Value, sessionID string, lim *ratelimit.Limiter, client *http.Client, maxBytes int64) Result {
	in, err := Unmarshal[arxivInput](arxivSchema, input)
	if err != nil {
		return Result{Error: fmt.Errorf("invalid arxiv input: %w", err)}
	}
	id, ok := parseArXivID(in.ID)
	if !ok {
		return Result{Error: fmt.Errorf("arxiv: %q is not a recognizable arXiv id or URL", in.ID)}
	}
	if err := lim.Wait(ctx); err != nil {
		return Result{Error: fmt.Errorf("arxiv: %w", err)}
	}

	gctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(gctx, http.MethodGet, arxivEprintURL+id, nil)
	if err != nil {
		return Result{Error: fmt.Errorf("arxiv: build request: %w", err)}
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Error: fmt.Errorf("arxiv: %w", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Result{Error: fmt.Errorf("arxiv: %w for %s — %s", &httpStatusError{resp.StatusCode}, id, statusTip(resp.StatusCode))}
	}

	// Read one byte past the ceiling so an oversized body without
	// a declared Content-Length is still caught. The whole archive
	// is held in memory to do magic-byte classification and
	// gzip/tar extraction.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return Result{Error: fmt.Errorf("arxiv: read body: %w", err)}
	}
	if int64(len(data)) > maxBytes {
		return Result{Error: fmt.Errorf("arxiv: refusing %s: body %w (%d bytes)", id, errFetchExceedsCeiling, maxBytes)}
	}

	// PDF-only papers carry no .tex, so nothing
	// is written; the model is told to fall
	// back to tool_fetch + pdftotext.
	if bytes.HasPrefix(data, []byte("%PDF")) {
		out := fmt.Sprintf("arXiv:%s has no .tex source (PDF-only).\n"+
			"Fetch it with tool_fetch (https://arxiv.org/pdf/%s) and convert with pdftotext.", id, id)
		if err := appendArxivLog(id, ""); err != nil {
			return Result{Error: fmt.Errorf("arxiv: %w", err)}
		}
		return Result{Output: out}
	}

	outdir, err := arxivOutDir(sessionID, id)
	if err != nil {
		return Result{Error: err}
	}

	var files []string
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		files, err = handleArxivGzip(data, outdir, maxBytes)
	} else {
		files, err = writeArxivTex(outdir, "paper.tex", data)
	}
	if err != nil {
		return Result{Error: fmt.Errorf("arxiv: %w", err)}
	}
	if err := appendArxivLog(id, outdir); err != nil {
		return Result{Error: fmt.Errorf("arxiv: %w", err)}
	}

	if len(files) == 0 {
		return Result{Output: fmt.Sprintf("arXiv:%s e-print carried no .tex files; nothing to extract.\n"+
			"Fetch the PDF with tool_fetch (https://arxiv.org/pdf/%s) and convert with pdftotext.", id, id)}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "fetched arXiv:%s\nsaved %d .tex file(s) under %s:", id, len(files), outdir)
	for _, f := range files {
		fmt.Fprintf(&b, "\n  %s", f)
	}
	return Result{Output: b.String()}
}

func arxivOutDir(sessionID, id string) (string, error) {
	root := filepath.Join(security.DownloadsDir, sessionID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("arxiv: mkdir %q: %w", root, err)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("arxiv: resolve %q: %w", root, err)
	}
	if insideYahDir(real) {
		return "", fmt.Errorf("arxiv: refusing %q: resolves to %q inside ~/.yah", root, real)
	}
	outdir := filepath.Join(root, arxivDir(id))
	if err := os.MkdirAll(outdir, 0o755); err != nil {
		return "", fmt.Errorf("arxiv: mkdir %q: %w", outdir, err)
	}
	return outdir, nil
}

func handleArxivGzip(body []byte, outdir string, maxBytes int64) ([]string, error) {
	gr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	hdr, terr := tr.Next()
	if terr != nil {
		// Not a tar — a single gzipped .tex file.
		gr2, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		defer gr2.Close()
		dec, err := io.ReadAll(io.LimitReader(gr2, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(dec)) > maxBytes {
			return nil, fmt.Errorf("decompressed body %w (%d bytes)", errFetchExceedsCeiling, maxBytes)
		}
		return writeArxivTex(outdir, "paper.tex", dec)
	}

	var files []string
	for ; err == nil; hdr, err = tr.Next() {
		if !strings.HasSuffix(hdr.Name, ".tex") {
			continue
		}
		dst := filepath.Join(outdir, hdr.Name)
		if rel, err := filepath.Rel(outdir, dst); err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("%w: %s", errTarPathEscapes, hdr.Name)
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("tar entry %s %w (%d bytes)", hdr.Name, errFetchExceedsCeiling, maxBytes)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return nil, err
		}
		files = append(files, hdr.Name)
	}
	if err != io.EOF {
		return nil, err
	}
	return files, nil
}

func writeArxivTex(outdir, name string, data []byte) ([]string, error) {
	if err := os.WriteFile(filepath.Join(outdir, name), data, 0o644); err != nil {
		return nil, err
	}
	return []string{name}, nil
}

func parseArXivID(s string) (string, bool) {
	id := s
	for _, prefix := range []string{
		"https://arxiv.org/abs/",
		"https://arxiv.org/pdf/",
		"https://arxiv.org/e-print/",
		"http://arxiv.org/abs/",
		"http://arxiv.org/pdf/",
		"http://arxiv.org/e-print/",
	} {
		if after, ok := strings.CutPrefix(id, prefix); ok {
			id = normalizeArXivID(after)
			break
		}
	}
	if after, ok := strings.CutPrefix(id, "arXiv:"); ok {
		id = after
	}

	bare, _ := stripVersion(id)
	// New-style: YYMM.NNNNN[vN].
	if len(bare) >= 9 && bare[4] == '.' && isDigits(bare[:4]) && isDigits(bare[5:]) {
		return id, true
	}
	// Old-style: subject/NNNNNNN[vN] (alpha subject, exactly 7 digits).
	if i := strings.IndexByte(bare, '/'); i > 0 && i < len(bare)-1 && isAlpha(bare[:i]) && len(bare[i+1:]) == 7 && isDigits(bare[i+1:]) {
		return id, true
	}
	return "", false
}

func isDigits(s string) bool {
	return len(s) > 0 && !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsDigit(r) })
}

func isAlpha(s string) bool {
	return len(s) > 0 && !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && r != '-' })
}

func normalizeArXivID(id string) string {
	return strings.TrimSuffix(id, ".pdf")
}

func stripVersion(id string) (bare, version string) {
	if i := strings.LastIndex(id, "v"); i > 0 && isDigits(id[i+1:]) {
		return id[:i], id[i:]
	}
	return id, ""
}

func arxivDir(id string) string {
	bare, ver := stripVersion(id)
	name := "arXiv-" + strings.NewReplacer(".", "-", "/", "-").Replace(bare)
	if ver != "" {
		name += "-" + ver
	}
	return name
}

type arxivRecord struct {
	Hash string `json:"hash"`
	ID   string `json:"id"`
	Dir  string `json:"dir"`
}

func appendArxivLog(id, dir string) error {
	sum := sha256.Sum256([]byte(id))
	rec := arxivRecord{
		Hash: hex.EncodeToString(sum[:]),
		ID:   id,
		Dir:  dir,
	}
	line, _ := json.Marshal(rec)
	path := filepath.Join(security.SessionOutDir, "arxiv.jsonl")
	return store.AppendFile(path, append(line, '\n'))
}
