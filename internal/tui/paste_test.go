package tui

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"patel.codes/llm/internal/agent"
)

func pasteMsg(text string) tea.KeyMsg {
	return tea.KeyMsg{
		Type:  tea.KeyRunes,
		Runes: []rune(text),
		Paste: true,
	}
}

func backspaceMsg() tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyBackspace}
}

func tabMsg() tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyTab}
}

func TestPasteSingleLineInsertsInline(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(80)

	got, _ := updateModel(m, pasteMsg("single line"))

	if len(got.pastePending) != 0 {
		t.Errorf("pastePending len = %d, want 0", len(got.pastePending))
	}
	if !strings.Contains(got.input.Value(), "single line") {
		t.Errorf("input = %q, want to contain %q", got.input.Value(), "single line")
	}
}

func TestPasteMultiLineCreatesMarker(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(80)

	text := "line one\nline two\nline three"
	got, _ := updateModel(m, pasteMsg(text))

	if len(got.pastePending) != 1 {
		t.Fatalf("pastePending len = %d, want 1", len(got.pastePending))
	}
	want := pasteMarker(3, 1)
	if got.input.Value() != want {
		t.Errorf("input = %q, want %q", got.input.Value(), want)
	}
	if got.pastePending[0].payload != text {
		t.Errorf("payload = %q, want %q", got.pastePending[0].payload, text)
	}
}

func TestPasteTwoMarkersTabExpandsBoth(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(120)

	p1 := "alpha\nbeta"
	p2 := "one\ntwo\nthree"
	got, _ := updateModel(m, pasteMsg(p1))
	got.input.InsertString(" between ")
	got, _ = updateModel(got, pasteMsg(p2))

	if len(got.pastePending) != 2 {
		t.Fatalf("pastePending len = %d, want 2", len(got.pastePending))
	}

	// TAB expands all placeholders.
	got, _ = updateModel(got, tabMsg())

	if len(got.pastePending) != 0 {
		t.Errorf("pastePending len = %d after TAB, want 0", len(got.pastePending))
	}
	val := got.input.Value()
	if !strings.Contains(val, "alpha\nbeta") {
		t.Errorf("expanded value missing first payload: %q", val)
	}
	if !strings.Contains(val, "one\ntwo\nthree") {
		t.Errorf("expanded value missing second payload: %q", val)
	}
	if !strings.Contains(val, " between ") {
		t.Errorf("expanded value missing interstitial text: %q", val)
	}
}

func TestPasteBackspaceRemovesMarker(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(80)

	text := "foo\nbar"
	got, _ := updateModel(m, pasteMsg(text))
	// Cursor is right after the marker's ']'.
	got, _ = updateModel(got, backspaceMsg())

	if len(got.pastePending) != 0 {
		t.Errorf("pastePending len = %d, want 0 after backspace", len(got.pastePending))
	}
	if got.input.Value() != "" {
		t.Errorf("input = %q, want empty after marker deleted", got.input.Value())
	}
}

func TestPasteBackspaceEqualLineCountCollision(t *testing.T) {
	// Two pastes with identical line counts produce
	// identical markers. With the cursor at the first
	// marker's ']', backspace must remove only that
	// marker's text and registry entry, not misattribute
	// to the other paste. (#120)
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(120)

	p1 := "alpha\nbeta"
	p2 := "gamma\ndelta"
	got, _ := updateModel(m, pasteMsg(p1))
	got, _ = updateModel(got, pasteMsg(p2))

	if len(got.pastePending) != 2 {
		t.Fatalf("pastePending len = %d, want 2", len(got.pastePending))
	}

	// Move cursor to the end of the first marker
	// (between the two).
	marker1Len := len(got.pastePending[0].marker)
	setCursorAbsolute(&got, marker1Len)
	got, _ = updateModel(got, backspaceMsg())

	if got, want := len(got.pastePending), 1; got != want {
		t.Fatalf("pastePending len = %d, want %d", got, want)
	}
	// The surviving entry must be the second paste (p2), since we
	// deleted the first paste's marker.
	if got, want := got.pastePending[0].payload, p2; got != want {
		t.Errorf("surviving payload = %q, want %q", got, want)
	}
}

func TestPasteBackspaceElsewhereUnaffected(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(80)

	got, _ := updateModel(m, pasteMsg("a\nb"))
	got.input.InsertString("X")
	// Cursor is after "X", not at ']'.
	got, _ = updateModel(got, backspaceMsg())

	if len(got.pastePending) != 1 {
		t.Errorf("pastePending len = %d, want 1", len(got.pastePending))
	}
	if !strings.Contains(got.input.Value(), pasteMarker(2, 1)) {
		t.Errorf("marker lost: %q", got.input.Value())
	}
}

func TestPasteTabNoPlaceholdersFallsThrough(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(80)

	m.input.SetValue("hello")
	m.input.CursorEnd()

	// No paste pending — TAB falls through
	// to the textarea, which does not alter
	// the buffer for a bare KeyTab msg (no
	// runes to insert).
	got, _ := updateModel(m, tabMsg())

	if got.input.Value() != "hello" {
		t.Errorf("input = %q, want %q (unchanged)", got.input.Value(), "hello")
	}
}

func enterMsg() tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyEnter}
}

func runeMsg(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

func TestBurstEnterSuppressesSubmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Non-bracketed paste delivers chars one-by-one
		// including CR. A CR arriving within the burst window
		// must insert a newline, not fire submit. (#120)
		m := newOwnedTestModel(t, nil, nil, "", "", Params{})
		m.input.SetWidth(80)

		// Type a character.
		m, _ = updateModel(m, runeMsg('h'))

		// Advance time by 1ms (within the 10ms
		// burst window) and press enter.
		time.Sleep(1 * time.Millisecond)
		m, _ = updateModel(m, enterMsg())

		// Enter should have inserted a newline, not submitted.
		if m.busy {
			t.Errorf("burst enter: busy = %t, want false", m.busy)
		}
		if !strings.Contains(m.input.Value(), "\n") {
			t.Errorf("input = %q, want newline inserted", m.input.Value())
		}
	})
}

func TestDeliberateEnterStillSubmits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A normal human enter press (well outside the burst window) must still
		// submit.
		m := newOwnedTestModel(t, newTestAgent(t, &agent.Params{}), nil, "test-session", "", Params{})
		m.input.SetWidth(80)
		m.width = 80

		// Type a character.
		m, _ = updateModel(m, runeMsg('h'))

		// Advance time well past the burst
		// window and press enter.
		time.Sleep(500 * time.Millisecond)
		m, _ = updateModel(m, enterMsg())

		if !m.busy {
			t.Errorf("deliberate enter: busy = %t, want true", m.busy)
		}
	})
}

func TestBurstEnterFirstKeystrokeSubmits(t *testing.T) {
	// The very first keystroke being enter (no previous key) must still submit,
	// not be suppressed.
	m := newOwnedTestModel(t, newTestAgent(t, &agent.Params{}), nil, "test-session", "", Params{})
	m.input.SetWidth(80)
	m.width = 80
	m.input.SetValue("hello")
	m.input.CursorEnd()

	m, _ = updateModel(m, enterMsg())

	if !m.busy {
		t.Errorf("first-ever enter: busy = %t, want true", m.busy)
	}
}

func TestPasteSubmitBusyExpandsAndQueues(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(80)
	m.busy = true

	got, _ := updateModel(m, pasteMsg("line1\nline2"))
	got.input.InsertString(" extra")

	next, _ := got.submit()
	submitted := next.(model)

	if len(submitted.queuedMessages) != 1 {
		t.Fatalf("queuedMessages len = %d, want 1", len(submitted.queuedMessages))
	}
	queued := submitted.queuedMessages[0].text
	if !strings.Contains(queued, "line1\nline2") {
		t.Errorf("queued text = %q, want expanded payload", queued)
	}
	if strings.Contains(queued, "TAB to expand") {
		t.Errorf("queued text still contains marker: %q", queued)
	}
	if got, want := submitted.queuedMessageBytes, len(queued); got != want {
		t.Errorf("queued bytes = %d, want %d", got, want)
	}
}
