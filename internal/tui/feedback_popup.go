package tui

import (
	"context"
	"strings"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"patel.codes/llm/internal/debug"
)

type feedbackSentMsg struct {
	err error
}

func (m *model) enterFeedback() {
	input := textarea.New()
	input.Placeholder = "What would you like us to know?"
	input.CharLimit = debug.MaxBugReportMarkdownBytes
	input.ShowLineNumbers = false
	input.SetHeight(3)
	input.Focus()
	input.Cursor.SetMode(cursor.CursorStatic)
	input.FocusedStyle.CursorLine = lipgloss.NewStyle()
	input.FocusedStyle.Prompt = stylePrimary
	input.BlurredStyle.Prompt = stylePrimary
	m.feedbackInput = input
	m.overlay = overlayFeedback
	m.resizeFeedback()
}

func (m *model) updateFeedback(msg tea.KeyMsg) (tea.Cmd, bool) {
	switch msg.String() {
	case "esc":
		m.overlay = overlayNone
		return nil, true
	case "enter":
		text := strings.TrimSpace(m.feedbackInput.Value())
		m.overlay = overlayNone
		if text == "" {
			return nil, true
		}
		send := m.feedback
		return m.lifecycle.command(func(ctx context.Context) tea.Msg {
			_, err := send(ctx, "This feedback was produced by a human.\n"+text)
			return feedbackSentMsg{err: err}
		}), true
	case "ctrl+j", "shift+enter":
		m.feedbackInput.InsertString("\n")
		m.resizeFeedback()
		return nil, true
	}
	var cmd tea.Cmd
	m.feedbackInput, cmd = m.feedbackInput.Update(msg)
	m.resizeFeedback()
	return cmd, true
}

func (m *model) resizeFeedback() {
	m.feedbackInput.SetWidth(max(m.width-4, 1))
	m.feedbackInput.SetHeight(min(max(visualHeight(m.feedbackInput.Value(), m.width), 3), inputMaxRows))
}

func (m model) feedbackView() string {
	m.resizeFeedback()
	title := styleAgentLabelFocused.Render("feedback") + "  " + hintKeys("enter", "send", "esc", "cancel")
	return title + "\n" + styleMuted.Render("Share feedback about this session.") + "\n" + m.feedbackInput.View()
}
