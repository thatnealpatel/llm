package tui

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

// newRewindJournal writes records 1-9: the baseline, a user
// message, a two-call tool round (3-5), a notice, a setting,
// and a user/assistant exchange.
func newRewindJournal(t *testing.T) (string, *store.Journal) {
	t.Helper()
	session := uuid.NewString()
	disk, err := store.NewStore(filepath.Join(security.Root, "sessions"))
	if err != nil {
		t.Fatalf("store.NewStore: %v", err)
	}
	journal, err := disk.CreateMain(session, *testRuntime(nil))
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	commit := func(role llm.Role, text string) {
		t.Helper()
		if _, err := journal.CommitMessage(store.MessageInput{Role: role, Msg: jsontext.Value(fmt.Sprintf(`{"role":%q,"text":%q}`, role, text))}); err != nil {
			t.Fatalf("CommitMessage: %v", err)
		}
	}
	commit(llm.RoleUser, "first question")
	if _, err := journal.CommitAssistantToolUnit(
		store.MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","tool_calls":[{"ID":"a","ItemID":"","Name":"tool_read","Input":{}},{"ID":"b","ItemID":"","Name":"tool_read","Input":{}}]}`)},
		store.MessageInput{Role: llm.RoleTool, Msg: jsontext.Value(`{"role":"tool","tool_id":"a","text":"A"}`)},
		store.MessageInput{Role: llm.RoleTool, Msg: jsontext.Value(`{"role":"tool","tool_id":"b","text":"B"}`)},
	); err != nil {
		t.Fatalf("CommitAssistantToolUnit: %v", err)
	}
	if err := journal.AppendDiagnostic(NoticeDiagnostic, jsontext.Value(`{"kind":"error","text":"Request blocked."}`)); err != nil {
		t.Fatalf("AppendDiagnostic: %v", err)
	}
	if _, err := journal.CommitRuntime(testRuntime(nil), ""); err != nil {
		t.Fatalf("CommitRuntime: %v", err)
	}
	commit(llm.RoleUser, "second question")
	commit(llm.RoleAssistant, "second answer")
	return session, journal
}

func openRewindPicker(t *testing.T, m model) model {
	t.Helper()
	load := m.handleSlash("/rewind")
	m, _ = updateModel(m, load())
	if m.overlay != overlayRewind {
		t.Fatalf("overlay = %v, want overlayRewind", m.overlay)
	}
	return m
}

func TestRewindPickerRows(t *testing.T) {
	session, _ := newRewindJournal(t)
	m := newOwnedTestModel(t, nil, nil, session, "", Params{})
	m = openRewindPicker(t, m)
	if got, want := m.rw.cursor, 6; got != want {
		t.Errorf("cursor = %d, want %d (latest selectable row)", got, want)
	}
	if view, want := m.rewindView(), "  3–5  tool_read +1  {}\n  6    error         Request blocked."; !strings.Contains(view, want) {
		t.Errorf("view = %q, want aligned rows %q", view, want)
	}
	for range 6 {
		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyUp})
	}
	m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil || m.overlay != overlayRewind {
		t.Errorf("enter on the baseline: cmd = %v, overlay = %v, want no command and an open picker", cmd != nil, m.overlay)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.overlay != overlayNone || m.rewind != nil {
		t.Errorf("after esc: overlay = %v, rewind = %+v, want closed without rewind", m.overlay, m.rewind)
	}
}

func TestRewindPickerAndNumericParity(t *testing.T) {
	for _, path := range []string{"Picker", "Numeric"} {
		t.Run(path, func(t *testing.T) {
			session, journal := newRewindJournal(t)
			a := newTestAgent(t, &agent.Params{SessionID: session, Persister: journal})
			m := newOwnedTestModel(t, a, nil, session, "", Params{})
			var cmd tea.Cmd
			if path == "Picker" {
				m = openRewindPicker(t, m)
				for range 4 {
					m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyUp})
				}
				if got := m.rw.rows[m.rw.cursor]; got.before != 3 {
					t.Fatalf("cursor row = %+v, want the tool round 3-5", got)
				}
				m, cmd = updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
			} else {
				load := m.handleSlash("/rewind 3")
				m, cmd = updateModel(m, load())
			}
			m, cmd = updateModel(m, cmd())
			if got, want := m.rewind, (&Rewind{Through: 2, Prefill: "second question"}); m.rewind == nil || *got != *want {
				t.Fatalf("rewind = %+v, want %+v", got, want)
			}
			select {
			case <-m.lifecycle.admission:
				t.Errorf("admission closed before the rewind notice printed, want closed after")
			default:
			}
			output := outputText(captureCommand(t, cmd))
			if !strings.Contains(output, "external effects were not undone") {
				t.Errorf("output = %q, want the external effects warning", output)
			}
			select {
			case <-m.lifecycle.admission:
			default:
				t.Errorf("admission open after rewind, want closed for reopen")
			}
			<-a.Done()
			replay, err := journal.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			var messages []uint64
			for _, message := range replay.Messages {
				messages = append(messages, message.Seq)
			}
			if want := []uint64{2}; !slices.Equal(messages, want) {
				t.Errorf("active messages = %v, want %v", messages, want)
			}
		})
	}
}

func TestRewindDiscardsSelectedEntry(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    Rewind
	}{
		{"/rewind 2", Rewind{Through: 1, Prefill: "first question"}},
		{"/rewind 9", Rewind{Through: 8}},
	} {
		session, journal := newRewindJournal(t)
		a := newTestAgent(t, &agent.Params{SessionID: session, Persister: journal})
		m := newOwnedTestModel(t, a, nil, session, "", Params{})
		load := m.handleSlash(tt.command)
		m, cmd := updateModel(m, load())
		m, cmd = updateModel(m, cmd())
		if m.rewind == nil || *m.rewind != tt.want {
			t.Fatalf("%s = %+v, want %+v", tt.command, m.rewind, tt.want)
		}
		captureCommand(t, cmd)
	}
}

func TestRewindNumericRejectsWithoutChange(t *testing.T) {
	session, journal := newRewindJournal(t)
	a := newTestAgent(t, &agent.Params{SessionID: session, Persister: journal})
	m := newOwnedTestModel(t, a, nil, session, "", Params{})
	before, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	for _, tt := range []struct {
		command string
		want    string
	}{
		{"/rewind 4", "nearest are 3 and 6"},
		{"/rewind 1", "first selectable entry is 2"},
		{"/rewind 99", "last selectable entry is 9"},
		{"/rewind 0", rewindUsage},
		{"/rewind 2 3", rewindUsage},
	} {
		var output strings.Builder
		cmd := m.handleSlash(tt.command)
		for cmd != nil {
			r := runNativeCommand(t.Context(), cmd)
			output.WriteString(r.output)
			cmd = nil
			for _, msg := range r.messages(t) {
				if loaded, ok := msg.(rewindLoadedMsg); ok {
					m, cmd = updateModel(m, loaded)
				}
			}
		}
		if got := outputText(output.String()); !strings.Contains(got, tt.want) {
			t.Errorf("%s output = %q, want containing %q", tt.command, got, tt.want)
		}
		if m.rewinding || m.rewind != nil {
			t.Errorf("%s rewind = %+v, want nil", tt.command, m.rewind)
		}
	}
	after, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if !slices.Equal(after, before) {
		t.Errorf("rejected rewinds changed the journal")
	}
}

func TestRewindReservesSubmission(t *testing.T) {
	session, journal := newRewindJournal(t)
	a := newTestAgent(t, &agent.Params{SessionID: session, Persister: journal})
	m := newOwnedTestModel(t, a, nil, session, "", Params{})
	const draft = "first line\nsecond line"
	m.handlePaste(tea.KeyMsg{
		Type:  tea.KeyRunes,
		Runes: []rune(draft),
		Paste: true,
	})
	cmd := m.handleSlash("/rewind 3")
	check := func() {
		t.Helper()
		ack := make(chan SubmitKind, 1)
		next, send := updateModel(m, submitMsg{
			submission: submission{source: submitBrowser, text: "another question"},
			ack:        ack,
			state:      new(atomic.Uint32),
		})
		if got := <-ack; got != SubmitModalBusy || send != nil {
			t.Fatalf("submit during rewind = %v, want modal busy", got)
		}
		_, send, got := next.reduceSubmission(submission{source: submitTerminal, text: next.input.Value()})
		if got != SubmitModalBusy || send != nil {
			t.Fatalf("terminal submit during rewind = %v, want modal busy", got)
		}
	}
	check()
	m, cmd = updateModel(m, cmd())
	result := cmd()
	check()
	m, cmd = updateModel(m, result)
	check()
	if m.rewind == nil || m.rewind.Prefill != draft {
		t.Fatalf("rewind = %+v, want expanded paste", m.rewind)
	}
	captureCommand(t, cmd)
}

func TestRewindBusyKeepsSession(t *testing.T) {
	session, journal := newRewindJournal(t)
	a := newTestAgent(t, &agent.Params{SessionID: session, Persister: journal})
	m := newOwnedTestModel(t, a, nil, session, "", Params{})
	m.lifecycle.setQueued(true)
	m, cmd := updateModel(m, m.handleSlash("/rewind 3")())
	msg, ok := cmd().(rewoundMsg)
	if !ok || !errors.Is(msg.err, agent.ErrAdmissionBusy) {
		t.Fatalf("rewind with a queued turn = %+v, want %v", msg, agent.ErrAdmissionBusy)
	}
	m, _ = updateModel(m, msg)
	if m.rewinding || m.rewind != nil {
		t.Errorf("rewinding = %v, rewind = %+v, want neither", m.rewinding, m.rewind)
	}
	select {
	case <-m.lifecycle.admission:
		t.Errorf("admission closed after a rejected rewind, want open")
	default:
	}
}

func TestRewindWindowFollowsCursor(t *testing.T) {
	session, journal := newRewindJournal(t)
	for i := range 10 {
		if _, err := journal.CommitMessage(store.MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(fmt.Sprintf(`{"role":"user","text":"m%d"}`, i))}); err != nil {
			t.Fatalf("CommitMessage: %v", err)
		}
	}
	m := newOwnedTestModel(t, nil, nil, session, "", Params{})
	m = openRewindPicker(t, m)
	if view := m.rewindView(); strings.Contains(view, "> 1 ") {
		t.Fatalf("view = %q, want the first row scrolled out", view)
	}
	for range 20 {
		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyUp})
	}
	if got, want := m.rw.cursor, 0; got != want {
		t.Fatalf("cursor = %d after 20 ups, want %d", got, want)
	}
	if view := m.rewindView(); !strings.Contains(view, "> 1 ") {
		t.Errorf("view = %q, want the cursor on the first row", view)
	}
}

func TestUpWhileBusyRestoresQueuedMessages(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(40)
	m.busy = true
	m.queuedMessages = queuedItems("first", "second")
	m.lifecycle.setQueued(true)

	got, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyUp})

	if got.lifecycle.queued {
		t.Errorf("lifecycle queued = true, want false")
	}

	if len(got.queuedMessages) != 0 {
		t.Fatalf("queuedMessages got %#v, want nil", got.queuedMessages)
	}
	if want := "first\nsecond"; got.input.Value() != want {
		t.Fatalf("input got %q, want joined queue %q", got.input.Value(), want)
	}
	if !got.busy {
		t.Fatal("busy cleared by up restore, want the turn left running")
	}
	if got.overlay != overlayNone {
		t.Fatalf("overlay got %v, want overlayNone", got.overlay)
	}
	if cmd != nil {
		t.Errorf("cmd got %T, want nil", cmd)
	}
}

func TestUpWhileBusyWithDraftKeepsQueue(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(40)
	m.busy = true
	m.queuedMessages = queuedItems("first", "second")
	m.input.SetValue("draft in progress")

	got, _ := updateModel(m, tea.KeyMsg{Type: tea.KeyUp})

	if len(got.queuedMessages) != 2 {
		t.Fatalf("queuedMessages got %#v, want both kept (draft present)", got.queuedMessages)
	}
	if want := "draft in progress"; got.input.Value() != want {
		t.Errorf("input got %q, want untouched draft %q", got.input.Value(), want)
	}
}

func TestUpWhileBusyEmptyQueueRecallsHistory(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(40)
	m.busy = true
	m.history = []string{"older", "newer"}

	got, _ := updateModel(m, tea.KeyMsg{Type: tea.KeyUp})

	if want := "newer"; got.input.Value() != want {
		t.Errorf("input got %q, want history recall %q", got.input.Value(), want)
	}
}

func accountingTestClient(server *httptest.Server) *http.Client {
	client := newAccountingHTTPClient()
	client.Transport = server.Client().Transport
	return client
}
