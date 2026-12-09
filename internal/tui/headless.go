package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
)

var (
	errHeadlessInput      = errors.New("headless session requires a non-whitespace prompt")
	errHeadlessIncomplete = errors.New("headless session ended before final quiescence")
	errHeadlessYielded    = errors.New("headless session yielded with no pending work to resume it")
)

// RunHeadless runs one prompt through final quiescence using ordinary session
// admission and continuations.
func (s *Session) RunHeadless(ctx context.Context, input string, output io.Writer) error {
	if !s.headless || strings.TrimSpace(input) == "" {
		return errHeadlessInput
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	s.initial.invocationInput = input
	_, final, err := s.run(ctx)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, strings.NewReader(final)); err != nil {
		return fmt.Errorf("write final response: %w", err)
	}
	return nil
}

type headlessStatusMsg struct {
	generation uint64
	status     agent.LifecycleSnapshot
	err        error
}

type headlessRefreshMsg struct{ generation uint64 }

func (m model) checkHeadless() tea.Cmd {
	if m.invocationInput == "" || m.lifecycle == nil {
		return nil
	}
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		status, err := m.agent.Lifecycle(ctx)
		return headlessStatusMsg{
			generation: m.invocationGeneration,
			status:     status,
			err:        err,
		}
	})
}

func (m model) updateHeadlessStatus(msg headlessStatusMsg) (tea.Model, tea.Cmd) {
	if msg.generation != m.invocationGeneration {
		return m, nil
	}
	if msg.err != nil {
		m.invocationErr = msg.err
		return m, m.quit()
	}
	if msg.status.YieldedWithoutWork && !m.busy && len(m.queuedMessages) == 0 {
		m.invocationErr = errHeadlessYielded
		return m, m.quit()
	}
	if msg.status.LatestFinal && !msg.status.Working && !msg.status.PendingWork && !m.busy && len(m.queuedMessages) == 0 {
		m.invocationComplete = true
		return m, m.quit()
	}
	return m, m.lifecycle.command(func(ctx context.Context) tea.Msg {
		timer := time.NewTimer(50 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return headlessRefreshMsg{generation: m.invocationGeneration}
		}
	})
}
