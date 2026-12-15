package tui

import (
	"slices"
	"strings"
	"testing"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
)

func TestBudgetPickerUnsupportedHints(t *testing.T) {
	m := newEffortModel(t)
	cmd := m.handleSlash("/budget")
	if cmd == nil {
		t.Fatal("missing command")
	}
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "does not support") {
		t.Errorf("scrollback = %q, want unsupported hint", got)
	}
}

func TestBudgetPickerSelectUsesAgentOwner(t *testing.T) {
	runtime := testRuntime(nil)
	a := newTestAgent(t, &agent.Params{
		Settings: runtime,
		Catalog: llm.NewFrozenCatalog(map[string]llm.Caps{
			runtime.Inference.Model.ModelID: {SupportsBudget: true},
		}),
	})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	m.busy = true
	m, _, _ = m.reduceSubmission(submission{source: submitTerminal, text: "/budget"})
	if m.overlay != overlayPicker {
		t.Fatal("/budget did not open while busy")
	}
	want := 8192
	idx := slices.Index(budgetPresets, want)
	if idx < 0 {
		t.Fatalf("presets %v missing %d", budgetPresets, want)
	}
	cmd := selectPickerRow(&m, idx)
	if cmd == nil {
		t.Fatalf("command = nil, want command")
	}
	raw := cmd()
	msg, ok := raw.(budgetSetMsg)
	if !ok {
		t.Fatalf("message type = %T, want budgetSetMsg", raw)
	}
	if msg.err != nil {
		t.Fatalf("set budget: %v", msg.err)
	}
	m, _ = updateModel(m, msg)
	if got := mustRuntimeStatus(t, a).ThinkingBudget; got != want {
		t.Errorf("agent budget = %d, want %d", got, want)
	}
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "budget set to 8192") {
		t.Errorf("scrollback = %q, want confirmation", got)
	}
}

func TestBudgetPresetsWithinBounds(t *testing.T) {
	if got, want := budgetPresets[0], 0; got != want {
		t.Errorf("first preset = %d, want %d", got, want)
	}
	for _, preset := range budgetPresets {
		if !llm.ValidThinkingBudget(preset) {
			t.Errorf("preset %d is out of bounds", preset)
		}
	}
}
