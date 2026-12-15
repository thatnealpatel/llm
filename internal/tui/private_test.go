package tui

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"patel.codes/llm/internal/agent"
)

func TestBTWTerminalPasteStaysPrivateWhileBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const question = "first line\nsecond line"
		m := newOwnedTestModel(t, nil, nil, "session", "", Params{})
		m, _ = updateModel(m, tea.WindowSizeMsg{Width: 80, Height: 24})
		m.busy = true
		history := slices.Clone(m.history)
		blocks := slices.Clone(*m.scrollbackBlocks)
		var asked string
		m.btw = func(_ context.Context, text string) (string, error) {
			asked = text
			return "**private** `answer`", nil
		}
		m, _ = updateModel(m, tea.KeyMsg{
			Type:  tea.KeyRunes,
			Runes: []rune("/btw " + question),
			Paste: true,
		})
		// Submit deliberately, outside the
		// non-bracketed paste newline window.
		m.lastKeyAt = time.Time{}
		m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
		if cmd == nil || m.privatePending != "btw" {
			t.Fatal("private operation was not admitted")
		}
		if m.live().PrivatePending != "btw" || !strings.Contains(m.View(), "◐") || m.privateSpin.Style.GetForeground() != styleDotDone.GetForeground() {
			t.Error("pending indicator: want visible green indicator and live pending state")
		}
		for _, msg := range collectMsgs(t, cmd) {
			m, _ = updateModel(m, msg)
		}
		if asked != question {
			t.Errorf("question = %q, want %q", asked, question)
		}
		if m.privatePending != "" || m.live().PrivatePending != "" || m.privateResult == nil {
			t.Error("completion: want modal replacing pending state")
		}
		if m.input.Value() != "" || len(m.pastePending) != 0 {
			t.Error("submitted command: want empty input and paste payloads")
		}
		if !slices.Equal(m.history, history) || !reflect.DeepEqual(*m.scrollbackBlocks, blocks) || len(m.queuedMessages) != 0 {
			t.Error("private request entered history, scrollback, or foreground queue")
		}
		if got := m.live(); got.Overlay != "btw" || got.Text != "**private** `answer`" || got.Response != "" {
			t.Errorf("private projection = %+v, want btw/private answer without foreground response", got)
		}
		if got := ansi.Strip(m.privateResult.view.View()); !strings.Contains(got, "private answer") {
			t.Errorf("popup = %q, want rendered Markdown", got)
		}
	})
}

func TestBTWCompletionCoversOverlayAndPreservesBrowserDraft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newOwnedTestModel(t, nil, nil, "session", "", Params{Prefill: "draft "})
		m, _ = updateModel(m, tea.WindowSizeMsg{Width: 50, Height: 12})
		m.input.CursorEnd()
		m, _ = updateModel(m, tea.KeyMsg{
			Type:  tea.KeyRunes,
			Runes: []rune("draft\npaste"),
			Paste: true,
		})
		draft, payloads := m.input.Value(), slices.Clone(m.pastePending)
		m.btw = func(context.Context, string) (string, error) { return "answer", nil }
		m, cmd, kind := m.reduceSubmission(submission{source: submitBrowser, text: "/btw question"})
		if kind != SubmitCommand || cmd == nil {
			t.Fatalf("browser admission = %v, want command", kind)
		}
		// Completion must cover an overlay
		// opened after submission.
		m.enterFeedback()
		m.feedbackInput.SetValue("feedback draft")
		for _, msg := range collectMsgs(t, cmd) {
			m, _ = updateModel(m, msg)
		}
		if got := m.live(); got.Overlay != "btw" || got.Picker != nil || !strings.Contains(m.View(), "answer") {
			t.Errorf("topmost modal = %+v, want visible btw answer", got)
		}
		if view := m.View(); strings.Contains(view, "Share feedback about this session.") {
			t.Errorf("covered view = %q, want feedback overlay hidden", view)
		}
		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
		m, _, kind = m.reduceSubmission(submission{source: submitBrowser, text: "/btw blocked"})
		if kind != SubmitModalBusy || m.input.Value() != draft || !slices.Equal(m.pastePending, payloads) || m.feedbackInput.Value() != "feedback draft" {
			t.Error("visible modal: want blocked submission and unchanged drafts")
		}
		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
		if m.privateResult != nil || m.live().Overlay != "feedback" || m.feedbackInput.Value() != "feedback draft" || !strings.Contains(m.View(), "feedback draft") {
			t.Error("Enter dismissal: want underlying feedback overlay and draft")
		}
	})
}

func TestBTWLongResponseSanitizedAndReachable(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{})
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 40, Height: 10})
	blocks := slices.Clone(*m.scrollbackBlocks)
	answer := "start\n" + strings.Repeat("a long wrapped line of private text\n", 30) + "last line"
	m.privatePending = "btw"
	m, _ = updateModel(m, privateResultMsg{text: "\x1b[31m\a\r\b" + answer})
	if got := m.live().Text; got != answer {
		t.Errorf("sanitized answer = %q, want %q", got, answer)
	}
	if strings.Contains(ansi.Strip(m.View()), "last line") {
		t.Error("initial viewport: want final line offscreen")
	}
	if got, want := strings.Count(m.privateView(), "\n")+1, m.height/2; got != want {
		t.Errorf("BTW height including title = %d, want %d", got, want)
	}
	initial := m.View()
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyCtrlD})
	if m.View() == initial {
		t.Error("Ctrl+D view: want moved content")
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyCtrlU})
	if got := m.View(); got != initial {
		t.Errorf("Ctrl+U view = %q, want initial %q", got, initial)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEnd})
	if !strings.Contains(ansi.Strip(m.View()), "last line") {
		t.Error("end of response is inaccessible")
	}
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	if got, want := m.privateResult.view.YOffset, m.privateResult.view.TotalLineCount()-m.privateResult.view.Height; got != want {
		t.Errorf("reflow offset = %d, want %d", got, want)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.privateResult != nil || m.live().Text != "" || !reflect.DeepEqual(*m.scrollbackBlocks, blocks) {
		t.Error("Esc dismissal: want no private response or added scrollback")
	}
}

func TestBTWInlineAnswer(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{Prefill: "prompt draft"})
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 21, Height: 24})
	m.busy = true
	m, _ = updateModel(m, agent.TurnEvent{Phase: agent.TurnDelta, Delta: "live output"})
	if view := m.View(); !strings.Contains(view, "working…") {
		t.Fatalf("initial view = %q, want working line", view)
	}
	m.privatePending = "btw"
	m, _ = updateModel(m, privateResultMsg{text: "alpha beta gamma delta"})
	view := ansi.Strip(m.View())
	lines := strings.Split(view, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	rest := strings.Join(lines, "\n")
	for _, want := range []string{"live output", "\n────────────────────\nbtw  enter/esc close\nalpha beta gamma\ndelta\n", "prompt draft"} {
		var ok bool
		if _, rest, ok = strings.Cut(rest, want); !ok {
			t.Errorf("inline view = %q, want %q after preceding rows", view, want)
			break
		}
	}
	if strings.Contains(view, "working…") {
		t.Errorf("inline view = %q, want BTW in place of working line", view)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
	if view := m.View(); !strings.Contains(view, "working…") || strings.Contains(view, "alpha beta gamma") {
		t.Errorf("dismissed view = %q, want working line without BTW answer", view)
	}
}

func TestBTWUsagePreservesDraft(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{Prefill: "/btw "})
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m, cmd, _ := m.reduceSubmission(submission{source: submitTerminal, text: m.input.Value()})
	if cmd != nil || !strings.Contains(ansi.Strip(m.View()), "usage: /btw QUESTION") || m.input.Value() != "/btw " {
		t.Error("empty question should preserve draft and show private usage")
	}
}

func TestBTWPendingRejectsDuplicatesAndAllowsForegroundQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newOwnedTestModel(t, nil, nil, "session", "", Params{Prefill: "/btw second"})
		m.btw = func(context.Context, string) (string, error) { return "answer", nil }
		m, cmd, _ := m.reduceSubmission(submission{source: submitBrowser, text: "/btw question"})
		if cmd == nil {
			t.Fatal("private operation was not admitted")
		}
		// Pending admission, not provider scheduling, rejects duplicates.
		for _, source := range []submitSource{submitBrowser, submitTerminal} {
			var (
				duplicate tea.Cmd
				kind      SubmitKind
			)
			m, duplicate, kind = m.reduceSubmission(submission{source: source, text: "/btw second"})
			if duplicate != nil || kind != SubmitModalBusy || m.privatePending != "btw" || m.input.Value() != "/btw second" {
				t.Errorf("duplicate source %v: want modal busy, pending request, and retained draft", source)
			}
		}
		m.busy = true
		m, foreground, kind := m.reduceSubmission(submission{source: submitBrowser, text: "ordinary foreground input"})
		if kind != SubmitQueued || foreground != nil || len(m.queuedMessages) != 1 || m.queuedMessages[0].text != "ordinary foreground input" || m.privatePending != "btw" || m.input.Value() != "/btw second" {
			t.Error("foreground admission: want queued input without changing pending request or draft")
		}
		collectMsgs(t, cmd)
	})
}

func TestBTWShutdownCancelsPendingRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newOwnedTestModel(t, nil, nil, "session", "", Params{})
		started := make(chan struct{})
		cancelled := make(chan error, 1)
		m.btw = func(ctx context.Context, _ string) (string, error) {
			close(started)
			<-ctx.Done()
			err := context.Cause(ctx)
			cancelled <- err
			return "", err
		}
		m, cmd, _ := m.reduceSubmission(submission{source: submitBrowser, text: "/btw question"})
		if cmd == nil {
			t.Fatal("private operation was not admitted")
		}
		done := make(chan commandResult, 1)
		go func() { done <- runNativeCommand(t.Context(), cmd) }()
		<-started
		m.lifecycle.closeAdmission()
		<-m.lifecycle.done
		if err := <-cancelled; !errors.Is(err, errSessionClosed) {
			t.Errorf("cancellation = %v, want %v", err, errSessionClosed)
		}
		(<-done).messages(t)
	})
}

func TestBTWFailureRendersPrivately(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{})
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	blocks := slices.Clone(*m.scrollbackBlocks)
	errBTW := errors.New("provider failure")
	m.btw = func(context.Context, string) (string, error) { return "", errBTW }
	m, cmd, kind := m.reduceSubmission(submission{source: submitBrowser, text: "/btw question"})
	if kind != SubmitCommand || cmd == nil || m.privatePending != "btw" {
		t.Fatalf("browser admission = %v, want pending command", kind)
	}
	for _, msg := range collectMsgs(t, cmd) {
		m, _ = updateModel(m, msg)
	}
	if m.privatePending != "" || m.privateResult == nil {
		t.Error("failure: want modal replacing pending state")
	}
	const want = "btw: request failed; try again"
	if got := m.live(); got.Overlay != "btw" || got.Text != want || !strings.Contains(ansi.Strip(m.View()), want) {
		t.Errorf("failure rendering = %+v, want visible private modal with %q", got, want)
	}
	if !reflect.DeepEqual(*m.scrollbackBlocks, blocks) {
		t.Error("failure changed the transcript")
	}
}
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
		blocks := len(*m.scrollbackBlocks)

		usage, _, _ := m.reduceSubmission(submission{source: submitTerminal, text: "/bug \t "})
		if usage.privatePending != "" || !strings.Contains(ansi.Strip(usage.View()), "usage: /bug DESCRIPTION") {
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
		if got := m.lifecycle.live.Load().PrivatePending; got != "bug" {
			t.Errorf("pending command = %q, want bug", got)
		}
		if _, _, kind := m.reduceSubmission(submission{source: submitBrowser, text: "/btw question"}); kind != SubmitModalBusy {
			t.Fatal("accepted a second private command during /bug")
		}
		advanced, tick := updateModel(m, m.privateSpin.Tick())
		if tick == nil || !strings.Contains(advanced.View(), "◓") {
			t.Fatal("report indicator did not advance")
		}
		for _, msg := range collectMsgs(t, cmd) {
			m, _ = updateModel(m, msg)
		}
		if got := m.lifecycle.live.Load(); got.PrivatePending != "" || got.Overlay != "bug" || got.Text != description {
			t.Errorf("report result = %+v, want private echo of exact description", got)
		}
		if got := len(m.queuedMessages); got != 0 {
			t.Errorf("foreground queued messages = %d, want 0", got)
		}
		if !slices.Equal(m.history, history) {
			t.Errorf("terminal history = %q, want unchanged %q", m.history, history)
		}
		if len(*m.scrollbackBlocks) != blocks {
			t.Error("private report entered scrollback")
		}
	})
}
