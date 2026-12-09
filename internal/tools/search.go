package tools

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
)

const (
	searchName        = "tool_search"
	searchDescription = `Search the web via Brave for ranked links or extracted page content.`

	searchTimeout = 30 * time.Second

	webMaxCount     = 20
	contextMaxCount = 50

	contextDefaultTokens    = 8192
	contextDefaultThreshold = "balanced"
)

var searchSchema = Parameters{
	Properties: map[string]Property{
		"mode": {
			Type:        "string",
			Enum:        []string{"web", "context"},
			Description: "web for ranked links, context for extracted page content",
		},
		"q":         {Type: "string", Description: "Search query (max 400 characters / 50 words)"},
		"count":     {Type: "integer", Description: "Number of results: web caps at 20, context caps the candidate pool at 50. Omit for the provider default."},
		"freshness": {Type: "string", Description: "Recency filter: pd/pw/pm/py (past day/week/month/year) or a YYYY-MM-DDtoYYYY-MM-DD range."},
	},
	Required: []string{"mode", "q"},
}

// SearchTool returns the Brave web-search tool. Requests are
// forwarded through the proxy's /search endpoint which injects
// the Brave auth header; no API key is read or sent client-side.
// The per-request log lands under the current session's `out/`.
func SearchTool(client *http.Client, baseURL string) *Function {
	return NewFunction(&Definition{
		Name:           searchName,
		Description:    searchDescription,
		Schema:         searchSchema,
		Verb:           "search",
		Formatter:      searchFormatter{},
		SpillThreshold: 0.02,
	}, func(ctx context.Context, input jsontext.Value) Result {
		return runSearch(ctx, input, client, baseURL)
	})
}

type searchInput struct {
	Mode      string `json:"mode"`
	Q         string `json:"q"`
	Count     int    `json:"count"`
	Freshness string `json:"freshness"`
}

// searchParams keeps wire requests and logs consistent.
type searchParams struct {
	Count                 int    `json:"count,omitzero"`
	Freshness             string `json:"freshness,omitempty"`
	MaximumNumberOfTokens int    `json:"maximum_number_of_tokens,omitzero"`
	ContextThresholdMode  string `json:"context_threshold_mode,omitempty"`
}

func runSearch(ctx context.Context, input jsontext.Value, client *http.Client, baseURL string) Result {
	in, err := Unmarshal[searchInput](searchSchema, input)
	if err != nil {
		return Result{Error: fmt.Errorf("invalid search input: %w", err)}
	}

	mode := in.Mode
	switch mode {
	case "web", "context":
	default:
		return Result{Error: fmt.Errorf("unknown mode %q: use web or context", mode)}
	}

	q := strings.TrimSpace(in.Q)
	if q == "" {
		return Result{Error: fmt.Errorf("q cannot be empty")}
	}

	var p searchParams
	if mode == "web" {
		p.Count = max(0, min(in.Count, webMaxCount))
		if in.Freshness != "" {
			p.Freshness = in.Freshness
		}
	} else {
		p.Count = max(0, min(in.Count, contextMaxCount))
		if in.Freshness != "" {
			p.Freshness = in.Freshness
		}
		p.MaximumNumberOfTokens = contextDefaultTokens
		p.ContextThresholdMode = contextDefaultThreshold
	}

	var req *http.Request
	if mode == "web" {
		req, err = buildWebRequest(ctx, q, &p, baseURL)
	} else {
		req, err = buildContextRequest(ctx, q, &p, baseURL)
	}
	if err != nil {
		return Result{Error: err}
	}

	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	req = req.WithContext(ctx)

	resp, err := client.Do(req)
	if err != nil {
		return Result{Error: fmt.Errorf("search: %w", err)}
	}
	defer resp.Body.Close()

	// Responses are untrusted web content (prompt-injection
	// surface); cap the body before it is parsed or
	// surfaced.
	body, err := security.ReadAllLimited(resp.Body, 1<<20)
	if err != nil {
		return Result{Error: fmt.Errorf("search: read response: %w", err)}
	}

	remaining := resp.Header.Get("X-RateLimit-Remaining")
	appendSearchLog(mode, q, &p, resp.StatusCode, remaining)

	// 429 is surfaced verbatim to the model: Brave
	// sends no Retry-After, so the model owns backoff
	// over the 1s sliding window.
	if resp.StatusCode == http.StatusTooManyRequests {
		return Result{Error: fmt.Errorf("search: brave rate limit hit (%w); remaining=%q. Wait for the 1s window to reset before retrying", &httpStatusError{resp.StatusCode}, remaining)}
	}
	if resp.StatusCode != http.StatusOK {
		return Result{Error: fmt.Errorf("search: brave returned %w", &httpStatusError{resp.StatusCode})}
	}

	if mode == "web" {
		return shapeWebResponse(q, body)
	}
	return shapeContextResponse(q, body)
}

func buildWebRequest(ctx context.Context, q string, p *searchParams, baseURL string) (*http.Request, error) {
	v := url.Values{}
	v.Set("q", q)
	v.Set("country", "us")
	v.Set("safesearch", "moderate")
	v.Set("extra_snippets", "true")

	if p.Count > 0 {
		v.Set("count", strconv.Itoa(p.Count))
	}
	if p.Freshness != "" {
		v.Set("freshness", p.Freshness)
	}

	u := baseURL + path.Join("/res/v1/web", "search") + "?" + v.Encode()
	req, err := yetwork.NewRequest(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("search: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

type braveContextRequest struct {
	Q                     string `json:"q"`
	Country               string `json:"country"`
	MaximumNumberOfTokens int    `json:"maximum_number_of_tokens"`
	ContextThresholdMode  string `json:"context_threshold_mode"`
	Count                 int    `json:"count,omitzero"`
	Freshness             string `json:"freshness,omitempty"`
}

func buildContextRequest(ctx context.Context, q string, p *searchParams, baseURL string) (*http.Request, error) {
	reqBody := braveContextRequest{
		Q:                     q,
		Country:               "us",
		MaximumNumberOfTokens: p.MaximumNumberOfTokens,
		ContextThresholdMode:  p.ContextThresholdMode,
		Count:                 p.Count,
		Freshness:             p.Freshness,
	}

	body, _ := json.Marshal(reqBody)
	u := baseURL + path.Join("/res/v1/llm", "context")
	req, err := yetwork.NewRequest(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("search: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

type webResultOut struct {
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	Description   string   `json:"description,omitempty"`
	ExtraSnippets []string `json:"extra_snippets,omitempty"`
	Age           string   `json:"age,omitempty"`
}

type webOutput struct {
	Mode    string         `json:"mode"`
	Query   string         `json:"query"`
	Results []webResultOut `json:"results"`
}

func shapeWebResponse(q string, body []byte) Result {
	var raw struct {
		Web struct {
			Results []webResultOut `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Result{Error: fmt.Errorf("search: decode web response: %w", err)}
	}
	results := raw.Web.Results
	if results == nil {
		results = []webResultOut{}
	}
	out := webOutput{
		Mode:    "web",
		Query:   q,
		Results: results,
	}
	shaped, _ := json.Marshal(out)
	return Result{Output: string(shaped)}
}

type braveGroundingEntry struct {
	URL      string           `json:"url"`
	Title    string           `json:"title"`
	Snippets []jsontext.Value `json:"snippets"`
}

type braveSource struct {
	Title    string   `json:"title"`
	Hostname string   `json:"hostname"`
	Age      []string `json:"age"`
}

type contextSnippet struct {
	Kind string         `json:"kind"`
	Text string         `json:"text,omitempty"`
	Data jsontext.Value `json:"data,omitempty"`
}

type contextEntryOut struct {
	URL      string           `json:"url"`
	Title    string           `json:"title"`
	Hostname string           `json:"hostname,omitempty"`
	Age      []string         `json:"age,omitempty"`
	Snippets []contextSnippet `json:"snippets"`
}

type contextOutput struct {
	Mode    string            `json:"mode"`
	Query   string            `json:"query"`
	Sources []contextEntryOut `json:"sources"`
}

func shapeContextResponse(q string, body []byte) Result {
	var raw struct {
		Grounding struct {
			Generic []braveGroundingEntry `json:"generic"`
		} `json:"grounding"`
		Sources map[string]braveSource `json:"sources"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Result{Error: fmt.Errorf("search: decode context response: %w", err)}
	}

	out := contextOutput{
		Mode:    "context",
		Query:   q,
		Sources: make([]contextEntryOut, 0, len(raw.Grounding.Generic)),
	}
	for _, g := range raw.Grounding.Generic {
		entry := contextEntryOut{URL: g.URL, Title: g.Title}
		if src, ok := raw.Sources[g.URL]; ok {
			entry.Hostname = src.Hostname
			entry.Age = src.Age
			if entry.Title == "" {
				entry.Title = src.Title
			}
		}
		for _, s := range g.Snippets {
			entry.Snippets = append(entry.Snippets, classifySnippet(s))
		}
		out.Sources = append(out.Sources, entry)
	}

	shaped, err := json.Marshal(out)
	if err != nil {
		return Result{Error: fmt.Errorf("search: encode context output: %w", err)}
	}
	return Result{Output: string(shaped)}
}

func classifySnippet(raw jsontext.Value) contextSnippet {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return contextSnippet{Kind: "text"}
	}
	switch trimmed[0] {
	case '{', '[':
		return contextSnippet{Kind: "structured", Data: trimmed}
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			return contextSnippet{Kind: "text", Text: text}
		}
	}
	return contextSnippet{Kind: "text", Text: string(trimmed)}
}

type searchLogLine struct {
	TS                 int64         `json:"ts"`
	Mode               string        `json:"mode"`
	Q                  string        `json:"q"`
	Params             *searchParams `json:"params"`
	Status             int           `json:"status"`
	RateLimitRemaining string        `json:"ratelimit_remaining"`
}

func appendSearchLog(mode, q string, params *searchParams, status int, remaining string) {
	path := filepath.Join(security.SessionOutDir, "search.jsonl")

	line := searchLogLine{
		TS:                 time.Now().Unix(),
		Mode:               mode,
		Q:                  q,
		Params:             params,
		Status:             status,
		RateLimitRemaining: remaining,
	}
	data, _ := json.Marshal(line)
	data = append(data, '\n')
	if err := store.AppendFile(path, data); err != nil {
		slog.Warn("search log append failed", "err", err)
	}
}

type searchFormatter struct{}

func (searchFormatter) Summary(input jsontext.Value, _ string) string {
	var in searchInput
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	if in.Mode == "context" {
		return in.Q + " · context=true"
	}
	return in.Q
}
