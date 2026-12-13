package dispatch

import (
	"errors"
	"os"
	"slices"
	"testing"

	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/llm"
)

func TestModelStrings(t *testing.T) {
	models := ModelStrings()
	for _, selector := range append([]string{"gpt-sol", "gpt-astra", "gpt-terra", "gpt-luna"}, claude.Models()...) {
		if !slices.Contains(models, selector) {
			t.Errorf("models %q missing selector %q", models, selector)
		}
	}
	for _, model := range llm.Models {
		id := model.ModelID
		if model.Backend == llm.Ant {
			if selector := "ant/" + id; !slices.Contains(models, selector) {
				t.Errorf("models %q missing hosted selector %q", models, selector)
			}
			if got, want := slices.Contains(models, id), claude.IsModel(id); got != want {
				t.Errorf("bare Ant ID %q advertised = %t, want %t", id, got, want)
			}
			continue
		}
		if got, want := slices.Contains(models, id), llm.GPTFamily(id) == ""; got != want {
			t.Errorf("exact model %q advertised = %v, want %v", id, got, want)
		}
	}
}

func TestSpecValidation(t *testing.T) {
	for _, model := range ModelStrings() {
		if err := (Spec{
			Message: "assignment",
			Model:   model,
			Effort:  EffortInherit,
		}).Validate(); err != nil {
			t.Errorf("offered selector %q validation error = %v, want nil", model, err)
		}
	}
	for _, model := range []string{"claude", "claude-opus", "claude-opus-5-5", "claude-sonnet-5-5[1m]", "gpt-6.1-sol", "retired-selector"} {
		spec := Spec{
			Message: "assignment",
			Model:   model,
			Effort:  EffortInherit,
		}
		if err := spec.Validate(); err == nil {
			t.Errorf("unoffered selector %q validation error = nil, want rejection", model)
		}
		if err := spec.ValidateStructure(); err != nil {
			t.Errorf("historical selector %q structure error = %v, want nil", model, err)
		}
	}
}

func TestSpecStructureRejectsMalformedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Spec)
	}{
		{"BlankMessage", func(s *Spec) { s.Message = " " }},
		{"BlankModel", func(s *Spec) { s.Model = " " }},
		{"InvalidMessage", func(s *Spec) { s.Message = "\xff" }},
		{"InvalidModel", func(s *Spec) { s.Model = "\xff" }},
		{"InvalidGuidance", func(s *Spec) { s.Guidance = "\xff" }},
		{"NulGuidance", func(s *Spec) { s.Guidance = "\x00" }},
		{"EmptyEffort", func(s *Spec) { s.Effort = "" }},
		{"InvalidEffort", func(s *Spec) { s.Effort = "ultra" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := Spec{
				Message: "assignment",
				Model:   "retired-selector",
				Effort:  EffortInherit,
			}
			tc.edit(&spec)
			if err := spec.ValidateStructure(); err == nil {
				t.Error("structure error = nil, want rejection")
			}
		})
	}
}

func TestValidateSelection(t *testing.T) {
	models, err := llm.NewRegistry("http://provider.test")
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	catalog := llm.NewFrozenCatalog(map[string]llm.Caps{
		"opencode/glm-5.3":       {Supported: []llm.Effort{llm.EffortLow, llm.EffortHigh, llm.EffortMax}},
		"opencode/kimi-k3.1-pro": {},
		"opencode/glm-5.3-flash": {Supported: []llm.Effort{llm.EffortLow}},
		"gpt-6.1-sol":            {Supported: []llm.Effort{llm.EffortLow}},
		"gpt-6.2-sol":            {Supported: []llm.Effort{llm.EffortHigh}},
	})
	for _, tc := range []struct {
		name      string
		model     string
		effort    EffortSelector
		inherited llm.Effort
		recursive bool
		want      error
	}{
		{
			name:   "Exact",
			model:  "opencode/glm-5.3",
			effort: "high",
		},
		{
			name:   "ExactUnsupported",
			model:  "opencode/glm-5.3",
			effort: "medium",
			want:   ErrUnsupportedEffort,
		},
		{
			name:      "ExactInherit",
			model:     "opencode/glm-5.3",
			effort:    EffortInherit,
			inherited: llm.EffortHigh,
		},
		{
			name:      "ExactInheritUnsupported",
			model:     "opencode/glm-5.3",
			effort:    EffortInherit,
			inherited: llm.EffortMedium,
			want:      ErrUnsupportedEffort,
		},
		{
			name:   "ExactDefault",
			model:  "opencode/glm-5.3",
			effort: EffortInherit,
		},
		{
			name:   "ExactDefaultUnsupported",
			model:  "opencode/glm-5.3-flash",
			effort: EffortInherit,
			want:   ErrUnsupportedEffort,
		},
		{
			name:   "UnknownCaps",
			model:  "opencode/kimi-k3.1-pro",
			effort: "minimal",
		},
		{
			name:   "MissingCatalogEntry",
			model:  "opencode/gemini-4-argon",
			effort: "high",
			want:   llm.ErrUnknownModel,
		},
		{
			name:   "GPTLow",
			model:  "gpt-sol",
			effort: "low",
		},
		{
			name:   "GPTHigh",
			model:  "gpt-sol",
			effort: "high",
		},
		{
			name:   "GPTUnsupported",
			model:  "gpt-sol",
			effort: "medium",
			want:   llm.ErrGPTFamily,
		},
		{
			name:      "GPTInherit",
			model:     "gpt-sol",
			effort:    EffortInherit,
			inherited: llm.EffortHigh,
		},
		{
			name:   "GPTUnset",
			model:  "gpt-sol",
			effort: EffortInherit,
			want:   llm.ErrGPTFamily,
		},
		{
			name:   "Claude",
			model:  "claude-opus-5-5[1m]",
			effort: "high",
		},
		{
			name:   "ClaudeUnset",
			model:  "claude-opus-5-5[1m]",
			effort: EffortInherit,
		},
		{
			name:      "ClaudeInheritedUnsupported",
			model:     "claude-opus-5-5[1m]",
			effort:    EffortInherit,
			inherited: llm.EffortNone,
			want:      claude.ErrEffort,
		},
		{
			name:   "ClaudeUnsupported",
			model:  "claude-opus-5-5[1m]",
			effort: "minimal",
			want:   claude.ErrEffort,
		},
		{
			name:      "ClaudeRecursive",
			model:     "claude-opus-5-5[1m]",
			effort:    "high",
			recursive: true,
			want:      ErrRecursive,
		},
		{
			name:      "Recursive",
			model:     "opencode/glm-5.3",
			effort:    "high",
			recursive: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := Spec{
				Message:   "assignment",
				Model:     tc.model,
				Effort:    tc.effort,
				Recursive: tc.recursive,
			}
			metadata := Metadata{
				Models:    ModelStrings(),
				Effort:    tc.inherited,
				Recursive: true,
			}
			if err := spec.ValidateSelection(t.Context(), metadata, models, catalog); !errors.Is(err, tc.want) {
				t.Errorf("validation error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestValidateSelectionRequestLimits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		models    []string
		recursive bool
		want      error
	}{
		{
			name: "NoModels",
			want: ErrModelUnavailable,
		},
		{
			name:   "DifferentModel",
			models: []string{"claude-sonnet-5-5"},
			want:   ErrModelUnavailable,
		},
		{
			name:      "RecursionUnavailable",
			models:    []string{"claude-opus-5-5[1m]"},
			recursive: true,
			want:      ErrRecursive,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := Spec{
				Message:   "assignment",
				Model:     "claude-opus-5-5[1m]",
				Effort:    "high",
				Recursive: tc.recursive,
			}
			if err := spec.ValidateSelection(t.Context(), Metadata{Models: tc.models}, nil, nil); !errors.Is(err, tc.want) {
				t.Errorf("validation error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestClaudeRouting(t *testing.T) {
	t.Parallel()
	models, err := llm.NewRegistry("http://provider.test")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	const id = "claude-sonnet-5-5"
	catalog := llm.NewFrozenCatalog(map[string]llm.Caps{
		id: {Supported: []llm.Effort{llm.EffortHigh}},
	})
	metadata := Metadata{
		Models:    ModelStrings(),
		Recursive: true,
	}
	t.Run("Hosted", func(t *testing.T) {
		selector := "ant/" + id
		if got, want := ModelSelector(&llm.Model{Backend: llm.Ant, ModelID: id}), selector; got != want {
			t.Errorf("hosted selector = %q, want %q", got, want)
		}
		if claude.IsModel(selector) {
			t.Errorf("hosted selector %q entered native route", selector)
		}
		model, err := LookupModel(models, selector)
		if os.Getenv("YAH_ALLOW_CLAUDE_API") != "1" {
			if !errors.Is(err, llm.ErrUnknownModel) {
				t.Errorf("gated lookup error = %v, want %v", err, llm.ErrUnknownModel)
			}
			if slices.Contains(metadata.Models, selector) {
				t.Errorf("gated selector %q advertised", selector)
			}
			return
		}
		if err != nil {
			t.Fatalf("LookupModel: %v", err)
		}
		if got := model.ModelID; got != id {
			t.Errorf("provider ID = %q, want %q", got, id)
		}
		if got, want := model.Backend, llm.Ant; got != want {
			t.Errorf("backend = %q, want %q", got, want)
		}
		if _, err := LookupModel(models, id); !errors.Is(err, llm.ErrUnknownModel) {
			t.Errorf("bare hosted lookup error = %v, want %v", err, llm.ErrUnknownModel)
		}
		spec := Spec{
			Message:   "review",
			Model:     selector,
			Effort:    "high",
			Recursive: true,
		}
		if err := spec.ValidateSelection(t.Context(), metadata, models, catalog); err != nil {
			t.Errorf("hosted recursive selection: %v", err)
		}
		spec.Effort = "max"
		if err := spec.ValidateSelection(t.Context(), metadata, models, catalog); !errors.Is(err, ErrUnsupportedEffort) {
			t.Errorf("hosted effort error = %v, want %v", err, ErrUnsupportedEffort)
		}
	})
	spec := Spec{
		Message: "review",
		Model:   id,
		Effort:  "max",
	}
	if err := spec.ValidateSelection(t.Context(), metadata, models, catalog); err != nil {
		t.Errorf("native selection: %v", err)
	}
	spec.Recursive = true
	if err := spec.ValidateSelection(t.Context(), metadata, models, catalog); !errors.Is(err, ErrRecursive) {
		t.Errorf("native recursion error = %v, want %v", err, ErrRecursive)
	}
	if _, err := LookupModel(models, "ant/opencode/glm-5.3"); !errors.Is(err, llm.ErrUnknownModel) {
		t.Errorf("non-Ant prefix error = %v, want %v", err, llm.ErrUnknownModel)
	}
}
