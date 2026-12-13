package tools

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"patel.codes/llm/internal/security"
)

func runSearchWith(t *testing.T, client *http.Client, baseURL string, input map[string]any) Result {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	return runSearch(testContext(t), raw, client, baseURL)
}

func readSearchLog(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(security.SessionOutDir, "search.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read search log: %v", err)
	}
	return data
}

func TestSearchOverLimitReject(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Respond with a body larger than the 1 MiB limit.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(bytes.Repeat([]byte("x"), 1<<20+1)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))

	res := runSearchWith(t, srv.Client(), srv.URL, map[string]any{"mode": "web", "q": "overlimit"})
	if res.Error == nil {
		t.Fatalf("got output %q, want over-limit error", res.Output)
	}
	if !errors.Is(res.Error, security.ErrBodyExceedsLimit) {
		t.Errorf("got %v, want %v", res.Error, security.ErrBodyExceedsLimit)
	}
}

func TestSearchFormatterSummary(t *testing.T) {
	tests := []struct {
		name  string
		input jsontext.Value
		want  string
	}{
		{"Web", jsontext.Value(`{"mode":"web","q":"rank bounds"}`), "rank bounds"},
		{"Context", jsontext.Value(`{"mode":"context","q":"rank bounds"}`), "rank bounds · context=true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (searchFormatter{}).Summary(tt.input, ""); got != tt.want {
				t.Errorf("Summary() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSearchInvalidInput(t *testing.T) {

	t.Run("BadMode", func(t *testing.T) {
		res := runSearchWith(t, &http.Client{}, "", map[string]any{"mode": "deep", "q": "x"})
		if res.Error == nil {
			t.Errorf("got output %q, want error for bad mode", res.Output)
		}
	})
	t.Run("EmptyQuery", func(t *testing.T) {
		res := runSearchWith(t, &http.Client{}, "", map[string]any{"mode": "web", "q": "  "})
		if res.Error == nil {
			t.Errorf("got output %q, want error for empty query", res.Output)
		}
	})
	t.Run("MalformedJSON", func(t *testing.T) {
		res := SearchTool(&http.Client{}, "").Run(testContext(t), jsontext.Value(`{`))
		if res.Error == nil {
			t.Errorf("got output %q, want error for malformed JSON", res.Output)
		}
	})
}

func TestSearchContextRequestOmitsUnsetCount(t *testing.T) {
	req, err := buildContextRequest(t.Context(), "query", &searchParams{MaximumNumberOfTokens: 8192, ContextThresholdMode: "balanced"}, "https://search.test")
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	defer req.Body.Close()
	var got map[string]any
	if err := json.UnmarshalRead(req.Body, &got); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	want := map[string]any{"q": "query", "country": "us", "maximum_number_of_tokens": float64(8192), "context_threshold_mode": "balanced"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got request %v, want %v", got, want)
	}
}

func TestSearchLogNDJSON(t *testing.T) {
	testArtifactSession(t, "search-framing")
	for range 2 {
		appendSearchLog("web", "query\nwith newline", &searchParams{}, 200, "")
	}
	data := readSearchLog(t)
	lines := bytes.Split(data, []byte("\n"))
	if len(lines) != 3 || len(lines[2]) != 0 {
		t.Fatalf("got log %q, want two newline-terminated records", data)
	}
	for _, line := range lines[:2] {
		var got map[string]jsontext.Value
		if err := json.Unmarshal(line, &got); err != nil {
			t.Fatalf("decode physical line: %v", err)
		}
		var query string
		if err := json.Unmarshal(got["q"], &query); err != nil {
			t.Fatalf("decode query: %v", err)
		}
		if query != "query\nwith newline" {
			t.Errorf("got query %q, want embedded newline", query)
		}
		var params map[string]any
		if err := json.Unmarshal(got["params"], &params); err != nil {
			t.Fatalf("decode params: %v", err)
		}
		if params == nil || len(params) != 0 {
			t.Errorf("got params %v, want present empty object", params)
		}
	}
}
