package koa

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"patel.codes/llm/internal/security"
)

const (
	gerritMagic   = ")]}'\n"
	patchSetLevel = "/PATCHSET_LEVEL"
)

func (k *koa) gerrit(ctx context.Context, method string, parts []string, query url.Values, body any) ([]byte, error) {
	data, err := k.gerritRequest(ctx, method, parts, query, "application/json", body)
	return bytes.TrimPrefix(data, []byte(gerritMagic)), err
}

func (k *koa) gerritRequest(ctx context.Context, method string, parts []string, query url.Values, accept string, body any) ([]byte, error) {
	base := "https://go-review.googlesource.com"
	var elem []string
	if k.env.Gerrit != "go" {
		var err error
		base, err = k.base(ctx, security.TagSupermarket)
		if err != nil {
			return nil, err
		}
		elem = []string{"gerrit", "a"}
	}
	for _, p := range parts {
		elem = append(elem, url.PathEscape(p))
	}
	rawURL, err := url.JoinPath(base, elem...)
	if err != nil {
		return nil, err
	}
	if len(query) > 0 {
		rawURL += "?" + query.Encode()
	}
	data, _, err := k.do(ctx, method, rawURL, accept, body)
	return data, err
}

func (k *koa) gerritJSON(ctx context.Context, parts []string, query url.Values, v any) error {
	data, err := k.gerrit(ctx, http.MethodGet, parts, query, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decode %s: %w", strings.Join(parts, "/"), err)
	}
	return nil
}

func (k *koa) changeDetail(ctx context.Context, change string) (*changeDetail, error) {
	q := url.Values{"o": {"ALL_REVISIONS", "DETAILED_LABELS", "MESSAGES", "DETAILED_ACCOUNTS"}}
	var d changeDetail
	if err := k.gerritJSON(ctx, []string{"changes", change, "detail"}, q, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

func (k *koa) revisionMergeable(ctx context.Context, change, revision string) (*bool, error) {
	var m struct {
		Mergeable  *bool  `json:"mergeable"`
		SubmitType string `json:"submit_type"`
	}
	if err := k.gerritJSON(ctx, []string{"changes", change, "revisions", revision, "mergeable"}, nil, &m); err != nil {
		return nil, err
	}
	if m.Mergeable == nil {
		return nil, fmt.Errorf("revision %s: missing mergeable result", revision)
	}
	// Gerrit omits submit_type when the
	// revision is no longer current or the
	// change is abandoned. Its false is a
	// placeholder, not a computation.
	if m.SubmitType == "" {
		return nil, nil
	}
	return m.Mergeable, nil
}

func (k *koa) changeComments(ctx context.Context, change string) (map[string][]commentInfo, error) {
	m := map[string][]commentInfo{}
	if err := k.gerritJSON(ctx, []string{"changes", change, "comments"}, nil, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (k *koa) revisionFiles(ctx context.Context, change, revision string) (map[string]jsontext.Value, error) {
	m := map[string]jsontext.Value{}
	if err := k.gerritJSON(ctx, []string{"changes", change, "revisions", revision, "files"}, nil, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (k *koa) fileContent(ctx context.Context, change, revision, path string) (string, error) {
	var content string
	if err := k.gerritJSON(ctx, []string{"changes", change, "revisions", revision, "files", path, "content"}, nil, &content); err != nil {
		return "", err
	}
	return content, nil
}

func (k *koa) postReview(ctx context.Context, change, revision string, in *reviewInput) error {
	_, err := k.gerrit(ctx, http.MethodPost, []string{"changes", change, "revisions", revision, "review"}, nil, in)
	return err
}

func (k *koa) queryChanges(ctx context.Context, query string, limit int) ([]changeDetail, error) {
	q := url.Values{"q": {query}}
	if limit > 0 {
		q.Set("n", fmt.Sprint(limit))
	}
	var list []changeDetail
	if err := k.gerritJSON(ctx, []string{"changes"}, q, &list); err != nil {
		return nil, err
	}
	return list, nil
}

type accountInfo struct {
	ID       *int   `json:"_account_id,omitzero"`
	Name     string `json:"name,omitempty"`
	Email    string `json:"email,omitempty"`
	Username string `json:"username,omitempty"`
}

type commentRange struct {
	StartLine int `json:"start_line"`
	StartChar int `json:"start_character"`
	EndLine   int `json:"end_line"`
	EndChar   int `json:"end_character"`
}

type commentInfo struct {
	ID         string        `json:"id"`
	PatchSet   int           `json:"patch_set"`
	CommitID   string        `json:"commit_id"`
	InReplyTo  string        `json:"in_reply_to,omitempty"`
	Message    string        `json:"message"`
	Unresolved bool          `json:"unresolved"`
	Author     *accountInfo  `json:"author,omitzero"`
	Side       string        `json:"side,omitempty"`
	Parent     int           `json:"parent,omitzero"`
	Line       int           `json:"line,omitzero"`
	Range      *commentRange `json:"range,omitzero"`
}

type commentInput struct {
	Message    string        `json:"message"`
	InReplyTo  string        `json:"in_reply_to,omitempty"`
	Unresolved bool          `json:"unresolved"`
	Side       string        `json:"side,omitempty"`
	Parent     int           `json:"parent,omitzero"`
	Line       int           `json:"line,omitzero"`
	Range      *commentRange `json:"range,omitzero"`
}

type reviewInput struct {
	Comments map[string][]commentInput `json:"comments"`
}

type revisionInfo struct {
	Number int `json:"_number"`
}

type labelInfo struct {
	Value int        `json:"value"`
	All   []voteInfo `json:"all,omitempty"`
}

type voteInfo struct {
	Value int `json:"value"`
	accountInfo
}

type changeMessage struct {
	Author  *accountInfo `json:"author,omitzero"`
	Message string       `json:"message"`
}

type changeDetail struct {
	ID                     string                  `json:"id"`
	Project                string                  `json:"project"`
	Number                 int                     `json:"_number"`
	Status                 string                  `json:"status"`
	Subject                string                  `json:"subject"`
	CurrentRevision        string                  `json:"current_revision"`
	Revisions              map[string]revisionInfo `json:"revisions"`
	Labels                 map[string]labelInfo    `json:"labels"`
	Messages               []changeMessage         `json:"messages"`
	UnresolvedCommentCount *int                    `json:"unresolved_comment_count"`
}
