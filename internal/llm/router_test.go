package llm

import (
	"encoding/json/v2"
	"slices"
	"testing"
)

func TestNewRouter(t *testing.T) {
	t.Run("Unknown", func(t *testing.T) {
		r, err := newRouter(Backend("fireworks"), "", "", nil)
		if err == nil {
			t.Error("err = nil, want an unknown backend error")
		}
		if r != nil {
			t.Errorf("router = %v, want nil", r)
		}
	})

	// Codex is handled in internal/codex,
	// never through the router.
	t.Run("Codex", func(t *testing.T) {
		r, err := newRouter(Codex, "gpt-6.1-sol", "", nil)
		if err == nil {
			t.Error("err = nil, want an unknown backend error")
		}
		if r != nil {
			t.Errorf("router = %v, want nil", r)
		}
	})
}

func TestOpencodeApply(t *testing.T) {
	cases := []struct {
		name    string
		def     Effort
		perTurn Effort
		budget  int
		want    string // want reasoning_effort, "" means omitted
	}{
		{
			name: "ModelDefault",
			def:  "high",
			want: "high",
		},
		{
			name:    "PerTurnOverride",
			def:     "low",
			perTurn: "max",
			want:    "max",
		},
		{name: "NoneEmitsNothing", def: "none"},
		{
			name:    "PerTurnNoneEmitsNothing",
			def:     "high",
			perTurn: "none",
		},
		{name: "UnsetEmitsNothing"},
		{
			name:   "BudgetDropped",
			def:    "high",
			budget: 4096,
			want:   "high",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := newRouter(OpenCode, "opencode/glm-5.3", c.def, nil)
			if err != nil {
				t.Fatalf("newRouter: %v", err)
			}
			body := openAIRequest{Model: "opencode/glm-5.3"}
			r.Apply(&body, &Request{ReasoningEffort: c.perTurn, ThinkingBudget: c.budget})

			if got := body.ReasoningEffort; got != c.want {
				t.Errorf("reasoning_effort = %q, want %q", got, c.want)
			}
			if got, want := body.Model, "glm-5.3"; got != want {
				t.Errorf("model = %q, want %q (registry slug stripped)", got, want)
			}
			if body.Reasoning != nil || body.Provider != nil {
				t.Errorf("non-portable directive: reasoning=%v provider=%v", body.Reasoning, body.Provider)
			}
		})
	}
}

func TestOpenRouterApplyBudget(t *testing.T) {
	cases := []struct {
		name    string
		def     Effort
		perTurn Effort
		budget  int
		want    string // marshaled reasoning, "" means omitted
	}{
		{
			name:   "BudgetCoexistsWithEffort",
			def:    "high",
			budget: 4096,
			want:   `{"effort":"high","max_tokens":4096}`,
		},
		{
			name:   "BudgetWithUnsetEffort",
			budget: 8192,
			want:   `{"max_tokens":8192}`,
		},
		{
			name:   "NoneDropsBudget",
			def:    "none",
			budget: 4096,
			want:   `{"enabled":false}`,
		},
		{
			name:    "PerTurnNoneDropsBudget",
			def:     "high",
			perTurn: "none",
			budget:  4096,
			want:    `{"enabled":false}`,
		},
		{
			name:   "ZeroOmitsBudget",
			def:    "high",
			budget: 0,
			want:   `{"effort":"high"}`,
		},
		{name: "UnsetAll", want: ""},
		{
			name: "ModelDefaultLow",
			def:  "low",
			want: `{"effort":"low"}`,
		},
		{
			name:    "PerTurnOverride",
			def:     "low",
			perTurn: "high",
			want:    `{"effort":"high"}`,
		},
		{
			name: "ModelDefaultNone",
			def:  "none",
			want: `{"enabled":false}`,
		},
		{
			name:    "PerTurnNoneOverride",
			def:     "high",
			perTurn: "none",
			want:    `{"enabled":false}`,
		},
		{
			name:    "PerTurnLevelOverNone",
			def:     "none",
			perTurn: "high",
			want:    `{"effort":"high"}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := newRouter(OpenRouter, "", c.def, nil)
			if err != nil {
				t.Fatalf("newRouter: %v", err)
			}
			var body openAIRequest
			r.Apply(&body, &Request{ReasoningEffort: c.perTurn, ThinkingBudget: c.budget})
			var got string
			if body.Reasoning != nil {
				b, err := json.Marshal(body.Reasoning)
				if err != nil {
					t.Fatalf("marshal reasoning: %v", err)
				}
				got = string(b)
			}
			if got != c.want {
				t.Errorf("reasoning = %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseIgnoredProviders(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{name: "Empty"},
		{name: "Whitespace", raw: " : \t:\n"},
		{
			name: "Providers",
			raw:  " makora:open-inference: : sail-research ",
			want: []string{"makora", "open-inference", "sail-research"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseIgnoredProviders(tc.raw); !slices.Equal(got, tc.want) {
				t.Errorf("ParseIgnoredProviders(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestOpenRouterApplyIgnoreProviders(t *testing.T) {
	cases := []struct {
		name    string
		backend Backend
		modelID string
		ignored []string
		want    string
	}{
		{
			name:    "DeepSeekFlashEmpty",
			backend: OpenRouter,
			modelID: "deepseek/deepseek-v4.1-flash",
			want:    `{"data_collection":"deny"}`,
		},
		{
			name:    "Configured",
			backend: OpenRouter,
			modelID: "deepseek/deepseek-v4.1-flash",
			ignored: []string{"makora", "open-inference"},
			want:    `{"data_collection":"deny","ignore":["makora","open-inference"]}`,
		},
		{
			name:    "OtherModel",
			backend: OpenRouter,
			modelID: "deepseek/deepseek-v4-pro",
			ignored: []string{"sail-research"},
			want:    `{"data_collection":"deny","ignore":["sail-research"]}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := newRouter(c.backend, c.modelID, "", c.ignored)
			if err != nil {
				t.Fatalf("newRouter: %v", err)
			}
			var body openAIRequest
			r.Apply(&body, &Request{})
			var got string
			if body.Provider != nil {
				b, err := json.Marshal(body.Provider)
				if err != nil {
					t.Fatalf("marshal provider: %v", err)
				}
				got = string(b)
			}
			if got != c.want {
				t.Errorf("provider = %q, want %q", got, c.want)
			}
		})
	}
}
