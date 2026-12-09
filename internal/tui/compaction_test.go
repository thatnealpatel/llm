package tui

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
)

func TestAutocompactCount(t *testing.T) {
	for _, test := range []struct {
		input string
		want  int
	}{
		{"250000", 250_000}, {"250,000", 250_000}, {"250k", 250_000}, {"250K", 250_000},
		{"+2k", 2_000}, {"-2K", -2_000}, {"-0", 0},
	} {
		if got, err := parseAutocompact(test.input); got != test.want || err != nil {
			t.Errorf("parseAutocompact(%q) = (%d, %v), want (%d, nil)", test.input, got, err, test.want)
		}
	}
}

func TestAutocompactRejectsInvalidCommand(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    string
	}{
		{command: "/autocompact 2.5k", want: "invalid token count"},
		{command: "/autocompact", want: "usage: /autocompact <token count>"},
	} {
		m := newTestModel(t)
		if got := outputText(captureCommand(t, m.handleSlash(tt.command))); !strings.Contains(got, tt.want) {
			t.Errorf("%q output = %q, want containing %q", tt.command, got, tt.want)
		}
	}
}

func TestCompactionVisualUsesCurrentSnapshot(t *testing.T) {
	tests := []struct {
		name    string
		status  agent.CompactionStatus
		expired int
		want    compactionVisual
	}{
		{name: "Idle", want: compactionIdle},
		{
			name:    "RunningOverridesOldTerminal",
			status:  agent.CompactionStatus{Running: true},
			expired: 1,
			want:    compactionWorking,
		},
		{
			name:    "Success",
			status:  agent.CompactionStatus{Outcome: agent.ContextOutcomeCommitted},
			expired: 2,
			want:    compactionSuccess,
		},
		{
			name:    "ExpiredSuccess",
			status:  agent.CompactionStatus{Outcome: agent.ContextOutcomeCommitted},
			expired: 3,
			want:    compactionIdle,
		},
		{
			name:   "BelowThreshold",
			status: agent.CompactionStatus{Outcome: agent.ContextOutcomeBelow},
			want:   compactionIdle,
		},
		{
			name:   "Failure",
			status: agent.CompactionStatus{Outcome: agent.ContextOutcomeFailed},
			want:   compactionFailure,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot := agent.RuntimeStatus{Compaction: test.status, Compactions: 3}
			if got := compactionVisualFor(snapshot, test.expired); got != test.want {
				t.Errorf("visual = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCompactionSuccessExpiryIsGenerationScoped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cmd := compactionExpiryCmd(7)
		if cmd == nil {
			t.Fatalf("expiry command = nil, want command")
		}
		done := make(chan tea.Msg, 1)
		go func() { done <- cmd() }()
		raw := <-done
		msg, ok := raw.(compactionExpiryMsg)
		if !ok {
			t.Fatalf("message type = %T, want compactionExpiryMsg", raw)
		}
		if got, want := msg.compactions, 7; got != want {
			t.Errorf("compactions = %d, want %d", got, want)
		}
		if got, want := time.Since(start), compactionSuccessDuration; got != want {
			t.Errorf("expiry duration = %v, want %v", got, want)
		}

	})
}

func TestPendingChildContextCannotSuppressRootExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := NewEventSink()
		sink.Publish(agent.Event{Kind: agent.EventContext, Context: agent.ContextEvent{
			AgentID:     "EgbUUWE",
			Status:      agent.CompactionStatus{Outcome: agent.ContextOutcomeCommitted},
			Compactions: 1,
		}})
		sink.Publish(agent.Event{Kind: agent.EventContext, Context: agent.ContextEvent{
			Status:      agent.CompactionStatus{Outcome: agent.ContextOutcomeCommitted},
			Compactions: 1,
		}})

		m := model{}
		queued := sink.queue.nextOrDone(nil)
		next, expiry := m.Update(queued)
		m = next.(model)
		next, _ = m.Update(runtimeStatusMsg{status: agent.RuntimeStatus{
			Compaction:  agent.CompactionStatus{Outcome: agent.ContextOutcomeCommitted},
			Compactions: 1,
		}})
		m = next.(model)

		if expiry != nil {
			done := make(chan tea.Msg, 1)
			go func() { done <- expiry() }()
			next, _ = m.Update(<-done)
			m = next.(model)
		}
		if got, want := compactionVisualFor(m.runtimeStatus, m.compactionExpiredThrough), compactionIdle; got != want {
			t.Errorf("expired root visual = %v, want %v", got, want)
		}
		if got, want := m.compactionSegment(), statusField("compact", "1"); got != want {
			t.Errorf("expired root segment = %q, want %q", got, want)
		}
	})
}
