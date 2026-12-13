package llm

import (
	"testing"

	"patel.codes/llm/internal/claude"
)

func TestDispatchSelectorPins(t *testing.T) {
	native := DispatchSelectorNative
	if native.ModelID != "gpt-6.2-astra" || native.Effort != "medium" {
		t.Errorf("native pin = %+v", native)
	}
	registry, err := NewRegistry("http://proxy.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Lookup(native.ModelID); err != nil {
		t.Fatal(err)
	}
	c := DispatchSelectorClaude
	if c.ModelID != "claude-mythos-5-2[1m]" || c.Effort != "medium" || !claude.IsModel(c.ModelID) {
		t.Errorf("Claude pin = %+v", c)
	}
}
