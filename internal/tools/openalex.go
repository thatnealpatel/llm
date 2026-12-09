package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
)

const (
	OpenAlexName          = "tool_openalex"
	openAlexDescription   = "Search scholarly metadata, look up works, and explore indexed references or citers through OpenAlex."
	openAlexMaxResponse   = 1 << 20
	openAlexTimeout       = 30 * time.Second
	openAlexResultCount   = 5
	openAlexAuthorLimit   = 8
	openAlexTopicLimit    = 5
	openAlexMaxURL        = 4094
	openAlexAbstractLimit = 4096
)

var (
	errOpenAlexInvalid    = errors.New("invalid OpenAlex request")
	errOpenAlexNotFound   = errors.New("OpenAlex work not found")
	errOpenAlexAuth       = errors.New("OpenAlex authentication failed")
	errOpenAlexRateLimit  = errors.New("OpenAlex budget or rate limit reached")
	errOpenAlexTemporary  = errors.New("temporary OpenAlex failure")
	errOpenAlexResponse   = errors.New("invalid OpenAlex response")
	openAlexWorkIDPattern = regexp.MustCompile(`(?i)^W[1-9][0-9]*$`)
	openAlexDOIPattern    = regexp.MustCompile(`(?i)^10\.[0-9]{4,9}/\S+$`)
)

var openAlexSchema = Parameters{
	Properties: map[string]Property{
		"operation": {
			Type:        "string",
			Enum:        []string{"search", "lookup", "references", "citers"},
			Description: "Operation to perform.",
		},
		"query": {Type: "string", Description: "Search only: concise lexical terms, at most 2000 characters after trimming."},
		"id":    {Type: "string", Description: "Lookup, references or citers only: known DOI or OpenAlex Work ID."},
	},
	Required: []string{"operation"},
}

type openAlexInput struct {
	Operation string `json:"operation"`
	Query     string `json:"query,omitempty"`
	ID        string `json:"id,omitempty"`
}

type openAlexRetrievalReference struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	URL  string `json:"url,omitempty"`
}

type openAlexWork struct {
	Abstract            string                       `json:"abstract,omitempty"`
	AbstractState       string                       `json:"abstract_state"`
	Title               string                       `json:"title"`
	Year                int                          `json:"year,omitzero"`
	Authors             []string                     `json:"authors"`
	AuthorsTruncated    bool                         `json:"authors_truncated,omitzero"`
	Topics              []string                     `json:"topics"`
	OpenAlexID          string                       `json:"openalex_id"`
	DOI                 string                       `json:"doi,omitempty"`
	RetrievalReferences []openAlexRetrievalReference `json:"retrieval_refs"`
}

type openAlexOutput struct {
	Operation          string                      `json:"operation"`
	Results            []openAlexWork              `json:"results"`
	ProviderResponses  []jsontext.Value            `json:"provider_responses"`
	RequestedID        string                      `json:"requested_id,omitempty"`
	CanonicalID        string                      `json:"canonical_id,omitempty"`
	Seed               *openAlexWork               `json:"seed,omitzero"`
	Relation           string                      `json:"relation,omitempty"`
	ProviderCount      *int                        `json:"provider_count,omitzero"`
	CountScope         string                      `json:"count_scope,omitempty"`
	Ordering           string                      `json:"ordering,omitempty"`
	Limit              int                         `json:"limit"`
	Truncated          bool                        `json:"truncated"`
	ReferenceSelection *openAlexReferenceSelection `json:"reference_selection,omitzero"`
}

type openAlexReferenceSelection struct {
	Chosen       []string `json:"chosen_ids"`
	Resolved     []string `json:"resolved_ids"`
	Unresolved   []string `json:"unresolved_ids"`
	SourceOrder  string   `json:"source_order"`
	Limit        int      `json:"limit"`
	Truncated    bool     `json:"truncated"`
	IndexedCount int      `json:"indexed_reference_count"`
}

type openAlexLogLine struct {
	Operation string   `json:"operation"`
	ID        string   `json:"id,omitempty"`
	TS        int64    `json:"ts"`
	Query     string   `json:"query"`
	Status    int      `json:"status"`
	CostUSD   float64  `json:"cost_usd,omitzero"`
	IDs       []string `json:"ids,omitempty"`
	RequestID string   `json:"request_id,omitempty"`
}

type openAlexProviderWork struct {
	ID                    string               `json:"id"`
	DOI                   string               `json:"doi"`
	Title                 string               `json:"title"`
	ReferencedWorksCount  *int                 `json:"referenced_works_count"`
	PublicationYear       int                  `json:"publication_year"`
	Authorships           []openAlexAuthorship `json:"authorships"`
	Topics                []openAlexTopic      `json:"topics"`
	AbstractInvertedIndex jsontext.Value       `json:"abstract_inverted_index"`
	ReferencedWorks       []string             `json:"referenced_works"`
	Locations             []openAlexLocation   `json:"locations"`
	BestOALocation        openAlexLocation     `json:"best_oa_location"`
}

type openAlexAuthorship struct {
	Author struct {
		DisplayName string `json:"display_name"`
	} `json:"author"`
}

type openAlexTopic struct {
	DisplayName string `json:"display_name"`
}

type openAlexLocation struct {
	LandingPageURL string `json:"landing_page_url"`
	PDFURL         string `json:"pdf_url"`
}

type openAlexListResponse struct {
	Meta struct {
		CostUSD float64 `json:"cost_usd"`
		Count   *int    `json:"count"`
	} `json:"meta"`
	Results []openAlexProviderWork `json:"results"`
}

type openAlexCall struct {
	input     openAlexInput
	responses []jsontext.Value
	client    *http.Client
	baseURL   string
}

// OpenAlexTool returns bounded OpenAlex discovery and citation
// operations.
func OpenAlexTool(client *http.Client, baseURL string) *Function {
	return NewFunction(&Definition{
		Name:           OpenAlexName,
		Description:    openAlexDescription,
		Schema:         openAlexSchema,
		Verb:           "openalex",
		Formatter:      openAlexFormatter{},
		SpillThreshold: 0.02,
	}, func(ctx context.Context, input jsontext.Value) Result {
		return runOpenAlex(ctx, input, client, baseURL)
	})
}

func runOpenAlex(ctx context.Context, input jsontext.Value, client *http.Client, baseURL string) Result {
	in, err := decodeOpenAlexInput(input)
	if err != nil {
		return Result{Error: err}
	}
	ctx, cancel := context.WithTimeout(ctx, openAlexTimeout)
	defer cancel()
	call := &openAlexCall{
		input:   in,
		client:  client,
		baseURL: strings.TrimRight(baseURL, "/"),
	}
	out, err := call.run(ctx)
	if err != nil {
		return Result{Error: err}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return Result{Error: fmt.Errorf("openalex: encode output: %w", err)}
	}
	return Result{Output: string(encoded)}
}

func decodeOpenAlexInput(input jsontext.Value) (openAlexInput, error) {
	in, err := Unmarshal[openAlexInput](openAlexSchema, input)
	if err != nil {
		return openAlexInput{}, fmt.Errorf("invalid openalex input: %w: %w", errOpenAlexInvalid, err)
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(input, &fields); err != nil {
		return openAlexInput{}, fmt.Errorf("openalex: %w", errOpenAlexInvalid)
	}
	in.Query = strings.TrimSpace(in.Query)
	switch in.Operation {
	case "search":
		if _, present := fields["id"]; present || in.Query == "" || !utf8.ValidString(in.Query) || utf8.RuneCountInString(in.Query) > 2000 {
			return openAlexInput{}, fmt.Errorf("openalex: %w: search requires only a nonempty query of at most 2000 characters", errOpenAlexInvalid)
		}
	case "lookup", "references", "citers":
		if _, present := fields["query"]; present {
			return openAlexInput{}, fmt.Errorf("openalex: %w: query is search-only", errOpenAlexInvalid)
		}
		if id := normalizeOpenAlexWorkID(in.ID); id != "" {
			in.ID = id
		} else if doi := normalizeOpenAlexDOI(in.ID); doi != "" && !strings.ContainsAny(doi, ",|:!+&?#=%;") {
			in.ID = doi
		} else {
			return openAlexInput{}, fmt.Errorf("openalex: %w: a known Work ID or DOI without filter delimiters is required", errOpenAlexInvalid)
		}
	default:
		return openAlexInput{}, fmt.Errorf("openalex: %w: unsupported operation", errOpenAlexInvalid)
	}
	path := "works"
	params := url.Values{"search": {in.Query}, "per_page": {"5"}}
	if in.Operation != "search" {
		if normalizeOpenAlexWorkID(in.ID) != "" {
			path += "/" + in.ID
			params = nil
		} else {
			params = url.Values{"filter": {"doi:https://doi.org/" + in.ID}, "per_page": {"5"}}
		}
	}
	if err := validateOpenAlexURL(path, params); err != nil {
		return openAlexInput{}, err
	}
	return in, nil
}

func (c *openAlexCall) run(ctx context.Context) (openAlexOutput, error) {
	out := openAlexOutput{
		Operation:         c.input.Operation,
		Results:           []openAlexWork{},
		ProviderResponses: []jsontext.Value{},
		Limit:             openAlexResultCount,
	}
	if c.input.Operation == "search" {
		response, err := c.list(ctx, url.Values{"search": {c.input.Query}, "per_page": {"5"}})
		if err != nil {
			return out, err
		}
		out.ProviderCount = response.Meta.Count
		out.CountScope = "provider search count; advisory, not completeness"
		out.Truncated = len(response.Results) > openAlexResultCount || response.Meta.Count != nil && *response.Meta.Count > openAlexResultCount
		out.Results, err = enrichOpenAlexWorks(response.Results)
		if err != nil {
			return out, err
		}
	} else {
		out.RequestedID = c.input.ID
		seed, err := c.lookup(ctx, c.input.ID)
		if err != nil {
			return out, err
		}
		enriched := normalizeOpenAlexWork(seed)
		out.CanonicalID = enriched.OpenAlexID
		switch c.input.Operation {
		case "lookup":
			out.Results = append(out.Results, enriched)
		case "references":
			out.Seed = &enriched
			out.Relation = "seed_cites_results"
			selection := &openAlexReferenceSelection{
				Chosen:       []string{},
				Resolved:     []string{},
				Unresolved:   []string{},
				Limit:        openAlexResultCount,
				SourceOrder:  "first valid distinct Work IDs in provider referenced_works order",
				IndexedCount: len(seed.ReferencedWorks),
			}
			seen := map[string]bool{}
			for _, raw := range seed.ReferencedWorks {
				id := normalizeOpenAlexWorkID(raw)
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true
				if len(selection.Chosen) == openAlexResultCount {
					selection.Truncated = true
					continue
				}
				selection.Chosen = append(selection.Chosen, id)
			}
			out.ReferenceSelection = selection
			out.ProviderCount = seed.ReferencedWorksCount
			out.Truncated = selection.Truncated
			out.CountScope = "provider reference count and indexed referenced_works entries; advisory, not the paper bibliography or exhaustive coverage"
			if len(selection.Chosen) != 0 {
				response, err := c.list(ctx, url.Values{"filter": {"openalex:" + strings.Join(selection.Chosen, "|")}, "per_page": {"5"}})
				if err != nil {
					return out, err
				}
				works, err := enrichOpenAlexWorks(response.Results)
				if err != nil {
					return out, err
				}
				byID := map[string]openAlexWork{}
				for _, work := range works {
					byID[work.OpenAlexID] = work
				}
				for _, id := range selection.Chosen {
					if work, ok := byID[id]; ok {
						selection.Resolved = append(selection.Resolved, id)
						out.Results = append(out.Results, work)
					} else {
						selection.Unresolved = append(selection.Unresolved, id)
					}
				}
			}
		case "citers":
			out.Seed = &enriched
			out.Relation = "results_cite_seed"
			out.Ordering = "publication_date:desc; ties provider-defined"
			response, err := c.list(ctx, url.Values{"filter": {"cites:" + out.CanonicalID}, "per_page": {"5"}, "sort": {"publication_date:desc"}})
			if err != nil {
				return out, err
			}
			out.ProviderCount = response.Meta.Count
			out.CountScope = "provider citing-work count; advisory, not completeness"
			out.Truncated = len(response.Results) > openAlexResultCount || response.Meta.Count != nil && *response.Meta.Count > openAlexResultCount
			out.Results, err = enrichOpenAlexWorks(response.Results)
			if err != nil {
				return out, err
			}
		}
	}
	out.ProviderResponses = c.responses
	return out, nil
}

func enrichOpenAlexWorks(providers []openAlexProviderWork) ([]openAlexWork, error) {
	results := make([]openAlexWork, 0, min(len(providers), openAlexResultCount))
	for _, provider := range providers[:min(len(providers), openAlexResultCount)] {
		work := normalizeOpenAlexWork(provider)
		if work.OpenAlexID == "" {
			return nil, fmt.Errorf("openalex: %w: missing canonical Work ID", errOpenAlexResponse)
		}
		results = append(results, work)
	}
	return results, nil
}

func (c *openAlexCall) lookup(ctx context.Context, id string) (openAlexProviderWork, error) {
	var work openAlexProviderWork
	if normalizeOpenAlexWorkID(id) != "" {
		body, err := c.request(ctx, "works/"+id, nil)
		if err != nil {
			return work, err
		}
		if err := json.Unmarshal(body, &work); err != nil {
			return work, fmt.Errorf("openalex: %w", errOpenAlexResponse)
		}
	} else {
		response, err := c.list(ctx, url.Values{"filter": {"doi:https://doi.org/" + id}, "per_page": {"5"}})
		if err != nil {
			return work, err
		}
		if len(response.Results) == 0 {
			return work, errOpenAlexNotFound
		}
		work = response.Results[0]
	}
	if normalizeOpenAlexWorkID(work.ID) == "" {
		return work, fmt.Errorf("openalex: %w: missing canonical Work ID", errOpenAlexResponse)
	}
	return work, nil
}

func (c *openAlexCall) list(ctx context.Context, params url.Values) (openAlexListResponse, error) {
	var response openAlexListResponse
	body, err := c.request(ctx, "works", params)
	if err != nil {
		return response, err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body, &fields); err != nil || len(fields["results"]) == 0 || fields["results"][0] != '[' {
		return response, fmt.Errorf("openalex: %w: missing results array", errOpenAlexResponse)
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return response, fmt.Errorf("openalex: %w: invalid list", errOpenAlexResponse)
	}
	return response, nil
}

func (c *openAlexCall) request(ctx context.Context, path string, params url.Values) ([]byte, error) {
	if err := validateOpenAlexURL(path, params); err != nil {
		return nil, err
	}
	u, _ := url.Parse(c.baseURL)
	u = u.JoinPath(path)
	u.RawQuery = params.Encode()
	req, err := yetwork.NewRequest(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("openalex: %w: build request", errOpenAlexInvalid)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		c.log(0, 0, nil, "")
		if ctx.Err() != nil {
			return nil, fmt.Errorf("openalex: %w: %w", errOpenAlexTemporary, ctx.Err())
		}
		return nil, fmt.Errorf("openalex: %w: transport failure", errOpenAlexTemporary)
	}
	defer resp.Body.Close()
	cost := openAlexHeaderCost(resp.Header)
	requestID := resp.Header.Get("X-Request-ID")
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.log(resp.StatusCode, cost, nil, requestID)
		if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(path, "works/") {
			return nil, fmt.Errorf("openalex: %w (%w)", errOpenAlexNotFound, &httpStatusError{StatusCode: resp.StatusCode})
		}
		return nil, openAlexStatusError(resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	body, err := security.ReadAllLimited(resp.Body, openAlexMaxResponse)
	if err != nil {
		c.log(resp.StatusCode, cost, nil, requestID)
		return nil, fmt.Errorf("openalex: %w: %w", errOpenAlexResponse, err)
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		c.log(resp.StatusCode, cost, nil, requestID)
		return nil, fmt.Errorf("openalex: %w: expected JSON object", errOpenAlexResponse)
	}
	c.responses = append(c.responses, jsontext.Value(body))
	var response openAlexListResponse
	if err := json.Unmarshal(body, &response); err != nil {
		response = openAlexListResponse{}
	}
	if response.Meta.CostUSD != 0 {
		cost = response.Meta.CostUSD
	}
	ids := []string{}
	if id := normalizeOpenAlexWorkID(stringValue(fields["id"])); id != "" {
		ids = append(ids, id)
	}
	for _, work := range response.Results {
		if id := normalizeOpenAlexWorkID(work.ID); id != "" {
			ids = append(ids, id)
		}
	}
	c.log(resp.StatusCode, cost, ids, requestID)
	return body, nil
}

func stringValue(raw jsontext.Value) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

func normalizeOpenAlexWork(work openAlexProviderWork) openAlexWork {
	authors, authorsTruncated := boundedOpenAlexLabels(len(work.Authorships), func(i int) string {
		return work.Authorships[i].Author.DisplayName
	}, openAlexAuthorLimit)
	topics, _ := boundedOpenAlexLabels(len(work.Topics), func(i int) string {
		return work.Topics[i].DisplayName
	}, openAlexTopicLimit)
	doi := normalizeOpenAlexDOI(work.DOI)
	abstract, state := reconstructOpenAlexAbstract(work.AbstractInvertedIndex)
	return openAlexWork{
		Abstract: abstract, AbstractState: state,
		Title:               work.Title,
		Year:                work.PublicationYear,
		Authors:             authors,
		AuthorsTruncated:    authorsTruncated,
		Topics:              topics,
		OpenAlexID:          normalizeOpenAlexWorkID(work.ID),
		DOI:                 doi,
		RetrievalReferences: openAlexRetrievalReferences(doi, append([]openAlexLocation{work.BestOALocation}, work.Locations...)...),
	}
}

func boundedOpenAlexLabels(count int, label func(int) string, limit int) ([]string, bool) {
	labels := make([]string, 0, min(count, limit))
	seen := make(map[string]struct{}, min(count, limit))
	truncated := false
	for i := 0; i < count; i++ {
		value := strings.TrimSpace(label(i))
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		if len(labels) == limit {
			truncated = true
			continue
		}
		seen[value] = struct{}{}
		labels = append(labels, value)
	}
	return labels, truncated
}

type openAlexReferenceSet struct {
	refs []openAlexRetrievalReference
	seen map[openAlexRetrievalReference]struct{}
}

func newOpenAlexReferenceSet(capacity int) *openAlexReferenceSet {
	return &openAlexReferenceSet{
		refs: make([]openAlexRetrievalReference, 0, capacity),
		seen: make(map[openAlexRetrievalReference]struct{}, capacity),
	}
}

func (s *openAlexReferenceSet) add(ref openAlexRetrievalReference) {
	if _, ok := s.seen[ref]; ok {
		return
	}
	s.seen[ref] = struct{}{}
	s.refs = append(s.refs, ref)
}

func openAlexRetrievalReferences(doi string, locations ...openAlexLocation) []openAlexRetrievalReference {
	refs := newOpenAlexReferenceSet(3)
	if id, ok := openAlexArXivID(doi); ok {
		refs.add(openAlexRetrievalReference{Kind: "arxiv", ID: id})
	}
	for _, location := range locations {
		for _, raw := range []string{location.PDFURL, location.LandingPageURL} {
			if normalized, ok := normalizeOpenAlexRetrievalURL(raw); ok {
				if id, ok := openAlexURLArXivID(normalized); ok {
					refs.add(openAlexRetrievalReference{Kind: "arxiv", ID: id})
				}
				refs.add(openAlexRetrievalReference{Kind: "url", URL: normalized})
			}
		}
	}
	return refs.refs
}

func openAlexArXivID(doi string) (string, bool) {
	const prefix = "10.48550/arxiv."
	if len(doi) <= len(prefix) || !strings.EqualFold(doi[:len(prefix)], prefix) {
		return "", false
	}
	return parseArXivID(doi[len(prefix):])
}

func normalizeOpenAlexRetrievalURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", false
	}
	return u.String(), true
}

func normalizeOpenAlexWorkID(raw string) string {
	id := strings.TrimSpace(raw)
	for _, prefix := range []string{"https://openalex.org/", "http://openalex.org/", "https://www.openalex.org/", "http://www.openalex.org/"} {
		if len(id) >= len(prefix) && strings.EqualFold(id[:len(prefix)], prefix) {
			id = strings.Trim(id[len(prefix):], "/")
			break
		}
	}
	if !openAlexWorkIDPattern.MatchString(id) {
		return ""
	}
	return "W" + id[1:]
}

func normalizeOpenAlexDOI(raw string) string {
	doi := strings.TrimSpace(raw)
	if len(doi) >= 4 && strings.EqualFold(doi[:4], "doi:") {
		doi = strings.TrimSpace(doi[4:])
	}
	if u, err := url.Parse(doi); err == nil && u.IsAbs() {
		if (u.Scheme != "http" && u.Scheme != "https") || !strings.EqualFold(u.Hostname(), "doi.org") || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
			return ""
		}
		unescaped, err := url.PathUnescape(strings.TrimPrefix(u.EscapedPath(), "/"))
		if err != nil {
			return ""
		}
		doi = unescaped
	}
	if len(doi) >= 4 && strings.EqualFold(doi[:4], "doi:") {
		doi = doi[4:]
	}
	doi = strings.TrimSpace(doi)
	if !openAlexDOIPattern.MatchString(doi) || strings.ContainsFunc(doi, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) || strings.Contains(doi, `\`) {
		return ""
	}
	for _, segment := range strings.Split(doi, "/") {
		if segment == "." || segment == ".." {
			return ""
		}
	}
	return strings.ToLower(doi)
}

func openAlexHeaderCost(header http.Header) float64 {
	for _, name := range []string{"X-RateLimit-Credits-Used", "X-OpenAlex-Cost", "X-OpenAlex-Cost-USD"} {
		if cost, err := strconv.ParseFloat(header.Get(name), 64); err == nil && cost > 0 {
			return cost
		}
	}
	return 0
}

func openAlexStatusError(status int, retryAfter string) error {
	httpErr := &httpStatusError{StatusCode: status}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("openalex: %w (%w)", errOpenAlexAuth, httpErr)
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return fmt.Errorf("openalex: %w (%w)", errOpenAlexInvalid, httpErr)
	case http.StatusRequestTimeout:
		return fmt.Errorf("openalex: %w (%w)", errOpenAlexTemporary, httpErr)
	case http.StatusTooManyRequests:
		guidance := safeOpenAlexRetryAfter(retryAfter)
		if guidance == "" {
			guidance = "retry after the provider limit resets"
		}
		return fmt.Errorf("openalex: %w (%w); %s", errOpenAlexRateLimit, httpErr, guidance)
	default:
		if status >= 500 && status <= 599 {
			return fmt.Errorf("openalex: %w (%w); retry later", errOpenAlexTemporary, httpErr)
		}
		return fmt.Errorf("openalex: %w (%w)", errOpenAlexResponse, httpErr)
	}
}

func safeOpenAlexRetryAfter(value string) string {
	if seconds, err := strconv.ParseUint(value, 10, 31); err == nil {
		return fmt.Sprintf("retry after %d seconds", seconds)
	}
	if when, err := http.ParseTime(value); err == nil {
		return "retry after " + when.UTC().Format(time.RFC1123)
	}
	return ""
}

func (c *openAlexCall) log(status int, cost float64, ids []string, requestID string) {
	appendOpenAlexLog(openAlexLogLine{
		TS:        time.Now().Unix(),
		Operation: c.input.Operation, ID: c.input.ID, Query: c.input.Query,
		Status:    status,
		CostUSD:   cost,
		IDs:       slices.Clone(ids),
		RequestID: requestID,
	})
}

func appendOpenAlexLog(line openAlexLogLine) {
	data, err := json.Marshal(line)
	if err != nil {
		slog.Warn("openalex log marshal failed", "err", err)
		return
	}
	data = append(data, '\n')
	logPath := filepath.Join(security.SessionOutDir, "openalex.jsonl")
	if err := store.AppendFile(logPath, data); err != nil {
		slog.Warn("openalex log append failed", "err", err)
	}
}

type openAlexFormatter struct{}

func (openAlexFormatter) Summary(input jsontext.Value, _ string) string {
	var in openAlexInput
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	if in.Operation == "search" {
		return "search: " + strings.TrimSpace(in.Query)
	}
	return in.Operation + ": " + strings.TrimSpace(in.ID)
}

func openAlexURLArXivID(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Hostname(), "arxiv.org") || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	for _, prefix := range []string{"/abs/", "/pdf/", "/e-print/"} {
		if suffix, ok := strings.CutPrefix(u.Path, prefix); ok {
			return parseArXivID(strings.TrimSuffix(suffix, ".pdf"))
		}
	}
	return "", false
}

func reconstructOpenAlexAbstract(raw jsontext.Value) (string, string) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", "missing"
	}
	var index map[string][]jsontext.Value
	if err := json.Unmarshal(raw, &index); err != nil || len(index) == 0 {
		return "", "malformed"
	}
	positions := map[int]string{}
	maxPosition := -1
	for word, offsets := range index {
		if strings.TrimSpace(word) == "" || len(offsets) == 0 {
			return "", "malformed"
		}
		for _, rawOffset := range offsets {
			var offset int
			if string(rawOffset) == "null" {
				return "", "malformed"
			}
			if err := json.Unmarshal(rawOffset, &offset); err != nil {
				return "", "malformed"
			}
			if offset < 0 {
				return "", "malformed"
			}
			if _, exists := positions[offset]; exists {
				return "", "malformed"
			}
			positions[offset] = word
			maxPosition = max(maxPosition, offset)
		}
	}
	if maxPosition != len(positions)-1 {
		return "", "malformed"
	}
	var b strings.Builder
	length := 0
	for i := 0; i < len(positions); i++ {
		word := positions[i]
		separator := ""
		if i != 0 {
			separator = " "
		}
		piece := separator + word
		size := utf8.RuneCountInString(piece)
		if size > openAlexAbstractLimit-length {
			for _, r := range piece {
				if length == openAlexAbstractLimit {
					break
				}
				b.WriteRune(r)
				length++
			}
			return b.String(), "truncated"
		}
		b.WriteString(piece)
		length += size
	}
	return b.String(), "complete"
}

func validateOpenAlexURL(path string, params url.Values) error {
	upstream := "https://api.openalex.org/" + path
	if query := params.Encode(); query != "" {
		upstream += "?" + query
	}
	if len(upstream) > openAlexMaxURL {
		return fmt.Errorf("openalex: %w: encoded URL exceeds 4094 bytes", errOpenAlexInvalid)
	}
	return nil
}
