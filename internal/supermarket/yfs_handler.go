package supermarket

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tailscale.com/client/tailscale/apitype"

	"patel.codes/llm/internal/gerrit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yfspath"
)

func (a *yfsAuthority) routeYFS(srv *yetwork.YetworkServer, peers yfsWhoIs) {
	srv.TrustedMux.HandleFunc("GET /yfs/v1/policy", a.servePolicy)
	srv.TrustedMux.HandleFunc("POST /yfs/v1/gerrit", a.serveMapping)
	srv.TrustedMux.HandleFunc("DELETE /yfs/v1/gerrit", a.serveUnmapping)
	srv.UntrustedMux.Handle("/yfs/", &yfsHandler{authority: a, peers: peers})
}

func (a *yfsAuthority) servePolicy(w http.ResponseWriter, _ *http.Request) {
	p := a.policy.Load()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, struct {
		Epoch string `json:"epoch"`

		Projects map[string]string `json:"projects"`
	}{a.epoch, p.projects()})
}

func (a *yfsAuthority) serveMapping(w http.ResponseWriter, r *http.Request) {
	body, err := security.ReadAllLimited(r.Body, 8<<10)
	if err != nil {
		http.Error(w, "invalid mapping body", http.StatusBadRequest)
		return
	}
	err = a.appendMapping(strings.TrimSuffix(string(body), "\n"))
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errYFSMapping), errors.Is(err, errYFSMapScope):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, errYFSConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (a *yfsAuthority) serveUnmapping(w http.ResponseWriter, r *http.Request) {
	project, err := a.removeMapping(r.URL.Query().Get("path"))
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, project+"\n")
	case errors.Is(err, errYFSMapping):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, errYFSConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

type yfsWhoIs interface {
	WhoIs(context.Context, string) (*apitype.WhoIsResponse, error)
}

// yfsHandler serves the whole-file
// replica protocol on /yfs/v1/. Bootstrap
// from snapshot: fetch each live path
// at its exact epoch:seq revision,
// remove stale replica-owned files,
// then checkpoint the snapshot cursor.
// Apply changes after that cursor in
// order, including tombstones, before
// checkpointing a complete page. Changes
// list only the newest revision per path.
// A 409 on discovery means bootstrap
// again. Revisions overwritten or deleted
// over seven days ago lose their bytes;
// on a revision 404, rediscover the
// path's newest state.
//
// The server orders changes by commit,
// not by client timestamps. A successful
// PUT or DELETE acknowledges one change,
// not every change through that cursor. A
// lost response does not imply rejection.
// Reconcile before retrying: each retry
// is a new write, which may overwrite a
// later edit or recreate a file.
type yfsHandler struct {
	authority *yfsAuthority
	peers     yfsWhoIs
}

func (h *yfsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	// RemoteAddr is the socket peer, not a
	// forwarding header or client identity.
	peer, err := h.peers.WhoIs(ctx, r.RemoteAddr)
	cancel()
	if err != nil || !security.IsSandbox(peer) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case "/yfs/v1/policy":
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		h.authority.servePolicy(w, r)
	case "/yfs/v1/snapshot", "/yfs/v1/changes":
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		h.discover(w, r)
	case "/yfs/v1/track":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		h.authority.serveTrack(w, r)
	case "/yfs/v1/file":
		host, _, _ := strings.Cut(peer.Node.Name, ".")
		h.file(w, r, host)
	default:
		http.NotFound(w, r)
	}
}

func (a *yfsAuthority) serveTrack(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	name, project := query.Get("path"), query.Get("project")
	if !yfspath.Allows(nil, name, true) {
		http.Error(w, "track path must be under a published YFS root", http.StatusBadRequest)
		return
	}
	if err := security.ValidateAgentProject(project); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !yfspath.Allows(a.policy.Load().managed, name, true) {
		http.Error(w, "track path overlaps a YFS mapping", http.StatusConflict)
		return
	}
	target := defaultGerritTarget().JoinPath("gerrit/a")
	client := gerrit.NewClient(&http.Client{
		Transport:     &gerritHumanTransport{base: http.DefaultTransport},
		CheckRedirect: yetwork.RejectRedirect,
	}, target.String())
	err := client.ImportAgent(r.Context(), project, r.Body)
	if err == nil {
		err = a.appendMapping(name + "\t" + project)
	}
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, gerrit.ErrAgentBundle):
		http.Error(w, gerrit.ErrAgentBundle.Error(), http.StatusBadRequest)
	case errors.Is(err, gerrit.ErrProjectExists), errors.Is(err, errYFSConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		slog.ErrorContext(r.Context(), "YFS track failed", "path", name, "project", project, "err", err)
		http.Error(w, "track failed", http.StatusInternalServerError)
	}
}

func (h *yfsHandler) discover(w http.ResponseWriter, r *http.Request) {
	var after *int64
	limit := 1000
	if r.URL.Path == "/yfs/v1/changes" {
		epoch, raw, ok := strings.Cut(r.URL.Query().Get("after"), ":")
		n, err := strconv.ParseInt(raw, 10, 64)
		if !ok || err != nil || epoch != h.authority.epoch || n < 0 {
			http.Error(w, "snapshot required", http.StatusConflict)
			return
		}
		after = &n
		limit, err = queryLimit(r, "limit", 1000, 1000)
		if err != nil {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
	}
	page, err := h.authority.discover(r.Context(), after, limit)
	if err != nil {
		yfsError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, page)
}

func (h *yfsHandler) file(w http.ResponseWriter, r *http.Request, host string) {
	write := r.Method == http.MethodPut || r.Method == http.MethodDelete
	name := r.URL.Query().Get("path")
	if !h.authority.policy.Load().allows(name, write) {
		http.Error(w, "path forbidden", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodGet:
		epoch, raw, ok := strings.Cut(r.URL.Query().Get("rev"), ":")
		seq, err := strconv.ParseInt(raw, 10, 64)
		if !ok || err != nil || seq < 1 {
			http.Error(w, "revision required", http.StatusBadRequest)
			return
		}
		if epoch != h.authority.epoch {
			http.Error(w, "snapshot required", http.StatusConflict)
			return
		}
		f, entry, err := h.authority.openFile(r.Context(), name, seq)
		if err != nil {
			yfsError(w, err)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(entry.Size, 10))
		w.Header().Set("X-Yfs-Mode", strconv.FormatUint(uint64(entry.Mode), 8))
		_, _ = io.Copy(w, f)
	case http.MethodPut:
		mode, err := strconv.ParseUint(r.URL.Query().Get("mode"), 8, 32)
		if err != nil || mode != 0o644 && mode != 0o755 {
			http.Error(w, "mode must be 0644 or 0755", http.StatusBadRequest)
			return
		}
		object, err := h.authority.stage(r.Body, r.ContentLength)
		if err != nil {
			yfsError(w, err)
			return
		}
		h.accept(w, r, yfsEntry{
			Path: name,
			Size: r.ContentLength,
			Mode: uint32(mode),
		}, object, host)
	case http.MethodDelete:
		h.accept(w, r, yfsEntry{Path: name, Deleted: true}, "", host)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *yfsHandler) accept(w http.ResponseWriter, r *http.Request, entry yfsEntry, object, host string) {
	seq, err := h.authority.accept(r.Context(), entry, object, host)
	if err != nil {
		yfsError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, struct {
		Cursor string `json:"cursor"`
		Seq    int64  `json:"seq"`
	}{Cursor: h.authority.cursor(seq), Seq: seq})
}

func yfsError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, errYFSCursor), errors.Is(err, errYFSConflict):
		status = http.StatusConflict
	case errors.Is(err, errYFSSize), errors.Is(err, io.ErrUnexpectedEOF):
		status = http.StatusBadRequest
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, fs.ErrNotExist):
		status = http.StatusNotFound
	case errors.Is(err, fs.ErrPermission):
		status = http.StatusForbidden
	}
	http.Error(w, http.StatusText(status), status)
}
