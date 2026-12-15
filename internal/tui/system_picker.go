package tui

import (
	"cmp"
	"context"
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/cortex"
)

func (m *model) enterSystemPicker() tea.Cmd {
	if m.busy {
		return m.printBlock(hintBlock{"system: finish current work before changing"})
	}
	names := cortex.SystemProfiles()
	// Presentation puts default first without changing catalog
	// ordering.
	if i := slices.Index(names, cortex.SystemProfileDefault); i > 0 {
		copy(names[1:i+1], names[:i])
		names[0] = cortex.SystemProfileDefault
	}
	current := slices.Index(names, cmp.Or(m.runtimeStatus.SystemProfile, cortex.SystemProfileDefault))
	openPicker(m, "system — ↑/↓ to choose, enter to switch, esc to cancel", names, current, sanitizePreviewLine, (*model).setSystemProfile)
	return nil
}

func (m *model) setSystemProfile(name string) tea.Cmd {
	if m.busy {
		return m.printBlock(hintBlock{"system: finish current work before changing"})
	}
	a := m.agent
	return m.lifecycle.configurationCommand(func(ctx context.Context) tea.Msg {
		request := &agent.SystemProfileRequest{
			Name:     name,
			Response: make(chan agent.SystemProfileResult, 1),
		}
		if err := a.Ask(ctx, request); err != nil {
			return agent.SystemProfileResult{Err: err}
		}
		return <-request.Response
	})
}
