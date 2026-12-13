package debug

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"patel.codes/llm/internal/yetwork"
)

// MaxBugReportMarkdownBytes is the tool
// input limit before environment metadata
// is appended.
const MaxBugReportMarkdownBytes = 64 << 10

var ErrReportingDisabled = errors.New("reporting disabled: configure reporting URLs in ~/.config/yah/config.toml")

type BugData struct {
	Model     string
	Effort    string
	Rev       string
	GoVersion string
	SessionID string
	Subagent  string
	AgentID   string
	Host      string
	Deposit   string
}

// ExtractBugReport splits a bug-report buffer into title and
// body. A leading `# ` heading is stripped to the title; without
// one, the first line is used raw. Returns ok=false for empty or
// whitespace-only input.
func ExtractBugReport(s string) (title, body string, ok bool) {
	if strings.TrimSpace(s) == "" {
		return "", "", false
	}
	lines := strings.Split(s, "\n")
	idx := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "# ") {
			idx = i
			break
		}
	}
	if idx == -1 {
		first, rest, _ := strings.Cut(s, "\n")
		return strings.TrimSpace(first), rest, true
	}
	title = strings.TrimSpace(strings.TrimPrefix(lines[idx], "# "))
	body = strings.Join(append(lines[:idx:idx], lines[idx+1:]...), "\n")
	return title, body, true
}

// FileBug posts an issue to the complete configured report URL.
func FileBug(ctx context.Context, client *http.Client, reportURL, title, body string) (int, string, error) {
	if reportURL == "" {
		return 0, "", ErrReportingDisabled
	}
	payload, err := json.Marshal(struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels"`
	}{
		Title:  title,
		Body:   body,
		Labels: []string{"bug", "auto-filed"},
	})
	if err != nil {
		return 0, "", fmt.Errorf("bug: marshal: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, reportingRequestTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(ctx, http.MethodPost, reportURL, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("bug: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("bug: post: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		return 0, "", fmt.Errorf("bug: %w %s", ErrRemoteStatus, resp.Status)
	}
	var result struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return 0, "", fmt.Errorf("bug: decode response: %w", err)
	}
	return result.Number, result.HTMLURL, nil
}
