package tui

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"patel.codes/llm/internal/security"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

func userMsg(text string) jsontext.Value {
	b, _ := json.Marshal(llm.UserMessage(text))
	return b
}

func asstMsg(text string) jsontext.Value {
	b, _ := json.Marshal(llm.Message{Role: llm.RoleAssistant, Text: text})
	return b
}

func toolMsg(text string) jsontext.Value {
	b, _ := json.Marshal(llm.ToolMessage("", text))
	return b
}

func newRewindModel(t *testing.T) model {
	t.Helper()
	rep := &store.Replay{
		Records: []store.Record{
			{Seq: 1, Type: store.RecordRuntimeBaseline},
			{
				Seq:  2,
				Type: store.RecordMessage,
				Role: "user",
				Msg:  userMsg("first question"),
			},
			{
				Seq:  3,
				Type: store.RecordMessage,
				Role: "assistant",
				Msg:  asstMsg("first answer"),
			},
			{
				Seq:  4,
				Type: store.RecordMessage,
				Role: "tool",
				Msg:  toolMsg("tool noise"),
			},
			{
				Seq:  5,
				Type: store.RecordMessage,
				Role: "user",
				Msg:  userMsg("second question"),
			},
			{
				Seq:  6,
				Type: store.RecordMessage,
				Role: "assistant",
				Msg:  asstMsg("second answer"),
			},
		},
		UserRows: []store.UserRow{
			{Seq: 2, Boundary: 1},
			{Seq: 5, Boundary: 3},
		},
		RewindCuts: []uint64{1, 2, 3, 5, 6},
	}
	ta := textarea.New()
	ta.SetWidth(80)
	ta.Focus()
	return model{
		session:    writeReplayFixture(t, rep),
		input:      ta,
		historyIdx: -1,
		scrollback: &[]string{},
		registry:   newRegistry(),
		panelFocus: -1,
		width:      80,
		loader:     diskLoader{},
	}
}

func openRewind(t *testing.T, m model) model {
	t.Helper()
	m.input.SetValue("/rewind")
	next, cmd := m.submit()
	m = next.(model)
	if cmd == nil {
		t.Fatalf("rewind load command is nil")
	}
	for _, msg := range collectMsgs(t, cmd) {
		if _, ok := msg.(rewindLoadedMsg); ok {
			m, _ = updateModel(m, msg)
		}
	}
	return m
}

func TestRewindEntersAndNavigates(t *testing.T) {
	m := newRewindModel(t)

	m = openRewind(t, m)
	if m.overlay != overlayRewind {
		t.Fatalf("overlay got %v, want overlayRewind", m.overlay)
	}
	if len(m.rw.items) != 4 {
		t.Fatalf("rewindItems got %d, want 4 (tool and baseline hidden)", len(m.rw.items))
	}
	if m.rw.cursor != 2 {
		t.Fatalf("cursor got %d, want 2 (newest user row)", m.rw.cursor)
	}

	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyUp})
	if m.rw.cursor != 1 {
		t.Fatalf("cursor after up got %d, want 1", m.rw.cursor)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyDown})
	if m.rw.cursor != 2 {
		t.Errorf("cursor after down got %d, want 2", m.rw.cursor)
	}
}

func TestRewindEnterOnUserRowProducesForkRequest(t *testing.T) {
	m := newRewindModel(t)
	s := newTestSession(t)
	s.lifecycle.ready.Store(true)
	m.lifecycle = &s.lifecycle

	m = openRewind(t, m)
	m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})

	if m.overlay == overlayRewind {
		t.Fatalf("overlay still open after enter on user row")
	}
	if m.forkReq == nil {
		t.Fatalf("forkReq is nil, want a ForkRequest")
	}
	if got, want := m.forkReq.SourceSession, m.session; got != want {
		t.Errorf("forkReq.SourceSession got %q, want %q", got, want)
	}
	if got, want := m.forkReq.ThroughSeq, uint64(4); got != want {
		t.Errorf("forkReq.ThroughSeq got %d, want %d", got, want)
	}
	if cmd == nil {
		t.Errorf("cmd is nil, want tea.Quit")
	}
	if got, want := isAdmissionClosed(s), true; got != want {
		t.Errorf("admission closed = %t, want %t", got, want)
	}
	if s.lifecycle.ready.Load() {
		t.Errorf("ready = true, want false")
	}
}

func TestRewindEnterOnAgentRowNoOp(t *testing.T) {
	m := newRewindModel(t)

	m = openRewind(t, m)
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyUp})
	if m.rw.items[m.rw.cursor].enterable {
		t.Fatalf("row at cursor %d enterable = true, want false (assistant row)", m.rw.cursor)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})

	if m.overlay != overlayRewind {
		t.Fatalf("overlay closed after enter on agent row, want no-op")
	}
	if m.forkReq != nil {
		t.Errorf("forkReq is non-nil, want nil (agent row does not fork)")
	}
}

func TestRewindEscClosesWithoutForkRequest(t *testing.T) {
	m := newRewindModel(t)

	m = openRewind(t, m)
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})

	if m.overlay == overlayRewind {
		t.Fatalf("overlay still open after esc")
	}
	if m.forkReq != nil {
		t.Errorf("forkReq is non-nil, want nil (esc must not fork)")
	}
}

func TestRewindWindowFollowsCursor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		records := []store.Record{{Seq: 1, Type: store.RecordRuntimeBaseline}}
		var (
			userRows   []store.UserRow
			boundaries []uint64
		)
		boundaries = append(boundaries, 1)
		for i := range 20 {
			q := "question " + string(rune('A'+i))
			ans := "answer " + string(rune('A'+i))
			uSeq := uint64(2 + i*2)
			aSeq := uSeq + 1
			records = append(
				records,
				store.Record{
					Seq:  uSeq,
					Type: store.RecordMessage,
					Role: "user",
					Msg:  userMsg(q),
				},
				store.Record{
					Seq:  aSeq,
					Type: store.RecordMessage,
					Role: "assistant",
					Msg:  asstMsg(ans),
				},
			)
			boundary := uint64(1)
			if i > 0 {
				boundary = uint64(2 + (i-1)*2 + 1)
			}
			userRows = append(userRows, store.UserRow{Seq: uSeq, Boundary: boundary})
			boundaries = append(boundaries, uSeq, aSeq)
		}
		rep := &store.Replay{
			Records:    records,
			UserRows:   userRows,
			RewindCuts: boundaries,
		}
		ta := textarea.New()
		ta.SetWidth(80)
		ta.Focus()
		m := model{
			session:    writeReplayFixture(t, rep),
			input:      ta,
			historyIdx: -1,
			scrollback: &[]string{},
			registry:   newRegistry(),
			panelFocus: -1,
			width:      80,
			height:     40,
			loader:     diskLoader{},
		}

		m = openRewind(t, m)
		if m.overlay != overlayRewind {
			t.Fatalf("overlay not active")
		}
		if len(m.rw.items) != 40 {
			t.Fatalf("items got %d, want 40 (20 user + 20 assistant)", len(m.rw.items))
		}

		for range 50 {
			m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyUp})
		}
		if m.rw.cursor != 0 {
			t.Fatalf("cursor got %d after 50 UPs, want 0 (clamped)", m.rw.cursor)
		}

		view := m.rewindView()
		if !strings.Contains(view, "> ") {
			t.Fatalf("cursor row marker missing from view after scrolling to top:\n%s", view)
		}
	})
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

func TestRewindWhileBusyProducesForkRequest(t *testing.T) {
	m := newRewindModel(t)
	m.busy = true
	m.queuedMessages = queuedItems("first", "second", "third")

	got := openRewind(t, m)

	if got.overlay != overlayRewind {
		t.Fatalf("overlay got %v, want overlayRewind", got.overlay)
	}
	if got, want := len(got.queuedMessages), 3; got != want {
		t.Errorf("queuedMessages length = %d, want %d", got, want)
	}
	if !got.busy {
		t.Error("busy = false, want true until session shutdown")
	}

	got, cmd := updateModel(got, tea.KeyMsg{Type: tea.KeyEnter})
	if got.forkReq == nil {
		t.Fatalf("forkReq is nil, want a ForkRequest")
	}
	if got, want := got.forkReq.ThroughSeq, uint64(4); got != want {
		t.Errorf("forkReq.ThroughSeq = %d, want %d", got, want)
	}
	if cmd == nil {
		t.Errorf("cmd is nil, want tea.Quit")
	}
}

func writeReplayFixture(t *testing.T, replay *store.Replay) string {
	t.Helper()
	session := uuid.NewString()
	disk, err := store.NewStore(filepath.Join(security.Root, "sessions"))
	if err != nil {
		t.Fatalf("store.NewStore: %v", err)
	}
	journal, err := disk.CreateMain(session, store.RuntimeBaseline{
		Inference: *testInference(nil),
	})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	for i := 1; i < len(replay.Records); i++ {
		rec := replay.Records[i]
		if i+1 < len(replay.Records) && replay.Records[i+1].Role == llm.RoleTool {
			var message llm.Message
			if err := json.Unmarshal(rec.Msg, &message); err != nil {
				t.Fatalf("decode assistant: %v", err)
			}
			message.ToolCalls = []llm.ToolCall{{
				ID:    "call",
				Name:  "tool_read",
				Input: []byte(`{}`),
			}}
			raw, err := json.Marshal(message)
			if err != nil {
				t.Fatalf("encode assistant: %v", err)
			}
			tool, err := json.Marshal(llm.ToolMessage("call", "tool noise"))
			if err != nil {
				t.Fatalf("encode tool: %v", err)
			}
			_, err = journal.CommitAssistantToolUnit(store.MessageInput{
				Role: rec.Role,
				Msg:  raw,
			}, store.MessageInput{
				Role: llm.RoleTool,
				Msg:  tool,
			})
			if err != nil {
				t.Fatalf("commit tool unit: %v", err)
			}
			i++
		} else {
			if _, err := journal.CommitMessage(store.MessageInput{
				Role: rec.Role,
				Msg:  rec.Msg,
			}); err != nil {
				t.Fatalf("commit message: %v", err)
			}
		}
	}
	return session
}

func accountingTestClient(server *httptest.Server) *http.Client {
	client := newAccountingHTTPClient()
	client.Transport = server.Client().Transport
	return client
}

func TestRewindAnnouncement(t *testing.T) {
	for _, test := range []struct {
		name   string
		record store.Record
	}{
		{"SystemPrompt", store.Record{
			Type:          store.RecordSystemPrompt,
			SystemProfile: "socratic",
			Announcement:  "System profile notice",
		}},
		{"Fork", store.Record{Type: store.RecordForkRuntime, ForkRuntime: &store.ForkRuntime{Announcement: "Fork notice"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := test.record
			record.Seq = 3
			items := rewindItems(&store.Replay{
				Records: []store.Record{
					{Seq: 1, Type: store.RecordRuntimeBaseline},
					{
						Seq:  2,
						Type: store.RecordMessage,
						Role: llm.RoleUser,
						Msg:  userMsg("question"),
					},
					record,
					{
						Seq:           4,
						Type:          store.RecordSystemPrompt,
						SystemPrompt:  "ordinary edit",
						SystemProfile: "socratic",
					},
					{
						Seq:         5,
						Type:        store.RecordForkRuntime,
						ForkRuntime: &store.ForkRuntime{},
					},
				},
				UserRows: []store.UserRow{{Seq: 2, Boundary: 1}},
			})
			if got, want := len(items), 2; got != want {
				t.Fatalf("rewind item count = %d, want %d", got, want)
			}
			item := items[1]
			if got, want := item.role, llm.RoleSystem; got != want {
				t.Errorf("announcement role = %q, want %q", got, want)
			}
			want := record.Announcement
			if record.ForkRuntime != nil {
				want = record.ForkRuntime.Announcement
			}
			if got := item.text; got != want {
				t.Errorf("announcement text = %q, want %q", got, want)
			}
			if item.enterable || item.boundary != 0 {
				t.Errorf("announcement selection = (%t, %d), want (false, 0)", item.enterable, item.boundary)
			}
			m := model{}
			if got := m.rewindRow(item, false); !strings.Contains(got, "system:") {
				t.Errorf("announcement row = %q, want system label", got)
			}
		})
	}
}
