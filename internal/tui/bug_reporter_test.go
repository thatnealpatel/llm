package tui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	tea "github.com/charmbracelet/bubbletea"
)

func TestBugCommandUsesPrivateOperationWhileBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const description = "  redraw failed after resume  "
		m := newOwnedTestModel(t, nil, nil, "session", "", Params{})
		m.reportBug = func(_ context.Context, text string) (string, error) {
			return text, nil
		}
		m, _ = updateModel(m, tea.WindowSizeMsg{Width: 80, Height: 24})
		m.busy = true
		history := slices.Clone(m.history)

		m, _, _ = m.reduceSubmission(submission{source: submitTerminal, text: "/bug \t "})
		if m.bugPending || !slices.Contains(*m.scrollbackBlocks, block(hintBlock{"usage: /bug <description>"})) {
			t.Fatal("whitespace-only report should show usage without starting a report")
		}

		m.input.SetValue("/bug " + description)
		m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
		if cmd == nil {
			t.Fatal("busy terminal submission returned no command")
		}
		if !strings.Contains(m.View(), "◐") {
			t.Fatal("pending report indicator not visible")
		}
		if got := m.lifecycle.live.Load().BugPending; !got {
			t.Errorf("published BugPending = %t, want true", got)
		}
		advanced, tick := updateModel(m, m.bugSpin.Tick())
		if tick == nil || !strings.Contains(advanced.View(), "◓") {
			t.Fatal("report indicator did not advance")
		}
		for _, msg := range collectMsgs(t, cmd) {
			if result, ok := msg.(bugReportedMsg); ok {
				m, _ = updateModel(m, result)
			}
		}
		if strings.ContainsAny(m.View(), "◐◓◑◒") {
			t.Fatal("report indicator still visible after completion")
		}
		if got := m.lifecycle.live.Load().BugPending; got {
			t.Errorf("published BugPending after result = %t, want false", got)
		}
		if got := len(m.queuedMessages); got != 0 {
			t.Errorf("foreground queued messages = %d, want 0", got)
		}
		if !slices.Equal(m.history, history) {
			t.Errorf("terminal history = %q, want unchanged %q", m.history, history)
		}
		if !slices.Contains(*m.scrollbackBlocks, block(hintBlock{"bug: " + description})) {
			t.Errorf("reporter did not receive and echo the exact description")
		}
	})
}
