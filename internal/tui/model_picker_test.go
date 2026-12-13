package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
)

func requireModelPickerResult(t *testing.T, cmd tea.Cmd) modelPickerResultMsg {
	t.Helper()
	if cmd == nil {
		t.Fatalf("command = nil, want command")
	}
	msg, ok := cmd().(modelPickerResultMsg)
	if !ok {
		t.Fatalf("message type = %T, want modelPickerResultMsg", cmd())
	}
	return msg
}

func newPickerModel(t *testing.T, live *llm.Model) model {
	t.Helper()
	a := newTestAgent(t, &agent.Params{
		Inference: testInference(live),
		Models:    newTestModelRegistry(t),
	})
	return newOwnedTestModel(t, a, newToolEventQueue(), "", "", Params{})
}

func selectPickerRow(m *model, row int) tea.Cmd {
	m.picker.cursor = row
	next, cmd := updateModel(*m, tea.KeyMsg{Type: tea.KeyEnter})
	*m = next
	return cmd
}

func TestModelPickerOpensAndNavigates(t *testing.T) {
	m := newPickerModel(t, lookupBoundTestModel(t, llm.Models[0].ModelID))
	m.enterModelPicker()
	if got, want := m.overlay, overlayPicker; got != want {
		t.Fatalf("overlay = %d, want %d", got, want)
	}
	if got, want := m.picker.cursor, 0; got != want {
		t.Errorf("cursor = %d, want %d", got, want)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyDown})
	if got, want := m.picker.cursor, 1; got != want {
		t.Errorf("cursor after down = %d, want %d", got, want)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
	if got, want := m.overlay, overlayNone; got != want {
		t.Errorf("overlay after escape = %d, want %d", got, want)
	}
}

func TestModelPickerSelectUsesAgentOwner(t *testing.T) {
	m := newPickerModel(t, lookupBoundTestModel(t, llm.Models[0].ModelID))
	m.enterModelPicker()
	want := llm.Models[1]
	idx := slices.Index(llm.Models, want)
	if idx < 0 {
		t.Fatalf("model list missing %q", want.ModelID)
	}
	msg := requireModelPickerResult(t, selectPickerRow(&m, idx))
	if msg.err != nil {
		t.Fatalf("result = %+v, want current success", msg)
	}
	m, _ = updateModel(m, msg)
	status, err := requestRuntimeStatus(t.Context(), m.agent)
	if err != nil {
		t.Fatalf("runtime status: %v", err)
	}
	if got := status.Model.ModelID; got != want.ModelID {
		t.Errorf("agent model = %q, want %q", got, want.ModelID)
	}
	if got := m.runtimeStatus.Model.ModelID; got != want.ModelID {
		t.Errorf("display model = %q, want %q", got, want.ModelID)
	}
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "swapped to "+want.ModelID) {
		t.Errorf("scrollback = %q, want swap confirmation", got)
	}
}

func TestModelPickerRunsOneInFlightAndLatestSelection(t *testing.T) {
	m := newPickerModel(t, lookupBoundTestModel(t, llm.Models[0].ModelID))
	m.enterModelPicker()
	first := selectPickerRow(&m, 0)
	m.enterModelPicker()
	if cmd := selectPickerRow(&m, 1); cmd != nil {
		t.Errorf("second command = %v, want nil while first is in flight", cmd)
	}
	m.enterModelPicker()
	if cmd := selectPickerRow(&m, 2); cmd != nil {
		t.Errorf("third command = %v, want nil while first is in flight", cmd)
	}
	firstResult := requireModelPickerResult(t, first)
	next, cmd := m.Update(firstResult)
	m = next.(model)
	latest := requireModelResultFromBatch(t, cmd)
	if got, want := latest.model.ModelID, llm.Models[2].ModelID; got != want {
		t.Errorf("latest model = %q, want %q", got, want)
	}
}

func requireModelResultFromBatch(t *testing.T, cmd tea.Cmd) modelPickerResultMsg {
	t.Helper()
	batch, ok := cmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("message type = %T, want tea.BatchMsg", cmd())
	}
	for _, child := range batch {
		if msg, ok := child().(modelPickerResultMsg); ok {
			return msg
		}
	}
	t.Fatalf("batch has no modelPickerResultMsg")
	return modelPickerResultMsg{}
}

func TestModelPickerBusyDoesNotOpen(t *testing.T) {
	m := newPickerModel(t, lookupBoundTestModel(t, llm.Models[0].ModelID))
	m.busy = true
	cmd := m.handleSlash("/model")
	if cmd == nil {
		t.Fatal("missing command")
	}
	if got, want := m.overlay, overlayNone; got != want {
		t.Errorf("overlay = %d, want %d", got, want)
	}
}

func TestModelPickerRowFormat(t *testing.T) {
	pad := len("vendor/cloud")
	row := fmt.Sprintf("%-*s  %s  %dk", pad, "vendor/cloud", backendTag(llm.OpenRouter), 128000/1000)
	if want := "vendor/cloud  or  128k"; !strings.Contains(row, want) {
		t.Errorf("row = %q, want substring %q", row, want)
	}
	if got := pickerRow("vendor/live  or  64k", false, true); !strings.Contains(got, "(current)") {
		t.Errorf("current row = %q, want marker", got)
	}
}

func TestAntBackendTag(t *testing.T) {
	if got, want := backendTag(llm.Ant), "ant"; got != want {
		t.Errorf("tag = %q, want %q", got, want)
	}
}
