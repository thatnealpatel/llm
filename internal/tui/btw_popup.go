package tui

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"patel.codes/llm/internal/security"
)

type btwResultMsg struct {
	text string
	err  error
}

func (m *model) submitBTW(in submission, input string) tea.Cmd {
	var question string
	if sep := strings.IndexFunc(input, unicode.IsSpace); sep >= 0 {
		_, width := utf8.DecodeRuneInString(input[sep:])
		question = input[sep+width:]
	}
	if strings.TrimSpace(question) == "" {
		m.showBTW("usage: /btw <question>")
		return nil
	}
	if m.btw == nil || m.lifecycle == nil || !m.lifecycle.acceptsWork() {
		m.showBTW("btw: unavailable")
		return nil
	}
	if in.source == submitTerminal {
		m.input.Reset()
		m.pastePending = nil
	}
	m.btwPending = true
	m.btwSpin = newCommandSpinner(styleDotDone)
	ask := m.btw
	return tea.Batch(m.btwSpin.Tick, m.lifecycle.command(func(ctx context.Context) tea.Msg {
		text, err := ask(ctx, question)
		return btwResultMsg{text: text, err: err}
	}))
}

// The private result covers, rather than
// replaces, the current overlay so its
// asynchronous updates and dismissal
// still belong to its original owner.
type btwPopup struct {
	text string
	view viewport.Model
}

func (m *model) showBTW(text string) {
	m.btwResult = &btwPopup{
		text: security.SanitizeOutput(ansi.Strip(text)),
		view: viewport.New(1, 1),
	}
	m.resizeBTW()
}

func (m *model) resizeBTW() {
	if m.btwResult == nil {
		return
	}
	v := &m.btwResult.view
	v.Width = max(m.width-2, 1)
	content := ansi.Wrap(m.btwResult.text, v.Width, "")
	v.Height = min(strings.Count(content, "\n")+1, max(m.height/2-2, 1))
	v.SetContent(content)
	v.SetYOffset(v.YOffset)
}

func (m *model) updateBTW(msg tea.Msg) tea.Cmd {
	if key, ok := msg.(tea.KeyMsg); ok {
		switch key.String() {
		case "enter", "esc":
			m.btwResult = nil
			return nil
		case "home":
			m.btwResult.view.GotoTop()
			return nil
		case "end":
			m.btwResult.view.GotoBottom()
			return nil
		}
	}
	var cmd tea.Cmd
	m.btwResult.view, cmd = m.btwResult.view.Update(msg)
	return cmd
}

func (m model) btwView() string {
	popup := m.btwResult.view.View()
	if m.height/2 >= 2 {
		title := styleDotDone.Render("btw") + "  " + hintKeys("enter/esc", "close")
		if m.btwResult.view.TotalLineCount() > m.btwResult.view.Height {
			title += "  " + hintKeys("ctrl+d/u ↑↓ pgup/pgdown home/end", "scroll")
		}
		title = ansi.Truncate(title, max(m.width, 1), "")
		popup = title + "\n" + popup
		if m.height/2 >= 3 {
			rule := strings.Repeat("─", ansi.StringWidth(title))
			popup = styleBorderMuted.Render(rule) + "\n" + popup
		}
	}
	return popup
}
