// Package cortex implements a
// quasi-intelligence layer that is meant
// to enhance general-purpose inferencing.
package cortex

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"text/template"
)

func RenderUserSystemFile(path, text string, headless bool) (string, error) {
	const marker = "<!-- yah:template -->"
	line, body, newline := strings.Cut(text, "\n")
	if line != marker && !(newline && line == marker+"\r") {
		return text, nil
	}
	// Count the marker line in diagnostics without adding to
	// the rendered text.
	tmpl, err := template.New(path).Parse("{{/*\n*/}}" + body)
	if err != nil {
		return "", err
	}
	data := struct {
		Headless bool
	}{
		Headless: headless,
	}
	var rendered bytes.Buffer
	if err := tmpl.Execute(&rendered, data); err != nil {
		return "", err
	}
	return rendered.String(), nil
}

var (
	// ErrUnknownToolTemplate reports a requested tool without prompt
	// guidance.
	ErrUnknownToolTemplate = errors.New("unknown tool prompt template")

	toolTemplateOrder = []string{
		"tool_read",
		"tool_edit",
		"tool_write",
		"tool_bash",
		"tool_task",
		"tool_search",
		"tool_openalex",
		"tool_fetch",
		"tool_arxiv",
		"tool_think",
		"tool_subagent",
		"tool_yield",
	}
)

// NamedFragment retains one rendered
// template for attribution.
type NamedFragment struct {
	Name string
	Text string
}

var (
	// YahTagTemplate defines the shared
	// "yah_tags" prompt fragment.
	//go:embed templates/yah_tags.md
	YahTagTemplate string

	//go:embed templates/runtime.md
	runtimePromptRaw string

	//go:embed templates/system_prompt.md
	systemPromptRaw string

	//go:embed templates/profiles/*.md
	profileFS  embed.FS
	systemTmpl = template.Must(mustRuntimeTemplate("system", systemPromptRaw).ParseFS(profileFS, "templates/profiles/*.md"))

	//go:embed templates/subagent_system_prompt.md
	subagentSystemPromptRaw string
	subagentTmpl            = mustRuntimeTemplate("subagent", subagentSystemPromptRaw)

	//go:embed templates/tools.md templates/tools/*.md
	toolPromptFS embed.FS
	toolTmpl     = mustToolTemplates()
)

func mustRuntimeTemplate(name, source string) *template.Template {
	tmpl := template.New(name).Option("missingkey=error")
	tmpl = template.Must(tmpl.Parse(source))
	tmpl = template.Must(tmpl.Parse(runtimePromptRaw))
	return template.Must(tmpl.Parse(YahTagTemplate))
}

type mainTemplateData struct {
	Profile           string
	ProfileBehavior   string
	Headless          bool
	FinalResponseOnly bool
}

func mustToolTemplates() *template.Template {
	parsed, err := template.New("tools").
		Option("missingkey=error").
		ParseFS(toolPromptFS, "templates/tools.md", "templates/tools/*.md")
	if err != nil {
		panic(fmt.Sprintf("parse cortex tool templates: %v", err))
	}
	for _, name := range ToolTemplateNames() {
		if parsed.Lookup(name) == nil {
			panic(fmt.Sprintf("cortex: missing tool template %q", name))
		}
	}
	return parsed
}

// ToolTemplateNames returns the canonical
// real tool names with prompt templates.
func ToolTemplateNames() []string {
	names := slices.Clone(toolTemplateOrder)
	slices.Sort(names)
	return names
}

func renderToolFragments(agentType string, names []string) ([]NamedFragment, error) {
	if len(names) == 0 {
		return nil, nil
	}
	for _, name := range names {
		if !slices.Contains(toolTemplateOrder, name) {
			return nil, fmt.Errorf("%w: %q", ErrUnknownToolTemplate, name)
		}
	}
	fragments := make([]NamedFragment, 0, len(toolTemplateOrder))
	for _, name := range toolTemplateOrder {
		if !slices.Contains(names, name) {
			continue
		}
		var out strings.Builder
		if err := toolTmpl.ExecuteTemplate(&out, name, agentType); err != nil {
			return nil, err
		}
		text := strings.TrimSpace(out.String())
		if text != "" {
			fragmentName := strings.TrimPrefix(name, "tool_")
			fragments = append(fragments, NamedFragment{Name: fragmentName, Text: text})
		}
	}
	return fragments, nil
}

func composeFragments(fragments []NamedFragment) (string, error) {
	texts := make([]string, 0, len(fragments))
	for _, fragment := range fragments {
		texts = append(texts, fragment.Text)
	}
	body := strings.Join(texts, "\n\n")
	var out strings.Builder
	if err := toolTmpl.ExecuteTemplate(&out, "tools", body); err != nil {
		return "", fmt.Errorf("render tool wrapper: %w", err)
	}
	return out.String(), nil
}

// SubagentSystemPrompt renders the canonical child-agent
// base prompt.
func SubagentSystemPrompt(hostPolicy string) (string, error) {
	data := subagentTemplateData{
		Headless:   true,
		HostPolicy: hostPolicy,
	}
	var out strings.Builder
	if err := subagentTmpl.Execute(&out, data); err != nil {
		return "", fmt.Errorf("render subagent system prompt: %w", err)
	}
	return out.String(), nil
}

// ToolGuidance renders canonical guidance for the agent type and
// exact admitted tool set.
func ToolGuidance(agentType string, names []string) (string, error) {
	fragments, err := renderToolFragments(agentType, names)
	if err != nil {
		return "", err
	}
	tools, err := composeFragments(fragments)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(tools), nil
}

type subagentTemplateData struct {
	HostPolicy        string
	Headless          bool
	FinalResponseOnly bool
}

// Parts holds system prompt components.
type Parts struct {
	Base          string
	Tools         string
	ToolFragments []NamedFragment
	Personality   string
	SystemRider   string
}

// String reassembles the parts into the full system prompt.
func (p Parts) String() string {
	return p.Base + p.Tools + p.Personality + p.SystemRider
}

// NamedTokenEstimate is independent of
// its aggregate estimate.
type NamedTokenEstimate struct {
	Name   string
	Tokens int
}

// TokenBreakdown holds per-component estimates.
type TokenBreakdown struct {
	Base          int
	Tools         int
	ToolFragments []NamedTokenEstimate
	Personality   int
	User          int
	UserFragments []NamedTokenEstimate
}

// TokenEstimates returns a [TokenBreakdown] by applying estimate to each
// field independently. estimate is typically [EstimateTokens].
func (p Parts) TokenEstimates(estimate func(string) int) TokenBreakdown {
	b := TokenBreakdown{
		Base:        estimate(p.Base),
		Tools:       estimate(p.Tools),
		Personality: estimate(p.Personality),
		User:        estimate(p.SystemRider),
	}
	for _, fragment := range p.ToolFragments {
		b.ToolFragments = append(b.ToolFragments, NamedTokenEstimate{Name: fragment.Name, Tokens: estimate(fragment.Text)})
	}
	return b
}

// SystemPromptParts renders the system prompt's pieces separately so a caller
// can count each. `names` is the admitted tool name set.
func SystemPromptParts(personality string, names []string, headless bool, profile string) (Parts, error) {
	slog.Debug("cortex: SystemPromptParts", "tools", names, "personalityLen", len(personality))
	data := mainTemplateData{
		Profile:           profile,
		Headless:          headless,
		FinalResponseOnly: headless,
	}
	if !IsBuiltInSystemProfile(profile) {
		behavior, err := readSystemProfile(profile, headless)
		if err != nil {
			return Parts{}, fmt.Errorf("load system profile: %w", err)
		}
		data.ProfileBehavior = behavior
	}
	var base strings.Builder
	if err := systemTmpl.Execute(&base, data); err != nil {
		return Parts{}, err
	}
	toolFragments, err := renderToolFragments("main", names)
	if err != nil {
		return Parts{}, err
	}
	tools, err := composeFragments(toolFragments)
	if err != nil {
		return Parts{}, err
	}
	var pers string
	if personality != "" {
		pers = "\n\n" + personality
	}
	return Parts{
		Base:          base.String(),
		Tools:         tools,
		ToolFragments: toolFragments,
		Personality:   pers,
	}, nil
}
