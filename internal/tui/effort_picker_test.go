package tui

import (
	"slices"
	"strings"
	"testing"

	"patel.codes/llm/internal/llm"
)

func newEffortModel(t *testing.T) model {
	t.Helper()
	live := lookupBoundTestModel(t, llm.Models[0].ModelID)
	live.Backend = llm.OpenCode
	live.ModelID = "qwen3-235b-thinking"
	live.Effort = ""
	return newPickerModel(t, live)
}

func TestEffortPickerSelectUsesAgentOwner(t *testing.T) {
	m := newEffortModel(t)
	m.busy = true
	m, _, _ = m.reduceSubmission(submission{source: submitTerminal, text: "/effort"})
	if m.overlay != overlayPicker {
		t.Fatal("/effort did not open while busy")
	}
	if got, want := m.picker.cursor, 0; got != want {
		t.Errorf("cursor = %d, want %d", got, want)
	}
	want := llm.EffortLow
	idx := slices.Index(m.runtimeStatus.ReasoningCaps.Supported, want)
	if idx < 0 {
		t.Fatalf("supported efforts %v missing %q", m.runtimeStatus.ReasoningCaps.Supported, want)
	}
	cmd := selectPickerRow(&m, idx)
	if cmd == nil {
		t.Fatalf("command = nil, want command")
	}
	msg, ok := cmd().(effortSetMsg)
	if !ok {
		t.Fatalf("message type = %T, want effortSetMsg", msg)
	}
	if msg.err != nil {
		t.Fatalf("set effort: %v", msg.err)
	}
	m, _ = updateModel(m, msg)
	status, err := requestRuntimeStatus(t.Context(), m.agent)
	if err != nil {
		t.Fatalf("runtime status: %v", err)
	}
	if got := status.Effort; got != want {
		t.Errorf("agent effort = %q, want %q", got, want)
	}
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "effort set to low") {
		t.Errorf("scrollback = %q, want confirmation", got)
	}
}

func TestEffortPickerUnknownCapsHints(t *testing.T) {
	m := newTestModel(t)
	cmd := m.handleSlash("/effort")
	if cmd == nil {
		t.Fatal("missing command")
	}
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "capabilities not yet known") {
		t.Errorf("scrollback = %q, want unknown capabilities hint", got)
	}
}
