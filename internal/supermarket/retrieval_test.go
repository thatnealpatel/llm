package supermarket

import (
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"patel.codes/retrieval"
	"patel.codes/llm/internal/security"
)

var errTestLoad = errors.New("test load error")

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func fixtureRetrievalConfig(wikiDir, root string, limit int) *RetrievalConfig {
	c := new(RetrievalConfig)
	c.Wiki.CacheDir, c.Wiki.MaxResults = wikiDir, limit
	c.Oeis.CacheDir, c.Oeis.SearchCap = root, limit
	c.Erdos.CacheDir, c.Erdos.MaxMatches = root, limit
	return c
}

func TestPresentDatasetsWithConfig(t *testing.T) {
	root := t.TempDir()
	config := fixtureRetrievalConfig(filepath.Join(root, "wiki"), root, 10)
	for name, text := range map[string]string{
		"oeisdata.git/seq/A000/A000001.seq":    "%N A000001 Natural numbers\n%S A000001 1,2,3,4,5\n",
		"erdosproblems.git/data/problems.yaml": "- number: '1'\n  comments: Natural numbers\n",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatalf("create fixture directory: %v", err)
		}
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}
	s := NewStores(discardLogger(), config)
	for _, status := range s.PluginStatuses() {
		if status.Name == "wikipedia" {
			if got, want := errors.Is(status.Err, os.ErrNotExist), true; got != want {
				t.Errorf("missing wiki = %t, want %t: %v", got, want, status.Err)
			}
		} else if status.Err != nil {
			t.Errorf("%s load error = %v, want nil", status.Name, status.Err)
		}
	}
	h, mux, _ := testHandlers(t)
	h.stores.Store(s)
	for _, route := range []string{security.PathOeis, security.PathErdos} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, route, strings.NewReader(`{"subcommand":"search","query":"Natural"}`)))
		if got, want := rec.Code, http.StatusOK; got != want {
			t.Errorf("%s status = %d, want %d", route, got, want)
		}
		if got, want := strings.Contains(rec.Body.String(), "Natural numbers"), true; got != want {
			t.Errorf("%s fixture returned = %t, want %t", route, got, want)
		}
	}
}

func TestMissingDatasets(t *testing.T) {
	root := t.TempDir()
	config := fixtureRetrievalConfig(filepath.Join(root, "wiki"), root, 10)
	s := NewStores(discardLogger(), config)
	for _, status := range s.PluginStatuses() {
		if got, want := errors.Is(status.Err, os.ErrNotExist), true; got != want {
			t.Errorf("%s missing = %t, want %t: %v", status.Name, got, want, status.Err)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read fixture directory: %v", err)
	}
	if got, want := len(entries), 0; got != want {
		t.Errorf("created entries = %d, want %d", got, want)
	}
	if got, want := len(s.PluginStatuses()), 3; got != want {
		t.Errorf("plugins = %d, want %d", got, want)
	}
	h, mux, _ := testHandlers(t)
	h.stores.Store(s)
	for _, route := range []string{security.PathWikipedia, security.PathOeis, security.PathErdos} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, route, strings.NewReader(`{"subcommand":"search","query":"x"}`)))
		if got, want := rec.Code, http.StatusServiceUnavailable; got != want {
			t.Errorf("status = %d, want %d", got, want)
		}
	}
}

func TestRetrievalFailures(t *testing.T) {
	query := `{"subcommand":"search","query":"x"}`
	tests := []struct {
		name       string
		stores     *Stores
		body       string
		wantStatus int
	}{
		{
			name:       "NilSnapshot",
			body:       query,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "MissingStores",
			stores:     &Stores{},
			body:       query,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "BodyTooLarge",
			stores:     &Stores{},
			body:       strings.Repeat("x", int(security.MaxDocBody)+1),
			wantStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name: "StoreError",
			stores: &Stores{
				WikiErr:  errTestLoad,
				OeisErr:  errTestLoad,
				ErdosErr: errTestLoad,
			},
			body:       query,
			wantStatus: http.StatusServiceUnavailable,
		},
	}
	routes := []struct {
		name string
		path string
	}{
		{"Wikipedia", security.PathWikipedia},
		{"Oeis", security.PathOeis},
		{"Erdos", security.PathErdos},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h, mux, _ := testHandlers(t)
			if test.stores != nil {
				h.stores.Store(test.stores)
			}
			for _, route := range routes {
				t.Run(route.name, func(t *testing.T) {
					req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, route.path, strings.NewReader(test.body))
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, req)

					if got, want := rec.Code, test.wantStatus; got != want {
						t.Errorf("status = %d, want %d", got, want)
					}
					if got, want := strings.TrimSpace(rec.Body.String()), security.GenericStatusBody(test.wantStatus); got != want {
						t.Errorf("body = %q, want %q", got, want)
					}
				})
			}
		})
	}
}

func newWikiFixture(t *testing.T) (*retrieval.Wiki, string) {
	t.Helper()
	dir := t.TempDir()
	const dumpName = "enwiki-20260101-pages-articles-multistream.xml.bz2"
	for _, name := range []string{dumpName, "enwiki-20260101-pages-articles-multistream-index.txt.bz2"} {
		data, err := os.ReadFile(filepath.Join("testdata", "wiki", name))
		if err != nil {
			t.Fatalf("read wiki fixture: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatalf("write wiki fixture: %v", err)
		}
	}
	if err := retrieval.BuildWiki(dir); err != nil {
		t.Fatalf("build wiki fixture: %v", err)
	}
	wiki, err := retrieval.NewWiki(dir, 10)
	if err != nil {
		t.Fatalf("load wiki fixture: %v", err)
	}
	return wiki, filepath.Join(dir, dumpName)
}

func TestWikipediaTitles(t *testing.T) {
	wiki, _ := newWikiFixture(t)
	h, mux, _ := testHandlers(t)
	h.stores.Store(&Stores{Wiki: wiki})
	for _, action := range []string{WikiArticle, WikiLinks} {
		t.Run(action, func(t *testing.T) {
			for _, test := range []struct {
				title  string
				status int
			}{
				{"Missing", http.StatusNotFound},
				{"alpha", http.StatusNotFound},
				{"Alpha", http.StatusOK},
				{"Redirector", http.StatusOK},
				{"Ghost", http.StatusInternalServerError},
				{"BrokenRedirect", http.StatusInternalServerError},
			} {
				t.Run(test.title, func(t *testing.T) {
					body, err := json.Marshal(WikiRequest{Subcommand: action, Query: test.title})
					if err != nil {
						t.Fatalf("marshal request: %v", err)
					}
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, security.PathWikipedia, strings.NewReader(string(body))))
					if got, want := rec.Code, test.status; got != want {
						t.Fatalf("status = %d, want %d", got, want)
					}
					if test.status != http.StatusOK {
						if got, want := strings.TrimSpace(rec.Body.String()), security.GenericStatusBody(test.status); got != want {
							t.Errorf("body = %q, want %q", got, want)
						}
						return
					}
					if action == WikiArticle {
						if got, want := rec.Body.String(), "Alpha links to Beta.\n"; got != want {
							t.Errorf("article = %q, want %q", got, want)
						}
					} else {
						var links retrieval.WikiLinksResult
						if err := json.Unmarshal(rec.Body.Bytes(), &links); err != nil {
							t.Fatalf("decode links: %v", err)
						}
						if got, want := links.Title, "Alpha"; got != want {
							t.Errorf("title = %q, want %q", got, want)
						}
						if got, want := links.Links, []string{"Beta"}; !slices.Equal(got, want) {
							t.Errorf("links = %v, want %v", got, want)
						}
					}
				})
			}
		})
	}
	h.stores.Store(&Stores{})
	for _, action := range []string{WikiArticle, WikiLinks} {
		t.Run("Unavailable"+action, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, security.PathWikipedia, strings.NewReader(`{"subcommand":"`+action+`","query":"Missing"}`)))
			if got, want := rec.Code, http.StatusServiceUnavailable; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
}

func TestWikipediaDumpFailures(t *testing.T) {
	for _, failure := range []string{"Missing", "Corrupt"} {
		t.Run(failure, func(t *testing.T) {
			wiki, dump := newWikiFixture(t)
			if failure == "Missing" {
				if err := os.Remove(dump); err != nil {
					t.Fatalf("remove dump: %v", err)
				}
			} else if err := os.WriteFile(dump, []byte("corrupt dump"), 0600); err != nil {
				t.Fatalf("corrupt dump: %v", err)
			}
			h, mux, _ := testHandlers(t)
			h.stores.Store(&Stores{Wiki: wiki})
			for _, action := range []string{WikiArticle, WikiLinks, WikiSearch, "unknown"} {
				t.Run(action, func(t *testing.T) {
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, security.PathWikipedia, strings.NewReader(`{"subcommand":"`+action+`","query":"Alpha"}`)))
					want := http.StatusInternalServerError
					if action == WikiSearch {
						want = http.StatusOK
					} else if action == "unknown" {
						want = http.StatusBadRequest
					}
					if got := rec.Code; got != want {
						t.Fatalf("status = %d, want %d", got, want)
					}
					if action == WikiSearch {
						var result retrieval.WikiSearchResult
						if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
							t.Fatalf("decode search: %v", err)
						}
						if len(result.Matches) == 0 {
							t.Fatalf("matches = %v, want Alpha match", result.Matches)
						}
						if got, want := result.Matches[0].Title, "Alpha"; got != want {
							t.Errorf("match title = %q, want %q", got, want)
						}
					}
				})
			}
		})
	}
}

func TestConfiguredRetrievalCaps(t *testing.T) {
	_, dump := newWikiFixture(t)
	root := t.TempDir()
	for name, text := range map[string]string{
		"oeisdata.git/seq/A000/A000001.seq":    "%N A000001 Natural numbers\n%S A000001 1,2,3,4,5\n",
		"oeisdata.git/seq/A000/A000002.seq":    "%N A000002 Natural numbers again\n%S A000002 1,2,3,4,5\n",
		"erdosproblems.git/data/problems.yaml": "- number: '1'\n  comments: Natural numbers\n- number: '2'\n  comments: Natural numbers again\n",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, cap := range []int{1, 2} {
		s := NewStores(discardLogger(), fixtureRetrievalConfig(filepath.Dir(dump), root, cap))
		for _, status := range s.PluginStatuses() {
			if status.Err != nil {
				t.Fatalf("%s load: %v", status.Name, status.Err)
			}
		}
		wiki := s.Wiki.Search("Alpha Redirector")
		oeis := s.Oeis.Search("Natural")
		erdos := s.Erdos.Search("Natural")
		for name, got := range map[string]int{"wiki": len(wiki.Matches), "oeis": len(oeis.Matches), "erdos": len(erdos.Matches)} {
			if got != cap {
				t.Errorf("%s matches = %d, want configured cap %d", name, got, cap)
			}
		}
	}
}
