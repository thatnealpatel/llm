package supermarket

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

const (
	issueCloseQueueSize  = 100
	issueCloseTimeout    = 45 * time.Second
	issueCommentTimeout  = 45 * time.Second
	issueRetryCooldown   = time.Minute
	issueCommentPageSize = "100"
	issueRepoPath        = "/gh/repos/thatnealpatel/yah"
)

var (
	issueFix              = regexp.MustCompile(`\bFixes[ \t]+#([0-9]+)\b`)
	issueProject          = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	errIssueProject       = errors.New("Gerrit project is not a GitHub repository name")
	errIssueCloseStatus   = errors.New("unexpected issue close status")
	errIssueCloseQueue    = errors.New("issue close queue is full")
	issueMention          = regexp.MustCompile(`\b\w+[ \t]+#([0-9]+)\b`)
	errIssueCommit        = errors.New("missing Gerrit commit message")
	errIssueCommentStatus = errors.New("unexpected issue comment status")
	errIssueCommentPage   = errors.New("invalid issue comment page")
)

type issueUpdateState struct {
	updated string
	retryAt time.Time // zero after a successful sync
}

func (w *clWatcher) syncIssueMentions(ctx context.Context, pending []watchedCL) {
	for _, cl := range pending {
		if ctx.Err() != nil {
			return
		}
		if state, ok := w.issueUpdates[cl.Number]; ok && state.updated == cl.Updated &&
			(state.retryAt.IsZero() || time.Now().Before(state.retryAt)) {
			continue
		}
		state := issueUpdateState{updated: cl.Updated}
		if err := w.commentOnMentionedIssues(ctx, cl.Number); err != nil {
			state.retryAt = time.Now().Add(issueRetryCooldown)
			w.logger.Error("sync CL issue mentions", "cl", cl.Number, "err", err)
		}
		w.issueUpdates[cl.Number] = state
	}
}

func (w *clWatcher) commentOnMentionedIssues(ctx context.Context, cl int) error {
	message, err := w.commitMessage(ctx, cl)
	if err != nil {
		return err
	}
	issues := mentionedIssueNumbers(message)
	if len(issues) == 0 {
		return nil
	}
	resolveCtx, cancel := context.WithTimeout(ctx, clRequestTimeout)
	defer cancel()
	proxy, err := yetwork.ResolveService(resolveCtx, w.localClient, security.TagProxy, security.UntrustedPort)
	if err != nil {
		return err
	}
	body := fmt.Sprintf("[CL %d](http://supermarket:9999/gerrit/c/yah/+/%d) mentions this issue.", cl, cl)
	var syncErr error
	for _, issue := range issues {
		if err := w.ensureIssueComment(ctx, proxy, issue, body); err != nil {
			syncErr = errors.Join(syncErr, fmt.Errorf("issue #%d: %w", issue, err))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return syncErr
}

func (w *clWatcher) commitMessage(ctx context.Context, cl int) (string, error) {
	var commit struct {
		Message string `json:"message"`
	}
	if err := w.get(ctx, fmt.Sprintf("/gerrit/a/changes/%d/revisions/current/commit", cl), nil, &commit); err != nil {
		return "", err
	}
	if commit.Message == "" {
		return "", errIssueCommit
	}
	return commit.Message, nil
}

func mentionedIssueNumbers(message string) []int {
	return issueNumbers(message, issueMention)
}

func issueNumbers(message string, pattern *regexp.Regexp) []int {
	var issues []int
	seen := make(map[int]bool)
	for _, match := range pattern.FindAllStringSubmatchIndex(message, -1) {
		// Check the left boundary without
		// consuming the separator between
		// mentions.
		if match[0] > 0 {
			switch message[match[0]-1] {
			case '/', '.', '-':
				continue
			}
		}
		issue, err := strconv.Atoi(message[match[2]:match[3]])
		if err == nil && issue > 0 && !seen[issue] {
			seen[issue] = true
			issues = append(issues, issue)
		}
	}
	return issues
}

// With one writer, the exact body on this issue is durable evidence for the
// CL/issue pair. Every POST attempt, including after ambiguous failures,
// starts with a fresh lookup.
func (w *clWatcher) ensureIssueComment(ctx context.Context, proxy string, issue int, body string) error {
	ctx, cancel := context.WithTimeout(ctx, issueCommentTimeout)
	defer cancel()
	target := url.URL{
		Scheme: "http",
		Host:   proxy,
		Path:   fmt.Sprintf("%s/issues/%d/comments", issueRepoPath, issue),
	}
	shouldPost, err := w.shouldPostIssueComment(ctx, target, body)
	if err != nil || !shouldPost {
		return err
	}
	data, err := json.Marshal(struct {
		Body string `json:"body"`
	}{body})
	if err != nil {
		return err
	}
	resp, err := w.issueRequest(ctx, http.MethodPost, target.String(), bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("post: %w: %d", errIssueCommentStatus, resp.StatusCode)
	}
	return nil
}

func (w *clWatcher) shouldPostIssueComment(ctx context.Context, target url.URL, body string) (bool, error) {
	query := url.Values{"per_page": {issueCommentPageSize}}
	for page := 1; ; page++ {
		query.Set("page", strconv.Itoa(page))
		target.RawQuery = query.Encode()
		resp, err := w.issueRequest(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return false, err
		}
		switch resp.StatusCode {
		case http.StatusNotFound, http.StatusGone:
			resp.Body.Close()
			return false, nil
		case http.StatusOK:
		default:
			resp.Body.Close()
			return false, fmt.Errorf("list: %w: %d", errIssueCommentStatus, resp.StatusCode)
		}
		var comments []struct {
			Body *string `json:"body"`
		}
		err = json.UnmarshalRead(resp.Body, &comments)
		resp.Body.Close()
		if err != nil {
			return false, err
		}
		if comments == nil {
			return false, errIssueCommentPage
		}
		for _, c := range comments {
			if c.Body == nil {
				return false, errIssueCommentPage
			}
			if *c.Body == body {
				return false, nil
			}
		}
		if len(comments) == 0 {
			return true, nil
		}
	}
}

func (w *clWatcher) issueRequest(ctx context.Context, method, target string, body io.Reader) (*http.Response, error) {
	req, err := yetwork.NewRequest(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return w.client.Do(req)
}

func (w *clWatcher) queueIssueClosure(cl watchedCL) {
	select {
	case w.issueClosures <- cl:
	default:
		w.logger.Warn("queue merged CL issues", "cl", cl.Number, "project", cl.Project, "issue", "unknown", "err", errIssueCloseQueue)
	}
}

func (w *clWatcher) runIssueClosures(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case cl := <-w.issueClosures:
			w.closeFixedIssues(ctx, cl)
		}
	}
}

func (w *clWatcher) closeFixedIssues(ctx context.Context, cl watchedCL) {
	ctx, cancel := context.WithTimeout(ctx, issueCloseTimeout)
	defer cancel()
	message, err := w.commitMessage(ctx, cl.Number)
	if err != nil {
		w.logger.Warn("read merged CL commit", "cl", cl.Number, "project", cl.Project, "issue", "unknown", "err", err)
		return
	}
	issues := fixedIssueNumbers(message)
	if len(issues) == 0 {
		return
	}
	var proxy string
	if !issueProject.MatchString(cl.Project) || cl.Project == "." || cl.Project == ".." {
		err = errIssueProject
	} else {
		proxy, err = w.issueProxy(ctx)
	}
	for _, issue := range issues {
		closeErr := err
		if closeErr == nil {
			closeErr = w.closeIssue(ctx, proxy, cl.Project, issue)
		}
		if closeErr != nil {
			w.logger.Warn("close merged CL issue", "cl", cl.Number, "project", cl.Project, "issue", issue, "err", closeErr)
		}
	}
}

func fixedIssueNumbers(message string) []int {
	return issueNumbers(message, issueFix)
}

func (w *clWatcher) issueProxy(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, clRequestTimeout)
	defer cancel()
	return yetwork.ResolveService(ctx, w.localClient, security.TagProxy, security.UntrustedPort)
}

func (w *clWatcher) closeIssue(ctx context.Context, proxy, project string, issue int) error {
	ctx, cancel := context.WithTimeout(ctx, clRequestTimeout)
	defer cancel()
	target := url.URL{
		Scheme: "http",
		Host:   proxy,
		Path:   fmt.Sprintf("/gh/repos/thatnealpatel/%s/issues/%d", project, issue),
	}
	// PATCH also succeeds for an already closed issue; no read or replay is
	// needed.
	resp, err := w.issueRequest(ctx, http.MethodPatch, target.String(), strings.NewReader(`{"state":"closed","state_reason":"completed"}`))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %d", errIssueCloseStatus, resp.StatusCode)
	}
	return nil
}
