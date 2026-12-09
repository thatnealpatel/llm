package tui

import (
	"context"
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
)

type speedChoice struct {
	mode      llm.SpeedMode
	recursive bool
}

func (choice speedChoice) label() string {
	name := "fast"
	if choice.mode == llm.UltraFast {
		name = "ultrafast"
	}
	if choice.recursive {
		name += " (all)"
	}
	return name
}

func (m *model) enterSpeedPicker() {
	choices := []speedChoice{{llm.Fast, false}, {llm.Fast, true}, {llm.UltraFast, false}, {llm.UltraFast, true}}
	current := slices.Index(choices, speedChoice{m.runtimeStatus.SpeedMode, m.runtimeStatus.SpeedRecursive})
	openPicker(m, "faster — ↑/↓ to choose, enter to toggle, esc to cancel", choices, current, speedChoice.label, (*model).toggleSpeed)
}

func (m *model) toggleSpeed(choice speedChoice) tea.Cmd {
	a := m.agent
	return m.lifecycle.configurationCommand(func(ctx context.Context) tea.Msg {
		request := &agent.SpeedModeRequest{
			SpeedMode: choice.mode,
			Recursive: choice.recursive,
			Response:  make(chan agent.SpeedModeResult, 1),
		}
		if err := a.Ask(ctx, request); err != nil {
			return fastToggleMsg{requested: choice.mode, err: err}
		}
		result := <-request.Response
		return fastToggleMsg{
			requested: choice.mode,
			mode:      result.SpeedMode,
			recursive: result.Recursive,
			err:       result.Err,
		}
	})
}
