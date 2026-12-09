package tui

import (
	"context"
	"fmt"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
)

type forkPublishedMsg struct {
	session string
	err     error
}

func (l *sessionState) configurationCommand(run func(context.Context) tea.Msg) tea.Cmd {
	l.mu.Lock()
	l.configuring++
	l.mu.Unlock()
	return l.command(func(ctx context.Context) tea.Msg {
		defer func() { l.mu.Lock(); l.configuring--; l.mu.Unlock() }()
		return run(ctx)
	})
}

func (m *model) forkCommand() tea.Cmd {
	if m.promptPending != nil || m.modelPickerInFlight || m.modelPickerLatest != nil || m.compactionInFlight {
		return m.printBlock(errorBlock{"fork: configuration pending"})
	}
	a, l := m.agent, m.lifecycle
	return l.command(func(ctx context.Context) tea.Msg {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.admitting || l.queued || l.configuring != 0 {
			return forkPublishedMsg{err: agent.ErrAdmissionBusy}
		}
		session, err := a.Fork(ctx)
		return forkPublishedMsg{session: session, err: err}
	})
}

func (m *model) forkResult(msg forkPublishedMsg) tea.Cmd {
	if msg.err != nil {
		return m.printBlock(errorBlock{"fork: " + msg.err.Error()})
	}
	return m.printBlock(hintBlock{fmt.Sprintf("Fork created: %s\nResume with: yah -r %s", msg.session, msg.session)})
}
