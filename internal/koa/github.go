package koa

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"patel.codes/llm/internal/gerrit"
	"patel.codes/llm/internal/security"
)

const githubAccept = "application/vnd.github+json"

type issueRef struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
}

type issuePatch struct {
	Title       *string `json:"title,omitzero"`
	Body        *string `json:"body,omitzero"`
	State       *string `json:"state,omitzero"`
	StateReason *string `json:"state_reason,omitzero"`
}

type commentRequest struct {
	Body string `json:"body"`
}

type label struct {
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type searchResult struct {
	TotalCount        int              `json:"total_count"`
	IncompleteResults bool             `json:"incomplete_results"`
	Items             []jsontext.Value `json:"items"`
}

func (k *koa) github(ctx context.Context, method string, parts []string, query url.Values, body, v any) (http.Header, error) {
	base, err := k.base(ctx, security.TagProxy)
	if err != nil {
		return nil, err
	}
	rawURL, err := url.JoinPath(base, append([]string{"gh"}, parts...)...)
	if err != nil {
		return nil, err
	}
	if len(query) > 0 {
		rawURL += "?" + query.Encode()
	}
	return k.githubURL(ctx, method, rawURL, body, v)
}

func (k *koa) githubURL(ctx context.Context, method, rawURL string, body, v any) (http.Header, error) {
	data, header, err := k.do(ctx, method, rawURL, githubAccept, body)
	if err != nil {
		return nil, err
	}
	if v != nil {
		if err := json.Unmarshal(data, v); err != nil {
			return nil, fmt.Errorf("decode %s: %w", rawURL, err)
		}
	}
	return header, nil
}

func repoArgs(verb string, args []string, wantNumber bool) (string, int, []string, error) {
	usage := fmt.Errorf("usage: koa issue %s <owner/repo> <num> [flags]", verb)
	if !wantNumber {
		usage = fmt.Errorf("usage: koa %s <owner/repo> [flags]", verb)
	}
	if len(args) == 0 || strings.Count(args[0], "/") != 1 || strings.HasPrefix(args[0], "-") {
		return "", 0, nil, usage
	}
	if !wantNumber {
		return args[0], 0, args[1:], nil
	}
	if len(args) < 2 {
		return "", 0, nil, usage
	}
	n, err := strconv.Atoi(args[1])
	if err != nil || n < 1 {
		return "", 0, nil, fmt.Errorf("invalid issue number %q", args[1])
	}
	return args[0], n, args[2:], nil
}

func issueParts(repo string, number int, rest ...string) []string {
	parts := append(strings.Split(repo, "/"), "issues")
	if number > 0 {
		parts = append(parts, strconv.Itoa(number))
	}
	return append([]string{"repos"}, append(parts, rest...)...)
}

func readBody(inline, file string, required bool) (string, error) {
	switch {
	case inline != "" && file != "":
		return "", errors.New("-body and -file are mutually exclusive")
	case file != "":
		b, err := os.ReadFile(file)
		return string(b), err
	case inline == "" && required:
		return "", errors.New("exactly one of -body or -file is required")
	}
	return inline, nil
}

func remoteRepository(raw string) string {
	path := raw
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		path = u.Path
	} else if before, after, ok := strings.Cut(raw, ":"); ok && !strings.Contains(before, "/") {
		path = after
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(path, ".git"), "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	for _, part := range parts[:len(parts)-1] {
		if part == "gerrit" {
			return ""
		}
	}
	return parts[len(parts)-2] + "/" + parts[len(parts)-1]
}

func (k *koa) provenance(ctx context.Context, target string) string {
	if !strings.HasPrefix(k.env.SessionTag, "Yah-Session: ") {
		return ""
	}
	s := "\n\n" + k.env.SessionTag
	repo, err := gerrit.OpenRepo(ctx)
	if err != nil {
		return s
	}
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return s
	}
	names := []string{"origin", "upstream"}
	for _, name := range slices.Sorted(maps.Keys(remotes)) {
		if name != "origin" && name != "upstream" {
			names = append(names, name)
		}
	}
	var remoteURL string
	for _, name := range names {
		raw, ok := remotes[name]
		if !ok {
			continue
		}
		remoteURL = raw
		break
	}
	if remoteURL == "" || strings.EqualFold(remoteRepository(remoteURL), target) {
		return s
	}
	head, err := repo.Head(ctx)
	if err != nil {
		return s
	}
	return s + "\nYah-Source: " + remoteURL + "@" + head[:min(len(head), 12)]
}

func (k *koa) issueView(ctx context.Context, args []string) error {
	repo, n, rest, err := repoArgs("view", args, true)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return errors.New("usage: koa issue view <owner/repo> <num>")
	}
	var issue jsontext.Value
	if _, err := k.github(ctx, http.MethodGet, issueParts(repo, n), nil, nil, &issue); err != nil {
		return err
	}
	return writeJSON(k.env.Stdout, issue)
}

func (k *koa) issueCreate(ctx context.Context, args []string) error {
	repo, _, rest, err := repoArgs("issue create", args, false)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("issue create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	title := fs.String("title", "", "")
	inline := fs.String("body", "", "")
	file := fs.String("file", "", "")
	labelCSV := fs.String("label", "", "")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if *title == "" || fs.NArg() != 0 {
		return errors.New("usage: koa issue create <owner/repo> -title <t> [-body <b>|-file <f>] [-label <l>]")
	}
	body, err := readBody(*inline, *file, false)
	if err != nil {
		return err
	}
	var labels []string
	for l := range strings.SplitSeq(*labelCSV, ",") {
		if l = strings.TrimSpace(l); l != "" {
			labels = append(labels, l)
		}
	}
	req := struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels,omitempty"`
	}{*title, body + k.provenance(ctx, repo), labels}
	var created struct {
		issueRef
		Labels []label `json:"labels"`
	}
	if _, err := k.github(ctx, http.MethodPost, issueParts(repo, 0), nil, req, &created); err != nil {
		return err
	}
	var missing []string
	for _, want := range labels {
		found := false
		for _, got := range created.Labels {
			found = found || got.Name == want
		}
		if !found {
			missing = append(missing, want)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("created issue #%d (%s) without requested labels %s; do not retry issue creation", created.Number, created.HTMLURL, strings.Join(missing, ", "))
	}
	return writeJSON(k.env.Stdout, created.issueRef)
}

func (k *koa) issueEdit(ctx context.Context, args []string) error {
	repo, n, rest, err := repoArgs("edit", args, true)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("issue edit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	title := fs.String("title", "", "")
	body := fs.String("body", "", "")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	var patch issuePatch
	if *title != "" {
		patch.Title = title
	}
	if *body != "" {
		patch.Body = body
	}
	if patch.Title == nil && patch.Body == nil || fs.NArg() != 0 {
		return errors.New("usage: koa issue edit <owner/repo> <num> [-title <t>] [-body <b>]")
	}
	return k.patchIssue(ctx, repo, n, patch, "")
}

func (k *koa) issueComment(ctx context.Context, args []string) error {
	repo, n, rest, err := repoArgs("comment", args, true)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("issue comment", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	inline := fs.String("body", "", "")
	file := fs.String("file", "", "")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: koa issue comment <owner/repo> <num> [-body <b>|-file <f>]")
	}
	body, err := readBody(*inline, *file, true)
	if err != nil {
		return err
	}
	var comment struct {
		HTMLURL string `json:"html_url"`
	}
	if _, err := k.github(ctx, http.MethodPost, issueParts(repo, n, "comments"), nil, commentRequest{body + k.provenance(ctx, repo)}, &comment); err != nil {
		return err
	}
	return writeJSON(k.env.Stdout, comment)
}

func (k *koa) issueClose(ctx context.Context, args []string) error {
	repo, n, rest, err := repoArgs("close", args, true)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("issue close", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	reason := fs.String("r", "completed", "")
	dupeof := fs.Int("dupeof", 0, "")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	state, why := "closed", strings.ReplaceAll(*reason, " ", "_")
	switch {
	case fs.NArg() != 0 || *dupeof < 0:
		return errors.New(`usage: koa issue close <owner/repo> <num> [-r completed|"not planned"] [-dupeof <n>]`)
	case *dupeof > 0 && why != "completed":
		return errors.New("-r and -dupeof are mutually exclusive")
	case *dupeof > 0:
		why = "duplicate"
	case why != "completed" && why != "not_planned":
		return fmt.Errorf(`invalid -r %q; want completed or "not planned"`, *reason)
	}
	comment := ""
	if *dupeof > 0 {
		comment = fmt.Sprintf("Duplicate of #%d", *dupeof)
	}
	return k.patchIssue(ctx, repo, n, issuePatch{State: &state, StateReason: &why}, comment)
}

func (k *koa) issueReopen(ctx context.Context, args []string) error {
	repo, n, rest, err := repoArgs("reopen", args, true)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("issue reopen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	comment := fs.String("c", "", "")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: koa issue reopen <owner/repo> <num> [-c <comment>]")
	}
	state, why := "open", "reopened"
	return k.patchIssue(ctx, repo, n, issuePatch{State: &state, StateReason: &why}, *comment)
}

func (k *koa) patchIssue(ctx context.Context, repo string, n int, patch issuePatch, comment string) error {
	var ref issueRef
	if _, err := k.github(ctx, http.MethodPatch, issueParts(repo, n), nil, patch, &ref); err != nil {
		return err
	}
	if comment != "" {
		if _, err := k.github(ctx, http.MethodPost, issueParts(repo, n, "comments"), nil, commentRequest{comment + k.provenance(ctx, repo)}, nil); err != nil {
			return err
		}
	}
	return writeJSON(k.env.Stdout, ref)
}

func (k *koa) labelList(ctx context.Context, args []string) error {
	repo, _, rest, err := repoArgs("label list", args, false)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return errors.New("usage: koa label list <owner/repo>")
	}
	all := []label{}
	var page []label
	header, err := k.github(ctx, http.MethodGet, append([]string{"repos"}, append(strings.Split(repo, "/"), "labels")...), url.Values{"per_page": {"100"}}, nil, &page)
	for {
		if err != nil {
			return err
		}
		all = append(all, page...)
		next := nextLink(header.Get("Link"))
		if next == "" {
			return writeJSON(k.env.Stdout, all)
		}
		page = nil
		header, err = k.githubURL(ctx, http.MethodGet, next, nil, &page)
	}
}

func (k *koa) searchIssues(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: koa search issues <query>")
	}
	result := searchResult{Items: []jsontext.Value{}}
	var page searchResult
	header, err := k.github(ctx, http.MethodGet, []string{"search", "issues"}, url.Values{"q": {strings.Join(args, " ")}, "per_page": {"100"}}, nil, &page)
	result.TotalCount, result.IncompleteResults = page.TotalCount, page.IncompleteResults
	for {
		if err != nil {
			return err
		}
		result.Items = append(result.Items, page.Items...)
		next := nextLink(header.Get("Link"))
		if next == "" {
			return writeJSON(k.env.Stdout, result)
		}
		page = searchResult{}
		header, err = k.githubURL(ctx, http.MethodGet, next, nil, &page)
	}
}

func nextLink(header string) string {
	for part := range strings.SplitSeq(header, ",") {
		ref, params, ok := strings.Cut(part, ";")
		ref = strings.TrimSpace(ref)
		if ok && strings.Contains(params, `rel="next"`) && strings.HasPrefix(ref, "<") && strings.HasSuffix(ref, ">") {
			return ref[1 : len(ref)-1]
		}
	}
	return ""
}
