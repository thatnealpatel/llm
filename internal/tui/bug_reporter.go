package tui

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type bugReportedMsg struct {
	text string
	err  error
}

func (m *model) submitBug(input string) tea.Cmd {
	input = strings.TrimLeftFunc(input, unicode.IsSpace)
	var description string
	if sep := strings.IndexFunc(input, unicode.IsSpace); sep >= 0 {
		_, width := utf8.DecodeRuneInString(input[sep:])
		description = m.expandPastePayloads(input[sep+width:])
	}
	if strings.TrimSpace(description) == "" {
		return m.printBlock(hintBlock{"usage: /bug <description>"})
	}
	if m.reportBug == nil || m.lifecycle == nil || !m.lifecycle.acceptsWork() {
		return m.printBlock(errorBlock{"bug: reporting is unavailable"})
	}
	if m.bugPending {
		return m.printBlock(hintBlock{"bug: a report is already in progress"})
	}
	m.input.Reset()
	m.pastePending = nil
	m.bugPending = true
	m.bugSpin = newCommandSpinner(styleDotError)
	report := m.reportBug
	return tea.Batch(m.bugSpin.Tick, m.lifecycle.command(func(ctx context.Context) tea.Msg {
		text, err := report(ctx, description)
		return bugReportedMsg{text: text, err: err}
	}))
}

func newCommandSpinner(style lipgloss.Style) spinner.Model {
	return spinner.New(spinner.WithSpinner(spinner.Spinner{
		Frames: []string{"◐", "◓", "◑", "◒"},
		FPS:    time.Second / 8,
	}), spinner.WithStyle(style))
}
