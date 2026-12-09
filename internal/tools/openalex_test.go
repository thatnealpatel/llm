package tools

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/security"
)

func runOpenAlexWith(t *testing.T, client *http.Client, baseURL string, input map[string]any) Result {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	return runOpenAlex(t.Context(), raw, client, baseURL)
}

func decodeOpenAlexOutput(t *testing.T, output string) openAlexOutput {
	t.Helper()
	var got openAlexOutput
	if err := json.Unmarshal([]byte(output), &got); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	return got
}

func writeOpenAlexJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.MarshalWrite(w, value); err != nil {
		t.Errorf("encode response: %v", err)
	}
}

func TestOpenAlexInputValidation(t *testing.T) {
	tests := []struct {
		name  string
		input map[string]any
	}{
		{name: "NullQuery", input: map[string]any{"operation": "search", "query": nil}},
		{name: "EmptyQuery", input: map[string]any{"operation": "search", "query": " \n"}},
		{name: "TooLong", input: map[string]any{"operation": "search", "query": strings.Repeat("é", 2001)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := runOpenAlexWith(t, nil, "http://unused", tc.input)
			if !errors.Is(result.Error, errOpenAlexInvalid) {
				t.Errorf("error = %v, want wrapping %v", result.Error, errOpenAlexInvalid)
			}
		})
	}
}

func TestOpenAlexOutputBoundsAndReferenceValidation(t *testing.T) {
	work := openAlexProviderWork{
		ID:  "https://openalex.org/W1",
		DOI: "10.48550/arXiv.not-an-id",
		BestOALocation: openAlexLocation{
			PDFURL:         "javascript:alert(1)",
			LandingPageURL: "https://user:secret@repo.test/paper",
		},
	}
	for i := 0; i < 12; i++ {
		var authorship openAlexAuthorship
		authorship.Author.DisplayName = fmt.Sprintf("Author %d", i)
		work.Authorships = append(work.Authorships, authorship)
		work.Topics = append(work.Topics, openAlexTopic{DisplayName: fmt.Sprintf("Topic %d", i)})
	}
	got := normalizeOpenAlexWork(work)
	if got, want := len(got.Authors), openAlexAuthorLimit; got != want {
		t.Errorf("authors = %d, want %d", got, want)
	}
	if !got.AuthorsTruncated {
		t.Errorf("authors truncated = %t, want true", got.AuthorsTruncated)
	}
	if got, want := len(got.Topics), openAlexTopicLimit; got != want {
		t.Errorf("topics = %d, want %d", got, want)
	}
	if got, want := len(got.RetrievalReferences), 0; got != want {
		t.Errorf("retrieval reference count = %d, want %d", got, want)
	}
	deduplicated := openAlexRetrievalReferences("", openAlexLocation{
		PDFURL:         "https://repo.test/paper",
		LandingPageURL: "https://repo.test/paper",
	})
	if got, want := deduplicated, []openAlexRetrievalReference{{Kind: "url", URL: "https://repo.test/paper"}}; !slices.Equal(got, want) {
		t.Errorf("deduplicated references = %#v, want %#v", got, want)
	}
}

func TestOpenAlexFormatter(t *testing.T) {
	formatter := openAlexFormatter{}
	if got, want := formatter.Summary(jsontext.Value(`{"operation":"search","query":"  graph theory  "}`), ""), "search: graph theory"; got != want {
		t.Errorf("short = %q, want %q", got, want)
	}
}

func TestOpenAlexDiscovery(t *testing.T) {
	var requests int
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if got, want := r.Method, http.MethodGet; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.Path, "/openalex/works"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		query := r.URL.Query()
		if got, want := len(query), 2; got != want {
			t.Errorf("query fields = %d, want %d", got, want)
		}
		if got, want := query.Get("search"), "graph theory"; got != want {
			t.Errorf("search = %q, want %q", got, want)
		}
		if got, want := query.Get("per_page"), "5"; got != want {
			t.Errorf("per_page = %q, want %q", got, want)
		}
		if got, want := query.Get("select"), ""; got != want {
			t.Errorf("select = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("Accept"), "application/json"; got != want {
			t.Errorf("Accept = %q, want %q", got, want)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		if got, want := len(body), 0; got != want {
			t.Errorf("body bytes = %d, want %d", got, want)
		}
		writeOpenAlexJSON(t, w, map[string]any{
			"meta": map[string]any{"cost_usd": 0.001},
			"results": []any{
				map[string]any{
					"id": "https://openalex.org/W1", "doi": "https://doi.org/10.48550/arXiv.2402.01011v2", "title": "First <paper>", "publication_year": 2024,
					"authorships":      []any{map[string]any{"author": map[string]any{"display_name": "Ada"}}, map[string]any{"author": map[string]any{"display_name": "Bob"}}},
					"topics":           []any{map[string]any{"display_name": "Graph Theory"}, map[string]any{"display_name": "Combinatorics"}},
					"best_oa_location": map[string]any{"landing_page_url": "https://repo.test/one", "pdf_url": "https://repo.test/one.pdf"},
				},
			},
		})
	}))

	result := runOpenAlexWith(t, srv.Client(), srv.URL+"/openalex", map[string]any{"operation": "search", "query": "  graph theory  "})
	if result.Error != nil {
		t.Fatalf("run discovery: %v", result.Error)
	}
	if got, want := requests, 1; got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
	out := decodeOpenAlexOutput(t, result.Output)
	if got, want := len(out.Results), 1; got != want {
		t.Fatalf("results = %d, want %d", got, want)
	}
	work := out.Results[0]
	if got, want := work.OpenAlexID, "W1"; got != want {
		t.Errorf("OpenAlex ID = %q, want %q", got, want)
	}
	if got, want := work.DOI, "10.48550/arxiv.2402.01011v2"; got != want {
		t.Errorf("DOI = %q, want %q", got, want)
	}
	if got, want := work.Year, 2024; got != want {
		t.Errorf("year = %d, want %d", got, want)
	}
	if got, want := work.Authors, []string{"Ada", "Bob"}; !slices.Equal(got, want) {
		t.Errorf("authors = %q, want %q", got, want)
	}
	if got, want := work.Topics, []string{"Graph Theory", "Combinatorics"}; !slices.Equal(got, want) {
		t.Errorf("topics = %q, want %q", got, want)
	}
	wantRefs := []openAlexRetrievalReference{
		{Kind: "arxiv", ID: "2402.01011v2"},
		{Kind: "url", URL: "https://repo.test/one.pdf"},
		{Kind: "url", URL: "https://repo.test/one"},
	}
	if got := work.RetrievalReferences; !slices.Equal(got, wantRefs) {
		t.Errorf("retrieval references = %#v, want %#v", got, wantRefs)
	}

}

func TestOpenAlexCapsProviderResults(t *testing.T) {
	results := make([]any, 0, 7)
	for i := 1; i <= 7; i++ {
		id := url.URL{
			Scheme: "https",
			Host:   "openalex.org",
			Path:   fmt.Sprintf("/W%d", i),
		}
		results = append(results, map[string]any{"id": id.String(), "title": fmt.Sprintf("Work %d", i)})
	}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeOpenAlexJSON(t, w, map[string]any{"results": results})
	}))
	result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "search", "query": "works"})
	if result.Error != nil {
		t.Fatalf("run discovery: %v", result.Error)
	}
	out := decodeOpenAlexOutput(t, result.Output)
	var provider openAlexListResponse
	if err := json.Unmarshal(out.ProviderResponses[0], &provider); err != nil {
		t.Fatalf("decode provider: %v", err)
	}
	if got, want := len(provider.Results), 7; got != want {
		t.Errorf("raw results = %d, want %d", got, want)
	}
	if got, want := out.Truncated, true; got != want {
		t.Errorf("truncated = %t, want %t", got, want)
	}
	if got, want := len(decodeOpenAlexOutput(t, result.Output).Results), openAlexResultCount; got != want {
		t.Errorf("results = %d, want %d", got, want)
	}
}

func TestOpenAlexCancellationInterruptsHTTP(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	ctx, cancel := context.WithCancel(t.Context())
	resultc := make(chan Result, 1)
	go func() {
		resultc <- runOpenAlex(ctx, jsontext.Value(`{"operation":"search","query":"x"}`), srv.Client(), srv.URL)
	}()
	<-started
	cancel()
	if result := <-resultc; !errors.Is(result.Error, context.Canceled) {
		t.Errorf("error = %v, want wrapping %v", result.Error, context.Canceled)
	}
}

func TestOpenAlexResponseFailures(t *testing.T) {
	tests := []struct {
		name string
		body string
		want error
	}{
		{
			name: "InvalidJSON",
			body: `{`,
			want: errOpenAlexResponse,
		},
		{
			name: "MissingResults",
			body: `{}`,
			want: errOpenAlexResponse,
		},
		{
			name: "MissingID",
			body: `{"results":[{"title":"missing"}]}`,
			want: errOpenAlexResponse,
		},
		{
			name: "NullResults",
			body: `{"results":null}`,
			want: errOpenAlexResponse,
		},
		{
			name: "Oversize",
			body: strings.Repeat("x", openAlexMaxResponse+1),
			want: security.ErrBodyExceedsLimit,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "search", "query": "x"})
			if !errors.Is(result.Error, tc.want) {
				t.Errorf("error = %v, want wrapping %v", result.Error, tc.want)
			}
		})
	}
}

func TestOpenAlexStatuses(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		retryAfter string
		want       error
	}{
		{
			name:   "BadRequest",
			status: http.StatusBadRequest,
			want:   errOpenAlexInvalid,
		},
		{
			name:   "NotFound",
			status: http.StatusNotFound,
			want:   errOpenAlexInvalid,
		},
		{
			name:       "RateLimit",
			status:     http.StatusTooManyRequests,
			retryAfter: "17",
			want:       errOpenAlexRateLimit,
		},
		{
			name:   "Unauthorized",
			status: http.StatusUnauthorized,
			want:   errOpenAlexAuth,
		},
		{
			name:   "Forbidden",
			status: http.StatusForbidden,
			want:   errOpenAlexAuth,
		},
		{
			name:   "Redirect",
			status: http.StatusFound,
			want:   errOpenAlexResponse,
		},
		{
			name:   "Timeout",
			status: http.StatusRequestTimeout,
			want:   errOpenAlexTemporary,
		},
		{
			name:   "ServerFailure",
			status: http.StatusBadGateway,
			want:   errOpenAlexTemporary,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", tc.retryAfter)
				w.WriteHeader(tc.status)
			}))
			result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "search", "query": "x"})
			if !errors.Is(result.Error, tc.want) {
				t.Errorf("error = %v, want wrapping %v", result.Error, tc.want)
			}
			var statusErr *httpStatusError
			if !errors.As(result.Error, &statusErr) || statusErr.StatusCode != tc.status {
				t.Errorf("status error = %v, want HTTP %d", statusErr, tc.status)
			}
		})
	}
}

func TestOpenAlexLookup(t *testing.T) {
	tests := []struct{ name, input, path, filter, requested string }{
		{
			name:      "WorkID",
			input:     " https://openalex.org/w1/ ",
			path:      "/works/W1",
			requested: "W1",
		},
		{
			name:      "DOI",
			input:     " DOI:10.1234/ABC(test) ",
			path:      "/works",
			filter:    "doi:https://doi.org/10.1234/abc(test)",
			requested: "10.1234/abc(test)",
		},
		{
			name:      "DOIURL",
			input:     "https://doi.org/10.1234/ABC",
			path:      "/works",
			filter:    "doi:https://doi.org/10.1234/abc",
			requested: "10.1234/abc",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if got, want := r.URL.Path, tc.path; got != want {
					t.Errorf("path = %q, want %q", got, want)
				}
				if got, want := r.URL.Query().Get("filter"), tc.filter; got != want {
					t.Errorf("filter = %q, want %q", got, want)
				}
				if tc.filter != "" {
					if got, want := r.URL.Query().Get("per_page"), "5"; got != want {
						t.Errorf("per page = %q, want %q", got, want)
					}
				} else if got, want := r.URL.RawQuery, ""; got != want {
					t.Errorf("query = %q, want %q", got, want)
				}
				work := map[string]any{"id": "https://openalex.org/W2", "title": "Canonical work"}
				if tc.filter == "" {
					writeOpenAlexJSON(t, w, work)
				} else {
					writeOpenAlexJSON(t, w, map[string]any{"results": []any{work}})
				}
			}))
			result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "lookup", "id": tc.input})
			if result.Error != nil {
				t.Fatalf("lookup: %v", result.Error)
			}
			out := decodeOpenAlexOutput(t, result.Output)
			if got, want := out.RequestedID, tc.requested; got != want {
				t.Errorf("requested = %q, want %q", got, want)
			}
			if got, want := out.CanonicalID, "W2"; got != want {
				t.Errorf("canonical = %q, want %q", got, want)
			}
			if got, want := len(out.ProviderResponses), 1; got != want {
				t.Errorf("provider responses = %d, want %d", got, want)
			}
			if got, want := requests, 1; got != want {
				t.Errorf("requests = %d, want %d", got, want)
			}
		})
	}
}

func TestOpenAlexIncompatibleInputs(t *testing.T) {
	inputs := []map[string]any{
		{"query": "graphs"}, {"operation": "semantic", "query": "graphs"},
		{"operation": "search", "query": "graphs", "id": ""},
		{"operation": "lookup", "id": "W1", "query": ""},
		{"operation": "references"}, {"operation": "citers", "id": "https://example.com/W1"},
		{"operation": "lookup", "id": "W0"}, {"operation": "lookup", "id": "W1?key=secret"},
		{"operation": "search", "query": "graphs", "filter": "doi:x"},
	}
	for _, suffix := range []string{"x,y", "x|y", "x:y", "x!y", "x+y", "x&y", "x?y", "x#y", "x=y", "x%y", "x;y", "../x", "x/./y", "x\\y", "x y", "x\ny"} {
		inputs = append(inputs, map[string]any{"operation": "lookup", "id": "10.1234/" + suffix})
	}
	for i, input := range inputs {
		t.Run(fmt.Sprintf("Input%d", i), func(t *testing.T) {
			result := runOpenAlexWith(t, nil, "http://unused", input)
			if !errors.Is(result.Error, errOpenAlexInvalid) {
				t.Errorf("error = %v, want %v", result.Error, errOpenAlexInvalid)
			}
		})
	}
}

func TestOpenAlexReferences(t *testing.T) {
	requests := 0
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path == "/works/W1" {
			writeOpenAlexJSON(t, w, map[string]any{"id": "https://openalex.org/W9", "referenced_works": []string{"bad", "W4", "https://openalex.org/W3", "W4", "W2", "W5", "W6", "W7"}, "referenced_works_count": 100})
			return
		}
		if got, want := r.URL.Query().Get("filter"), "openalex:W4|W3|W2|W5|W6"; got != want {
			t.Errorf("filter = %q, want %q", got, want)
		}
		if got, want := len(r.URL.Query()), 2; got != want {
			t.Errorf("query fields = %d, want %d", got, want)
		}
		writeOpenAlexJSON(t, w, map[string]any{"results": []any{map[string]any{"id": "W2"}, map[string]any{"id": "W4"}, map[string]any{"id": "W6"}}})
	}))
	result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "references", "id": "W1"})
	if result.Error != nil {
		t.Fatalf("references: %v", result.Error)
	}
	out := decodeOpenAlexOutput(t, result.Output)
	if got, want := out.Relation, "seed_cites_results"; got != want {
		t.Errorf("relation = %q, want %q", got, want)
	}
	if out.Seed == nil || out.ReferenceSelection == nil {
		t.Fatalf("seed or selection missing: %v", out)
	}
	if out.ProviderCount == nil {
		t.Fatalf("provider count = %v, want nonnil", out.ProviderCount)
	}
	if got, want := *out.ProviderCount, 100; got != want {
		t.Errorf("provider count = %d, want %d", got, want)
	}
	selection := out.ReferenceSelection
	if got, want := selection.Chosen, []string{"W4", "W3", "W2", "W5", "W6"}; !slices.Equal(got, want) {
		t.Errorf("chosen = %q, want %q", got, want)
	}
	if got, want := selection.Resolved, []string{"W4", "W2", "W6"}; !slices.Equal(got, want) {
		t.Errorf("resolved = %q, want %q", got, want)
	}
	if got, want := selection.Unresolved, []string{"W3", "W5"}; !slices.Equal(got, want) {
		t.Errorf("unresolved = %q, want %q", got, want)
	}
	if got, want := selection.IndexedCount, 8; got != want {
		t.Errorf("indexed count = %d, want %d", got, want)
	}
	if got, want := selection.Truncated, true; got != want {
		t.Errorf("selection truncated = %t, want %t", got, want)
	}
	if got, want := selection.Limit, 5; got != want {
		t.Errorf("limit = %d, want %d", got, want)
	}
	if got, want := selection.SourceOrder, "first valid distinct Work IDs in provider referenced_works order"; got != want {
		t.Errorf("order = %q, want %q", got, want)
	}
	ids := []string{}
	for _, work := range out.Results {
		ids = append(ids, work.OpenAlexID)
	}
	if got, want := ids, selection.Resolved; !slices.Equal(got, want) {
		t.Errorf("result order = %q, want %q", got, want)
	}
	if got, want := out.CanonicalID, "W9"; got != want {
		t.Errorf("canonical = %q, want %q", got, want)
	}
	if got, want := requests, 2; got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
	if got, want := len(out.ProviderResponses), 2; got != want {
		t.Errorf("provider responses = %d, want %d", got, want)
	}
}

func TestOpenAlexEmptyReferences(t *testing.T) {
	requests := 0
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		writeOpenAlexJSON(t, w, map[string]any{"id": "W1", "referenced_works": []string{}})
	}))
	result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "references", "id": "W1"})
	if result.Error != nil {
		t.Fatalf("references: %v", result.Error)
	}
	out := decodeOpenAlexOutput(t, result.Output)
	if got, want := requests, 1; got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
	if got, want := len(out.Results), 0; got != want {
		t.Errorf("results = %d, want %d", got, want)
	}
	if out.ReferenceSelection == nil {
		t.Fatalf("selection = %v, want nonnil", out.ReferenceSelection)
	}
	if got, want := out.ReferenceSelection.Truncated, false; got != want {
		t.Errorf("truncated = %t, want %t", got, want)
	}
}

func TestOpenAlexCiters(t *testing.T) {
	for _, count := range []int{0, 42} {
		t.Run(fmt.Sprintf("Count%d", count), func(t *testing.T) {
			requests := 0
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.URL.Path == "/works/W1" {
					writeOpenAlexJSON(t, w, map[string]any{"id": "W9", "cited_by_count": 999})
					return
				}
				if got, want := r.URL.Query().Get("filter"), "cites:W9"; got != want {
					t.Errorf("filter = %q, want %q", got, want)
				}
				if got, want := r.URL.Query().Get("sort"), "publication_date:desc"; got != want {
					t.Errorf("sort = %q, want %q", got, want)
				}
				if got, want := r.URL.Query().Get("per_page"), "5"; got != want {
					t.Errorf("per page = %q, want %q", got, want)
				}
				results := []any{}
				if count != 0 {
					results = append(results, map[string]any{"id": "W2"}, map[string]any{"id": "W3"})
				}
				writeOpenAlexJSON(t, w, map[string]any{"meta": map[string]any{"count": count}, "results": results})
			}))
			result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "citers", "id": "W1"})
			if result.Error != nil {
				t.Fatalf("citers: %v", result.Error)
			}
			out := decodeOpenAlexOutput(t, result.Output)
			if got, want := out.Relation, "results_cite_seed"; got != want {
				t.Errorf("relation = %q, want %q", got, want)
			}
			if out.ProviderCount == nil {
				t.Fatalf("count = %v, want nonnil", out.ProviderCount)
			}
			if got, want := *out.ProviderCount, count; got != want {
				t.Errorf("count = %d, want %d", got, want)
			}
			if got, want := out.Truncated, count > 5; got != want {
				t.Errorf("truncated = %t, want %t", got, want)
			}
			if got, want := out.Ordering, "publication_date:desc; ties provider-defined"; got != want {
				t.Errorf("ordering = %q, want %q", got, want)
			}
			if got, want := len(out.ProviderResponses), 2; got != want {
				t.Errorf("provider responses = %d, want %d", got, want)
			}
			if got, want := requests, 2; got != want {
				t.Errorf("requests = %d, want %d", got, want)
			}
		})
	}
}

func TestOpenAlexRichProviderData(t *testing.T) {
	provider := map[string]any{
		"id": "W1", "doi": "10.1234/foo:bar", "title": "A work", "unknown_field": map[string]any{"preserved": true},
		"abstract_inverted_index": map[string]any{"world": []int{1}, "Hello": []int{0}},
		"best_oa_location":        map[string]any{"pdf_url": "https://repo.test/main.pdf"},
		"locations": []any{
			map[string]any{"landing_page_url": "https://arxiv.org/abs/2402.01011v2", "source": map[string]any{"id": "S1", "display_name": "arXiv"}, "version": "submittedVersion", "license": "cc-by"},
			map[string]any{"pdf_url": "https://arxiv.org/pdf/2402.01011v3.pdf", "version": "acceptedVersion", "license": "cc-by-sa"},
			map[string]any{"landing_page_url": "https://arxiv.org.evil.test/abs/2402.01011v4"},
		},
	}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeOpenAlexJSON(t, w, provider) }))
	result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "lookup", "id": "W1"})
	if result.Error != nil {
		t.Fatalf("lookup: %v", result.Error)
	}
	out := decodeOpenAlexOutput(t, result.Output)
	if got, want := len(out.Results), 1; got != want {
		t.Fatalf("results = %d, want %d", got, want)
	}
	work := out.Results[0]
	if got, want := work.Abstract, "Hello world"; got != want {
		t.Errorf("abstract = %q, want %q", got, want)
	}
	if got, want := work.AbstractState, "complete"; got != want {
		t.Errorf("abstract state = %q, want %q", got, want)
	}
	if got, want := work.DOI, "10.1234/foo:bar"; got != want {
		t.Errorf("DOI = %q, want %q", got, want)
	}
	refs := []openAlexRetrievalReference{
		{Kind: "url", URL: "https://repo.test/main.pdf"},
		{Kind: "arxiv", ID: "2402.01011v2"}, {Kind: "url", URL: "https://arxiv.org/abs/2402.01011v2"},
		{Kind: "arxiv", ID: "2402.01011v3"}, {Kind: "url", URL: "https://arxiv.org/pdf/2402.01011v3.pdf"},
		{Kind: "url", URL: "https://arxiv.org.evil.test/abs/2402.01011v4"},
	}
	if got, want := work.RetrievalReferences, refs; !slices.Equal(got, want) {
		t.Errorf("retrieval refs = %#v, want %#v", got, want)
	}
	if got, want := len(out.ProviderResponses), 1; got != want {
		t.Fatalf("provider responses = %d, want %d", got, want)
	}
	encoded, err := json.Marshal(provider)
	if err != nil {
		t.Fatalf("marshal provider: %v", err)
	}
	var got, want any
	if err := json.Unmarshal(out.ProviderResponses[0], &got); err != nil {
		t.Fatalf("decode raw provider: %v", err)
	}
	if err := json.Unmarshal(encoded, &want); err != nil {
		t.Fatalf("decode expected provider: %v", err) //yah:exempt
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("provider response = %#v, want %#v", got, want)
	}
}

func TestOpenAlexAbstractStates(t *testing.T) {
	tests := []struct{ name, raw, state, text string }{
		{name: "Missing", state: "missing"}, {
			name:  "Null",
			raw:   "null",
			state: "missing",
		},
		{
			name:  "Empty",
			raw:   "{}",
			state: "malformed",
		}, {
			name:  "Array",
			raw:   "[]",
			state: "malformed",
		},
		{
			name:  "Negative",
			raw:   `{"word":[-1]}`,
			state: "malformed",
		},
		{
			name:  "Sparse",
			raw:   `{"word":[999999999]}`,
			state: "malformed",
		},
		{
			name:  "Conflict",
			raw:   `{"one":[0],"two":[0]}`,
			state: "malformed",
		},
		{
			name:  "NonInteger",
			raw:   `{"word":[0.5]}`,
			state: "malformed",
		},
		{
			name:  "NullPosition",
			raw:   `{"word":[null]}`,
			state: "malformed",
		},
		{
			name:  "EmptyPositions",
			raw:   `{"word":[]}`,
			state: "malformed",
		},
		{
			name:  "EmptyWord",
			raw:   `{" ":[0]}`,
			state: "malformed",
		},
		{
			name:  "Order",
			raw:   `{"B":[1,3],"A":[0,2]}`,
			state: "complete",
			text:  "A B A B",
		},
		{
			name:  "Truncated",
			raw:   `{"` + strings.Repeat("é", 4097) + `":[0]}`,
			state: "truncated",
			text:  strings.Repeat("é", 4096),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				work := map[string]any{"id": "W1"}
				if tc.raw != "" {
					work["abstract_inverted_index"] = jsontext.Value(tc.raw)
				}
				writeOpenAlexJSON(t, w, work)
			}))
			result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "lookup", "id": "W1"})
			if result.Error != nil {
				t.Fatalf("lookup: %v", result.Error)
			}
			work := decodeOpenAlexOutput(t, result.Output).Results[0]
			if got, want := work.AbstractState, tc.state; got != want {
				t.Errorf("state = %q, want %q", got, want)
			}
			if got, want := work.Abstract, tc.text; got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
		})
	}
}

func TestOpenAlexNotFound(t *testing.T) {
	for _, id := range []string{"W1", "10.1234/abc"} {
		t.Run(fmt.Sprintf("ID%d", len(id)), func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if id == "W1" {
					w.WriteHeader(http.StatusNotFound)
				} else {
					writeOpenAlexJSON(t, w, map[string]any{"results": []any{}})
				}
			}))
			result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "lookup", "id": id})
			if !errors.Is(result.Error, errOpenAlexNotFound) {
				t.Errorf("error = %v, want %v", result.Error, errOpenAlexNotFound)
			}
			if errors.Is(result.Error, errOpenAlexInvalid) {
				t.Errorf("invalid = %t, want false", true)
			}
		})
	}
}

func TestOpenAlexEncodedURLLimit(t *testing.T) {
	requests := 0
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		writeOpenAlexJSON(t, w, map[string]any{"results": []any{}})
	}))
	overhead := len("https://api.openalex.org/works?per_page=5&search=")
	for _, tc := range []struct {
		name, query, id string
		want            error
	}{
		{name: "ExactLimit", query: strings.Repeat("é", 674) + strings.Repeat("a", openAlexMaxURL-overhead-674*6)},
		{
			name:  "AboveLimit",
			query: strings.Repeat("é", 674) + strings.Repeat("a", openAlexMaxURL-overhead-674*6+1),
			want:  errOpenAlexInvalid,
		},
		{
			name:  "Multibyte",
			query: strings.Repeat("界", 1000),
			want:  errOpenAlexInvalid,
		},
		{
			name: "DOILimit",
			id:   "10.1234/" + strings.Repeat("a", 4094),
			want: errOpenAlexInvalid,
		},
		{
			name: "IDLimit",
			id:   "W" + strings.Repeat("1", 4094),
			want: errOpenAlexInvalid,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := map[string]any{"operation": "search", "query": tc.query}
			if tc.id != "" {
				input = map[string]any{"operation": "lookup", "id": tc.id}
			}
			result := runOpenAlexWith(t, srv.Client(), srv.URL, input)
			if !errors.Is(result.Error, tc.want) {
				t.Errorf("error = %v, want %v", result.Error, tc.want)
			}
		})
	}
	if got, want := requests, 1; got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
}

func TestOpenAlexTransportFailure(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) }))
	result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "search", "query": "graphs"})
	if !errors.Is(result.Error, errOpenAlexTemporary) {
		t.Errorf("error = %v, want %v", result.Error, errOpenAlexTemporary)
	}
}

func TestOpenAlexOverallTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		started := time.Now()
		result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "lookup", "id": "W1"})
		if !errors.Is(result.Error, context.DeadlineExceeded) {
			t.Errorf("error = %v, want %v", result.Error, context.DeadlineExceeded)
		}
		if got, want := time.Since(started), openAlexTimeout; got != want {
			t.Errorf("elapsed = %v, want %v", got, want)
		}
	})
}

func TestOpenAlexResponseCapPerCall(t *testing.T) {
	for _, oversizedSeed := range []bool{false, true} {
		t.Run(fmt.Sprintf("Seed%t", oversizedSeed), func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.URL.Path == "/works/W1") == oversizedSeed {
					if _, err := io.WriteString(w, strings.Repeat(" ", openAlexMaxResponse+1)); err != nil {
						t.Errorf("write oversized response: %v", err)
					}
				} else if r.URL.Path == "/works/W1" {
					writeOpenAlexJSON(t, w, map[string]any{"id": "W1", "referenced_works": []string{"W2"}})
				} else {
					writeOpenAlexJSON(t, w, map[string]any{"results": []any{}})
				}
			}))
			result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "references", "id": "W1"})
			if !errors.Is(result.Error, security.ErrBodyExceedsLimit) {
				t.Errorf("error = %v, want %v", result.Error, security.ErrBodyExceedsLimit)
			}
		})
	}
}

func TestOpenAlexPerRequestLogging(t *testing.T) {
	testArtifactSession(t, "openalex-log")
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-ID", "req-1")
		writeOpenAlexJSON(t, w, map[string]any{
			"meta":    map[string]any{"cost_usd": 0.0001},
			"results": []any{map[string]any{"id": "https://openalex.org/W2", "title": "must not log"}},
		})
	}))
	result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "search", "query": "graph theory"})
	if result.Error != nil {
		t.Fatalf("run discovery: %v", result.Error)
	}
	encoded, err := os.ReadFile(filepath.Join(security.SessionOutDir, "openalex.jsonl"))
	if err != nil {
		t.Fatalf("read logs: %v", err)
	}
	var line openAlexLogLine
	if err := json.Unmarshal(bytes.TrimSpace(encoded), &line); err != nil {
		t.Fatalf("unmarshal log: %v", err)
	}
	if got, want := line.Query, "graph theory"; got != want {
		t.Errorf("query = %q, want %q", got, want)
	}
	if got, want := line.IDs, []string{"W2"}; !slices.Equal(got, want) {
		t.Errorf("IDs = %q, want %q", got, want)
	}
	if got, want := line.CostUSD, 0.0001; got != want {
		t.Errorf("cost = %v, want %v", got, want)
	}
	if got, want := line.RequestID, "req-1"; got != want {
		t.Errorf("request ID = %q, want %q", got, want)
	}
	for _, forbidden := range []string{"must not log", "title", "Authorization", "api_key", "action", "mode", "direction"} {
		if got := strings.Contains(string(encoded), forbidden); got {
			t.Errorf("logs contain %q = %t, want false", forbidden, got)
		}
	}
}

func TestOpenAlexJSONContract(t *testing.T) {
	testArtifactSession(t, "openalex-contract")
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, `{"results":[{"id":"https://openalex.org/W1","title":"Untitled"}]}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	result := runOpenAlexWith(t, srv.Client(), srv.URL, map[string]any{"operation": "search", "query": "graph"})
	if result.Error != nil {
		t.Fatalf("run search: %v", result.Error)
	}
	var got map[string]jsontext.Value
	if err := json.Unmarshal([]byte(result.Output), &got); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if truncated := string(got["truncated"]); truncated != "false" {
		t.Errorf("got truncated %s, want required false", truncated)
	}
	for _, name := range []string{"provider_count", "seed", "reference_selection"} {
		if _, ok := got[name]; ok {
			t.Errorf("got %s, want omitted absent field", name)
		}
	}
	var results []map[string]jsontext.Value
	if err := json.Unmarshal(got["results"], &results); err != nil {
		t.Fatalf("decode results: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	for _, name := range []string{"year", "authors_truncated", "abstract", "doi"} {
		if _, ok := results[0][name]; ok {
			t.Errorf("got %s, want omitted zero value", name)
		}
	}
	for _, name := range []string{"authors", "topics"} {
		if value := string(results[0][name]); value != "[]" {
			t.Errorf("got %s %s, want required []", name, value)
		}
	}
}
