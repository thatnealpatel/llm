package tui

import (
	"context"
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
)

func (m *model) enterEffortPicker() bool {
	items := m.runtimeStatus.ReasoningCaps.Supported
	if len(items) == 0 {
		return false
	}
	current := slices.Index(items, m.runtimeStatus.Effort)
	openPicker(m, "effort — ↑/↓ to choose, enter to set, esc to cancel", items, current,
		func(e llm.Effort) string { return string(e) }, (*model).setEffort)
	return true
}

func (m *model) setEffort(selected llm.Effort) tea.Cmd {
	a := m.agent
	return m.lifecycle.configurationCommand(func(ctx context.Context) tea.Msg {
		request := &agent.EffortRequest{
			Effort:   selected,
			Response: make(chan error, 1),
		}
		err := a.Ask(ctx, request)
		if err == nil {
			err = <-request.Response
		}
		return effortSetMsg{effort: selected, err: err}
	})
}
