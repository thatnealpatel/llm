package tools

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchWebQueryString(t *testing.T) {

	var got *http.Request
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"web":{"results":[{"title":"T","url":"https://e.com","description":"d","extra_snippets":["s1"],"age":"1 day"}]}}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))

	res := runSearchWith(t, srv.Client(), srv.URL, map[string]any{
		"mode": "web", "q": "go generics", "count": 3, "freshness": "pw",
	})
	if res.Error != nil {
		t.Fatalf("unexpected error: %v", res.Error)
	}

	if got.Method != http.MethodGet {
		t.Errorf("method = %q, want GET", got.Method)
	}
	if got.URL.Path != "/res/v1/web/search" {
		t.Errorf("path = %q, want /res/v1/web/search", got.URL.Path)
	}
	q := got.URL.Query()
	if q.Get("q") != "go generics" {
		t.Errorf("q = %q, want %q", q.Get("q"), "go generics")
	}
	if q.Get("count") != "3" {
		t.Errorf("count = %q, want 3", q.Get("count"))
	}
	if q.Get("freshness") != "pw" {
		t.Errorf("freshness = %q, want pw", q.Get("freshness"))
	}
	if q.Get("country") != "us" {
		t.Errorf("country = %q, want us", q.Get("country"))
	}
	if acc := got.Header.Get("Accept"); acc != "application/json" {
		t.Errorf("accept = %q, want application/json", acc)
	}
}

func TestSearchWebClampsCount(t *testing.T) {

	var count string
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count = r.URL.Query().Get("count")
		if _, err := io.WriteString(w, `{"web":{"results":[]}}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))

	res := runSearchWith(t, srv.Client(), srv.URL, map[string]any{"mode": "web", "q": "x", "count": 999})
	if res.Error != nil {
		t.Fatalf("unexpected error: %v", res.Error)
	}
	if count != "20" {
		t.Errorf("count = %q, want 20 (clamped)", count)
	}
}

func TestSearchWebShapesResults(t *testing.T) {

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Brave's full envelope carries far more than results; the tool must keep
		// only the essential per-result fields.
		if _, err := io.WriteString(w, `{"web":{"results":[{"title":"Go 1.18","url":"https://go.dev","description":"generics","extra_snippets":["a","b"],"age":"2 days"}]},"news":{"results":[{"title":"noise"}]}}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))

	res := runSearchWith(t, srv.Client(), srv.URL, map[string]any{"mode": "web", "q": "go"})
	if res.Error != nil {
		t.Fatalf("unexpected error: %v", res.Error)
	}
	var out webOutput
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if out.Mode != "web" {
		t.Errorf("mode = %q, want web", out.Mode)
	}
	if len(out.Results) != 1 {
		t.Fatalf("results = %d, want 1", len(out.Results))
	}
	r := out.Results[0]
	if r.Title != "Go 1.18" || r.URL != "https://go.dev" {
		t.Errorf("got %q %q, want %q %q", r.Title, r.URL, "Go 1.18", "https://go.dev")
	}
	if len(r.ExtraSnippets) != 2 {
		t.Errorf("extra_snippets = %d, want 2", len(r.ExtraSnippets))
	}
	if strings.Contains(res.Output, "noise") {
		t.Errorf("output leaked non-web section: %q", res.Output)
	}
}

func TestSearchContextPostBody(t *testing.T) {

	var (
		method string
		path   string
		ctype  string
		body   braveContextRequest
	)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, ctype = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if _, err := io.WriteString(w, `{"grounding":{"generic":[]},"sources":{}}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))

	res := runSearchWith(t, srv.Client(), srv.URL, map[string]any{
		"mode": "context", "q": "raft consensus", "count": 8, "freshness": "py",
	})
	if res.Error != nil {
		t.Fatalf("unexpected error: %v", res.Error)
	}
	if method != http.MethodPost {
		t.Errorf("method = %q, want POST", method)
	}
	if path != "/res/v1/llm/context" {
		t.Errorf("path = %q, want /res/v1/llm/context", path)
	}
	if ctype != "application/json" {
		t.Errorf("content-type = %q, want application/json", ctype)
	}
	if body.Q != "raft consensus" {
		t.Errorf("q = %q, want %q", body.Q, "raft consensus")
	}
	if body.MaximumNumberOfTokens != contextDefaultTokens {
		t.Errorf("max tokens = %d, want %d", body.MaximumNumberOfTokens, contextDefaultTokens)
	}
	if body.ContextThresholdMode != contextDefaultThreshold {
		t.Errorf("threshold = %q, want %q", body.ContextThresholdMode, contextDefaultThreshold)
	}
	if body.Count != 8 {
		t.Errorf("count = %d, want 8", body.Count)
	}
	if body.Freshness != "py" {
		t.Errorf("freshness = %q, want py", body.Freshness)
	}
}

func TestSearchContextPolymorphicSnippetsAndSources(t *testing.T) {

	// snippets[0] is plain text, snippets[1]
	// is a JSON-serialized structured
	// object; sources[url] metadata must
	// fold into the entry.
	const resp = `{
      "grounding": {"generic": [{
        "url": "https://ex.com/a",
        "title": "A",
        "snippets": ["plain chunk", {"type":"table","headers":["h"],"rows":[["r"]]}]
      }]},
      "sources": {"https://ex.com/a": {"title":"A","hostname":"ex.com","age":["Monday","2025-01-01","1 day ago"]}}
    }`
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, resp); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))

	res := runSearchWith(t, srv.Client(), srv.URL, map[string]any{"mode": "context", "q": "x"})
	if res.Error != nil {
		t.Fatalf("unexpected error: %v", res.Error)
	}
	var out contextOutput
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if len(out.Sources) != 1 {
		t.Fatalf("sources = %d, want 1", len(out.Sources))
	}
	e := out.Sources[0]
	if e.Hostname != "ex.com" {
		t.Errorf("hostname = %q, want ex.com (folded from sources)", e.Hostname)
	}
	if len(e.Age) != 3 {
		t.Errorf("age = %d entries, want 3", len(e.Age))
	}
	if len(e.Snippets) != 2 {
		t.Fatalf("snippets = %d, want 2", len(e.Snippets))
	}
	if e.Snippets[0].Kind != "text" || e.Snippets[0].Text != "plain chunk" {
		t.Errorf("snippet[0] = %+v, want text plain chunk", e.Snippets[0])
	}
	if e.Snippets[1].Kind != "structured" {
		t.Errorf("snippet[1] kind = %q, want structured", e.Snippets[1].Kind)
	}
	var table struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(e.Snippets[1].Data, &table); err != nil {
		t.Fatalf("decode structured snippet: %v", err)
	}
	if table.Type != "table" {
		t.Errorf("structured type = %q, want table", table.Type)
	}
}

func TestSearchRateLimitSurfaced(t *testing.T) {

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		if _, err := io.WriteString(w, `{"error":"rate limited"}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))

	testArtifactSession(t, "sess-429")
	res := runSearchWith(t, srv.Client(), srv.URL, map[string]any{"mode": "web", "q": "x"})
	if res.Error == nil {
		t.Fatalf("got output %q, want rate-limit error", res.Output)
	}
	var he *httpStatusError
	if !errors.As(res.Error, &he) {
		t.Fatalf("errors.As: want *httpStatusError, got %T", res.Error)
	}
	if got, want := he.StatusCode, http.StatusTooManyRequests; got != want {
		t.Errorf("StatusCode = %d, want %d", got, want)
	}
	var record searchLogLine
	if err := json.Unmarshal(bytes.TrimSpace(readSearchLog(t)), &record); err != nil {
		t.Fatalf("decode search record: %v", err)
	}
	if got, want := record.Status, http.StatusTooManyRequests; got != want {
		t.Errorf("record status = %d, want %d", got, want)
	}
}

func TestSearchLogShape(t *testing.T) {
	tests := []struct {
		name          string
		mode          string
		response      string
		wantMaxTokens int
		wantThreshold string
	}{
		{
			name:     "Web",
			mode:     "web",
			response: `{"web":{"results":[]}}`,
		},
		{
			name:          "Context",
			mode:          "context",
			response:      `{"grounding":{"generic":[]},"sources":{}}`,
			wantMaxTokens: contextDefaultTokens,
			wantThreshold: contextDefaultThreshold,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "42")
				if _, err := io.WriteString(w, test.response); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			testArtifactSession(t, "sess-log")
			result := runSearchWith(t, srv.Client(), srv.URL, map[string]any{"mode": test.mode, "q": "secret query", "count": 5, "freshness": "pd"})
			if result.Error != nil {
				t.Fatalf("runSearch: %v", result.Error)
			}
			var line searchLogLine
			if err := json.Unmarshal(bytes.TrimSpace(readSearchLog(t)), &line); err != nil {
				t.Fatalf("decode log line: %v", err)
			}
			if line.TS <= 0 {
				t.Errorf("ts = %d, want positive", line.TS)
			}
			if got, want := line.Mode, test.mode; got != want {
				t.Errorf("mode = %q, want %q", got, want)
			}
			if got, want := line.Q, "secret query"; got != want {
				t.Errorf("q = %q, want %q", got, want)
			}
			if got, want := line.Status, http.StatusOK; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := line.RateLimitRemaining, "42"; got != want {
				t.Errorf("ratelimit_remaining = %q, want %q", got, want)
			}
			if line.Params == nil {
				t.Fatalf("params = nil, want non-nil")
			}
			if got, want := line.Params.Count, 5; got != want {
				t.Errorf("params.count = %d, want %d", got, want)
			}
			if got, want := line.Params.Freshness, "pd"; got != want {
				t.Errorf("params.freshness = %q, want %q", got, want)
			}
			if got, want := line.Params.MaximumNumberOfTokens, test.wantMaxTokens; got != want {
				t.Errorf("params.maximum_number_of_tokens = %d, want %d", got, want)
			}
			if got, want := line.Params.ContextThresholdMode, test.wantThreshold; got != want {
				t.Errorf("params.context_threshold_mode = %q, want %q", got, want)
			}
		})
	}
}
