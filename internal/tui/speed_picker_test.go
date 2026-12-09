package tui

import (
	"slices"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
)

func openTestSpeedPicker(t *testing.T, m *model) {
	t.Helper()
	if cmd := m.handleSlash("/faster"); cmd != nil || m.overlay != overlayPicker || m.picker == nil {
		t.Fatal("/faster did not open the picker")
	}
}

func TestSpeedPickerToggle(t *testing.T) {
	sol := llm.Model{
		URI:             "http://127.0.0.1:1",
		Backend:         llm.Codex,
		ModelID:         "unlisted-subscription-model",
		MaxOutputTokens: 1024,
		ContextWindow:   8192,
	}
	a := newTestAgent(t, &agent.Params{Inference: testInference(&sol), Catalog: llm.NewFrozenCatalog(map[string]llm.Caps{sol.ModelID: {}})})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	m.busy = true
	openTestSpeedPicker(t, &m)
	if got, want := m.picker.rows, []string{"fast", "fast (all)", "ultrafast", "ultrafast (all)"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	current := -1
	for _, tc := range []struct {
		row       int
		mode      llm.SpeedMode
		recursive bool
		hint      string
	}{
		{0, llm.Fast, false, "Fast enabled for subsequent turns."},
		{1, llm.Fast, true, "Fast enabled for subsequent turns."},
		{3, llm.UltraFast, true, "Ultra Fast enabled for subsequent turns."},
		{2, llm.UltraFast, false, "Ultra Fast enabled for subsequent turns."},
		{2, llm.Standard, false, "Ultra Fast disabled for subsequent turns."},
	} {
		if m.picker.current != current || m.picker.cursor != max(0, current) {
			t.Fatalf("current = %d, cursor = %d, want %d, %d", m.picker.current, m.picker.cursor, current, max(0, current))
		}
		cmd := selectPickerRow(&m, tc.row)
		if cmd == nil || m.overlay == overlayPicker {
			t.Fatal("selection did not submit and close picker")
		}
		m, _ = updateModel(m, cmd())
		status := mustRuntimeStatus(t, a)
		if status.SpeedMode != tc.mode || status.SpeedRecursive != tc.recursive || m.runtimeStatus.SpeedMode != tc.mode || m.runtimeStatus.SpeedRecursive != tc.recursive {
			t.Fatalf("row %d: owner = (%v, %t), TUI = (%v, %t), want (%v, %t)", tc.row, status.SpeedMode, status.SpeedRecursive, m.runtimeStatus.SpeedMode, m.runtimeStatus.SpeedRecursive, tc.mode, tc.recursive)
		}
		if got := (*m.scrollbackBlocks)[len(*m.scrollbackBlocks)-1]; got != (hintBlock{tc.hint}) {
			t.Errorf("hint = %v, want %q", got, tc.hint)
		}
		current = tc.row
		openTestSpeedPicker(t, &m)
	}
	if m.picker.current != -1 {
		t.Errorf("standard speed marked row %d as current", m.picker.current)
	}
}

func TestSpeedPickerCancel(t *testing.T) {
	m := newTestModel(t)
	openTestSpeedPicker(t, &m)
	m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
	if cmd != nil || m.overlay == overlayPicker {
		t.Fatal("escape did not dismiss without a command")
	}
}

func TestSpeedPickerRejectsArguments(t *testing.T) {
	m := newTestModel(t)
	m.handleSlash("/faster\tall")
	if m.overlay == overlayPicker {
		t.Fatal("unexpected picker")
	}
	if got := (*m.scrollbackBlocks)[len(*m.scrollbackBlocks)-1]; got != (hintBlock{"usage: /faster"}) {
		t.Errorf("unexpected usage hint: %v", got)
	}
}

func TestSpeedPickerUnsupported(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	openTestSpeedPicker(t, &m)
	cmd := selectPickerRow(&m, 0)
	m, _ = updateModel(m, cmd())
	if got := (*m.scrollbackBlocks)[len(*m.scrollbackBlocks)-1]; got != (hintBlock{"Fast is unavailable for test-model."}) {
		t.Errorf("unexpected unavailable hint: %v", got)
	}
	if mustRuntimeStatus(t, a).SpeedMode != llm.Standard {
		t.Error("unsupported selection changed speed")
	}
}
