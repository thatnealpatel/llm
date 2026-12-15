package tui

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"patel.codes/llm/internal/security"
)

type privateResultMsg struct {
	text string
	err  error
}

func (m *model) submitPrivate(in submission, command, input string) tea.Cmd {
	name := strings.TrimPrefix(command, "/")
	args := input[len(command):]
	var ask func(context.Context) (string, error)
	if command == "/doctor" {
		if strings.TrimSpace(args) != "" {
			m.showPrivate(name, "usage: /doctor")
			return nil
		}
		if m.agent != nil {
			ask = m.agent.Doctor
		}
	} else {
		run, usage := m.btw, "usage: /btw QUESTION"
		switch command {
		case "/glean":
			run, usage = m.gleanCommand(), "usage: /glean QUESTION"
		case "/bug":
			run, usage = m.reportBug, "usage: /bug DESCRIPTION"
		}
		if strings.TrimSpace(args) == "" {
			m.showPrivate(name, usage)
			return nil
		}
		if run != nil {
			_, width := utf8.DecodeRuneInString(args)
			ask = func(ctx context.Context) (string, error) { return run(ctx, args[width:]) }
		}
	}
	if ask == nil || m.lifecycle == nil || !m.lifecycle.acceptsWork() {
		m.showPrivate(name, name+": unavailable")
		return nil
	}
	if in.source == submitTerminal {
		m.input.Reset()
		m.pastePending = nil
	}
	m.privatePending = name
	m.privateSpin = spinner.New(spinner.WithSpinner(spinner.Spinner{
		Frames: []string{"◐", "◓", "◑", "◒"},
		FPS:    time.Second / 8,
	}), spinner.WithStyle(styleDotDone))
	return tea.Batch(m.privateSpin.Tick, m.lifecycle.command(func(ctx context.Context) tea.Msg {
		text, err := ask(ctx)
		return privateResultMsg{text: text, err: err}
	}))
}

// The private result covers, rather than
// replaces, the current overlay so its
// asynchronous updates and dismissal
// still belong to its original owner.
type privatePopup struct {
	name string
	text string
	view viewport.Model
}

func (m *model) showPrivate(name, text string) {
	m.privateResult = &privatePopup{
		name: name,
		text: security.SanitizeOutput(ansi.Strip(text)),
		view: viewport.New(1, 1),
	}
	m.resizePrivate()
}

func (m *model) resizePrivate() {
	if m.privateResult == nil {
		return
	}
	v := &m.privateResult.view
	v.Width = max(m.width-2, 1)
	v.SetContent(ansi.Wrap(agentBlock{m.privateResult.text}.render(v.Width), v.Width, ""))
	v.Height = min(v.TotalLineCount(), max(m.height/2-2, 1))
	v.SetYOffset(v.YOffset)
}

func (m *model) updatePrivate(msg tea.Msg) tea.Cmd {
	if key, ok := msg.(tea.KeyMsg); ok {
		switch key.String() {
		case "enter", "esc":
			m.privateResult = nil
			return nil
		case "home":
			m.privateResult.view.GotoTop()
			return nil
		case "end":
			m.privateResult.view.GotoBottom()
			return nil
		}
	}
	var cmd tea.Cmd
	m.privateResult.view, cmd = m.privateResult.view.Update(msg)
	return cmd
}

func (m model) privateView() string {
	popup := m.privateResult.view.View()
	if m.height/2 >= 2 {
		title := styleDotDone.Render(m.privateResult.name) + "  " + hintKeys("enter/esc", "close")
		if m.privateResult.view.TotalLineCount() > m.privateResult.view.Height {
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
