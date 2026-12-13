package llm

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestRegisteredCompactionDefaults(t *testing.T) {
	t.Parallel()
	models := startupModels("1", "1")
	registry, err := newRegistry(models, "http://proxy.test")
	if err != nil {
		t.Fatalf("newRegistry: %v", err)
	}
	for _, model := range models {
		registered, err := registry.Lookup(model.ModelID)
		if err != nil {
			t.Fatalf("Lookup(%q): %v", model.ModelID, err)
		}
		if got, want := registered.Compaction, model.ContextWindow/4; got != want {
			t.Errorf("%s threshold = %d, want %d tokens", model.ModelID, got, want)
		}
	}
}

func TestOpenRouterAlternativesStartupModels(t *testing.T) {
	ids := []string{"z-ai/glm-5.3", "z-ai/glm-5.3-flash", "moonshotai/kimi-k3"}
	for _, tc := range []struct {
		name, claude, alternatives string
	}{
		{name: "Default"},
		{name: "OptIn", alternatives: "1"},
		{name: "Other", alternatives: "true"},
		{name: "Zero", alternatives: "0"},
		{name: "ClaudeOnly", claude: "1"},
		{
			name:         "Both",
			claude:       "1",
			alternatives: "1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry, err := newRegistry(startupModels(tc.claude, tc.alternatives), "http://proxy.test")
			if err != nil {
				t.Fatalf("newRegistry: %v", err)
			}
			for _, id := range ids {
				_, err := registry.Lookup(id)
				if tc.alternatives == "1" {
					if err != nil {
						t.Errorf("Lookup(%q): %v", id, err)
					}
					continue
				}
				if !errors.Is(err, ErrUnknownModel) {
					t.Errorf("Lookup(%q) error = %v, want %v", id, err, ErrUnknownModel)
				}
				if _, err := registry.Rebind(Model{ModelID: id}); !errors.Is(err, ErrUnknownModel) {
					t.Errorf("Rebind(%q) error = %v, want %v", id, err, ErrUnknownModel)
				}
			}
			for _, id := range []string{"deepseek/deepseek-v4-pro-0813", "deepseek/deepseek-v4.1-flash"} {
				if _, err := registry.Lookup(id); err != nil {
					t.Errorf("Lookup(%q): %v", id, err)
				}
			}
			_, err = registry.Lookup("claude-haiku-5-5")
			if tc.claude == "1" {
				if err != nil {
					t.Errorf("Claude Lookup: %v", err)
				}
			} else if !errors.Is(err, ErrUnknownModel) {
				t.Errorf("Claude Lookup error = %v, want %v", err, ErrUnknownModel)
			}
		})
	}
}

func TestClaudeCatalog(t *testing.T) {
	var models []*Model
	for _, m := range startupModels("1", "") {
		if m.Backend == Ant {
			models = append(models, m)
		}
	}
	registry, err := newRegistry(models, "http://unused.test")
	if err != nil {
		t.Fatalf("newRegistry: %v", err)
	}
	catalog, err := LoadCatalog(t.Context(), registry, nil)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	for _, m := range models {
		caps, err := catalog.Capabilities(t.Context(), m)
		if err != nil {
			t.Fatalf("Capabilities: %v", err)
		}
		for _, effort := range []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax} {
			if got := Clamp(effort, caps); got != effort {
				t.Errorf("%s clamp = %q, want %q", m.ModelID, got, effort)
			}
		}
		want := EffortLow
		if m.ModelID == "claude-haiku-5-5" {
			want = EffortNone
		}
		if got := Clamp(EffortNone, caps); got != want {
			t.Errorf("%s clamp none = %q, want %q", m.ModelID, got, want)
		}
		if caps.SupportsBudget {
			t.Errorf("budget = %t, want false", caps.SupportsBudget)
		}
	}
}

func TestGPTFamiliesAndDistinctVersions(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want string
	}{
		{"gpt-6.1-sol", "gpt-sol"},
		{"gpt-6.2-sol", "gpt-sol"},
		{"gpt-6-astra", "gpt-astra"},
		{"gpt-6.3-astra", "gpt-astra"},
		{"gpt-6.1-terra", "gpt-terra"},
		{"gpt-5.6-luna", "gpt-luna"},
		{"gpt-sol", ""},
		{"deepseek/deepseek-v4-pro-0813", ""},
	} {
		if got := GPTFamily(tc.id); got != tc.want {
			t.Errorf("GPTFamily(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
	registry, err := NewRegistry("http://proxy.test")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	versions := registry.GPTVersions("gpt-sol")
	var ids []string
	for _, model := range versions {
		ids = append(ids, model.ModelID)
	}
	slices.Sort(ids)
	if want := []string{"gpt-6.1-sol", "gpt-6.2-sol"}; !slices.Equal(ids, want) {
		t.Errorf("versions = %v, want %v", ids, want)
	}
}

func TestEligibleGPTVersions(t *testing.T) {
	models, err := newRegistry([]*Model{CodexGPT61Sol, CodexGPT62Sol}, "http://provider.test")
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	catalog := NewFrozenCatalog(map[string]Caps{
		"gpt-6.1-sol": {Supported: []Effort{EffortLow, EffortHigh}},
		"gpt-6.2-sol": {Supported: []Effort{EffortHigh}},
	})
	for _, tc := range []struct {
		name   string
		family string
		effort Effort
		want   []string
		err    error
	}{
		{
			name:   "AllEligible",
			family: "gpt-sol",
			effort: EffortHigh,
			want:   []string{"gpt-6.1-sol", "gpt-6.2-sol"},
		},
		{
			name:   "OneEligible",
			family: "gpt-sol",
			effort: EffortLow,
			want:   []string{"gpt-6.1-sol"},
		},
		{
			name:   "Unsupported",
			family: "gpt-sol",
			effort: EffortMedium,
			err:    ErrGPTFamily,
		},
		{
			name:   "Unset",
			family: "gpt-sol",
			err:    ErrGPTFamily,
		},
		{
			name:   "NoDeployments",
			family: "gpt-astra",
			effort: EffortHigh,
			err:    ErrGPTFamily,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eligible, err := models.EligibleGPTVersions(t.Context(), catalog, tc.family, tc.effort)
			if !errors.Is(err, tc.err) {
				t.Errorf("eligibility error = %v, want %v", err, tc.err)
			}
			var got []string
			for _, model := range eligible {
				got = append(got, model.ModelID)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("eligible models = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPredicate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		want     float64
		invalid  bool
		cause    error
	}{
		{
			name:     "Probability",
			response: `{"model":"gemini-decision-1","answers":[{"type":"predicate","probability":0.96}],"usage":{}}`,
			want:     0.96,
		},
		{
			name:     "Zero",
			response: `{"answers":[{"type":"predicate","probability":0}]}`,
		},
		{
			name:     "One",
			response: `{"answers":[{"type":"predicate","probability":1}]}`,
			want:     1,
		},
		{
			name:     "MissingProbability",
			response: `{"answers":[{"type":"predicate"}]}`,
			invalid:  true,
		},
		{
			name:     "NullProbability",
			response: `{"answers":[{"type":"predicate","probability":null}]}`,
			invalid:  true,
		},
		{
			name:     "Negative",
			response: `{"answers":[{"type":"predicate","probability":-0.1}]}`,
			invalid:  true,
		},
		{
			name:     "TooLarge",
			response: `{"answers":[{"type":"predicate","probability":1.1}]}`,
			invalid:  true,
		},
		{
			name:     "WrongType",
			response: `{"answers":[{"type":"other","probability":0.5}]}`,
			invalid:  true,
		},
		{
			name:     "NoAnswers",
			response: `{}`,
			invalid:  true,
		},
		{
			name:     "ExtraAnswer",
			response: `{"answers":[{"type":"predicate","probability":0},{"type":"predicate","probability":1}]}`,
			invalid:  true,
		},
		{
			name:     "Malformed",
			response: `{`,
			invalid:  true,
		},
		{
			name:     "APIError",
			response: `{"answers":"invalid","error":{"message":"context length exceeded"}}`,
			invalid:  true,
			cause:    ErrContextCapacity,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := nonChatServer(t, "/v1/decisions", `{"model":"gemini-decision-1","input":"The sky is blue.","questions":[{"type":"predicate","instructions":"Is the sky blue?"}]}`, tc.response)
			got, err := Predicate(t.Context(), srv.Client(), "http://proxy.test/", "The sky is blue.", "Is the sky blue?")
			if tc.invalid {
				if !errors.Is(err, errInvalidResponse) {
					t.Errorf("error = %v, want %v", err, errInvalidResponse)
				}
				if tc.cause != nil && !errors.Is(err, tc.cause) {
					t.Errorf("error cause = %v, want %v", err, tc.cause)
				}
				return
			}
			if err != nil {
				t.Errorf("Predicate error = %v, want nil", err)
			}
			if got != tc.want {
				t.Errorf("probability = %v, want %v", got, tc.want)
			}
		})
	}
}

func nonChatServer(t *testing.T, endpoint, request, response string) *httptest.Server {
	t.Helper()
	var want any
	if err := json.Unmarshal([]byte(request), &want); err != nil {
		t.Fatalf("decode request fixture: %v", err)
	}
	return httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Method, "POST"; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.RequestURI(), endpoint; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("Content-Type"), "application/json"; got != want {
			t.Errorf("Content-Type = %q, want %q", got, want)
		}
		if got, want := r.Header.Get(security.HeaderBackend), "opencode"; got != want {
			t.Errorf("%s = %q, want %q", security.HeaderBackend, got, want)
		}
		for _, header := range []string{"Authorization", "Cookie", security.HeaderSession, security.HeaderOpencodeSession} {
			if got := r.Header.Get(header); got != "" {
				t.Errorf("%s = %q, want empty", header, got)
			}
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		var got any
		if err := json.Unmarshal(data, &got); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("request = %s, want %s", data, request)
		}
		if _, err := fmt.Fprint(w, response); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
}

func TestEmbeddings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		invalid  bool
		cause    error
	}{
		{
			name:     "Reordered",
			response: `{"data":[{"index":1,"embedding":[-2.5,3]},{"index":0,"embedding":[0,1]}]}`,
		},
		{
			name:     "MissingIndex",
			response: `{"data":[{"embedding":[0,1]},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "NullIndex",
			response: `{"data":[{"index":null,"embedding":[0,1]},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "Duplicate",
			response: `{"data":[{"index":0,"embedding":[0,1]},{"index":0,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "Negative",
			response: `{"data":[{"index":-1,"embedding":[0,1]},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "OutOfRange",
			response: `{"data":[{"index":0,"embedding":[0,1]},{"index":2,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "MissingRecord",
			response: `{"data":[{"index":0,"embedding":[0,1]}]}`,
			invalid:  true,
		},
		{
			name:     "EmptyVector",
			response: `{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "MissingVector",
			response: `{"data":[{"index":0},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "NullComponent",
			response: `{"data":[{"index":0,"embedding":[null,1]},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "UnequalDimensions",
			response: `{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "NonNumeric",
			response: `{"data":[{"index":0,"embedding":["0",1]},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "Overflow",
			response: `{"data":[{"index":0,"embedding":[1e100,1]},{"index":1,"embedding":[2,3]}]}`,
			invalid:  true,
		},
		{
			name:     "APIError",
			response: `{"data":[{"index":1,"embedding":[2,3]},{"index":0,"embedding":[0,1]}],"error":"context length exceeded"}`,
			invalid:  true,
			cause:    ErrContextCapacity,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := nonChatServer(t, "/v1/embeddings", `{"model":"qwen3-embedding-8b","input":["hello","goodbye"]}`, tc.response)
			got, err := Embeddings(t.Context(), srv.Client(), "http://proxy.test", []string{"hello", "goodbye"})
			if tc.invalid {
				if !errors.Is(err, errInvalidResponse) {
					t.Errorf("error = %v, want %v", err, errInvalidResponse)
				}
				if tc.cause != nil && !errors.Is(err, tc.cause) {
					t.Errorf("error cause = %v, want %v", err, tc.cause)
				}
				if got != nil {
					t.Errorf("vectors = %v, want nil", got)
				}
				return
			}
			if err != nil {
				t.Errorf("Embeddings error = %v, want nil", err)
			}
			want := [][]float32{{0, 1}, {-2.5, 3}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("vectors = %v, want %v", got, want)
			}
		})
	}
}

func TestEmbeddingsHTTPFailure(t *testing.T) {
	srv := statusServer(t, http.StatusBadRequest, `{"error":"failed"}`)
	got, err := Embeddings(t.Context(), srv.Client(), "http://proxy.test", []string{"input"})
	var he *httpError
	if !errors.As(err, &he) {
		t.Errorf("error = %v, want *httpError", err)
	} else if he.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", he.StatusCode, http.StatusBadRequest)
	}
	if got != nil {
		t.Errorf("vectors = %v, want nil", got)
	}
}

func TestEmptyEmbeddings(t *testing.T) {
	got, err := Embeddings(t.Context(), nil, ":invalid", nil)
	if err != nil {
		t.Errorf("error = %v, want nil", err)
	}
	if len(got) != 0 {
		t.Errorf("vectors = %v, want empty", got)
	}
}

func TestOpenCodeChatModels(t *testing.T) {
	registry, err := newRegistry(startupModels("", ""), "http://proxy.test")
	if err != nil {
		t.Fatalf("newRegistry: %v", err)
	}
	for _, tc := range []struct {
		id     string
		output int
		effort Effort
	}{
		{"opencode/glm-5.4", 131072, EffortHigh},
		{"opencode/minimax-m4", 262144, EffortMax},
	} {
		t.Run(tc.id, func(t *testing.T) {
			model, err := registry.Lookup(tc.id)
			if err != nil {
				t.Fatalf("Lookup: %v", err)
			}
			if got, want := model.Backend, OpenCode; got != want {
				t.Errorf("backend = %q, want %q", got, want)
			}
			if got, want := model.ContextWindow, 1_000_000; got != want {
				t.Errorf("context window = %d, want %d", got, want)
			}
			if got, want := model.Compaction, 250_000; got != want {
				t.Errorf("compaction = %d, want %d", got, want)
			}
			if got := model.MaxOutputTokens; got != tc.output {
				t.Errorf("max output = %d, want %d", got, tc.output)
			}
			if got := model.Effort; got != tc.effort {
				t.Errorf("effort = %q, want %q", got, tc.effort)
			}
			if got, want := model.Temperature, 1.0; got != want {
				t.Errorf("temperature = %g, want %g", got, want)
			}
			if model.TopP != nil || model.TopK != nil || model.MinP != nil {
				t.Errorf("optional sampling = (%v, %v, %v), want unset", model.TopP, model.TopK, model.MinP)
			}
		})
	}
}
