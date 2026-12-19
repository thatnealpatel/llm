// Package cortex implements a
// quasi-intelligence layer that is meant
// to enhance general-purpose inferencing.
package cortex

import (
	"embed"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"text/template"

	"patel.codes/llm/internal/library"
)

func RenderUserSystemFile(path, text string, headless bool) (string, error) {
	const marker = "<!-- yah:template -->"
	line, body, newline := strings.Cut(text, "\n")
	if line != marker && !(newline && line == marker+"\r") {
		return text, nil
	}
	// Count the marker line in diagnostics without adding to the
	// rendered text.
	return render(path, "{{/*\n*/}}"+body, struct{ Headless bool }{headless})
}

func render(name, source string, data any) (string, error) {
	tmpl, err := template.New(name).Option("missingkey=error").Parse(source)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, data); err != nil {
		return "", err
	}
	return out.String(), nil
}

// NamedFragment retains one rendered
// template for attribution.
type NamedFragment struct {
	Name string
	Text string
}

var (
	// SharedTemplates defines prompt
	// fragments shared by hosted agents
	// and native Claude workers.
	//go:embed templates/shared.md
	SharedTemplates string

	//go:embed templates/runtime.md
	runtimePromptRaw string

	//go:embed templates/system_prompt.md
	systemPromptRaw string

	systemTmpl = mustRuntimeTemplate("system", systemPromptRaw)

	//go:embed templates/subagent_system_prompt.md
	subagentSystemPromptRaw string
	subagentTmpl            = mustRuntimeTemplate("subagent", subagentSystemPromptRaw)

	//go:embed templates/guidance/*.md
	guidanceFS      embed.FS
	guidanceCatalog = library.New("internal/cortex", "templates/guidance", guidanceFS, nil)
)

// LoadPrompts snapshots library content
// before the harness starts any agents.
func LoadPrompts(home string) error {
	for _, catalog := range []*library.Catalog{profiles, toolCatalog, guidanceCatalog} {
		if err := catalog.Load(home); err != nil {
			return err
		}
	}
	if !slices.Contains(profiles.Names(), SystemProfileDefault) {
		slog.Warn("unusable default system profile; using shipped catalog")
		profiles.UseBuiltins()
	}
	return nil
}

// Guidance supplies only the optional prose slots.
// The enclosing template always renders provenance
// and runtime restrictions.
func guidance(names ...string) map[string]string {
	text := make(map[string]string, len(names))
	for _, name := range names {
		body, _ := guidanceCatalog.Lookup(name)
		text[name] = strings.TrimSpace(body)
	}
	return text
}

func mustRuntimeTemplate(name, source string) *template.Template {
	tmpl := template.New(name).Option("missingkey=error")
	tmpl = template.Must(tmpl.Parse(source))
	tmpl = template.Must(tmpl.Parse(runtimePromptRaw))
	return template.Must(tmpl.Parse(SharedTemplates))
}

type mainTemplateData struct {
	Guidance          map[string]string
	ProfileBehavior   string
	ProfileAddendum   string
	Headless          bool
	FinalResponseOnly bool
}

// SubagentSystemPrompt renders the canonical child-agent
// base prompt.
func SubagentSystemPrompt(hostPolicy string) (string, error) {
	data := subagentTemplateData{
		Guidance:   guidance("subagent"),
		Headless:   true,
		HostPolicy: hostPolicy,
	}
	var out strings.Builder
	if err := subagentTmpl.Execute(&out, data); err != nil {
		return "", fmt.Errorf("render subagent system prompt: %w", err)
	}
	return out.String(), nil
}

type subagentTemplateData struct {
	Guidance          map[string]string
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
	behavior, addendum, err := profileBehavior(profile, headless)
	if err != nil {
		return Parts{}, fmt.Errorf("render system profile: %w", err)
	}
	data := mainTemplateData{
		Guidance:          guidance("interaction", "design", "output"),
		ProfileBehavior:   behavior,
		ProfileAddendum:   addendum,
		Headless:          headless,
		FinalResponseOnly: headless,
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
