package llm

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"
)

func TestModelJSONOptionalSettings(t *testing.T) {
	for _, model := range []Model{
		{},
		{
			Compaction:     1024,
			ThinkingBudget: 2048,
			ChatTimeout:    Duration(2 * time.Minute),
			RetryBackoff:   Duration(1500 * time.Millisecond),
			TopP:           new(0.0),
			TopK:           new(0),
			MinP:           new(0.0),
		},
	} {
		body, err := json.Marshal(model)
		if err != nil {
			t.Fatalf("Marshal model: %v", err)
		}
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(body, &fields); err != nil {
			t.Fatalf("Unmarshal model fields: %v", err)
		}
		for name, want := range map[string]string{
			"compaction":     `1024`,
			"thinkingBudget": `2048`,
			"chatTimeout":    `"2m0s"`,
			"retryBackoff":   `"1.5s"`,
			"topP":           `0`,
			"topK":           `0`,
			"minP":           `0`,
		} {
			if model.Compaction == 0 {
				want = ""
			}
			if got := string(fields[name]); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
	}
}

func TestDurationJSON(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    time.Duration
		wantErr bool
	}{
		{
			name:  "StringForm",
			input: `"10m0s"`,
			want:  10 * time.Minute,
		},
		{
			name:  "StringFormShort",
			input: `"1s"`,
			want:  time.Second,
		},
		{
			name:  "ZeroString",
			input: `"0s"`,
			want:  0,
		},
		{
			name:    "BadString",
			input:   `"notaduration"`,
			wantErr: true,
		},
		{
			name:    "BadType",
			input:   `true`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d Duration
			err := json.Unmarshal([]byte(tc.input), &d)
			if tc.wantErr {
				if err == nil {
					t.Fatal("Unmarshal = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Unmarshal error: %v", err)
			}
			if got, want := time.Duration(d), tc.want; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}

	t.Run("RoundTrip", func(t *testing.T) {
		orig := Duration(5 * time.Minute)
		b, err := json.Marshal(orig)
		if err != nil {
			t.Fatalf("Marshal error: %v", err)
		}
		if got, want := string(b), `"5m0s"`; got != want {
			t.Errorf("Marshal = %s, want %s", got, want)
		}
		var got Duration
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal error: %v", err)
		}
		if got != orig {
			t.Errorf("round-trip got %v, want %v", time.Duration(got), time.Duration(orig))
		}
	})
}

func TestModelValidate(t *testing.T) {
	valid := func() Model {
		return Model{
			URI:             "https://example.test",
			Backend:         OpenCode,
			ModelID:         "qwen3-32b",
			Temperature:     0.7,
			MaxOutputTokens: 1024,
			ContextWindow:   8192,
		}
	}
	cases := []struct {
		name     string
		mutate   func(*Model)
		wantErr  bool
		sentinel error
	}{
		{name: "Complete", mutate: func(*Model) {}},
		{
			name:     "MissingURI",
			mutate:   func(m *Model) { m.URI = "" },
			wantErr:  true,
			sentinel: errConfigURIRequired,
		},
		{
			name:    "MissingModel",
			mutate:  func(m *Model) { m.ModelID = "" },
			wantErr: true,
		},
		{
			name:    "MissingMaxOutputTokens",
			mutate:  func(m *Model) { m.MaxOutputTokens = 0 },
			wantErr: true,
		},
		{name: "ValidCompaction", mutate: func(m *Model) { m.Compaction = m.ContextWindow - 1 }},
		{
			name:     "NegativeCompaction",
			mutate:   func(m *Model) { m.Compaction = -1 },
			wantErr:  true,
			sentinel: errCompactionThreshold,
		},
		{
			name:     "CompactionAtContextWindow",
			mutate:   func(m *Model) { m.Compaction = m.ContextWindow },
			wantErr:  true,
			sentinel: errCompactionThreshold,
		},
		{
			name:     "MissingContextWindow",
			mutate:   func(m *Model) { m.ContextWindow = 0 },
			wantErr:  true,
			sentinel: errContextWindowRequired,
		},
		{
			name:    "EffortWithoutTemperature",
			mutate:  func(m *Model) { m.Effort = "high"; m.Temperature = 0 },
			wantErr: true,
		},
		{name: "EffortWithTemperature", mutate: func(m *Model) { m.Effort = "high" }},
		{name: "NoneEffortWithoutTemperature", mutate: func(m *Model) { m.Effort = "none"; m.Temperature = 0 }},
		{name: "UnsetEffortWithoutTemperature", mutate: func(m *Model) { m.Effort = ""; m.Temperature = 0 }},
		{
			name:    "CapitalizedEffort",
			mutate:  func(m *Model) { m.Effort = "High" },
			wantErr: true,
		},
		{
			name:    "GarbageEffort",
			mutate:  func(m *Model) { m.Effort = "garbage" },
			wantErr: true,
		},
		{name: "UnsetBudget", mutate: func(m *Model) { m.ThinkingBudget = 0 }},
		{name: "MinBudget", mutate: func(m *Model) { m.ThinkingBudget = MinThinkingBudget }},
		{name: "MaxBudget", mutate: func(m *Model) { m.ThinkingBudget = MaxThinkingBudget }},
		{
			name:    "BudgetBelowMin",
			mutate:  func(m *Model) { m.ThinkingBudget = MinThinkingBudget - 1 },
			wantErr: true,
		},
		{
			name:    "BudgetAboveMax",
			mutate:  func(m *Model) { m.ThinkingBudget = MaxThinkingBudget + 1 },
			wantErr: true,
		},
		{name: "OpenRouterExactoVariant", mutate: func(m *Model) { m.Backend = OpenRouter; m.OpenRouterVariant = "exacto" }},
		{name: "OpenRouterNitroVariant", mutate: func(m *Model) { m.Backend = OpenRouter; m.OpenRouterVariant = "nitro" }},
		{
			name:     "InvalidOpenRouterVariant",
			mutate:   func(m *Model) { m.Backend = OpenRouter; m.OpenRouterVariant = "fast" },
			wantErr:  true,
			sentinel: errOpenRouterVariantInvalid,
		},
		{
			name:     "VariantOnVLLM",
			mutate:   func(m *Model) { m.OpenRouterVariant = "exacto" },
			wantErr:  true,
			sentinel: errOpenRouterVariantInvalid,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := valid()
			tc.mutate(&m)
			err := m.Validate()
			if got, want := err != nil, tc.wantErr; got != want {
				t.Errorf("Validate() error = %v, want error %t", err, want)
			}
			if tc.sentinel != nil && !errors.Is(err, tc.sentinel) {
				t.Errorf("Validate() error = %v, want %v", err, tc.sentinel)
			}
		})
	}
}

func testRegistry(t *testing.T) *Registry {
	t.Helper()
	registry, err := NewRegistry("http://proxy.example")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return registry
}

func TestRegistryBindsBuiltInModelsWithoutRuntimeURI(t *testing.T) {
	const proxyURL = "https://proxy.example"
	registry, err := NewRegistry(proxyURL)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	for _, model := range Models {
		if got, want := model.URI, ""; got != want {
			t.Errorf("model %q URI = %q, want %q", model.ModelID, got, want)
		}
		bound, err := registry.Lookup(model.ModelID)
		if err != nil {
			t.Fatalf("Lookup(%q): %v", model.ModelID, err)
		}
		if got, want := bound.URI, proxyURL; got != want {
			t.Errorf("bound model %q URI = %q, want %q", model.ModelID, got, want)
		}
	}
}

func TestRegistryBindsAndDetachesModels(t *testing.T) {
	registry, err := NewRegistry("https://proxy.example/")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	first, err := registry.Lookup(DefaultModelID)
	if err != nil {
		t.Fatalf("first Lookup: %v", err)
	}
	second, err := registry.Lookup(DefaultModelID)
	if err != nil {
		t.Fatalf("second Lookup: %v", err)
	}
	if got, want := first.URI, "https://proxy.example"; got != want {
		t.Errorf("URI = %q, want %q", got, want)
	}
	first.URI = "https://mutated.example"
	if first.TopP != nil {
		*first.TopP = 0
	}
	if got, want := second.URI, "https://proxy.example"; got != want {
		t.Errorf("detached URI = %q, want %q", got, want)
	}
}

func TestRegistryRebindChangesOnlyURI(t *testing.T) {
	registry := testRegistry(t)
	historical := *ORDeepSeekV4Pro0813
	historical.URI = "http://old-proxy.example"
	historical.Personality = "historical"
	historical.ContextWindow = 123456
	historical.Compaction = 0
	historical.OpenRouterVariant = "nitro"
	rebound, err := registry.Rebind(historical)
	if err != nil {
		t.Fatalf("Rebind: %v", err)
	}
	if got, want := rebound.URI, "http://proxy.example"; got != want {
		t.Errorf("URI = %q, want %q", got, want)
	}
	if got, want := rebound.Personality, historical.Personality; got != want {
		t.Errorf("Personality = %q, want %q", got, want)
	}
	if got, want := rebound.ContextWindow, historical.ContextWindow; got != want {
		t.Errorf("ContextWindow = %d, want %d", got, want)
	}
	if got, want := rebound.Compaction, historical.Compaction; got != want {
		t.Errorf("Compaction = %d, want %d", got, want)
	}
	if got, want := rebound.OpenRouterVariant, historical.OpenRouterVariant; got != want {
		t.Errorf("OpenRouterVariant = %q, want %q", got, want)
	}
	if got, want := historical.URI, "http://old-proxy.example"; got != want {
		t.Errorf("historical URI = %q, want %q", got, want)
	}
}

func TestRegistryRejectsInvalidProxyURL(t *testing.T) {
	for _, endpoint := range []string{"", "proxy:9001", "ftp://proxy.example"} {
		t.Run(endpoint, func(t *testing.T) {
			_, err := NewRegistry(endpoint)
			if !errors.Is(err, ErrRegistryEndpoint) {
				t.Errorf("error = %v, want %v", err, ErrRegistryEndpoint)
			}
		})
	}
}

func TestModelIDs(t *testing.T) {
	seen := make(map[string]bool)
	for _, m := range Models {
		if seen[m.ModelID] {
			t.Errorf("duplicate slug %q", m.ModelID)
		}
		seen[m.ModelID] = true
	}
	if !seen[CodexGPT61Sol.ModelID] {
		t.Errorf("Models missing %q", CodexGPT61Sol.ModelID)
	}
}
