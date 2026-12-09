package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
)

const cancellationPickerTitle = "Cancel tasks and subagents"

type cancellationPicker struct {
	work   *agent.WorkTree
	counts agent.WorkCounts
	cursor int
}

type cancellationResultMsg struct {
	generation uint64
	result     agent.CancellationResult
}

type cancellationPickerTickMsg struct {
	generation uint64
}

type cancellationSnapshotMsg struct {
	generation uint64
	counts     agent.WorkCounts
}

func newCancellationPicker(work *agent.WorkTree) *cancellationPicker {
	return &cancellationPicker{work: work}
}

func (p *cancellationPicker) refresh(counts agent.WorkCounts) {
	p.counts = counts
	if !p.enabled(p.cursor) {
		p.cursor = 0
	}
}

func (p *cancellationPicker) enabled(row int) bool {
	switch row {
	case 0:
		return true
	case 1:
		return p.counts.Tasks > 0
	case 2:
		return p.counts.Subagents > 0
	case 3:
		return p.counts.Tasks > 0 || p.counts.Subagents > 0
	default:
		return false
	}
}

func (p *cancellationPicker) move(step int) {
	for row := p.cursor + step; row >= 0 && row < 4; row += step {
		if p.enabled(row) {
			p.cursor = row
			return
		}
	}
}

func (p *cancellationPicker) update(msg tea.KeyMsg) (agent.CancellationScope, agent.WorkCounts, bool, bool) {
	switch msg.String() {
	case "esc":
		return 0, agent.WorkCounts{}, false, false
	case "up", "k":
		p.move(-1)
	case "down", "j":
		p.move(1)
	case "enter":
		if p.cursor == 0 || !p.enabled(p.cursor) {
			return 0, agent.WorkCounts{}, false, false
		}
		switch p.cursor {
		case 1:
			return agent.CancelAllTasks, agent.WorkCounts{Tasks: p.counts.Tasks}, true, false
		case 2:
			return agent.CancelAllSubagents, agent.WorkCounts{Subagents: p.counts.Subagents}, true, false
		case 3:
			return agent.CancelEverything, p.counts, true, false
		}
	}
	return 0, agent.WorkCounts{}, false, true
}

func (p *cancellationPicker) rows() []Choice {
	return []Choice{
		{Label: "Cancel"},
		{Label: fmt.Sprintf("All tasks (%d)", p.counts.Tasks), Disabled: !p.enabled(1)},
		{Label: fmt.Sprintf("All subagents (%d)", p.counts.Subagents), Disabled: !p.enabled(2)},
		{Label: fmt.Sprintf("Everything (%d tasks, %d subagents)", p.counts.Tasks, p.counts.Subagents), Disabled: !p.enabled(3)},
	}
}

func (p *cancellationPicker) view() string {
	rows := p.rows()
	lines := make([]string, 0, len(rows)+1)
	lines = append(lines, styleAgentLabelFocused.Render(cancellationPickerTitle))
	for i, row := range rows {
		marker := "  "
		if i == p.cursor {
			marker = "> "
		}
		line := marker + row.Label
		switch {
		case i == p.cursor:
			line = styleCursor.Render(line)
		case row.Disabled:
			line = styleMuted.Render(line)
		default:
			line = stylePrimary.Render(line)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func (m *model) enterCancellationPicker() tea.Cmd {
	work := agent.NewWorkTree(m.agent)
	m.cancellationPickerGen++
	m.cancellationPicker = newCancellationPicker(work)
	m.overlay = overlayCancellationPicker
	return m.lifecycle.command(cancellationSnapshot(work, m.cancellationPickerGen))
}

func (m *model) updateCancellationPicker(msg tea.KeyMsg) tea.Cmd {
	scope, counts, selected, keepOpen := m.cancellationPicker.update(msg)
	if keepOpen {
		return nil
	}
	work := m.cancellationPicker.work
	m.cancellationPicker = nil
	m.overlay = overlayNone
	if !selected {
		return nil
	}
	m.cancellationOperationGen++
	generation := m.cancellationOperationGen
	m.cancellationStatus = cancellationProgress(counts)
	return m.lifecycle.command(cancelWork(work, scope, generation))
}

func cancellationPickerTickCmd(generation uint64) tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg {
		return cancellationPickerTickMsg{generation: generation}
	})
}

func cancellationSnapshot(work *agent.WorkTree, generation uint64) func(context.Context) tea.Msg {
	return func(ctx context.Context) tea.Msg {
		if ctx.Err() != nil {
			return cancellationSnapshotMsg{generation: generation}
		}
		return cancellationSnapshotMsg{generation: generation, counts: work.LiveWork(ctx)}
	}
}

func cancelWork(work *agent.WorkTree, scope agent.CancellationScope, generation uint64) func(context.Context) tea.Msg {
	return func(ctx context.Context) tea.Msg {
		if ctx.Err() != nil {
			return cancellationResultMsg{generation: generation}
		}
		return cancellationResultMsg{generation: generation, result: work.CancelWork(ctx, scope)}
	}
}

func cancellationProgress(counts agent.WorkCounts) string {
	return fmt.Sprintf("cancelling %d tasks and %d subagents...", counts.Tasks, counts.Subagents)
}

func cancellationComplete(result agent.CancellationResult) string {
	return fmt.Sprintf(
		"cancellation complete: attempted %d tasks and %d subagents; succeeded %d tasks and %d subagents",
		result.Attempted.Tasks,
		result.Attempted.Subagents,
		result.Succeeded.Tasks,
		result.Succeeded.Subagents,
	)
}
