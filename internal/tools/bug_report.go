package tools

import (
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"text/template"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/security"
)

var (
	errBugReportEmpty           = errors.New("content cannot be empty")
	errBugReportOversize        = errors.New("content exceeds 64KiB limit")
	errBugReportFileUnavailable = errors.New("bug report filing is unavailable")

	//go:embed templates/bugreport.md
	bugReportBodyRaw      string
	bugReportBodyTemplate = template.Must(template.New("bugreport").
				Option("missingkey=error").
				Parse(bugReportBodyRaw))
)

const (
	BugReportName        = "tool_bug_report"
	bugReportDescription = `File a bug report as a GitHub issue. Pass a markdown body: first line "# <title>" then the report body. The environment table (host, versions, session) is appended automatically.`
)

var bugReportSchema = Parameters{
	Properties: map[string]Property{
		"content": {Type: "string", Description: "Markdown body of the bug report (max 64KiB)"},
	},
	Required: []string{"content"},
}

// FileBugFunc files a bug through the proxy and returns its issue number and
// URL.
type FileBugFunc func(ctx context.Context, title, body string) (issueNum int, url string, err error)

// DepositFunc publishes the current session's debug corpus
// to supermarket. It returns the canonical retrieval URL.
type DepositFunc func(ctx context.Context) (string, error)

// BugReportParams groups the injected
// dependencies for [BugReportTool].
type BugReportParams struct {
	File             FileBugFunc
	HumanDescription string
	OriginMetadata   *InvocationMetadata
}

type BugReport struct {
	attempted  atomic.Bool
	definition *Definition
	params     *BugReportParams
}

func BugReportTool(p *BugReportParams) *BugReport {
	def := &Definition{
		Name:        BugReportName,
		Description: bugReportDescription,
		Schema:      bugReportSchema,
		Verb:        "bug",
		Formatter:   bugReportFormatter{},
	}
	if p == nil {
		p = &BugReportParams{}
	}
	if p.OriginMetadata != nil {
		def.Terminal = true
	}
	return &BugReport{definition: def, params: p}
}

func (t *BugReport) Definition() *Definition {
	return t.definition
}

type bugReportInput struct {
	Content string `json:"content"`
}

type bugReportTemplateData struct {
	Body         string
	HumanQuote   string
	Environment  debug.BugData
	SystemPrompt string
}

func (t *BugReport) Run(ctx context.Context, input jsontext.Value) Result {
	in, err := Unmarshal[bugReportInput](bugReportSchema, input)
	if err != nil {
		return Result{Error: fmt.Errorf("invalid bug report input: %w", err)}
	}
	if in.Content == "" {
		return Result{Error: errBugReportEmpty}
	}
	if len(in.Content) > debug.MaxBugReportMarkdownBytes {
		return Result{Error: fmt.Errorf("%w (%d bytes)", errBugReportOversize, len(in.Content))}
	}

	title, body, ok := debug.ExtractBugReport(in.Content)
	if !ok {
		return Result{Error: errBugReportEmpty}
	}
	authority, err := bugReportAuthority(ctx)
	if err != nil {
		return Result{Error: err}
	}
	metadata := invocationMetadata(ctx)
	p := t.params
	if p.OriginMetadata != nil {
		metadata = *p.OriginMetadata
	}

	env := debug.BugData{
		Model:     metadata.Model,
		Effort:    metadata.Effort,
		Rev:       security.BuildVersion(),
		GoVersion: runtime.Version(),
		SessionID: authority.SessionID,
		Subagent:  metadata.Slug,
		AgentID:   metadata.AgentID,
	}
	if h, err := os.Hostname(); err == nil {
		env.Host = h
	}

	if authority.Deposit != nil {
		name, err := authority.Deposit(ctx)
		if err != nil {
			slog.Warn("bug report: deposit failed", "err", err)
		} else if name != "" {
			env.Deposit = name
		}
	}

	var rendered strings.Builder
	if err := bugReportBodyTemplate.Execute(&rendered, bugReportTemplateData{
		Body:         body,
		HumanQuote:   quoteHumanDescription(p.HumanDescription),
		Environment:  env,
		SystemPrompt: metadata.SystemPrompt,
	}); err != nil {
		return Result{Error: fmt.Errorf("render bug report: %w", err)}
	}

	if p.File == nil {
		return Result{Error: errBugReportFileUnavailable}
	}
	if p.OriginMetadata != nil && t.attempted.Swap(true) {
		return Result{Error: errors.New("filing already attempted for this /bug; do not retry")}
	}
	_, url, err := p.File(ctx, title, rendered.String())
	if err != nil {
		return Result{Error: fmt.Errorf("file bug: %w", err)}
	}

	return Result{Output: url}
}

func quoteHumanDescription(text string) string {
	if text == "" {
		return ""
	}
	var quote strings.Builder
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	for line := range strings.SplitSeq(text, "\n") {
		if quote.Len() != 0 {
			quote.WriteByte('\n')
		}
		quote.WriteByte('>')
		if line != "" {
			quote.WriteByte(' ')
			quote.WriteString(line)
		}
	}
	return quote.String()
}
