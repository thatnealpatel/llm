package tui

import (
	"cmp"
	"context"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/cortex"
)

func (m *model) enterSystemPicker() tea.Cmd {
	if m.busy {
		return m.printBlock(hintBlock{"system: finish current work before changing"})
	}
	names, err := cortex.SystemProfiles()
	if err != nil {
		return m.printBlock(errorBlock{"system: list profiles: " + sanitizePreviewLine(err.Error())})
	}
	current := slices.Index(names, cmp.Or(m.runtimeStatus.SystemProfile, cortex.SystemProfileDefault))
	openPicker(m, "system — ↑/↓ to choose, enter to switch, esc to cancel", names, current, systemProfileLabel, (*model).setSystemProfile)
	return nil
}

func systemProfileLabel(name string) string {
	stem, ok := strings.CutSuffix(name, ".md")
	if ok && cortex.IsBuiltInSystemProfile(stem) {
		if stem == "" {
			return name
		}
		return stem + " (file)"
	}
	return sanitizePreviewLine(stem)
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
