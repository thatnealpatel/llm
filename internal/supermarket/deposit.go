package supermarket

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/security"
	sessionstore "patel.codes/llm/internal/store"
)

const (
	defaultRecordLimit = 50
	maxRecordLimit     = 500
	defaultRecordBytes = 64 << 10
	maxRecordBytes     = 256 << 10
	maxManifestBytes   = 8 << 20
)

type recordsPage struct {
	Records []jsontext.Value `json:"records"`
	NextSeq uint64           `json:"next_seq"`
	Done    bool             `json:"done"`
}

func queryLimit(r *http.Request, name string, fallback, max int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, fmt.Errorf("invalid %s %q", name, raw)
	}
	return n, nil
}

// Archive expansion is intentionally not hardened
// against resource exhaustion on the trusted
// supermarket. See the maintainer's disposition:
// https://github.com/thatnealpatel/yah/issues/1495#issuecomment-6905476184
func inspectDebugArchive(name string) (_ *debugDeposit, err error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, gz.Close()) }()
	tr := tar.NewReader(gz)
	archive := new(debugDeposit)
	var (
		manifest *debug.Manifest
		files    []debug.ManifestFile
	)
	seen := make(map[string]bool)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name := header.Name
		if header.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		if !fs.ValidPath(name) || seen[name] {
			return nil, fmt.Errorf("invalid or duplicate corpus path %q", name)
		}
		seen[name] = true
		if name != "MANIFEST.json" && name != "session" && name != "downloads" &&
			!strings.HasPrefix(name, "session/") && !strings.HasPrefix(name, "downloads/") {
			return nil, fmt.Errorf("unsupported corpus path %q", name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if name == "MANIFEST.json" || name == "session/main.jsonl" {
				return nil, fmt.Errorf("%q is not a regular file", name)
			}
			continue
		case tar.TypeReg:
			if name == "session" || name == "downloads" {
				return nil, fmt.Errorf("corpus root %q is not a directory", name)
			}
		default:
			return nil, fmt.Errorf("unsupported corpus entry %q", name)
		}
		if name == "MANIFEST.json" {
			body, err := io.ReadAll(io.LimitReader(tr, maxManifestBytes+1))
			if err != nil {
				return nil, err
			}
			if len(body) > maxManifestBytes {
				return nil, fmt.Errorf("manifest exceeds limit")
			}
			manifest = new(debug.Manifest)
			if err := json.Unmarshal(body, manifest); err != nil {
				return nil, err
			}
			continue
		}
		digest := sha256.New()
		content := io.TeeReader(tr, digest)
		if name == "session/main.jsonl" {
			archive.MainSeq, err = highestSequence(content)
			if err != nil {
				return nil, fmt.Errorf("main journal: %w", err)
			}
		} else if _, err := io.Copy(io.Discard, content); err != nil {
			return nil, err
		}
		files = append(files, debug.ManifestFile{
			Path:   name,
			Size:   header.Size,
			SHA256: hex.EncodeToString(digest.Sum(nil)),
		})
		if strings.HasPrefix(name, "session/agents/") {
			archive.UncompressedAgentFileBytes += header.Size
		}
	}
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return nil, err
	}
	if !seen["session/main.jsonl"] || manifest == nil || manifest.Format != "yanalyze-manifest" || manifest.Version != 1 {
		return nil, fmt.Errorf("missing main journal or unsupported manifest")
	}
	sortFiles := func(a, b debug.ManifestFile) int { return strings.Compare(a.Path, b.Path) }
	slices.SortFunc(files, sortFiles)
	slices.SortFunc(manifest.Files, sortFiles)
	if !slices.Equal(files, manifest.Files) {
		return nil, fmt.Errorf("manifest does not match corpus files")
	}
	checksum, err := debug.ManifestChecksum(files)
	if err != nil {
		return nil, err
	}
	archive.Checksum = hex.EncodeToString(checksum[:])
	return archive, nil
}

var errDebugSuperseded = errors.New("supermarket: debug deposit was superseded")

type debugDeposit struct {
	SessionID        string `json:"session_id"`
	Seq              uint64 `json:"seq"`
	Checksum         string `json:"checksum"`
	UploadedAtMillis int64  `json:"uploaded_at_millis"` // milliseconds since the Unix epoch
	MainSeq          uint64 `json:"main_seq"`
	// Sum of uncompressed sizes of regular files under session/agents/.
	UncompressedAgentFileBytes int64 `json:"uncompressed_agent_file_bytes"`
}

func (s *Store) debugDir() string {
	return filepath.Join(s.root, "debug", "untrusted")
}

func (s *Store) depositsPath() string {
	return filepath.Join(s.debugDir(), "deposits.jsonl")
}

func (s *Store) openDeposits() error {
	if err := os.MkdirAll(s.debugDir(), 0o700); err != nil {
		return fmt.Errorf("supermarket: create debug directory: %w", err)
	}
	s.debugCurrent = make(map[string]debugDeposit)
	file, err := os.Open(s.depositsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("supermarket: open deposits log: %w", err)
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return nil
		}
		if err != nil {
			return fmt.Errorf("supermarket: read deposits log after sequence %d: %w", s.debugSeq, err)
		}
		var record debugDeposit
		if err := json.Unmarshal(line, &record); err != nil {
			return fmt.Errorf("supermarket: decode deposits log after sequence %d: %w", s.debugSeq, err)
		}
		s.debugCurrent[record.SessionID] = record
		s.debugSeq = record.Seq
	}
}

// PublishDebug stores the first snapshot for a session. Snapshots can arrive
// out of order, so a different snapshot replaces the current one only if
// the main journal sequence increases or, at the same sequence, the total
// uncompressed size of the agent files increases. Identical uploads keep the
// current publication sequence.
func (s *Store) PublishDebug(ctx context.Context, id string, r io.Reader, maxBytes int64) error {
	if err := sessionstore.ValidateSessionID(id); err != nil {
		return fmt.Errorf("supermarket: invalid debug ID: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.active.Load() == nil {
		return ErrStoreClosed
	}
	dir := s.debugDir()
	staging, err := os.CreateTemp(dir, ".upload-"+id+"-")
	if err != nil {
		return fmt.Errorf("supermarket: create debug staging: %w", err)
	}
	stagePath := staging.Name()
	defer os.Remove(stagePath)
	defer staging.Close()
	n, err := io.CopyN(staging, r, maxBytes+1)
	if n > maxBytes {
		return ErrDebugTooLarge
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("supermarket: write debug archive: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	incoming, err := inspectDebugArchive(stagePath)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDebug, err)
	}

	// Serialize archive replacement,
	// sequence assignment, and indexing.
	s.debugMu.Lock()
	defer s.debugMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.active.Load() == nil {
		return ErrStoreClosed
	}
	current, exists := s.debugCurrent[id]
	switch {
	case !exists:
	case incoming.Checksum == current.Checksum:
		return nil
	case incoming.MainSeq > current.MainSeq:
	// Agent files can grow without advancing the main journal (#1492).
	case incoming.MainSeq == current.MainSeq && incoming.UncompressedAgentFileBytes > current.UncompressedAgentFileBytes:
	default:
		return ErrDebugConflict
	}
	incoming.SessionID = id
	incoming.Seq = s.debugSeq + 1
	incoming.UploadedAtMillis = time.Now().UnixMilli()
	data, err := json.Marshal(incoming)
	if err != nil {
		return err
	}
	if err := staging.Close(); err != nil {
		return fmt.Errorf("supermarket: close debug archive: %w", err)
	}
	log, err := os.OpenFile(s.depositsPath(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("supermarket: open deposits log: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, log.Close())
	}
	if err := os.Rename(stagePath, filepath.Join(dir, id+".tar.gz")); err != nil {
		return errors.Join(fmt.Errorf("supermarket: publish debug archive: %w", err), log.Close())
	}
	// An interruption between replacement
	// and append needs manual repair.
	s.debugSeq = incoming.Seq
	_, err = log.Write(append(data, '\n'))
	if err := errors.Join(err, log.Close()); err != nil {
		// Never use the previous publication's
		// pin for the replaced bytes.
		delete(s.debugCurrent, id)
		return fmt.Errorf("supermarket: append deposits log after replacing %q: %w", id, err)
	}
	s.debugCurrent[id] = *incoming
	return nil
}

func (s *Store) OpenDebug(id string) (*os.File, error) {
	if err := sessionstore.ValidateSessionID(id); err != nil {
		return nil, fmt.Errorf("supermarket: invalid debug ID: %w", err)
	}
	file, _, err := s.openDebug(id, 0)
	return file, err
}

func (s *Store) openDebug(id string, seq uint64) (*os.File, debugDeposit, error) {
	s.debugMu.Lock()
	defer s.debugMu.Unlock()
	if s.active.Load() == nil {
		return nil, debugDeposit{}, ErrStoreClosed
	}
	current, ok := s.debugCurrent[id]
	if !ok || seq > current.Seq {
		return nil, debugDeposit{}, os.ErrNotExist
	}
	if seq != 0 && seq < current.Seq {
		return nil, debugDeposit{}, errDebugSuperseded
	}
	file, err := os.Open(filepath.Join(s.debugDir(), id+".tar.gz"))
	return file, current, err
}

func (s *Store) listDebug(after uint64, limit int) ([]debugDeposit, error) {
	s.debugMu.Lock()
	if s.active.Load() == nil {
		s.debugMu.Unlock()
		return nil, ErrStoreClosed
	}
	page := make([]debugDeposit, 0, min(limit, len(s.debugCurrent)))
	for _, current := range s.debugCurrent {
		if current.Seq > after {
			page = append(page, current)
		}
	}
	s.debugMu.Unlock()
	slices.SortFunc(page, func(a, b debugDeposit) int { return cmp.Compare(a.Seq, b.Seq) })
	return page[:min(limit, len(page))], nil
}

func highestSequence(r io.Reader) (uint64, error) {
	reader := bufio.NewReader(r)
	var highest uint64
	for first := true; ; first = false {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return highest, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		var head struct {
			Seq *uint64 `json:"seq"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			return 0, err
		}
		if head.Seq == nil {
			if first {
				continue
			}
			return 0, fmt.Errorf("missing record seq")
		}
		highest = max(highest, *head.Seq)
	}
}

func (h *handlers) routeDeposits(mux *http.ServeMux) {
	mux.HandleFunc("POST /debug/{archive}", h.serveDebug)
	mux.HandleFunc("GET /debug/{archive}", h.serveDebug)
	mux.HandleFunc("GET /debug/sessions", h.serveDebugSessions)
	mux.HandleFunc("GET /debug/{id}/manifest", h.serveManifest)
	mux.HandleFunc("GET /debug/{id}/records", h.serveRecords)
}

func (h *handlers) serveDebug(w http.ResponseWriter, r *http.Request) {
	id, ok := strings.CutSuffix(r.PathValue("archive"), ".tar.gz")
	if !ok || sessionstore.ValidateSessionID(id) != nil {
		http.Error(w, "invalid debug archive", http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodPost {
		h.serveDebugDownload(w, r, id)
		return
	}
	if err := h.publishDebugRequest(r, id); err != nil {
		switch {
		case errors.Is(err, ErrDebugTooLarge):
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		case errors.Is(err, ErrInvalidDebug):
			http.Error(w, "invalid debug corpus", http.StatusBadRequest)
		case errors.Is(err, ErrDebugConflict):
			http.Error(w, "debug corpus does not advance stored evidence", http.StatusConflict)
		case r.Context().Err() != nil:
			http.Error(w, "debug upload canceled", http.StatusServiceUnavailable)
		default:
			h.logger.Error("publish debug archive", "id", id, "err", err)
			http.Error(w, "publish failed", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handlers) publishDebugRequest(r *http.Request, id string) error {
	ctx := r.Context()
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case h.debug <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-h.debug }()
	return h.store.PublishDebug(ctx, id, r.Body, h.maxDebugBody)
}

func (h *handlers) serveDebugDownload(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid archive query", http.StatusBadRequest)
		return
	}
	var seq uint64
	if values := query["seq"]; len(values) != 0 {
		seq, err = strconv.ParseUint(values[0], 10, 64)
		if len(values) != 1 || err != nil || seq == 0 {
			http.Error(w, "invalid publication sequence", http.StatusBadRequest)
			return
		}
	}
	file, deposit, err := h.store.openDebug(id, seq)
	if err != nil {
		switch {
		case errors.Is(err, errDebugSuperseded):
			http.Error(w, "debug deposit was superseded", http.StatusConflict)
		case errors.Is(err, os.ErrNotExist):
			http.NotFound(w, r)
		default:
			h.logger.Error("open debug archive", "id", id, "err", err)
			http.Error(w, "open debug archive failed", http.StatusInternalServerError)
		}
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		h.logger.Error("stat debug archive", "id", id, "err", err)
		http.Error(w, "read debug archive failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("ETag", strconv.Quote(deposit.Checksum))
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, file); err != nil {
			h.logger.Debug("serve debug archive", "id", id, "err", err)
		}
	}
}

func (h *handlers) serveDebugSessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid listing query", http.StatusBadRequest)
		return
	}
	var after uint64
	if values := query["after"]; len(values) != 0 {
		after, err = strconv.ParseUint(values[0], 10, 64)
		if len(values) != 1 || err != nil {
			http.Error(w, "invalid publication cursor", http.StatusBadRequest)
			return
		}
	}
	limit, err := queryLimit(r, "limit", 100, 1000)
	if err != nil {
		http.Error(w, "invalid limit", http.StatusBadRequest)
		return
	}
	page, err := h.store.listDebug(after, limit)
	if err != nil {
		h.logger.Error("list debug sessions", "err", err)
		http.Error(w, "list debug sessions failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.MarshalWrite(w, page); err != nil {
		h.logger.Debug("serve debug sessions", "err", err)
	}
}

func (h *handlers) serveManifest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := sessionstore.ValidateSessionID(id); err != nil {
		http.Error(w, "invalid session id", http.StatusBadRequest)
		return
	}
	h.withDeposit(w, r, id, "MANIFEST.json", func(entry io.Reader) {
		body, err := security.ReadAllLimited(entry, maxManifestBytes)
		if err != nil {
			h.logger.Error("read manifest", "id", id, "err", err)
			http.Error(w, "read manifest failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(body); err != nil {
			h.logger.Debug("serve manifest", "id", id, "err", err)
		}
	})
}

func (h *handlers) serveRecords(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := sessionstore.ValidateSessionID(id); err != nil {
		http.Error(w, "invalid session id", http.StatusBadRequest)
		return
	}
	query := r.URL.Query()
	name := query.Get("path")
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "..") || !strings.HasSuffix(name, ".jsonl") {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	var afterSeq uint64
	if raw := query.Get("after_seq"); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			http.Error(w, "invalid after_seq", http.StatusBadRequest)
			return
		}
		afterSeq = parsed
	}
	limit, err := queryLimit(r, "limit", defaultRecordLimit, maxRecordLimit)
	if err != nil {
		http.Error(w, "invalid limit", http.StatusBadRequest)
		return
	}
	maxBytes, err := queryLimit(r, "max_bytes", defaultRecordBytes, maxRecordBytes)
	if err != nil {
		http.Error(w, "invalid max_bytes", http.StatusBadRequest)
		return
	}
	h.withDeposit(w, r, id, name, func(entry io.Reader) {
		page, err := pageRecords(entry, afterSeq, limit, maxBytes)
		if err != nil {
			h.logger.Error("page records", "id", id, "path", name, "err", err)
			http.Error(w, "read records failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.MarshalWrite(w, page); err != nil {
			h.logger.Debug("serve records", "id", id, "err", err)
		}
	})
}

func (h *handlers) withDeposit(w http.ResponseWriter, r *http.Request, id, name string, serve func(io.Reader)) {
	select {
	case h.debug <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-h.debug }()
	file, err := h.store.OpenDebug(id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("open deposit", "id", id, "err", err)
		http.Error(w, "open deposit failed", http.StatusInternalServerError)
		return
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		h.logger.Error("decompress deposit", "id", id, "err", err)
		http.Error(w, "read deposit failed", http.StatusInternalServerError)
		return
	}
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			h.logger.Error("read deposit", "id", id, "err", err)
			http.Error(w, "read deposit failed", http.StatusInternalServerError)
			return
		}
		if header.Typeflag == tar.TypeReg && header.Name == name {
			serve(tr)
			return
		}
	}
}

func pageRecords(entry io.Reader, afterSeq uint64, limit, maxBytes int) (*recordsPage, error) {
	page := &recordsPage{Records: make([]jsontext.Value, 0, limit), NextSeq: afterSeq}
	reader := bufio.NewReader(entry)
	var total int
	for first := true; ; first = false {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(bytes.TrimSpace(line)) == 0 {
			page.Done = true
			return page, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		line = bytes.TrimRight(line, "\r\n")
		var head struct {
			Seq *uint64 `json:"seq"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			return nil, fmt.Errorf("record after seq %d: %w", page.NextSeq, err)
		}
		if head.Seq == nil {
			if first {
				continue
			}
			return nil, fmt.Errorf("record after seq %d: missing seq", page.NextSeq)
		}
		seq := *head.Seq
		if seq <= afterSeq {
			continue
		}
		if len(page.Records) == limit {
			return page, nil
		}
		if len(line) > maxBytes {
			line = fmt.Appendf(nil, `{"seq":%d,"omitted_bytes":%d}`, seq, len(line))
		}
		if len(page.Records) > 0 && total+len(line) > maxBytes {
			return page, nil
		}
		page.Records = append(page.Records, jsontext.Value(bytes.Clone(line)))
		page.NextSeq = seq
		total += len(line)
	}
}
