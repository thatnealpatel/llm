package tui

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
)

func TestForkResultDoesNotQuitOrReplaceSession(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "Published"
		if failed {
			name = "Rejected"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newOwnedTestModel(t, nil, nil, "source-session", "", Params{})
				msg := forkPublishedMsg{session: "019fb95b-42d8-72ed-8c66-5001b15ee884"}
				if failed {
					msg.err = agent.ErrAdmissionBusy
				}
				next, cmd := updateModel(m, msg)
				if got, want := next.session, m.session; got != want {
					t.Errorf("session = %q, want %q", got, want)
				}
				select {
				case <-next.lifecycle.admission:
					t.Errorf("admission closed = true, want false")
				default:
				}
				r := runNativeCommand(t.Context(), cmd)
				for _, msg := range r.messages(t) {
					if _, ok := msg.(tea.QuitMsg); ok {
						t.Errorf("message = %T, want no quit", msg)
					}
				}
				want := "yah -r " + msg.session
				if failed {
					want = "fork: "
				}
				if got := outputText(r.output); !strings.Contains(got, want) {
					t.Errorf("output = %q, want containing %q", got, want)
				}
			})
		})
	}
}

func TestForkRejectsPendingTUIWork(t *testing.T) {
	for _, state := range []string{"Admission", "Queued", "Configuration"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newOwnedTestModel(t, nil, nil, "source-session", "", Params{})
				m.agent = &agent.Agent{}
				switch state {
				case "Admission":
					m.lifecycle.admitting = true
				case "Queued":
					m.lifecycle.queued = true
				case "Configuration":
					m.lifecycle.configuring = 1
				}
				messages := collectMsgs(t, m.forkCommand())
				if len(messages) != 1 {
					t.Fatalf("message count = %d, want 1", len(messages))
				}
				result, ok := messages[0].(forkPublishedMsg)
				if !ok {
					t.Fatalf("message = %T, want forkPublishedMsg", messages[0])
				}
				if !errors.Is(result.err, agent.ErrAdmissionBusy) {
					t.Errorf("fork error = %v, want %v", result.err, agent.ErrAdmissionBusy)
				}
			})
		})
	}
}

func TestForkRejectsQueuedAutocompactBeforeResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newTestAgent(t, &agent.Params{})
		m := newOwnedTestModel(t, a, nil, "source-session", "", Params{})
		first := m.handleSlash("/autocompact 2k")
		for _, command := range []string{"/autocompact 3K", "/autocompact 0"} {
			if cmd := m.handleSlash(command); cmd != nil {
				t.Fatalf("%q returned a command while a setting was in flight", command)
			}
		}
		result := requireCompactionSettingResult(t, first)
		if result.err != nil {
			t.Errorf("first compaction error = %v, want nil", result.err)
		}
		if got, want := mustRuntimeStatus(t, a).CompactionSetting, 2_000; got == nil || *got != want {
			t.Errorf("applied first setting = %v, want token count %d", got, want)
		}
		m.lifecycle.mu.Lock()
		configuring := m.lifecycle.configuring
		m.lifecycle.mu.Unlock()
		if configuring != 0 {
			t.Fatalf("configuring = %d, want 0 before consuming result", configuring)
		}

		output := captureCommand(t, m.forkCommand())
		if got, want := outputText(output), "fork: configuration pending"; !strings.Contains(got, want) {
			t.Errorf("output = %q, want containing %q", got, want)
		}

		m, cmd := updateModel(m, result)
		latest := requireCompactionSettingResult(t, cmd)
		if latest.err != nil {
			t.Errorf("queued compaction error = %v, want nil", latest.err)
		}
		if got, want := mustRuntimeStatus(t, a).CompactionSetting, 0; got == nil || *got != want {
			t.Errorf("applied queued setting = %v, want token count %d", got, want)
		}
		m, _ = updateModel(m, latest)
		if m.compactionInFlight {
			t.Errorf("compaction in flight = true after the final result, want false")
		}
	})
}

func requireCompactionSettingResult(t *testing.T, cmd tea.Cmd) compactionSettingResultMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("missing compaction command")
	}
	for _, msg := range collectMsgs(t, cmd) {
		if setting, ok := msg.(compactionSettingResultMsg); ok {
			return setting
		}
	}
	t.Fatal("missing compaction result")
	return compactionSettingResultMsg{}
}
