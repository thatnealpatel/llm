package tui

import (
	"context"
	"fmt"
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
)

func (m *model) enterModelPicker() {
	items := llm.Models
	maxID := 0
	for _, mc := range items {
		maxID = max(maxID, len(mc.ModelID))
	}
	current := slices.IndexFunc(items, func(mc *llm.Model) bool { return mc.ModelID == m.runtimeStatus.Model.ModelID })
	openPicker(m, "model — ↑/↓ to choose, enter to swap, esc to cancel", items, current, func(mc *llm.Model) string {
		return fmt.Sprintf("%-*s  %s  %dk", maxID, mc.ModelID, backendTag(mc.Backend), mc.ContextWindow/1000)
	}, (*model).modelSwapCommand)
}

type modelPickerResultMsg struct {
	model llm.Model
	err   error
}

func (m *model) modelSwapCommand(selected *llm.Model) tea.Cmd {
	picked := *selected
	m.modelPickerLatest = &picked
	return m.nextModelSwap()
}

func (m *model) nextModelSwap() tea.Cmd {
	if m.modelPickerInFlight || m.modelPickerLatest == nil {
		return nil
	}
	picked := *m.modelPickerLatest
	m.modelPickerLatest = nil
	m.modelPickerInFlight = true
	a := m.agent
	return m.lifecycle.configurationCommand(func(ctx context.Context) tea.Msg {
		request := &agent.ModelSwapRequest{Model: &picked, Response: make(chan error, 1)}
		err := a.Ask(ctx, request)
		if err == nil {
			err = <-request.Response
		}
		return modelPickerResultMsg{model: picked, err: err}
	})
}

func backendTag(backend llm.Backend) string {
	switch backend {
	case llm.OpenRouter:
		return "or"
	case llm.PaperInstruments:
		return "pi"
	case llm.OpenCode:
		return "oc"
	case llm.Ant:
		return "ant"
	case llm.Codex:
		return "cx"
	default:
		return "??"
	}
}
