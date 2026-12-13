package tui

import (
	"slices"
	"strings"
	"testing"

	"patel.codes/llm/internal/llm"
)

func newVariantModel(t *testing.T, variant string) model {
	t.Helper()
	live := lookupBoundTestModel(t, llm.Models[0].ModelID)
	live.Backend = llm.OpenRouter
	live.OpenRouterVariant = variant
	return newPickerModel(t, live)
}

func TestVariantPickerRowsAndCurrent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		variant     string
		wantCurrent int
	}{
		{
			name:        "UnsetSelectsDefault",
			variant:     "",
			wantCurrent: 0,
		},
		{
			name:        "Exacto",
			variant:     "exacto",
			wantCurrent: 1,
		},
		{
			name:        "Nitro",
			variant:     "nitro",
			wantCurrent: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newVariantModel(t, tc.variant)
			if !m.enterVariantPicker() {
				t.Fatalf("enterVariantPicker = false, want true")
			}
			if got, want := m.picker.rows, []string{"default", "exacto", "nitro"}; !slices.Equal(got, want) {
				t.Errorf("rows = %v, want %v", got, want)
			}
			if got := m.picker.current; got != tc.wantCurrent {
				t.Errorf("current = %d, want %d", got, tc.wantCurrent)
			}
		})
	}
}

func TestVariantPickerDeclinesNonOpenRouter(t *testing.T) {
	m := newEffortModel(t)
	if m.enterVariantPicker() {
		t.Fatalf("enterVariantPicker = true, want false")
	}
	cmd := m.handleSlash("/variant")
	if cmd == nil {
		t.Fatal("missing command")
	}
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "only OpenRouter models") {
		t.Errorf("scrollback = %q, want unavailable hint", got)
	}
}

func TestVariantPickerSelectUsesAgentOwner(t *testing.T) {
	m := newVariantModel(t, "")
	if !m.enterVariantPicker() {
		t.Fatalf("enterVariantPicker = false, want true")
	}
	idx := slices.Index(llm.OpenRouterVariants(), "nitro")
	msg := requireModelPickerResult(t, selectPickerRow(&m, idx))
	if msg.err != nil {
		t.Fatalf("result = %+v, want current success", msg)
	}
	m, _ = updateModel(m, msg)
	status, err := requestRuntimeStatus(t.Context(), m.agent)
	if err != nil {
		t.Fatalf("runtime status: %v", err)
	}
	if got, want := status.Model.OpenRouterVariant, "nitro"; got != want {
		t.Errorf("agent variant = %q, want %q", got, want)
	}
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "route nitro") {
		t.Errorf("scrollback = %q, want route confirmation", got)
	}
}
