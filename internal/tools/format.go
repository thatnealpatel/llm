package tools

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"patel.codes/llm/internal/cortex"
)

type fetchFormatter struct{}

func (fetchFormatter) Summary(input jsontext.Value, _ string) string {
	var in fetchInput
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	return in.URL
}

type arxivFormatter struct{}

func (arxivFormatter) Summary(input jsontext.Value, _ string) string {
	var in arxivInput
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	return in.ID
}

// SubagentFormatter omits delegated prompt
// content from tool summaries.
type SubagentFormatter struct{ Recursive *bool }

func (f SubagentFormatter) Summary(input jsontext.Value, _ string) string {
	var in struct {
		Intent    string `json:"intent"`
		Slug      string `json:"slug"`
		Message   string `json:"message"`
		Recursive bool   `json:"recursive"`
		Resume    bool   `json:"resume"`
	}
	if err := json.Unmarshal(input, &in); err != nil || in.Slug == "" {
		return ""
	}
	intent := "resumed"
	if !in.Resume {
		intent = fmt.Sprintf("intent: %d tokens", cortex.EstimateTokens(in.Intent))
	}
	summary := fmt.Sprintf("%s · %s · prompt: %d tokens", in.Slug, intent, cortex.EstimateTokens(in.Message))
	if f.Recursive != nil {
		in.Recursive = *f.Recursive
	}
	if in.Recursive {
		summary += " · recursive"
	}
	return summary
}

type readFormatter struct{}

func (readFormatter) Summary(input jsontext.Value, output string) string {
	path := pathArg(input)
	if output == "" {
		return path
	}
	lines := lineCount(output)
	return fmt.Sprintf("%s · %s · %d lines", path, compactBytes(len(output)), lines)
}

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	lines := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		lines++
	}
	return lines
}

func compactBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	}
}

type writeFormatter struct{}

func (writeFormatter) Summary(input jsontext.Value, _ string) string {
	return pathArg(input)
}

type bashFormatter struct{}

func (bashFormatter) Summary(input jsontext.Value, _ string) string {
	var in bashInput
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	return strings.ReplaceAll(in.Command, "\n", " ")
}

type bugReportFormatter struct{}

func (bugReportFormatter) Summary(input jsontext.Value, _ string) string {
	var in struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	if title, _, ok := strings.Cut(in.Content, "\n"); ok {
		return strings.TrimSpace(title)
	}
	return strings.TrimSpace(in.Content)
}

func pathArg(input jsontext.Value) string {
	var in struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	return in.Path
}
