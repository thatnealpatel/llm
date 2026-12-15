package tui

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
)

func TestDoctorDuringTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, journal := newRewindJournal(t)
		main := &blockedTurnHandler{started: make(chan struct{}), release: make(chan struct{})}
		flash := llm.ORDeepSeekV41Flash
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Model    string `json:"model"`
				Stream   bool   `json:"stream"`
				Tools    []any  `json:"tools"`
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.UnmarshalRead(r.Body, &req); err != nil {
				t.Errorf("decode request: %v", err)
				return
			}
			if req.Stream {
				main.ServeHTTP(w, r)
				return
			}
			if got, want := req.Model, flash.ModelID+":"+flash.OpenRouterVariant; got != want || len(req.Tools) != 0 {
				t.Errorf("doctor model, tools = %q, %v, want %q, none", got, req.Tools, want)
			}
			if len(req.Messages) != 2 {
				t.Errorf("messages = %v, want system and user messages", req.Messages)
				return
			}
			if prompt := req.Messages[0].Content; strings.Contains(prompt, "Where, if anywhere,") || !strings.Contains(prompt, `{"before":0,`) {
				t.Errorf("doctor prompt = %q, want response contract without the user question", prompt)
			}
			evidence := req.Messages[1].Content
			const boundary = `

<yah type="harness">Eligible targets: [2 3 6 7 8 9 10]</yah>

<yah type="external" source="session journal">
`
			if !strings.HasPrefix(evidence, "Where, if anywhere,") || !strings.Contains(evidence, boundary) || !strings.HasSuffix(evidence, "\n</yah>") {
				t.Errorf("doctor user message = %q, want question before journal", evidence)
			}
			for _, want := range []string{"3 assistant", "tool_read", "5 tool", "6 notice error", "Request blocked.", "10 user", "original"} {
				if !strings.Contains(evidence, want) {
					t.Errorf("evidence = %q, want %q", evidence, want)
				}
			}
			fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"before\":6,\"why\":\"Keep the tool results.\"}"}}]}`)
		})
		events := newToolEventQueue()
		a := newInferenceAgent(t, handler, &agent.Params{
			SessionID: session,
			Persister: journal,
			Models:    newTestModelRegistry(t),
			Sink:      (&EventSink{queue: events}).Publish,
		})
		m := newOwnedTestModel(t, a, events, session, "", Params{})
		m, _ = updateModel(m, tea.WindowSizeMsg{Width: 80, Height: 24})
		defer main.unblock()
		m, result := startBlockedTurn(t, m, main)
		m, cmd, kind := m.reduceSubmission(submission{source: submitBrowser, text: "/doctor"})
		if kind != SubmitCommand || cmd == nil || m.live().PrivatePending != "doctor" {
			t.Fatalf("admission = %v, pending = %q, want pending doctor command", kind, m.live().PrivatePending)
		}
		if _, _, got := m.reduceSubmission(submission{source: submitTerminal, text: "/btw second"}); got != SubmitModalBusy {
			t.Errorf("concurrent btw = %v, want modal busy", got)
		}
		for _, msg := range collectMsgs(t, cmd) {
			m, _ = updateModel(m, msg)
		}
		if got := m.live(); got.Overlay != "doctor" || !strings.HasPrefix(got.Text, "/rewind 6\n\nKeep the tool results.") {
			t.Errorf("popup = %+v, want doctor recommendation before 6", got)
		}
		line, _, _ := strings.Cut(ansi.Strip(m.privateResult.view.View()), "\n")
		if strings.TrimSpace(line) != "/rewind 6" {
			t.Errorf("first popup line = %q, want standalone rewind command", line)
		}
		m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
		if m.privateResult != nil || !m.busy || m.rewind != nil || len(m.queuedMessages) != 0 {
			t.Error("dismissal should leave only the original turn running")
		}
		main.unblock()
		if got := <-result; got.err != nil || got.text != "ok" {
			t.Errorf("foreground result = %q, %v, want ok, nil", got.text, got.err)
		}
		replay, err := journal.Replay()
		if err != nil {
			t.Fatal(err)
		}
		if got := len(replay.Records); got != 11 {
			t.Errorf("journal records = %d, want 11 (only the main question and answer added)", got)
		}
	})
}
