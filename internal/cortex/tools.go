package cortex

import (
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"text/template"

	"patel.codes/llm/internal/library"
)

var (
	// ErrUnknownToolTemplate reports a tool name outside the
	// canonical set.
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

	//go:embed templates/tools.md
	toolWrapperRaw string
	toolWrapper    = template.Must(template.New("tools").Parse(toolWrapperRaw))

	//go:embed templates/tools/*.md
	toolPromptFS embed.FS
	toolCatalog  = library.New("internal/cortex", "templates/tools", toolPromptFS, validateTool)
)

// ToolGuidance renders guidance for the agent type and exact
// admitted tool set.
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

func renderToolFragments(agentType string, names []string) ([]NamedFragment, error) {
	if len(names) == 0 {
		return nil, nil
	}
	for _, name := range names {
		if !slices.Contains(toolTemplateOrder, name) {
			return nil, fmt.Errorf("%w: %q", ErrUnknownToolTemplate, name)
		}
	}
	var fragments []NamedFragment
	for _, name := range toolTemplateOrder {
		stem := strings.TrimPrefix(name, "tool_")
		if !slices.Contains(names, name) {
			continue
		}
		source, ok := toolCatalog.Lookup(stem)
		if !ok {
			continue
		}
		text, err := renderToolFragment(stem, source, agentType)
		if err != nil {
			slog.Warn("cortex: omit tool guidance", "tool", name, "error", err)
			continue
		}
		if text != "" {
			fragments = append(fragments, NamedFragment{
				Name: stem,
				Text: text,
			})
		}
	}
	return fragments, nil
}

func validateTool(name, body string) error {
	for _, role := range []string{"main", "child"} {
		if _, err := renderToolFragment(name, body, role); err != nil {
			return err
		}
	}
	return nil
}

func renderToolFragment(name, body, agentType string) (string, error) {
	out, err := render(name, body, struct{ AgentType string }{agentType})
	return strings.TrimSpace(out), err
}

func composeFragments(fragments []NamedFragment) (string, error) {
	texts := make([]string, 0, len(fragments))
	for _, fragment := range fragments {
		texts = append(texts, fragment.Text)
	}
	body := strings.Join(texts, "\n\n")
	var out strings.Builder
	if err := toolWrapper.ExecuteTemplate(&out, "tools", body); err != nil {
		return "", fmt.Errorf("render tool wrapper: %w", err)
	}
	return out.String(), nil
}

// ToolTemplateNames returns the canonical
// real tool names with shipped prompt
// templates, in sorted order.
func ToolTemplateNames() []string {
	names := slices.Clone(toolTemplateOrder)
	slices.Sort(names)
	return names
}
