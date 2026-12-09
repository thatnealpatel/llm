package supermarket

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"patel.codes/retrieval"
	"patel.codes/llm/internal/security"
)

const (
	WikiSearch  = "search"
	WikiArticle = "article"
	WikiLinks   = "links"
)

const (
	OeisShow   = "show"
	OeisSearch = "search"
	OeisMatch  = "match"
)

const (
	ErdosList   = "list"
	ErdosSearch = "search"
)

type WikiRequest struct {
	Subcommand string `json:"subcommand"`
	Query      string `json:"query"`
}

type OeisRequest struct {
	Subcommand string `json:"subcommand"`
	Query      string `json:"query"`
}

type ErdosRequest struct {
	Subcommand string `json:"subcommand"`
	Query      string `json:"query"`
}

// PluginStatus pairs a plugin's banner
// name with its load or readiness error.
type PluginStatus struct {
	Name string
	Err  error
}

type Stores struct {
	Wiki    *retrieval.Wiki
	WikiErr error

	Oeis    *retrieval.Oeis
	OeisErr error

	Erdos    *retrieval.Erdos
	ErdosErr error
}

func (s *Stores) PluginStatuses() []PluginStatus {
	return []PluginStatus{{"wikipedia", s.WikiErr}, {"oeis", s.OeisErr}, {"erdos", s.ErdosErr}}
}

// NewStores loads local datasets in parallel without downloading missing data;
// load errors degrade to 503.
func NewStores(logger *slog.Logger, wikiMaxResults, oeisSearchCap, erdosMaxMatches int) *Stores {
	s := new(Stores)

	load := func(name string, fn func()) {
		logger.Debug("loading store", "store", name)
		start := time.Now()
		fn()
		logger.Debug("store loaded", "store", name, "elapsed", time.Since(start))
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		load("wiki", func() {
			dir, err := wikiDataDir()
			if err != nil {
				s.WikiErr = err
				return
			}
			s.Wiki, s.WikiErr = retrieval.NewWiki(dir, wikiMaxResults)
		})
		if s.WikiErr != nil {
			logger.Error("wiki store load failed; /wikipedia will degrade", "err", s.WikiErr)
		}
	})
	wg.Go(func() {
		load("oeis", func() {
			dir, err := oeisDataDir()
			if err != nil {
				s.OeisErr = err
				return
			}
			s.Oeis, s.OeisErr = retrieval.NewOeis(dir, oeisSearchCap)
		})
		if s.OeisErr != nil {
			logger.Error("oeis store load failed; /oeis will degrade", "err", s.OeisErr)
		}
	})
	wg.Go(func() {
		load("erdos", func() {
			dir, err := erdosDataDir()
			if err != nil {
				s.ErdosErr = err
				return
			}
			s.Erdos, s.ErdosErr = retrieval.NewErdos(dir, erdosMaxMatches)
		})
		if s.ErdosErr != nil {
			logger.Error("erdos store load failed; /erdos will degrade", "err", s.ErdosErr)
		}
	})
	wg.Wait()
	return s
}

func dataDir(envKey, subdir string) (string, error) {
	if d := os.Getenv(envKey); d != "" {
		return d, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, subdir), nil
}

func wikiDataDir() (string, error)  { return dataDir("WIKI_CACHE_DIR", "wiki") }
func oeisDataDir() (string, error)  { return dataDir("OEIS_CACHE_DIR", "oeis") }
func erdosDataDir() (string, error) { return dataDir("ERDOS_CACHE_DIR", "erdos") }

func ErdosCloneDir() (string, error) {
	dir, err := erdosDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "erdosproblems.git"), nil
}

func OeisCloneDir() (string, error) {
	dir, err := oeisDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "oeisdata.git"), nil
}

// WikiMaxResults reads the
// WIKI_MAX_RESULTS env var, defaulting
// to 100.
func WikiMaxResults() int {
	if s := os.Getenv("WIKI_MAX_RESULTS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return 100
}

func (h *handlers) handleWikipedia(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), security.DocTimeout)
	defer cancel()
	req = req.WithContext(ctx)

	body, err := security.ReadAllLimited(req.Body, security.MaxDocBody)
	if err != nil {
		h.retrievalError(w, "handleWikipedia", http.StatusRequestEntityTooLarge, "read query: %v", err)
		return
	}
	var wr WikiRequest
	if err := json.Unmarshal(body, &wr); err != nil {
		h.retrievalError(w, "handleWikipedia", http.StatusBadRequest, "decode wiki request: %v", err)
		return
	}
	h.logger.Info("retrieval request", "handler", "handleWikipedia", "path", req.URL.Path,
		"method", req.Method, "subcommand", wr.Subcommand)

	snap := h.stores.Load()
	if snap == nil || snap.Wiki == nil {
		var loadErr error
		if snap != nil {
			loadErr = snap.WikiErr
		}
		h.retrievalError(w, "handleWikipedia", http.StatusServiceUnavailable, "wiki store unavailable: %v", loadErr)
		return
	}

	if wr.Subcommand == WikiArticle || wr.Subcommand == WikiLinks {
		if _, ok := snap.Wiki.Lookup(wr.Query); !ok {
			h.retrievalError(w, "handleWikipedia", http.StatusNotFound, "wiki %s title not found: %q", wr.Subcommand, wr.Query)
			return
		}
	}

	start := time.Now()
	switch wr.Subcommand {
	case WikiSearch:
		h.writeJSON(w, http.StatusOK, snap.Wiki.Search(wr.Query))
	case WikiLinks:
		links, err := snap.Wiki.Links(wr.Query)
		if err != nil {
			h.retrievalError(w, "handleWikipedia", http.StatusInternalServerError, "wiki links %q: %v", wr.Query, err)
			return
		}
		h.writeJSON(w, http.StatusOK, links)
	case WikiArticle:
		md, err := snap.Wiki.Article(wr.Query)
		if err != nil {
			h.retrievalError(w, "handleWikipedia", http.StatusInternalServerError, "wiki article %q: %v", wr.Query, err)
			return
		}
		w.Header().Set("Content-Type", "text/markdown")
		w.WriteHeader(http.StatusOK)
		if _, err := io.WriteString(w, md+"\n"); err != nil {
			h.logger.Error("write wiki response failed", "err", err)
		}
	default:
		h.retrievalError(w, "handleWikipedia", http.StatusBadRequest, "unknown wiki subcommand: %q", wr.Subcommand)
		return
	}
	h.logger.Info("retrieval served", "handler", "handleWikipedia", "subcommand", wr.Subcommand, "elapsed", time.Since(start))
}

func (h *handlers) handleOeis(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), security.DocTimeout)
	defer cancel()
	req = req.WithContext(ctx)

	body, err := security.ReadAllLimited(req.Body, security.MaxDocBody)
	if err != nil {
		h.retrievalError(w, "handleOeis", http.StatusRequestEntityTooLarge, "read query: %v", err)
		return
	}
	var or OeisRequest
	if err := json.Unmarshal(body, &or); err != nil {
		h.retrievalError(w, "handleOeis", http.StatusBadRequest, "decode oeis request: %v", err)
		return
	}
	h.logger.Info("retrieval request", "handler", "handleOeis", "path", req.URL.Path,
		"method", req.Method, "subcommand", or.Subcommand)

	snap := h.stores.Load()
	if snap == nil || snap.Oeis == nil {
		var loadErr error
		if snap != nil {
			loadErr = snap.OeisErr
		}
		h.retrievalError(w, "handleOeis", http.StatusServiceUnavailable, "oeis store unavailable: %v", loadErr)
		return
	}

	start := time.Now()
	switch or.Subcommand {
	case OeisShow:
		entry, err := snap.Oeis.Show(or.Query)
		if err != nil {
			h.retrievalError(w, "handleOeis", http.StatusInternalServerError, "oeis show %q: %v", or.Query, err)
			return
		}
		h.writeJSON(w, http.StatusOK, entry)
	case OeisSearch:
		h.writeJSON(w, http.StatusOK, snap.Oeis.Search(or.Query))
	case OeisMatch:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		enc := jsontext.NewEncoder(w)
		for _, m := range snap.Oeis.Match(or.Query) {
			if err := json.MarshalEncode(enc, m); err != nil {
				h.logger.Error("write oeis match response failed", "err", err)
				break
			}
		}
	default:
		h.retrievalError(w, "handleOeis", http.StatusBadRequest, "unknown oeis subcommand: %q", or.Subcommand)
		return
	}
	h.logger.Info("retrieval served", "handler", "handleOeis", "subcommand", or.Subcommand, "elapsed", time.Since(start))
}

func (h *handlers) handleErdos(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), security.DocTimeout)
	defer cancel()
	req = req.WithContext(ctx)

	body, err := security.ReadAllLimited(req.Body, security.MaxDocBody)
	if err != nil {
		h.retrievalError(w, "handleErdos", http.StatusRequestEntityTooLarge, "read query: %v", err)
		return
	}
	var er ErdosRequest
	if err := json.Unmarshal(body, &er); err != nil {
		h.retrievalError(w, "handleErdos", http.StatusBadRequest, "decode erdos request: %v", err)
		return
	}
	h.logger.Info("retrieval request", "handler", "handleErdos", "path", req.URL.Path,
		"method", req.Method, "subcommand", er.Subcommand)

	snap := h.stores.Load()
	if snap == nil || snap.Erdos == nil {
		var loadErr error
		if snap != nil {
			loadErr = snap.ErdosErr
		}
		h.retrievalError(w, "handleErdos", http.StatusServiceUnavailable, "erdos store unavailable: %v", loadErr)
		return
	}

	start := time.Now()
	switch er.Subcommand {
	case ErdosList:
		h.writeJSON(w, http.StatusOK, snap.Erdos.List())
	case ErdosSearch:
		h.writeJSON(w, http.StatusOK, snap.Erdos.Search(er.Query))
	default:
		h.retrievalError(w, "handleErdos", http.StatusBadRequest, "unknown erdos subcommand: %q", er.Subcommand)
		return
	}
	h.logger.Info("retrieval served", "handler", "handleErdos", "subcommand", er.Subcommand, "elapsed", time.Since(start))
}

func (h *handlers) retrievalError(w http.ResponseWriter, handler string, status int, format string, args ...any) {
	h.logger.Error(fmt.Sprintf(format, args...), "handler", handler, "status", status)
	h.logger.Info("retrieval rejected", "handler", handler, "status", status)
	http.Error(w, security.GenericStatusBody(status), status)
}

func (h *handlers) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.MarshalWrite(w, v); err != nil {
		h.logger.Error("encode response failed", "err", err)
	}
}
