package tui

import (
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/llm"
)

func (m *model) enterVariantPicker() bool {
	live := m.runtimeStatus.Model
	if live.Backend != llm.OpenRouter {
		return false
	}
	variants := llm.OpenRouterVariants()
	openPicker(m, "variant — ↑/↓ to choose, enter to set, esc to cancel", variants, slices.Index(variants, live.OpenRouterVariant), variantLabel, func(m *model, v string) tea.Cmd {
		live.OpenRouterVariant = v
		return m.modelSwapCommand(&live)
	})
	return true
}

func variantLabel(v string) string {
	if v == "" {
		return "default"
	}
	return v
}
