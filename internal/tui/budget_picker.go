package tui

import (
	"context"
	"fmt"
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
)

var budgetPresets = []int{0, 1024, 2048, 4096, 8192, 16384, 32768, 65536, 128000}

func (m *model) enterBudgetPicker() bool {
	if !m.runtimeStatus.ReasoningCaps.SupportsBudget {
		return false
	}
	current := slices.Index(budgetPresets, m.runtimeStatus.ThinkingBudget)
	openPicker(m, "budget — ↑/↓ to choose, enter to set, esc to cancel", budgetPresets, current,
		budgetLabel, (*model).setBudget)
	return true
}

func (m *model) setBudget(sel int) tea.Cmd {
	a := m.agent
	return m.lifecycle.configurationCommand(func(ctx context.Context) tea.Msg {
		request := &agent.ThinkingBudgetRequest{
			Budget:   sel,
			Response: make(chan error, 1),
		}
		err := a.Ask(ctx, request)
		if err == nil {
			err = <-request.Response
		}
		return budgetSetMsg{budget: sel, err: err}
	})
}

func budgetLabel(b int) string {
	if b == 0 {
		return "off"
	}
	return fmt.Sprintf("%d", b)
}
